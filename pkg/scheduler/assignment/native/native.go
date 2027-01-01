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

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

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
func (p *nativePlanner) Plan(ctx context.Context, asgn *flavorassigner.Assignment, options ...assignment.PlannerOption) assignment.Plan {
	log := log.FromContext(ctx)
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	preTASMode := asgn.RepresentativeMode()
	var opts assignment.PlannerOptions
	for _, option := range options {
		option(&opts)
	}

	var simulatedUnmanagedPodPreemption bool
	if preTASMode == flavorassigner.Preempt {
		// Keep the simulation for the rest of the plan: the preemption targets,
		// and the topology assignment that reserves capacity when there are
		// none, both assume kube-scheduler can preempt these Pods.
		if revert, ok := p.simulateUnmanagedTASPodPreemptionForQuotaPreemption(ctx, asgn, opts.Client); ok {
			defer revert()
			simulatedUnmanagedPodPreemption = true
		}
	}

	if asgn.RepresentativeMode() != flavorassigner.NoFit {
		p.assigner.AssignTopology(ctx, log, asgn, p.topologyOpts()...)
	}

	arm := asgn.RepresentativeMode()
	if arm != flavorassigner.Fit && p.deferForResidualTASPods(ctx, asgn, preTASMode) {
		asgn.NeedsUnmanagedPodPreemption = simulatedUnmanagedPodPreemption
		return assignment.Plan{Assignment: asgn}
	}

	if arm != flavorassigner.Fit && preTASMode == flavorassigner.Fit {
		if opts.Client != nil && (p.fitAfterUnmanagedPodPreemption(ctx, asgn, opts.Client) ||
			p.deferForResidualAndUnmanagedTASPods(ctx, asgn, opts.Client)) {
			return assignment.Plan{Assignment: asgn}
		}
	}

	if arm == flavorassigner.Preempt {
		getTargets := func() []*preemption.Target {
			strategies := p.preemptor.GetPreemptionStrategyIterator(ctx, *p.wl, p.snapshot, *asgn, preemption.WithNodeFeasibilityEvaluator(p.nodeFeasibilityEvaluator))
			return p.preemptor.GetTargetsWithStrategy(ctx, strategies)
		}
		faPreemptionTargets := getTargets()
		if !simulatedUnmanagedPodPreemption && p.canSimulateUnmanagedTASPodPreemption(opts.Client) && len(p.placeableTASRequests(ctx, cq, asgn)) > 0 {
			if revert, ok := p.simulateUnmanagedTASPodPreemption(ctx, asgn, opts.Client); ok {
				// As in the residual Pod check above, waiting comes before more
				// evictions, even if another Workload could be evicted instead.
				if p.deferForResidualTASPods(ctx, asgn, preTASMode) {
					defer revert()
					asgn.NeedsUnmanagedPodPreemption = true
					return assignment.Plan{Assignment: asgn}
				}
				var simulatedTargets []*preemption.Target
				if len(faPreemptionTargets) == 0 {
					// The topology may fit only after both Kueue and kube-scheduler
					// preempt, for example when a Workload that cannot be preempted
					// holds the rest of the domain.
					simulatedTargets = getTargets()
				}
				if len(simulatedTargets) > 0 {
					defer revert()
					faPreemptionTargets = simulatedTargets
					simulatedUnmanagedPodPreemption = true
				} else {
					// Reserve capacity as if the unmanaged Pods stay.
					revert()
				}
			}
		}
		if len(faPreemptionTargets) > 0 {
			// The admission recheck must omit the same unmanaged Pods.
			asgn.NeedsUnmanagedPodPreemption = simulatedUnmanagedPodPreemption
			p.updateAssignmentForTAS(ctx, cq, asgn, faPreemptionTargets)
			return assignment.Plan{Assignment: asgn, PreemptionTargets: faPreemptionTargets}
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
		restore := p.snapshot.SimulateRemovals(ctx, log, cq, victims)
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

// placeableTASRequests returns the Workload's TAS requests, or none when there
// are none or a PodSet already failed for a reason topology cannot fix.
func (p *nativePlanner) placeableTASRequests(ctx context.Context, cq *schdcache.ClusterQueueSnapshot, asgn *flavorassigner.Assignment) schdcache.WorkloadTASRequests {
	for i := range asgn.PodSets {
		if asgn.PodSets[i].Status.IsError() {
			return nil
		}
	}
	return asgn.WorkloadsTopologyRequests(log.FromContext(ctx), p.wl, cq)
}

// canSimulateUnmanagedTASPodPreemption is a cheap check that unmanaged Pods
// may be omitted at all, before any topology search.
func (p *nativePlanner) canSimulateUnmanagedTASPodPreemption(cl client.Client) bool {
	return cl != nil && features.Enabled(features.TASResidualPodAccounting) && features.Enabled(features.TopologyAwareScheduling) &&
		!workload.HasUnhealthyNodes(p.wl.Obj) && p.snapshot.HasUnmanagedTASPodCandidates()
}

// simulateUnmanagedTASPodPreemption omits eligible lower-priority unmanaged
// Pods from the snapshot. The caller must call the returned function to
// restore the snapshot.
func (p *nativePlanner) simulateUnmanagedTASPodPreemption(ctx context.Context, asgn *flavorassigner.Assignment, cl client.Client) (func(), bool) {
	if !p.canSimulateUnmanagedTASPodPreemption(cl) {
		return nil, false
	}
	revert, found := p.snapshot.SimulateUnmanagedTASPodPreemption(ctx, log.FromContext(ctx), p.wl.Obj, asgn.PodSetCounts(), cl)
	if !found {
		revert()
		return nil, false
	}
	return revert, true
}

// simulateUnmanagedTASPodPreemptionForQuotaPreemption omits eligible lower-priority
// unmanaged Pods from the snapshot when the Workload needs quota preemption and
// does not fit the topology even if all Workloads were preempted, but would
// fit without those Pods. The caller must call the returned function to
// restore the snapshot.
func (p *nativePlanner) simulateUnmanagedTASPodPreemptionForQuotaPreemption(ctx context.Context, asgn *flavorassigner.Assignment, cl client.Client) (func(), bool) {
	// Checking for candidates first keeps the extra topology search off the
	// common path, where no unmanaged Pods hold capacity.
	if !p.canSimulateUnmanagedTASPodPreemption(cl) {
		return nil, false
	}
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	tasRequests := p.placeableTASRequests(ctx, cq, asgn)
	if len(tasRequests) == 0 {
		return nil, false
	}
	fitsIfAllPreempted := func() bool {
		result := asgn.FindTopologyAssignments(ctx, cq, tasRequests,
			p.topologyOpts(schdcache.WithSimulateEmpty(true), schdcache.WithWorkloadInfo(p.wl))...)
		return result.Failure() == nil
	}
	if fitsIfAllPreempted() {
		return nil, false
	}
	revert, ok := p.simulateUnmanagedTASPodPreemption(ctx, asgn, cl)
	if !ok {
		return nil, false
	}
	if !fitsIfAllPreempted() {
		revert()
		return nil, false
	}
	return revert, true
}

// fitAfterUnmanagedPodPreemption leaves actual Pod preemption to kube-scheduler.
func (p *nativePlanner) fitAfterUnmanagedPodPreemption(ctx context.Context, asgn *flavorassigner.Assignment, cl client.Client) bool {
	if !features.Enabled(features.TASResidualPodAccounting) || workload.HasUnhealthyNodes(p.wl.Obj) {
		return false
	}
	log := log.FromContext(ctx)
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	tasRequests := asgn.WorkloadsTopologyRequests(log, p.wl, cq)
	if len(tasRequests) == 0 {
		return false
	}
	for i := range asgn.PodSets {
		if asgn.PodSets[i].Status.IsError() {
			return false
		}
	}
	revert, found := p.snapshot.SimulateUnmanagedTASPodPreemption(ctx, log, p.wl.Obj, asgn.PodSetCounts(), cl)
	defer revert()
	if !found {
		return false
	}
	result := asgn.FindTopologyAssignments(ctx, cq, tasRequests, p.topologyOpts(schdcache.WithWorkloadInfo(p.wl))...)
	if result.Failure() != nil {
		return false
	}
	// PodSets without a topology request only need their quota assignment.
	for _, requests := range tasRequests {
		for _, request := range requests {
			if result[request.PodSet.Name].TopologyAssignment == nil {
				return false
			}
		}
	}
	for i := range asgn.PodSets {
		asgn.PodSets[i].Status = flavorassigner.Status{}
	}
	asgn.NoFitReason = ""
	asgn.UpdateForTASResult(log, cq, p.wl, result)
	asgn.SetRepresentativeMode(flavorassigner.Fit)
	asgn.NeedsUnmanagedPodPreemption = true
	return true
}

// deferForResidualAndUnmanagedTASPods keeps the Workload waiting when it fits
// only once both bound residual Pods are gone and kube-scheduler preempts
// lower-priority unmanaged Pods. It runs after neither alone was enough.
func (p *nativePlanner) deferForResidualAndUnmanagedTASPods(ctx context.Context, asgn *flavorassigner.Assignment, cl client.Client) bool {
	if !p.canSimulateUnmanagedTASPodPreemption(cl) {
		return false
	}
	log := log.FromContext(ctx)
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	tasRequests := p.placeableTASRequests(ctx, cq, asgn)
	if len(tasRequests) == 0 {
		return false
	}
	restoreResidual, found, onlyDevices := p.snapshot.SimulateResidualTASPodRelease(ctx, log, p.wl)
	defer restoreResidual()
	if !found {
		return false
	}
	revert, found := p.snapshot.SimulateUnmanagedTASPodPreemption(ctx, log, p.wl.Obj, asgn.PodSetCounts(), cl)
	defer revert()
	if !found {
		return false
	}
	result := asgn.FindTopologyAssignments(ctx, cq, tasRequests, p.topologyOpts(schdcache.WithWorkloadInfo(p.wl))...)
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
	asgn.NeedsUnmanagedPodPreemption = true
	return true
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
			revertRemoval := p.snapshot.SimulateRemovals(ctx, log, cq, targetWorkloads)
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
