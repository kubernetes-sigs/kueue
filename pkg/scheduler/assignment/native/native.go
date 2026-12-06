/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package native

import (
	"context"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/assignment"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	"sigs.k8s.io/kueue/pkg/workload"
)

// NewPlanner returns a native implementation of assignment.Planner
// that utilizes the internal Kueue topology-assignment and preemption logic.
// It is meant to emulate the real scheduler via internally defined heuristics.
func NewPlanner(
	wl *workload.Info,
	snapshot *schdcache.Snapshot,
	preemptor *preemption.Preemptor,
	assigner *flavorassigner.FlavorAssigner,
	nodeFeasibilityEvaluator simulator.NodeFeasibilityEvaluator,
) assignment.Planner {
	return &nativePlanner{wl, snapshot, preemptor, assigner, nodeFeasibilityEvaluator}
}

var _ assignment.Planner = (*nativePlanner)(nil)

type nativePlanner struct {
	wl                       *workload.Info
	snapshot                 *schdcache.Snapshot
	preemptor                *preemption.Preemptor
	assigner                 *flavorassigner.FlavorAssigner
	nodeFeasibilityEvaluator simulator.NodeFeasibilityEvaluator
}

// Plan builds an assignment plan using kueue-native algorithms.
// As of right now, this implementation is expected to never return an Error-Plan.
func (p *nativePlanner) Plan(ctx context.Context, asgn *flavorassigner.Assignment, _ ...assignment.PlannerOption) assignment.Plan {
	log := log.FromContext(ctx)
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	var originalAsgn *flavorassigner.Assignment
	if asgn.RepresentativeMode() != flavorassigner.NoFit {
		if features.Enabled(features.TopologyAwareScheduling) &&
			features.Enabled(features.FlavorFungibility) &&
			p.shouldTryNextTASFlavor(cq) {
			orig := cloneAssignment(asgn)
			originalAsgn = &orig
			p.assignTopologyWithFlavorRetry(ctx, log, asgn)
			if asgn.RepresentativeMode() == flavorassigner.NoFit {
				p.assigner.AssignTopology(ctx, log, originalAsgn, p.topologyOpts()...)
				if originalAsgn.RepresentativeMode() != flavorassigner.NoFit {
					*asgn = *originalAsgn
					originalAsgn = nil
				}
			}
		} else {
			p.assigner.AssignTopology(ctx, log, asgn, p.topologyOpts()...)
		}
	}

	arm := asgn.RepresentativeMode()
	if arm != flavorassigner.Fit && p.deferForResidualTASPods(ctx, asgn, asgn.QuotaMode()) {
		return assignment.Plan{Assignment: asgn}
	}

	if arm == flavorassigner.Preempt {
		strategies := p.preemptor.GetPreemptionStrategyIterator(ctx, *p.wl, p.snapshot, *asgn, preemption.WithNodeFeasibilityEvaluator(p.nodeFeasibilityEvaluator))
		faPreemptionTargets := p.preemptor.GetTargetsWithStrategy(ctx, strategies)
		if len(faPreemptionTargets) > 0 {
			p.updateAssignmentForTAS(ctx, cq, asgn, faPreemptionTargets)
			return assignment.Plan{Assignment: asgn, PreemptionTargets: faPreemptionTargets}
		}
		if originalAsgn != nil && !flavorsEqual(asgn, originalAsgn) {
			p.assigner.AssignTopology(ctx, log, originalAsgn, p.topologyOpts()...)
			if origMode := originalAsgn.RepresentativeMode(); origMode == flavorassigner.Fit ||
				p.deferForResidualTASPods(ctx, originalAsgn, originalAsgn.QuotaMode()) {
				*asgn = *originalAsgn
				return assignment.Plan{Assignment: asgn}
			} else if origMode == flavorassigner.Preempt {
				origStrategies := p.preemptor.GetPreemptionStrategyIterator(ctx, *p.wl, p.snapshot, *originalAsgn, preemption.WithNodeFeasibilityEvaluator(p.nodeFeasibilityEvaluator))
				origTargets := p.preemptor.GetTargetsWithStrategy(ctx, origStrategies)
				if len(origTargets) > 0 {
					*asgn = *originalAsgn
					p.updateAssignmentForTAS(ctx, cq, asgn, origTargets)
					return assignment.Plan{Assignment: asgn, PreemptionTargets: origTargets}
				}
			}
		}
	}

	p.updateAssignmentForTAS(ctx, cq, asgn, nil)
	return assignment.Plan{Assignment: asgn, PreemptionTargets: nil}
}

func (p *nativePlanner) deferForResidualTASPods(ctx context.Context, asgn *flavorassigner.Assignment, quotaMode flavorassigner.FlavorAssignmentMode) bool {
	log := log.FromContext(ctx)
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	if !features.Enabled(features.TASResidualPodAccounting) || !features.Enabled(features.TopologyAwareScheduling) || quotaMode == flavorassigner.NoFit ||
		(!workload.IsExplicitlyRequestingTAS(p.wl.Obj.Spec.PodSets...) && !cq.IsTASOnly()) {
		return false
	}
	tasRequests := asgn.WorkloadsTopologyRequests(log, p.wl, cq)
	if len(tasRequests) == 0 {
		return false
	}
	for _, ps := range asgn.PodSets {
		if ps.Status.IsError() {
			return false
		}
	}
	restoreResidual, found, onlyDevices := p.snapshot.SimulateResidualTASPodRelease(ctx, log, p.wl)
	defer restoreResidual()
	if !found {
		return false
	}
	result := asgn.FindTopologyAssignments(
		ctx,
		cq,
		tasRequests,
		p.topologyOpts(schdcache.WithWorkloadInfo(p.wl))...,
	)
	if quotaMode != flavorassigner.Fit || result.Failure() != nil {
		// Victims can release quota at different times. Probe with the normal
		// policy selector, but only wait if no additional eviction is needed.
		strategies := p.preemptor.GetPreemptionStrategyIterator(ctx, *p.wl, p.snapshot, *asgn, preemption.WithNodeFeasibilityEvaluator(p.nodeFeasibilityEvaluator))
		targets := p.preemptor.GetTargetsWithStrategy(ctx, strategies)
		if len(targets) == 0 {
			return false
		}
		victims := make([]*workload.Info, 0, len(targets))
		for _, target := range targets {
			if !workload.IsEvicted(target.WorkloadInfo.Obj) {
				return false
			}
			victims = append(victims, target.WorkloadInfo)
		}
		restore := p.snapshot.SimulateRemovals(ctx, log, victims)
		defer restore()
		// The fit also waits for these victims, not only for devices being deallocated.
		onlyDevices = false
		result = asgn.FindTopologyAssignments(
			ctx,
			cq,
			tasRequests,
			p.topologyOpts(schdcache.WithWorkloadInfo(p.wl))...,
		)
	}
	if result.Failure() != nil {
		return false
	}
	for i := range asgn.PodSets {
		asgn.PodSets[i].Status = flavorassigner.Status{}
	}
	asgn.NoFitReason = ""
	asgn.UpdateForTASResult(log, cq, p.wl, result)
	asgn.SetRepresentativeMode(flavorassigner.DeferredFit)
	asgn.WaitingForResidualTASPods = true
	asgn.WaitingForDeallocatingDevices = onlyDevices
	return true
}

func (p *nativePlanner) assignTopologyWithFlavorRetry(
	ctx context.Context,
	log logr.Logger,
	asgn *flavorassigner.Assignment,
) {
	var counts workload.PodSetsCounts
	if len(asgn.PodSets) > 0 {
		counts = make(workload.PodSetsCounts, len(asgn.PodSets))
		for i := range asgn.PodSets {
			counts[asgn.PodSets[i].Name] = asgn.PodSets[i].Count
		}
	}

	maxAttempts := 2
	if cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue); cq != nil {
		flavorCount := 0
		for _, rg := range cq.ResourceGroups {
			flavorCount += len(rg.Flavors)
		}
		// Each (PodSet group, flavor) pair can be downgraded at most twice
		// (fit -> preempt -> noFit); len(asgn.PodSets) upper-bounds the group count.
		if budget := 2*max(1, len(asgn.PodSets))*flavorCount + 1; budget > maxAttempts {
			maxAttempts = budget
		}
	}

	tasModes := make(flavorassigner.TASFlavorModes)
	for range maxAttempts {
		retry := p.assigner.AssignTopologyWithModes(ctx, log, asgn, tasModes, p.topologyOpts()...)
		if !retry || asgn.RepresentativeMode() == flavorassigner.NoFit {
			return
		}
		if p.deferForResidualTASPods(ctx, asgn, asgn.QuotaMode()) {
			return
		}
		prevAssignment := *asgn
		*asgn = p.assigner.AssignFlavorsWithTASModes(ctx, log, counts, tasModes)
		if asgn.RepresentativeMode() == flavorassigner.NoFit {
			// All flavors were TAS-downgraded to noFit. Restore the pre-retry
			// assignment and let AssignTopologyWithModes complete normally
			// (nil tasModes = no retry short-circuit) so TAS failures are
			// resolved via updateMode, leaving NoFitReason unset as the
			// scheduler expects (it resolves it after planning).
			*asgn = prevAssignment
			p.assigner.AssignTopologyWithModes(ctx, log, asgn, nil, p.topologyOpts()...)
			return
		}
		if flavorsEqual(asgn, &prevAssignment) {
			// If the selected flavor did not change (e.g. flavor-a was capped from Fit
			// to Preempt and tied with flavor-b which also needs quota preemption),
			// run the capped assignment through AssignTopologyWithModes so a
			// simulated-empty failure can downgrade flavor-a from preempt to noFit.
			if p.assigner.AssignTopologyWithModes(ctx, log, asgn, tasModes, p.topologyOpts()...) {
				*asgn = p.assigner.AssignFlavorsWithTASModes(ctx, log, counts, tasModes)
				if asgn.RepresentativeMode() == flavorassigner.NoFit {
					*asgn = prevAssignment
					p.assigner.AssignTopologyWithModes(ctx, log, asgn, nil, p.topologyOpts()...)
					return
				}
				if !flavorsEqual(asgn, &prevAssignment) {
					continue
				}
			}
			// Flavor selection converged: restore the pre-retry assignment and
			// complete topology assignment with nil modes so status reasons match
			// single-pass behavior.
			*asgn = prevAssignment
			p.assigner.AssignTopologyWithModes(ctx, log, asgn, nil, p.topologyOpts()...)
			return
		}
	}
	log.V(2).Info("TAS flavor retry loop reached maximum attempts", "maxAttempts", maxAttempts)
	p.assigner.AssignTopologyWithModes(ctx, log, asgn, nil, p.topologyOpts()...)
}

func cloneAssignment(a *flavorassigner.Assignment) flavorassigner.Assignment {
	cp := *a
	if a.PodSets != nil {
		cp.PodSets = make([]flavorassigner.PodSetAssignment, len(a.PodSets))
		for i := range a.PodSets {
			cp.PodSets[i] = a.PodSets[i]
			if a.PodSets[i].Flavors != nil {
				cp.PodSets[i].Flavors = make(flavorassigner.ResourceAssignment, len(a.PodSets[i].Flavors))
				for k, v := range a.PodSets[i].Flavors {
					if v != nil {
						vCopy := *v
						cp.PodSets[i].Flavors[k] = &vCopy
					}
				}
			}
		}
	}
	return cp
}

func flavorsEqual(a, b *flavorassigner.Assignment) bool {
	if a == nil || b == nil || len(a.PodSets) != len(b.PodSets) {
		return a == b
	}
	for i := range a.PodSets {
		psA := &a.PodSets[i]
		psB := &b.PodSets[i]
		if psA.Name != psB.Name || len(psA.Flavors) != len(psB.Flavors) {
			return false
		}
		for res, flvA := range psA.Flavors {
			flvB, ok := psB.Flavors[res]
			if !ok || flvA == nil || flvB == nil || flvA.Name != flvB.Name {
				return false
			}
		}
	}
	return true
}

func (p *nativePlanner) shouldTryNextTASFlavor(cq *schdcache.ClusterQueueSnapshot) bool {
	if cq == nil {
		return false
	}
	if cq.FlavorFungibility.WhenCanPreempt != kueue.TryNextFlavor {
		return false
	}
	if len(p.wl.NominationMapping) > 0 {
		return false
	}
	if workload.HasUnhealthyNodes(p.wl.Obj) {
		return false
	}
	for _, rg := range cq.ResourceGroups {
		if len(rg.Flavors) > 1 {
			return true
		}
	}
	return false
}

func (p *nativePlanner) updateAssignmentForTAS(
	ctx context.Context,
	cq *schdcache.ClusterQueueSnapshot,
	asgn *flavorassigner.Assignment,
	targets []*preemption.Target,
) {
	log := log.FromContext(ctx)

	if features.Enabled(features.TopologyAwareScheduling) && asgn.RepresentativeMode() == flavorassigner.Preempt &&
		(workload.IsExplicitlyRequestingTAS(p.wl.Obj.Spec.PodSets...) || cq.IsTASOnly()) && !workload.HasTopologyAssignmentWithUnhealthyNode(p.wl.Obj) {
		tasRequests := asgn.WorkloadsTopologyRequests(log, p.wl, cq)
		var tasResult schdcache.TASAssignmentsResult
		log = log.WithValues("workload", klog.KRef(p.wl.Obj.Namespace, p.wl.Obj.Name))

		if len(targets) > 0 {
			var targetWorkloads []*workload.Info
			for _, target := range targets {
				targetWorkloads = append(targetWorkloads, target.WorkloadInfo)
			}
			revertRemoval := p.snapshot.SimulateRemovals(ctx, log, targetWorkloads)
			tasResult = asgn.FindTopologyAssignments(
				ctx,
				cq,
				tasRequests,
				p.topologyOpts(schdcache.WithWorkloadInfo(p.wl))...,
			)
			revertRemoval()
		} else {
			// In this scenario we don't have any preemption candidates, yet we need
			// to reserve the TAS resources to avoid the situation when a lower
			// priority workload further in the queue gets admitted and preempted
			// in the next scheduling cycle by the waiting workload. To obtain
			// a TAS assignment for reserving the resources we run the algorithm
			// assuming the cluster is empty.
			tasResult = asgn.FindTopologyAssignments(
				ctx,
				cq,
				tasRequests,
				p.topologyOpts(schdcache.WithSimulateEmpty(true), schdcache.WithWorkloadInfo(p.wl))...,
			)
		}
		asgn.UpdateForTASResult(log, cq, p.wl, tasResult)
	}
}

func (p *nativePlanner) topologyOpts(extra ...schdcache.FindTopologyAssignmentsOption) []schdcache.FindTopologyAssignmentsOption {
	return append(
		extra,
		schdcache.WithNodeFeasibilityEvaluator(p.nodeFeasibilityEvaluator),
		schdcache.WithDRAChecker(p.snapshot.DRAChecker),
	)
}
