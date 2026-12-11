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

package was

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schedcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	wassim "sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/assignment"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

// NewPlanner returns an implementation of the assignment Planner
// that utilizes the Scheduler Simulation Library to determine Pod placement.
func NewPlanner(
	wl *workload.Info,
	snapshot *schedcache.Snapshot,
	preemptor *preemption.Preemptor,
) assignment.Planner {
	return &wasPlanner{wl: wl, snapshot: snapshot, preemptor: preemptor}
}

var _ assignment.Planner = (*wasPlanner)(nil)

type wasPlanner struct {
	wl        *workload.Info
	snapshot  *schedcache.Snapshot
	preemptor *preemption.Preemptor
}

func (p *wasPlanner) Plan(ctx context.Context, initialAssignment *flavorassigner.Assignment, _ ...assignment.PlannerOption) (plan assignment.Plan) {
	plan = assignment.Plan{
		Assignment: initialAssignment,
	}
	if plan.Assignment.RepresentativeMode() == flavorassigner.NoFit {
		return
	}

	vPgs, err := wassim.BuildVirtualPodGroups(p.wl.Obj)
	if err != nil {
		plan.Error = fmt.Errorf("virtualization error: unable to build virtual pod groups: %w", err)
		return
	}
	if vPgs == nil {
		return
	}

	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	pods, err := plan.Assignment.CandidateVirtualPods(p.wl, cq, vPgs)
	if err != nil {
		plan.Error = fmt.Errorf("virtualization error: unable to build virtual pods: %w", err)
		return
	}
	if len(pods) == 0 {
		return
	}
	// The requests select one TAS flavor per PodSet, the same flavor
	// calculateTopologyAssignment uses below. The simulation may place a Pod
	// only on that flavor's nodes.
	log := ctrl.LoggerFrom(ctx)
	tasRequests := plan.Assignment.WorkloadsTopologyRequests(log, p.wl, cq)
	// A request error, such as more than one TAS flavor, is already NoFit.
	// Skip adding pod groups and the simulation.
	if plan.Assignment.RepresentativeMode() == flavorassigner.NoFit {
		return
	}
	topologyNodes := topologyNodesFor(cq, tasRequests)

	revert, err := p.addPodGroups(ctx, vPgs)
	if err != nil {
		plan.Error = fmt.Errorf("virtualization error: %w", err)
		return
	}
	defer func() {
		if err := revert(); err != nil {
			plan.Error = errors.Join(plan.Error, fmt.Errorf("virtualization error: %w", err))
		}
	}()

	placementSummary, failures, targets, err := p.simulateWorkloadPlacement(ctx, pods, plan.Assignment, topologyNodes)
	if err != nil {
		plan.Error = err
		return
	}

	if len(failures) > 0 {
		recordSimulationFailure(plan.Assignment, simulationFailureStatuses(failures))
		return
	}

	// Process topology assignments for PodSets with successfully calculated allotments.
	tasAssignment := p.calculateTopologyAssignment(ctx, tasRequests, placementSummary)
	if topologyFailures := tasAssignment.Failures(); len(topologyFailures) > 0 {
		for _, failure := range topologyFailures {
			log.V(3).Info("Simulated placement is outside the flavor topology", "podSet", failure.PodSetName, "reason", failure.Reason)
		}
		recordSimulationFailure(plan.Assignment, topologyFailureStatuses(topologyFailures))
		return
	}
	plan.PreemptionTargets = targets
	plan.Assignment.UpdateForTASResult(log, cq, p.wl, tasAssignment)
	return
}

func (p *wasPlanner) simulateWorkloadPlacement(
	ctx context.Context,
	pods []*corev1.Pod,
	assignment *flavorassigner.Assignment,
	topologyNodes simulator.TopologyNodes,
) (placementSummary podSetPlacementSummary, failures podSetFailureSummary, targets []*preemption.Target, err error) {
	if assignment.RepresentativeMode() == flavorassigner.Fit {
		placementSummary, failures, _, err = p.schedule(ctx, pods, topologyNodes)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(failures) > 0 {
			if failures.hasErrors() {
				return nil, failures, nil, nil
			}
			if !workload.HasUnhealthyNodes(p.wl.Obj) {
				resolvePodSetFailures(assignment, failures, flavorassigner.Preempt)
			}
		}
	}
	if assignment.RepresentativeMode() == flavorassigner.Preempt && !workload.HasUnhealthyNodes(p.wl.Obj) {
		// Lower any remaining Fit resources to Preempt so candidate selection
		// considers every resource the workload uses.
		assignment.DemoteTo(flavorassigner.Preempt)
		return p.scheduleWithPreemption(ctx, pods, *assignment, topologyNodes)
	}
	return placementSummary, failures, nil, nil
}

// resolvePodSetFailures records the placement failure status on each failed
// PodSet and lowers the mode of those PodSets and the assignment to targetMode.
func resolvePodSetFailures(
	assignment *flavorassigner.Assignment,
	failures podSetFailureSummary,
	targetMode flavorassigner.FlavorAssignmentMode,
) {
	for psRef, summary := range failures {
		assignment.ResolvePodSetFailure(
			psRef,
			targetMode,
			summary.asStatus(),
		)
	}
}

func (p *wasPlanner) schedule(
	ctx context.Context,
	pods []*corev1.Pod,
	topologyNodes simulator.TopologyNodes,
	opts ...simulator.ScheduleOption,
) (podSetPlacementSummary, podSetFailureSummary, []workload.Reference, error) {
	opts = append([]simulator.ScheduleOption{simulator.WithTopologyNodes(topologyNodes)}, opts...)
	schedulingResult := p.snapshot.SchedulerSimulator.ScheduleWorkload(ctx, pods, opts...)
	if schedulingResult.Error != nil {
		return nil, nil, nil, fmt.Errorf("failed to schedule workload: %w", schedulingResult.Error)
	}
	placementSummary, failures := groupByPodSet(pods, schedulingResult.PodPlacements)
	return placementSummary, failures, schedulingResult.PreemptionVictims, nil
}

func (p *wasPlanner) scheduleWithPreemption(
	ctx context.Context,
	pods []*corev1.Pod,
	assignment flavorassigner.Assignment,
	topologyNodes simulator.TopologyNodes,
) (podSetPlacementSummary, podSetFailureSummary, []*preemption.Target, error) {
	for strategy := range p.preemptor.GetPreemptionStrategyIterator(ctx, *p.wl, p.snapshot, assignment, preemption.WithNodeFeasibilityEvaluator(p.snapshot.SchedulerSimulator)) {
		placementSummary, failures, preemptedWorkloads, err := p.schedule(
			ctx,
			pods,
			topologyNodes,
			simulator.WithPreemptionCandidates(strategy.Candidates()),
			simulator.WithPreemptionFilter(&strategy),
		)
		strategy.Reset()
		if err != nil {
			return nil, nil, nil, err
		}
		if len(failures) == 0 {
			targets, err := strategy.GetTargets(preemptedWorkloads)
			if err != nil {
				return nil, nil, nil, err
			}
			if len(targets) > 0 {
				return placementSummary, nil, targets, nil
			}
		}
	}
	ctrl.LoggerFrom(ctx).V(5).Info("Preemption target search found no suitable targets")

	// No preemption targets succeeded. Simulate against an empty cluster to check
	// if the workload can fit at all and, if so, reserve TAS resources while waiting
	// for quota so lower-priority workloads do not admit ahead of it.
	placementSummary, failures, _, err := p.schedule(ctx, pods, topologyNodes, simulator.WithSimulateEmpty(true))
	if err != nil {
		return nil, nil, nil, err
	}
	return placementSummary, failures, nil, nil
}

// recordSimulationFailure marks every PodSet in statuses as NoFit with
// SchedulingSimulationFailed, and the assignment with it.
func recordSimulationFailure(assignment *flavorassigner.Assignment, statuses map[kueue.PodSetReference]*flavorassigner.Status) {
	for psRef, status := range statuses {
		assignment.ResolvePodSetFailure(
			psRef,
			flavorassigner.NoFit,
			status.WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
		)
	}
	assignment.SetRepresentativeMode(flavorassigner.NoFit)
	assignment.NoFitReason = kueue.WorkloadQuotaReservedReasonSimulationFailed
	if !features.Enabled(features.UnadmittedWorkloadsObservability) {
		return
	}
	for psRef := range statuses {
		psa := assignment.PodSetAssignmentByName(psRef)
		if psa == nil {
			continue
		}
		for _, flv := range psa.Flavors {
			psa.MarkFlavorAttempt(flv.Name, flavorassigner.NoFit, kueue.WorkloadQuotaReservedReasonSimulationFailed)
		}
	}
}

func simulationFailureStatuses(failures podSetFailureSummary) map[kueue.PodSetReference]*flavorassigner.Status {
	statuses := make(map[kueue.PodSetReference]*flavorassigner.Status, len(failures))
	for psRef, summary := range failures {
		statuses[psRef] = summary.asStatus()
	}
	return statuses
}

func topologyFailureStatuses(failures []*schedcache.FailureInfo) map[kueue.PodSetReference]*flavorassigner.Status {
	statuses := make(map[kueue.PodSetReference]*flavorassigner.Status, len(failures))
	for _, failure := range failures {
		statuses[failure.PodSetName] = flavorassigner.NewStatus(failure.Reason)
	}
	return statuses
}

// groupByPodSet groups the PodPlacements by PodSet
// and counts Pods of the PodSet per Node assigned.
// If any Pod fails to be scheduled, the whole PodSet reports the failure
// and no healthy allotments are reported, as we will immediately branch into a failure case.
func groupByPodSet(
	pods []*corev1.Pod,
	placements simulator.PodPlacements,
) (podSetPlacementSummary, podSetFailureSummary) {
	placementSummary := make(podSetPlacementSummary)
	failureSummary := make(podSetFailureSummary)
	for _, pod := range pods {
		podRef := client.ObjectKeyFromObject(pod)
		placement, ok := placements[podRef]
		if !ok {
			continue
		}
		psRef := utilpod.PodSetName(pod)
		if placement.IsSuccess() {
			placementSummary.countPodPlacement(psRef, placement.Node)
		} else {
			failureSummary.add(psRef, podRef, placement.Error, placement.Reasons)
		}
	}
	if len(failureSummary) > 0 {
		placementSummary = nil
	}
	return placementSummary, failureSummary
}

func (p *wasPlanner) calculateTopologyAssignment(
	ctx context.Context,
	tasRequests schedcache.WorkloadTASRequests,
	placementSummary podSetPlacementSummary,
) schedcache.TASAssignmentsResult {
	cq := p.snapshot.ClusterQueue(p.wl.ClusterQueue)
	tasAssignment := make(schedcache.TASAssignmentsResult, len(placementSummary))
	for flavor, requests := range tasRequests {
		tasFlavorCache := cq.TASFlavors[flavor]
		for _, psRequests := range requests {
			psRef := psRequests.PodSet.Name
			if podsPerNode, psRequested := placementSummary[psRef]; psRequested {
				tasAssignment[psRef] = *tasFlavorCache.BuildTopologyAssignmentsForPodSet(
					ctx,
					psRequests.PodSet,
					psRequests.Flavor,
					podsPerNode,
				)
			}
		}
	}
	return tasAssignment
}

func (p *wasPlanner) addPodGroups(ctx context.Context, vPgs *wassim.WorkloadVirtualPodGroups) (func() error, error) {
	var addedPGs []*schedulingv1beta1.PodGroup
	var addedCPGs []*schedulingv1alpha3.CompositePodGroup
	revert := func() error {
		var errs []error
		for _, pg := range addedPGs {
			if err := p.snapshot.SchedulerSimulator.RemovePodGroup(ctx, pg); err != nil {
				errs = append(errs, fmt.Errorf("unable to remove pod group %q from simulator: %w", pg.Name, err))
			}
		}
		for _, cpg := range addedCPGs {
			if err := p.snapshot.SchedulerSimulator.RemoveCompositePodGroup(ctx, cpg); err != nil {
				errs = append(errs, fmt.Errorf("unable to remove composite pod group %q from simulator: %w", cpg.Name, err))
			}
		}
		return errors.Join(errs...)
	}

	for _, cpg := range vPgs.CompositePodGroups {
		if err := p.snapshot.SchedulerSimulator.AddCompositePodGroup(ctx, cpg); err != nil {
			revertErr := revert()
			return nil, errors.Join(fmt.Errorf("unable to add composite pod group %q to simulator: %w", cpg.Name, err), revertErr)
		}
		addedCPGs = append(addedCPGs, cpg)
	}
	for _, pg := range vPgs.PodGroups {
		if err := p.snapshot.SchedulerSimulator.AddPodGroup(ctx, pg); err != nil {
			revertErr := revert()
			return nil, errors.Join(fmt.Errorf("unable to add pod group %q to simulator: %w", pg.Name, err), revertErr)
		}
		addedPGs = append(addedPGs, pg)
	}

	return revert, nil
}

// topologyNodesFor returns the nodeToDomain map of the flavor each PodSet's
// topology request selected. calculateTopologyAssignment uses the same
// requests, so the simulation and the topology assignment share one snapshot.
// The maps are shared with the flavor tree and must not be mutated.
func topologyNodesFor(cq *schedcache.ClusterQueueSnapshot, requests schedcache.WorkloadTASRequests) simulator.TopologyNodes {
	var nodes simulator.TopologyNodes
	for flavor, podSets := range requests {
		snap := cq.TASFlavors[flavor]
		if snap == nil {
			continue
		}
		domainByNode := snap.NodeToDomain()
		for i := range podSets {
			if nodes == nil {
				nodes = make(simulator.TopologyNodes)
			}
			nodes[podSets[i].PodSet.Name] = domainByNode
		}
	}
	return nodes
}
