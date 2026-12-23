// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package preemption provides workload preemption types and simulation adapters
// that bridge the library's PreemptionVictim and PreemptionFilter interfaces to
// the scheduler framework's PreemptionManager and ReprieveFilter interfaces.
package preemption

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"
)

// EvaluateWorkloadPreemption finds the minimal prefix of victims from opts.PotentialVictims
// (yielded in preemption preference order, most preferred for preemption first) that allows
// the workload to fit, and then reprieves unneeded victims in reverse preemption preference
// order (least preferred for preemption first).
// It uses exponential and binary search (with reprieval disabled) to locate the minimal
// fitting prefix, followed by a final reprieval pass on the minimal winning prefix.
// Because exponential search doubles the prefix size at each step, it may pull more
// victims from opts.PotentialVictims than strictly needed (for example, pulling 8 victims
// when 6 suffice) before binary search narrows down to the exact minimal prefix.
// If opts.PreemptionFilter is set, it tracks active victims in the prefix and uses MayFit
// as a fast pre-check to skip probing prefixes or attempting victim reprievals that cannot
// satisfy external constraints. When opts.PreemptionFilter is nil, this pre-check is skipped.
// It returns the PodGroupPostFilterResult from the final pass along with the exact caller-provided
// victims from opts.PotentialVictims that were not reprieved.
func EvaluateWorkloadPreemption(
	ctx context.Context,
	schedFramework framework.Framework,
	podGroupCycleState *framework.CycleState,
	podGroupInfo fwk.PodGroupInfo,
	pgSchedulingFunc fwk.PodGroupSchedulingFunc,
	opts WorkloadPreemptionOptions,
) (*fwk.PodGroupPostFilterResult, []PreemptionVictim, *fwk.Status) {
	pm, ok := schedFramework.PreemptionManager().(*prefixPreemptionManager)
	if !ok {
		return nil, nil, fwk.AsStatus(fmt.Errorf(
			"unexpected PreemptionManager type %T, want one from NewPrefixPreemptionManager",
			schedFramework.PreemptionManager()))
	}
	if opts.PotentialVictims == nil {
		return nil, nil, fwk.NewStatus(fwk.Unschedulable)
	}
	pm.preemptionFilter = opts.PreemptionFilter
	defer pm.reset()

	probe := func() (*fwk.PodGroupPostFilterResult, *fwk.Status) {
		if opts.PreemptionFilter != nil && !opts.PreemptionFilter.MayFit() {
			return nil, fwk.NewStatus(fwk.Unschedulable)
		}
		return schedFramework.RunPodGroupPostFilterPlugins(ctx, podGroupCycleState, podGroupInfo, pgSchedulingFunc)
	}

	// Step 1: Exponential search over opts.PotentialVictims (with allowReprieve = false)
	// to bracket the minimal fitting prefix within (lo, hi].
	lo := 0
	target := 1
	found := false

	for v := range opts.PotentialVictims {
		sv, err := newSimPreemptionVictim(v, len(pm.victims))
		if err != nil {
			return nil, nil, fwk.AsStatus(err)
		}
		pm.victims = append(pm.victims, sv)

		if len(pm.victims) < target {
			continue
		}

		pm.moveCursor(len(pm.victims))
		_, status := probe()
		if status.IsError() {
			return nil, nil, status
		}
		if status.IsSuccess() {
			found = true
			break
		}
		lo = pm.cursor
		target *= 2
	}

	// If the iterator ended mid-step with unprobed victims above lo, probe the full slice.
	if !found {
		if len(pm.victims) <= lo {
			return nil, nil, fwk.NewStatus(fwk.Unschedulable)
		}
		pm.moveCursor(len(pm.victims))
		_, status := probe()
		if status.IsError() {
			return nil, nil, status
		}
		if !status.IsSuccess() {
			return nil, nil, fwk.NewStatus(fwk.Unschedulable)
		}
	}

	// Step 2: Binary search over (lo, hi] with allowReprieve = false to locate minimal fitting prefix hi.
	hi := pm.cursor
	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		pm.moveCursor(mid)
		_, status := probe()
		if status.IsError() {
			return nil, nil, status
		}
		if status.IsSuccess() {
			hi = mid
		} else {
			lo = mid
		}
	}

	// Step 3: Final reprieval pass on minimal prefix pm.victims[0:hi] with allowReprieve = true.
	// Note: Step 3 intentionally re-runs RunPodGroupPostFilterPlugins (and thus pgSchedulingFunc)
	// on pm.victims[0:hi] to respect upstream PodGroupEvaluator.Preempt's StartMutations/EndMutations lifecycle.
	// Avoiding the second pgSchedulingFunc call at hi by reusing the placement from Step 2
	// is a potential future optimization if profiling ever indicates a bottleneck.
	pm.moveCursor(hi)
	pm.allowReprieve = true
	postFilterResult, status := probe()
	if status.IsError() {
		return nil, nil, status
	}
	if !status.IsSuccess() {
		return nil, nil, fwk.NewStatus(fwk.Unschedulable)
	}
	return postFilterResult, pm.preemptedVictims(), nil
}

// simPreemptionVictim adapts a PreemptionVictim to the framework's PreemptionVictim interface.
type simPreemptionVictim struct {
	victim    PreemptionVictim
	pods      []fwk.PodInfo
	index     int
	reprieved bool
}

var _ fwk.PreemptionVictim = (*simPreemptionVictim)(nil)

func validateVictim(v PreemptionVictim) error {
	if v == nil {
		return fmt.Errorf("preemption victim cannot be nil")
	}
	for _, p := range v.Pods() {
		if p == nil {
			return fmt.Errorf("preemption victim pod cannot be nil")
		}
		if p.Spec.NodeName == "" {
			return fmt.Errorf("preemption victim pod cannot be unscheduled")
		}
	}
	return nil
}

func newSimPreemptionVictim(v PreemptionVictim, index int) (*simPreemptionVictim, error) {
	if err := validateVictim(v); err != nil {
		return nil, err
	}
	rawPods := v.Pods()
	podInfos := make([]fwk.PodInfo, 0, len(rawPods))
	for _, p := range rawPods {
		pi, err := framework.NewPodInfo(p)
		if err != nil {
			return nil, fmt.Errorf("failed to create PodInfo for victim pod: %w", err)
		}
		podInfos = append(podInfos, pi)
	}
	return &simPreemptionVictim{
		victim: v,
		pods:   podInfos,
		index:  index,
	}, nil
}

func (v *simPreemptionVictim) Pods() []fwk.PodInfo {
	return v.pods
}

// TODO: Support PodDisruptionBudget violation counting during preemption simulation,
// matching kube-scheduler's FilterVictimsWithPDBViolation behavior.
func (v *simPreemptionVictim) NumPDBViolations() int {
	return 0
}

// Type returns a value which is only used for metrics by the upstream.
// Since metrics are not registered in scheduler-library, the returned value is not relevant.
func (v *simPreemptionVictim) Type() fwk.EntityKeyType {
	return fwk.PodGroupKeyType
}

// prefixPreemptionManager provides candidate victims and creates a ReprieveFilter
// for prefix-search and reprieval preemption simulations.
type prefixPreemptionManager struct {
	victims          []*simPreemptionVictim
	cursor           int
	preemptionFilter PreemptionFilter
	allowReprieve    bool
}

var _ fwk.PreemptionManager = (*prefixPreemptionManager)(nil)

// NewPrefixPreemptionManager is the PreemptionManagerFactory that EvaluateWorkloadPreemption requires
// the Framework to be built with. Between EvaluateWorkloadPreemption calls the
// PreemptionManager it creates holds no victims and allows no reprieval.
func NewPrefixPreemptionManager(_ fwk.Handle) fwk.PreemptionManager {
	return &prefixPreemptionManager{}
}

// reset returns the manager to the state NewPrefixPreemptionManager creates. It does not
// unpreempt victims, because callers read the filter's final state.
func (pm *prefixPreemptionManager) reset() {
	*pm = prefixPreemptionManager{}
}

// moveCursor moves the active prefix boundary to target (clamped to [0, len(pm.victims)]),
// marking or unmarking victims in PreemptionFilter between the current cursor and target.
func (pm *prefixPreemptionManager) moveCursor(target int) {
	target = max(0, min(target, len(pm.victims)))
	defer func() { pm.cursor = target }()

	if pm.preemptionFilter == nil {
		return
	}

	for pm.cursor < target {
		pm.preemptionFilter.PreemptVictim(pm.victims[pm.cursor].victim)
		pm.cursor++
	}
	for pm.cursor > target {
		pm.cursor--
		pm.preemptionFilter.UnpreemptVictim(pm.victims[pm.cursor].victim)
	}
}

func (pm *prefixPreemptionManager) GenerateVictims(
	_ context.Context,
	_ fwk.PodGroupInfo,
) ([]fwk.PreemptionVictim, *fwk.Status) {
	res := make([]fwk.PreemptionVictim, pm.cursor)
	for i := range pm.cursor {
		res[i] = pm.victims[i]
	}
	return res, nil
}

// CompareVictimSets compares set1 and set2 lexicographically by victim index, where a smaller
// index in pm.victims is more preferred to preempt.
func (pm *prefixPreemptionManager) CompareVictimSets(
	_ context.Context,
	set1, set2 []fwk.PreemptionVictim,
) int {
	// Callers pass both sets in reverse GenerateVictims order (descending by index),
	// so comparing from the start avoids preempting higher-index victims first.
	return slices.CompareFunc(set1, set2, func(a, b fwk.PreemptionVictim) int {
		return cmp.Compare(a.(*simPreemptionVictim).index, b.(*simPreemptionVictim).index)
	})
}

func (pm *prefixPreemptionManager) NewReprieveFilter(
	_ context.Context,
	_ []fwk.PreemptionVictim,
) fwk.ReprieveFilter {
	return &workloadReprieveFilter{
		allowReprieve: pm.allowReprieve,
		filter:        pm.preemptionFilter,
	}
}

// Executor returns a PreemptionExecutor that actuates nothing, because simulations only report
// the victims to the caller.
func (pm *prefixPreemptionManager) Executor() fwk.PreemptionExecutor {
	return &noopExecutor{}
}

// preemptedVictims returns all non-reprieved victims from the active prefix pm.victims[:pm.cursor].
func (pm *prefixPreemptionManager) preemptedVictims() []PreemptionVictim {
	var res []PreemptionVictim
	for _, sv := range pm.victims[:pm.cursor] {
		if !sv.reprieved {
			res = append(res, sv.victim)
		}
	}
	return res
}

// workloadReprieveFilter evaluates and tracks victim reprieval using PreemptionFilter.
type workloadReprieveFilter struct {
	allowReprieve bool
	filter        PreemptionFilter
}

var _ fwk.ReprieveFilter = (*workloadReprieveFilter)(nil)

func (rf *workloadReprieveFilter) ShouldAttemptReprieval(
	_ context.Context,
	victim fwk.PreemptionVictim,
) (bool, error) {
	if !rf.allowReprieve {
		return false, nil
	}
	if rf.filter == nil {
		return true, nil
	}
	sv, ok := victim.(*simPreemptionVictim)
	if !ok {
		return false, fmt.Errorf("unexpected PreemptionVictim type %T", victim)
	}
	rf.filter.UnpreemptVictim(sv.victim)
	mayFit := rf.filter.MayFit()
	rf.filter.PreemptVictim(sv.victim)
	return mayFit, nil
}

func (rf *workloadReprieveFilter) OnVictimReprieved(
	_ context.Context,
	victim fwk.PreemptionVictim,
) error {
	sv, ok := victim.(*simPreemptionVictim)
	if !ok {
		return fmt.Errorf("unexpected PreemptionVictim type %T", victim)
	}
	sv.reprieved = true
	if rf.filter != nil {
		rf.filter.UnpreemptVictim(sv.victim)
	}
	return nil
}

// noopExecutor is a no-op implementation of PreemptionExecutor, returned by
// prefixPreemptionManager.Executor.
type noopExecutor struct{}

var _ fwk.PreemptionExecutor = &noopExecutor{}

// IsPodRunningPreemption is a no-op implementation of IsPodRunningPreemption from PreemptionExecutor interface.
func (s *noopExecutor) IsPodRunningPreemption(_ types.UID) bool {
	return false
}

// IsPodGroupRunningPreemption is a no-op implementation of IsPodGroupRunningPreemption from PreemptionExecutor interface.
func (s *noopExecutor) IsPodGroupRunningPreemption(_ types.UID) bool {
	return false
}

// IsPodGroupWaitingForVictims is a no-op implementation of IsPodGroupWaitingForVictims from PreemptionExecutor interface.
func (s *noopExecutor) IsPodGroupWaitingForVictims(_ fwk.PodGroupInfo) bool {
	return false
}

// ActuatePodPreemption is a no-op implementation of ActuatePodPreemption from PreemptionExecutor interface.
func (s *noopExecutor) ActuatePodPreemption(_ context.Context, _ fwk.PreemptionCandidate, _ *v1.Pod, _ string) *fwk.Status {
	return nil
}

// ActuatePodGroupPreemption is a no-op implementation of ActuatePodGroupPreemption from PreemptionExecutor interface.
func (s *noopExecutor) ActuatePodGroupPreemption(_ context.Context, _ fwk.PreemptionCandidate, _ fwk.PodGroupInfo, _ string) *fwk.Status {
	return nil
}
