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

package preemption

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"math"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/patching"
)

// What a plan leaves to a victim is a count of Pods of its shrinkable PodSet, or
// one of these two. A lower value takes more from the victim.
const (
	// keepNone evicts a victim. It is less than any count: keeping 0 Pods of the
	// shrinkable PodSet leaves the Workload admitted with its other PodSets.
	keepNone int32 = -1
	// keepAll leaves a victim as it was when the search started. It is more than
	// any count.
	keepAll int32 = math.MaxInt32
)

// victim is what a partialPlan memorizes about one candidate.
type victim struct {
	// target is the candidate as the strategy yielded it first. Its WorkloadInfo
	// is the victim as it was when the search started.
	target *Target
	// eviction is the candidate as the search without partial preemption evicts
	// it, nil if that search does not evict the victim. The plan evicts no other
	// victim.
	eviction *Target
	// podSet is the PodSet that partial preemption may shrink, empty when the
	// victim can only be evicted whole.
	podSet kueue.PodSetReference
	// keep is what the plan leaves to the victim right now.
	keep int32
	// current is the instance of the victim that is in the snapshot right now,
	// nil when keep is keepNone.
	current *workload.Info
}

// info is the victim as it was when the search started.
func (v *victim) info() *workload.Info {
	return v.target.WorkloadInfo
}

// canShrink tells whether partial preemption may shrink the victim.
func (v *victim) canShrink() bool {
	return v.podSet != ""
}

// floor is the lowest count that podSet may be shrunk to.
func (v *victim) floor() int32 {
	floor, _ := workload.PreemptionMinRetainedCount(v.info().Obj, v.podSet)
	return floor
}

// full is the count of podSet that the victim is charged for.
func (v *victim) full() int32 {
	return podSetRequestCount(v.info(), v.podSet)
}

// inProgress is what the victim keeps once the preemptions that are already in
// progress are done: nothing if it is being evicted, and the count that an
// earlier partial preemption asked for if it has not shrunk to it yet.
func (v *victim) inProgress() int32 {
	if workload.IsEvicted(v.info().Obj) {
		return keepNone
	}
	if count, found := workload.PreemptionRetainedCount(v.info().Obj, v.podSet); found && count < v.full() {
		return count
	}
	return keepAll
}

// shrunk is the least that the victim keeps without a new eviction.
func (v *victim) shrunk() int32 {
	if v.canShrink() {
		return v.floor()
	}
	return v.inProgress()
}

// partialPlan refines the preemption target search of one strategy with partial
// preemption: victims shrink before any victim is evicted.
//
// A strategy offers its candidates one at a time: it removes a candidate from
// the snapshot, yields it, and looks at the snapshot again to pick the next one.
// The plan walks the bands of the strategy in order (see candidateBands). For
// each band it:
//
//  1. shrinks the victims of the band to the least they keep without a new
//     eviction, in the order in which the strategy offers them, until the
//     workload fits, leaving them shrunk in the snapshot. The victims the
//     strategy offers first are the ones it would preempt first, so this takes
//     from them rather than from the rest of the band;
//  2. if that is not enough, evicts the victims of the band, in the same order,
//     on top of the shrinks, until the workload fits.
//
// Because the snapshot is not restored between the two steps, the strategy
// offers only the candidates that are still preemptible after the shrinks.
//
// Then it fills back what the workload does not need, starting with what
// disrupts the victims most (fillBack).
type partialPlan struct {
	strategy PreemptionStrategy
	// victims are the memorized candidates, in the order in which the strategy
	// offered them first.
	victims []*victim
	// lastBand holds the victims of the band the search fits with, in the order
	// in which the strategy offered them. It is the only band that fill-back
	// returns to: the earlier bands are evicted in full, and filling any of them
	// back would need what the workload took from this one.
	lastBand []*victim
	// byKey indexes the victims by Workload, for a walk to find a victim that
	// was offered before.
	byKey map[workload.Reference]*victim
}

// newPartialPlan returns the plan for the strategy, nil if the PartialPreemption
// feature gate is disabled. A nil plan finds no targets.
func newPartialPlan(strategy PreemptionStrategy) *partialPlan {
	if !features.Enabled(features.PartialPreemption) {
		return nil
	}
	return &partialPlan{strategy: strategy, byKey: make(map[workload.Reference]*victim)}
}

// search returns the targets that make the workload fit, nil if the plan finds
// none and the search without partial preemption goes on. It leaves the snapshot
// as it found it.
func (p *partialPlan) search(ctx context.Context) []*Target {
	if p == nil {
		return nil
	}
	defer p.restore()
	if p.creditInProgress(ctx) {
		return p.buildTargets(ctx)
	}
	for band := range p.strategy.candidateBands() {
		if p.shrinkBand(ctx, band) || p.evictBand(ctx, band) {
			return p.buildTargets(ctx)
		}
	}
	return nil
}

// creditInProgress takes the preemptions that are already in progress into
// account, so that the plan does not take from new victims when they suffice by
// themselves. It returns whether the workload fits then.
func (p *partialPlan) creditInProgress(ctx context.Context) bool {
	credited := false
	for band := range p.strategy.candidateBands() {
		for candidate := range band {
			v := p.observe(candidate)
			p.setKeep(v, v.inProgress())
			credited = credited || v.keep != keepAll
		}
	}
	return credited && p.fits(ctx)
}

// shrinkBand leaves victims of the band in the snapshot with the least they keep
// without a new eviction, in the order in which the strategy offers them, until
// the workload fits. It returns whether it fits. The victims offered last keep
// what they had.
func (p *partialPlan) shrinkBand(ctx context.Context, band iter.Seq[*Target]) bool {
	p.strategy.pCtx.shrinkingPlan = p
	defer func() { p.strategy.pCtx.shrinkingPlan = nil }()
	p.lastBand = p.lastBand[:0]
	for candidate := range band {
		v := p.observe(candidate)
		p.lastBand = append(p.lastBand, v)
		keep := v.shrunk()
		if keep == v.keep {
			continue
		}
		p.setKeep(v, keep)
		if p.fits(ctx) {
			return true
		}
	}
	return false
}

// evictBand evicts the victims of the band, in the order in which the strategy
// offers them, on top of the shrinks, until the workload fits. It returns whether
// it fits.
func (p *partialPlan) evictBand(ctx context.Context, band iter.Seq[*Target]) bool {
	for candidate := range band {
		v := p.observe(candidate)
		if v.eviction == nil {
			// The victim as the search without partial preemption evicts it. The
			// candidate may be the instance that holds the shrunk usage.
			eviction := *candidate
			eviction.WorkloadInfo = v.info()
			v.eviction = &eviction
		}
		p.setKeep(v, keepNone)
		if p.fits(ctx) {
			return true
		}
	}
	return false
}

// observe returns the victim for the candidate, and records what the search
// left of it in the snapshot: nothing if it removed the candidate, and the
// victim as it was when the search started otherwise.
func (p *partialPlan) observe(candidate *Target) *victim {
	key := workload.Key(candidate.WorkloadInfo.Obj)
	v, found := p.byKey[key]
	if !found {
		v = &victim{target: candidate, podSet: shrinkablePodSet(candidate)}
		p.byKey[key] = v
		p.victims = append(p.victims, v)
	}
	v.keep, v.current = keepNone, nil
	cq := p.strategy.pCtx.snapshot.ClusterQueue(candidate.WorkloadInfo.ClusterQueue)
	if _, inSnapshot := cq.Workloads[key]; inSnapshot {
		v.keep, v.current = keepAll, v.info()
	}
	return v
}

// shrinkablePodSet returns the PodSet of the candidate that partial preemption
// may shrink, empty if it may not shrink the candidate.
func shrinkablePodSet(candidate *Target) kueue.PodSetReference {
	// Victims selected by a PreemptionConfig rule are evicted whole.
	if candidate.Reason == kueue.ConfigurablePreemptionReason {
		return ""
	}
	podSet, _ := workload.PartialPreemptionPodSet(candidate.WorkloadInfo.Obj, candidate.WorkloadInfo.TotalRequests)
	return podSet
}

// buildTargets fills back what the workload does not need, and returns the targets
// for what the plan still takes from the victims. It returns nil if there are
// none, or if the strategy does not accept them: it verifies them like the
// targets of the search without partial preemption, so Fair Sharing verifies
// them only with the FairSharingVerifyFinalTargets feature gate.
func (p *partialPlan) buildTargets(ctx context.Context) []*Target {
	p.fillBack(ctx)

	var targets []*Target
	for _, v := range p.victims {
		switch v.keep {
		case keepAll:
		case keepNone:
			// A target of the search without partial preemption, or a victim that
			// is already being evicted.
			targets = append(targets, cmp.Or(v.eviction, v.target))
		default:
			target := *v.target
			target.PartialPreemption = &policy.PartialPreemptionTarget{
				PodSet:        v.podSet,
				RetainedCount: v.keep,
				ReducedInfo:   v.current,
			}
			targets = append(targets, &target)
		}
	}
	if len(targets) == 0 || !p.strategy.accepts(ctx, targets) {
		return nil
	}
	return targets
}

// fillBack returns to the victims what the workload does not need, starting
// with what disrupts them most. Each pass goes over the victims of the last
// band in the reverse order. A victim with a shrink in progress never gets more
// than that shrink leaves it, unless it is left out altogether.
//
// Only the last band is filled back. The workload fits with the last band only
// after the search evicted every earlier band in full, and the state with
// nothing taken from the last band did not fit. So the last band always keeps
// something preempted, and giving an earlier band back would leave the later
// one paying: the next search would preempt the earlier band again.
func (p *partialPlan) fillBack(ctx context.Context) {
	// tryKeep leaves more to the victim if the workload still fits then.
	tryKeep := func(v *victim, keep int32) bool {
		if keep <= v.keep {
			return false
		}
		previous := v.keep
		p.setKeep(v, keep)
		if p.fits(ctx) {
			return true
		}
		p.setKeep(v, previous)
		return false
	}
	// A. A victim that the plan evicted and that can shrink keeps its floor.
	for _, v := range slices.Backward(p.lastBand) {
		if v.keep == keepNone && v.canShrink() {
			tryKeep(v, v.floor())
		}
	}
	// B. A victim that the plan evicted is not evicted.
	for _, v := range slices.Backward(p.lastBand) {
		if v.keep == keepNone {
			tryKeep(v, v.inProgress())
		}
	}
	// C. A victim that the plan shrank does not shrink, or else shrinks to the
	// largest count that still fits.
	for _, v := range slices.Backward(p.lastBand) {
		inProgress := v.inProgress()
		if v.keep == keepNone || v.keep >= inProgress || tryKeep(v, inProgress) {
			continue
		}
		// The workload fits with v.keep and not with tooMany: bisect.
		tooMany := min(v.full(), inProgress)
		for v.keep+1 < tooMany {
			if count := v.keep + (tooMany-v.keep)/2; !tryKeep(v, count) {
				tooMany = count
			}
		}
	}
	// D. A victim whose eviction or shrink was already in progress is left out.
	for _, v := range slices.Backward(p.victims) {
		if v.keep == v.inProgress() {
			tryKeep(v, keepAll)
		}
	}
}

// setKeep makes the snapshot hold keep of the victim.
func (p *partialPlan) setKeep(v *victim, keep int32) {
	if v.keep == keep {
		return
	}
	snapshot := p.strategy.pCtx.snapshot
	if v.current != nil {
		snapshot.RemoveWorkload(v.current)
	}
	switch keep {
	case keepNone:
		v.current = nil
	case keepAll:
		v.current = v.info()
	default:
		v.current = reducedInfoForPartialPreemption(v.info(), v.podSet, keep)
	}
	if v.current != nil {
		snapshot.AddWorkload(v.current)
	}
	v.keep = keep
}

// reducedInfoForPartialPreemption returns a shallow copy of info with the named PodSet's usage scaled
// down to retainedCount. The original is left untouched so the snapshot can restore it unchanged.
func reducedInfoForPartialPreemption(info *workload.Info, podSetName kueue.PodSetReference, retainedCount int32) *workload.Info {
	reduced := *info
	reduced.TotalRequests = make([]workload.PodSetResources, len(info.TotalRequests))
	for idx := range info.TotalRequests {
		psr := info.TotalRequests[idx]
		if psr.Name == podSetName {
			if retainedCount >= 0 && retainedCount < psr.Count {
				psr = *psr.ScaledTo(retainedCount)
			}
		}
		reduced.TotalRequests[idx] = psr
	}
	return &reduced
}

// restore puts every memorized victim back into the snapshot.
func (p *partialPlan) restore() {
	for _, v := range p.victims {
		p.setKeep(v, keepAll)
	}
}

func (p *partialPlan) fits(ctx context.Context) bool {
	return workloadFits(ctx, p.strategy.pCtx, p.strategy.allowBorrowing)
}

func podSetRequestCount(info *workload.Info, podSet kueue.PodSetReference) int32 {
	for i := range info.TotalRequests {
		if info.TotalRequests[i].Name == podSet {
			return info.TotalRequests[i].Count
		}
	}
	return 0
}

// partiallyPreempt requests a scale-down; quota remains charged until the excess Pods terminate.
func (p *Preemptor) partiallyPreempt(ctx context.Context, preemptor *workload.Info, target *Target) error {
	pp := target.PartialPreemption
	wlCopy := target.WorkloadInfo.Obj.DeepCopy()
	message := fmt.Sprintf("Requested scale-down of PodSet %q to %d to accommodate workload %s",
		pp.PodSet, pp.RetainedCount, klog.KObj(preemptor.Obj))
	if err := patching.PatchAdmissionStatus(ctx, p.client, wlCopy, p.clock, func(wl *kueue.Workload) (bool, error) {
		setRetainedCount(wl, pp.PodSet, pp.RetainedCount)
		workload.SetPartiallyPreemptedCondition(wl, p.clock.Now(), true, target.Reason, message)
		return true, nil
	}, patching.WithLooseOnApply()); err != nil {
		return err
	}
	metrics.ReportPartialPreemption(preemptor.ClusterQueue, target.Reason, p.customLabels.CQGet(preemptor.ClusterQueue), p.roleTracker)
	ctrl.LoggerFrom(ctx).V(3).Info("Partial preemption: requested scale-down",
		"targetWorkload", klog.KObj(target.WorkloadInfo.Obj), "podSet", pp.PodSet,
		"RetainedCount", pp.RetainedCount, "preemptingWorkload", klog.KObj(preemptor.Obj))
	p.recorder.Eventf(target.WorkloadInfo.Obj, nil, corev1.EventTypeNormal, "PartiallyPreempted", "PartiallyPreempted", "%s", message)
	return nil
}

// setRetainedCount records count as the named PodSet's requested partial-preemption target,
// reporting whether the value changed.
func setRetainedCount(wl *kueue.Workload, podSetName kueue.PodSetReference, count int32) bool {
	if wl.Status.Admission == nil {
		return false
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if psa.Name == podSetName {
			if psa.PartialPreemption != nil && psa.PartialPreemption.RetainedCount != nil && *psa.PartialPreemption.RetainedCount <= count {
				return false
			}
			psa.PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(count)}
			return true
		}
	}
	return false
}
