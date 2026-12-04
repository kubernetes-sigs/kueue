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

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schddra "sigs.k8s.io/kueue/pkg/cache/scheduler/dra"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	utilpodset "sigs.k8s.io/kueue/pkg/util/podset"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

type inactiveCQReason string

const (
	inactiveCQReasonNotActive         inactiveCQReason = "NotActive"
	inactiveCQReasonHasCycle          inactiveCQReason = "HasCycle"
	inactiveCQReasonTASUsageNotSynced inactiveCQReason = "TASUsageNotSynced"
)

type Snapshot struct {
	hierarchy.Manager[*ClusterQueueSnapshot, *CohortSnapshot]
	ResourceFlavors          map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor
	InactiveClusterQueueSets sets.Set[kueue.ClusterQueueReference]
	SchedulerSimulator       simulator.SchedulerSimulator
	NativeNodeEvaluator      simulator.NodeFeasibilityEvaluator
	DRAChecker               *schddra.Checker

	// hostnameLeafTASFlavors holds the flavor snapshots sharing topology
	// capacity, fixed once the snapshot is built.
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot

	// nodesSnapshot is the snapshot of the node cache taken when this Snapshot
	// was built. The native node evaluator, the scheduler simulator, the DRA
	// checker and the TAS flavor snapshots all read nodes from it, so that they
	// see the same set of nodes. It is nil when TAS is disabled.
	nodesSnapshot *nodesSnapshot

	// candidateOrderCache memoizes per-CQ preemption candidate ordering per snapshot.
	candidateOrderCache *CandidateOrderCache

	// residualTASPods are bound Pods charged as physical usage because no active
	// reservation covers them. Retained only for this scheduling cycle so the
	// planner can distinguish eventual release from capacity to preempt.
	residualTASPods []tasPodUsageValue
}

func (s *Snapshot) CandidateOrder() *CandidateOrderCache {
	if s.candidateOrderCache == nil {
		s.candidateOrderCache = newCandidateOrderCache()
	}
	return s.candidateOrderCache
}

// RemoveWorkload removes a workload from its corresponding ClusterQueue and
// updates resource usage.
func (s *Snapshot) RemoveWorkload(wl *workload.Info) {
	cq := s.ClusterQueue(wl.ClusterQueue)
	delete(cq.Workloads, workload.Key(wl.Obj))
	if !cq.released.Has(workload.Key(wl.Obj)) {
		s.removeUsage(cq, wl.Usage())
		if s.DRAChecker != nil && s.DRAChecker.RemoveWorkload(workload.Key(wl.Obj)) {
			// Its devices are free now, so the cached feasibility no longer holds.
			s.forgetSimulatedFeasibility()
		}
	}
}

// AddWorkload adds a workload to its corresponding ClusterQueue and
// updates resource usage.
func (s *Snapshot) AddWorkload(wl *workload.Info) {
	cq := s.ClusterQueue(wl.ClusterQueue)
	cq.Workloads[workload.Key(wl.Obj)] = wl
	if !cq.released.Has(workload.Key(wl.Obj)) {
		s.AddUsage(cq, wl.Usage())
		if s.DRAChecker != nil && s.DRAChecker.AddWorkload(workload.Key(wl.Obj)) {
			s.forgetSimulatedFeasibility()
		}
	}
}

// ReleaseWorkloadUsage removes a workload's usage while keeping the workload in
// its ClusterQueue, for a workload the rest of the cycle must still find, such
// as a replaced workload slice.
func (s *Snapshot) ReleaseWorkloadUsage(wl *workload.Info) {
	key := workload.Key(wl.Obj)
	cq := s.ClusterQueue(wl.ClusterQueue)
	if cq.released.Has(key) {
		return
	}
	if cq.released == nil {
		cq.released = sets.New[workload.Reference]()
	}
	cq.released.Insert(key)
	s.removeUsage(cq, wl.Usage())
}

// AddUsage adds usage to the ClusterQueue and updates overlapping TAS flavors.
func (s *Snapshot) AddUsage(cq *ClusterQueueSnapshot, usage workload.Usage) {
	cq.AddUsage(usage)
	s.updateOverlappingTASUsage(cq.TASFlavors, usage.TAS, add)
}

func (s *Snapshot) removeUsage(cq *ClusterQueueSnapshot, usage workload.Usage) {
	cq.RemoveUsage(usage)
	s.updateOverlappingTASUsage(cq.TASFlavors, usage.TAS, subtract)
}

// updateOverlappingTASUsage keeps hostname-leaf flavor snapshots consistent
// with the cross-flavor usage aggregated when the snapshot is built.
func (s *Snapshot) updateOverlappingTASUsage(sourceFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot, usage workload.TASUsage, op usageOp) {
	if len(usage) == 0 {
		return
	}

	for sourceFlavor, tasUsage := range usage {
		if sourceFlavors[sourceFlavor] == nil || s.hostnameLeafTASFlavors[sourceFlavor] == nil {
			continue
		}
		for flavor, tasFlavor := range s.hostnameLeafTASFlavors {
			if flavor == sourceFlavor {
				continue
			}
			tasFlavor.updateTASUsageForHeldDomains(tasUsage, op)
		}
	}
}

// UsesTASNodesOf reports whether the Workload holds TAS capacity on nodes
// selected by any of the given flavors, whichever flavor it uses there.
// Flavors with a hostname lowest level account for the usage of each other on
// the nodes they share, so other flavors are ignored.
func (s *Snapshot) UsesTASNodesOf(wl *workload.Info, flavors sets.Set[kueue.ResourceFlavorReference]) bool {
	usage := wl.TASUsage()
	for flavor := range flavors {
		target := s.hostnameLeafTASFlavors[flavor]
		if target == nil {
			continue
		}
		for usageFlavor, flavorUsage := range usage {
			// Only flavors with a hostname leaf level record their usage per
			// node, while the domains of other levels can be named like nodes.
			if s.hostnameLeafTASFlavors[usageFlavor] == nil {
				continue
			}
			for _, tr := range flavorUsage {
				if target.hasDomain(utiltas.DomainID(tr.Values)) {
					return true
				}
			}
		}
	}
	return false
}

// SimulateWorkloadUsageRemoval modifies the snapshot by removing the usage
// corresponding to the list of workloads from workloads' respective
// ClusterQueues. It returns a function which can be used to restore
// this usage.
func (s *Snapshot) SimulateWorkloadUsageRemoval(workloads []*workload.Info) func() {
	type cqUsage struct {
		cq    kueue.ClusterQueueReference
		usage workload.Usage
	}
	cqUsages := make([]cqUsage, 0, len(workloads))
	for _, w := range workloads {
		if s.ClusterQueue(w.ClusterQueue).released.Has(workload.Key(w.Obj)) {
			continue
		}
		cqUsages = append(cqUsages, cqUsage{cq: w.ClusterQueue, usage: w.Usage()})
	}
	for _, cqUsage := range cqUsages {
		s.removeUsage(s.ClusterQueue(cqUsage.cq), cqUsage.usage)
	}
	return func() {
		for _, cqUsage := range cqUsages {
			s.AddUsage(s.ClusterQueue(cqUsage.cq), cqUsage.usage)
		}
	}
}

// WorkloadReplacement describes a workload removal. Reduced is the workload
// retained after partial preemption; nil means full eviction.
type WorkloadReplacement struct {
	Full    *workload.Info
	Reduced *workload.Info
}

// SimulateWorkloadRemoval temporarily removes each full workload from the
// snapshot. For partial preemption, it replaces the full workload with Reduced.
// It returns a function that restores the original workloads and usage.
func (s *Snapshot) SimulateWorkloadRemoval(replacements []WorkloadReplacement) func() {
	for _, replacement := range replacements {
		s.RemoveWorkload(replacement.Full)
		if replacement.Reduced != nil {
			s.AddWorkload(replacement.Reduced)
		}
	}
	return func() {
		for _, replacement := range slices.Backward(replacements) {
			if replacement.Reduced != nil {
				s.RemoveWorkload(replacement.Reduced)
			}
			s.AddWorkload(replacement.Full)
		}
	}
}

// forgetSimulatedFeasibility drops every cached node-feasibility result. Callers must
// use it after changing what the scheduling simulator reports.
func (s *Snapshot) forgetSimulatedFeasibility() {
	for _, cq := range s.ClusterQueues() {
		for _, tasSnapshot := range cq.TASFlavors {
			tasSnapshot.forgetMatchingLeaves()
		}
	}
}

func (s *Snapshot) Log(log logr.Logger) {
	for name, cq := range s.ClusterQueues() {
		cqLog := log.WithValues("clusterQueue", klog.KRef("", string(name)))
		if cq.HasParent() {
			cqLog = cqLog.WithValues("cohort", klog.KRef("", string(cq.Parent().Name)))
		}

		cqLog.Info("Found ClusterQueue",
			"resourceGroups", cq.ResourceGroups,
			"usage", cq.ResourceNode.Usage,
			"workloads", slices.Collect(maps.Keys(cq.Workloads)),
		)
	}
	for name, cohort := range s.Cohorts() {
		log.Info("Found cohort",
			"cohort", klog.KRef("", string(name)),
			"resources", cohort.ResourceNode.SubtreeQuota,
			"usage", cohort.ResourceNode.Usage,
		)
	}

	// Dump TAS snapshots if the feature is enabled
	if features.Enabled(features.TopologyAwareScheduling) {
		for cqName, cq := range s.ClusterQueues() {
			for tasFlavor, tasSnapshot := range cq.TASFlavors {
				freeCapacityPerDomain, err := tasSnapshot.SerializeFreeCapacityPerDomain()
				if err != nil {
					log.Error(err, "Failed to serialize TAS snapshot free capacity",
						"clusterQueue", klog.KRef("", string(cqName)),
						"resourceFlavor", klog.KRef("", string(tasFlavor)),
					)
					continue
				}

				log.Info("TAS Snapshot Free Capacity",
					"clusterQueue", klog.KRef("", string(cqName)),
					"resourceFlavor", klog.KRef("", string(tasFlavor)),
					"freeCapacityPerDomain", freeCapacityPerDomain,
				)
			}
		}
	}
}

type snapshotOption struct {
	afsUsageLedger *queueafs.AfsUsageLedger
}

type SnapshotOption func(*snapshotOption)

func WithAfsUsageLedger(ledger *queueafs.AfsUsageLedger) SnapshotOption {
	return func(o *snapshotOption) {
		o.afsUsageLedger = ledger
	}
}

// domainCoveredByFlavor reports whether a domain reservation from srcSnap was
// charged onto srcSnap itself or, for hostname-level topologies, propagated
// via aggregatedDomainUsages onto another hostname-level flavor snapshot.
func domainCoveredByFlavor(
	srcSnap *TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	domID utiltas.TopologyDomainID,
) bool {
	if srcSnap.hasDomain(domID) {
		return true
	}
	if !srcSnap.declaresHostnameLevel() {
		return false
	}
	for _, dstSnap := range hostnameLeafTASFlavors {
		if dstSnap != srcSnap && dstSnap.hasDomain(domID) {
			return true
		}
	}
	return false
}

// recordCoveredDomain records every snapshot that received the TAS reservation
// for domID from srcSnap (srcSnap itself and, for hostname-level topologies,
// any hostname-level snapshot that received it through aggregatedDomainUsages).
func recordCoveredDomain(
	srcSnap *TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	domID utiltas.TopologyDomainID,
	out map[*TASFlavorSnapshot]sets.Set[utiltas.TopologyDomainID],
) {
	if srcSnap.hasDomain(domID) {
		if out[srcSnap] == nil {
			out[srcSnap] = sets.New[utiltas.TopologyDomainID]()
		}
		out[srcSnap].Insert(domID)
	}
	if !srcSnap.declaresHostnameLevel() {
		return
	}
	for _, dstSnap := range hostnameLeafTASFlavors {
		if dstSnap != srcSnap && dstSnap.hasDomain(domID) {
			if out[dstSnap] == nil {
				out[dstSnap] = sets.New[utiltas.TopologyDomainID]()
			}
			out[dstSnap].Insert(domID)
		}
	}
}

// hasTrackedDomain reports whether srcSnap (or, for hostname-level topologies,
// another hostname-level snapshot receiving its aggregated usage) tracks at
// least one of the workload's recorded TAS domain IDs. When a flavor switched
// to a Topology with an incompatible lowest level while a workload remained
// admitted, none of its recorded domain IDs exist in any receiving snapshot,
// so omitting it from reserved lets TASResidualPodAccounting account its bound
// Pods on their nodes.
func hasTrackedDomain(
	srcSnap *TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	domReqs []workload.TopologyDomainRequests,
) bool {
	for _, req := range domReqs {
		if domainCoveredByFlavor(srcSnap, hostnameLeafTASFlavors, utiltas.DomainID(req.Values)) {
			return true
		}
	}
	return false
}

func podSetAllDomainsCovered(
	ps workload.PodSetResources,
	reclaimable bool,
	reservedFlavors sets.Set[kueue.ResourceFlavorReference],
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
) bool {
	if ps.TopologyRequest == nil || len(ps.TopologyRequest.DomainRequests) == 0 || (reclaimable && ps.Count == 0) {
		return false
	}
	for _, req := range ps.TopologyRequest.DomainRequests {
		domID := utiltas.DomainID(req.Values)
		covered := false
		for _, flv := range ps.Flavors {
			if !reservedFlavors.Has(flv) {
				continue
			}
			if tasSnap := tasSnapshots[flv]; tasSnap != nil && domainCoveredByFlavor(tasSnap, hostnameLeafTASFlavors, domID) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// buildTASReservedWorkload computes which PodSets and domains of info are still
// backed by a surviving TASFlavorSnapshot. When every required domain of every
// PodSet is covered, the returned entry keeps partial=false (the zero-allocation
// fast path). When one or more PodSets or domains lost their TAS reservation
// (for example, because a flavor had topologyName unset, switched to an
// incompatible Topology, or stopped selecting a node while another PodSet or
// domain remains reserved), partial=true restricts coverage to the surviving
// PodSet domains so uncovered Pods remain accounted as physical usage without
// double-counting covered ones.
func buildTASReservedWorkload(
	info *workload.Info,
	reservedFlavors sets.Set[kueue.ResourceFlavorReference],
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
) (tasReservedWorkload, bool) {
	reclaimable := features.Enabled(features.ReclaimablePods)
	partial := false
	for _, ps := range info.TotalRequests {
		if !podSetAllDomainsCovered(ps, reclaimable, reservedFlavors, tasSnapshots, hostnameLeafTASFlavors) {
			partial = true
			break
		}
	}
	if !partial {
		return tasReservedWorkload{info: info}, true
	}

	coveredPodSetDomains := make(map[kueue.PodSetReference][]coveredFlavorDomains)
	coveredAllBySnap := make(map[*TASFlavorSnapshot]sets.Set[utiltas.TopologyDomainID])
	for _, ps := range info.TotalRequests {
		if ps.TopologyRequest == nil || len(ps.TopologyRequest.DomainRequests) == 0 || (reclaimable && ps.Count == 0) {
			continue
		}
		psBySnap := make(map[*TASFlavorSnapshot]sets.Set[utiltas.TopologyDomainID])
		seenFlavors := sets.New[kueue.ResourceFlavorReference]()
		for _, flv := range ps.Flavors {
			if seenFlavors.Has(flv) || !reservedFlavors.Has(flv) {
				continue
			}
			seenFlavors.Insert(flv)
			tasSnap := tasSnapshots[flv]
			if tasSnap == nil {
				continue
			}
			for _, req := range ps.TopologyRequest.DomainRequests {
				recordCoveredDomain(tasSnap, hostnameLeafTASFlavors, utiltas.DomainID(req.Values), psBySnap)
			}
		}
		if len(psBySnap) == 0 {
			continue
		}
		entries := make([]coveredFlavorDomains, 0, len(psBySnap))
		for dstSnap, domains := range psBySnap {
			entries = append(entries, coveredFlavorDomains{
				tasSnap: dstSnap,
				domains: domains,
			})
			if coveredAllBySnap[dstSnap] == nil {
				coveredAllBySnap[dstSnap] = sets.New[utiltas.TopologyDomainID]()
			}
			coveredAllBySnap[dstSnap].Insert(domains.UnsortedList()...)
		}
		coveredPodSetDomains[ps.Name] = entries
	}
	if len(coveredAllBySnap) == 0 {
		return tasReservedWorkload{}, false
	}
	coveredDomains := make([]coveredFlavorDomains, 0, len(coveredAllBySnap))
	for dstSnap, domains := range coveredAllBySnap {
		coveredDomains = append(coveredDomains, coveredFlavorDomains{
			tasSnap: dstSnap,
			domains: domains,
		})
	}
	return tasReservedWorkload{
		info:                 info,
		partial:              true,
		coveredPodSetDomains: coveredPodSetDomains,
		coveredDomains:       coveredDomains,
	}, true
}

// Snapshot returns a point-in-time copy of the ClusterQueue and Cohort trees for
// one scheduling cycle. Quota is fixed for the snapshot's lifetime while Usage is
// cloned, so callers can simulate admission and preemption against it without
// affecting the cache.
func (c *Cache) Snapshot(ctx context.Context, options ...SnapshotOption) (*Snapshot, error) {
	c.RLock()
	defer c.RUnlock()

	opts := &snapshotOption{}
	for _, option := range options {
		option(opts)
	}

	snap := Snapshot{
		Manager:                  hierarchy.NewManager(newCohortSnapshot),
		ResourceFlavors:          make(map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor, len(c.resourceFlavors)),
		InactiveClusterQueueSets: sets.New[kueue.ClusterQueueReference](),
	}

	tasEnabled := features.Enabled(features.TopologyAwareScheduling)
	if tasEnabled {
		snap.nodesSnapshot = c.tasCache.nodesCache.snapshot()
		if err := c.setupTAS(ctx, &snap); err != nil {
			return nil, err
		}
	}

	c.snapshotCohorts(&snap)

	log := ctrl.LoggerFrom(ctx)
	clusterQueues := c.hm.ClusterQueues()
	recordInactiveClusterQueues(log, &snap, clusterQueues)

	var tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot
	if tasEnabled {
		var err error
		tasSnapshots, err = c.snapshotTASFlavors(ctx, log, &snap)
		if err != nil {
			return nil, err
		}
	}

	if err := c.snapshotActiveClusterQueues(ctx, &snap, clusterQueues, opts.afsUsageLedger, tasSnapshots); err != nil {
		return nil, err
	}

	// Shallow copy is enough
	maps.Copy(snap.ResourceFlavors, c.resourceFlavors)
	return &snap, nil
}

func (c *Cache) snapshotCohorts(snap *Snapshot) {
	for _, cohort := range c.hm.Cohorts() {
		if hierarchy.HasCycle(cohort) {
			continue
		}
		snap.AddCohort(cohort.Name)
		snap.Cohort(cohort.Name).ResourceNode = cohort.resourceNode.Clone()
		snap.Cohort(cohort.Name).FairWeight = cohort.FairWeight
		if cohort.HasParent() {
			snap.UpdateCohortEdge(cohort.Name, cohort.Parent().Name)
		}
	}
}

func recordInactiveClusterQueues(log logr.Logger, snap *Snapshot, clusterQueues map[kueue.ClusterQueueReference]*clusterQueue) {
	for _, cq := range clusterQueues {
		if reason := skipInactiveCQReason(cq); reason != "" {
			log.V(3).Info("Skipping ClusterQueue", "clusterQueue", klog.KRef("", string(cq.Name)), "reason", reason)
			snap.InactiveClusterQueueSets.Insert(cq.Name)
		}
	}
}

func (c *Cache) snapshotTASFlavors(
	ctx context.Context,
	log logr.Logger,
	snap *Snapshot,
) (map[kueue.ResourceFlavorReference]*TASFlavorSnapshot, error) {
	flvTASCache := c.tasCache.Clone()

	snap.hostnameLeafTASFlavors = make(map[kueue.ResourceFlavorReference]*TASFlavorSnapshot)
	aggregatedDomainUsages := make(map[utiltas.TopologyDomainID]resources.Requests)
	for _, cache := range flvTASCache {
		c.snapshotTopologyDomainUsages(cache, aggregatedDomainUsages)
	}
	log.V(4).Info("Aggregated TAS usage across flavors")

	tasSnapshots := make(map[kueue.ResourceFlavorReference]*TASFlavorSnapshot, len(flvTASCache))
	for flavor, cache := range flvTASCache {
		// Only when this flavor is aggregation targets,
		// we should propagate aggregated domain usages to snapshot constructions.
		var aggregatedDomainUsagesForFlavor map[utiltas.TopologyDomainID]resources.Requests
		if utiltas.IsLowestLevelHostname(cache.topology.Levels) {
			aggregatedDomainUsagesForFlavor = aggregatedDomainUsages
		}
		tasSnap, err := cache.snapshot(ctx, log, snap.nodesSnapshot, aggregatedDomainUsagesForFlavor)
		if err != nil {
			return nil, err
		}
		tasSnapshots[flavor] = tasSnap
		if tasSnap.declaresHostnameLevel() {
			snap.hostnameLeafTASFlavors[flavor] = tasSnap
		}
	}

	reserved := c.reservedTASWorkloads(flvTASCache, tasSnapshots, snap.hostnameLeafTASFlavors)
	c.applyResidualTASUsage(snap, tasSnapshots, reserved)
	return tasSnapshots, nil
}

func (c *Cache) reservedTASWorkloads(
	flvTASCache map[kueue.ResourceFlavorReference]*TASFlavorCache,
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
) map[workload.Reference]tasReservedWorkload {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return nil
	}
	reservedFlavors := make(map[workload.Reference]sets.Set[kueue.ResourceFlavorReference])
	for flavor, flavorCache := range flvTASCache {
		collectFlavorReservedWorkloads(flavor, flavorCache, tasSnapshots[flavor], hostnameLeafTASFlavors, reservedFlavors)
	}
	reserved := make(map[workload.Reference]tasReservedWorkload, len(reservedFlavors))
	for ref, flvs := range reservedFlavors {
		cq := c.hm.ClusterQueue(c.workloadAssignedQueues[ref])
		if cq == nil {
			continue
		}
		info := cq.Workloads[ref]
		if info == nil {
			continue
		}
		if entry, ok := buildTASReservedWorkload(info, flvs, tasSnapshots, hostnameLeafTASFlavors); ok {
			reserved[ref] = entry
		}
	}
	return reserved
}

func collectFlavorReservedWorkloads(
	flavor kueue.ResourceFlavorReference,
	flavorCache *TASFlavorCache,
	tasSnap *TASFlavorSnapshot,
	hostnameLeafTASFlavors map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	reservedFlavors map[workload.Reference]sets.Set[kueue.ResourceFlavorReference],
) {
	flavorCache.RLock()
	defer flavorCache.RUnlock()

	for ref, domReqs := range flavorCache.wlUsage {
		if !hasTrackedDomain(tasSnap, hostnameLeafTASFlavors, domReqs) {
			continue
		}
		if reservedFlavors[ref] == nil {
			reservedFlavors[ref] = sets.New[kueue.ResourceFlavorReference]()
		}
		reservedFlavors[ref].Insert(flavor)
	}
}

func (c *Cache) applyResidualTASUsage(
	snap *Snapshot,
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	reserved map[workload.Reference]tasReservedWorkload,
) {
	unreservedTASUsage, residualTASPods := c.tasCache.nonTasUsageCache.unreservedTASUsageAndPods(reserved)
	snap.residualTASPods = residualTASPods
	for _, snapshot := range tasSnapshots {
		for nodeName, usage := range unreservedTASUsage {
			if domainID, ok := snapshot.nodeToDomain[nodeName]; ok {
				snapshot.addNonTASUsage(domainID, usage)
			}
		}
	}
}

func (c *Cache) snapshotActiveClusterQueues(
	ctx context.Context,
	snap *Snapshot,
	clusterQueues map[kueue.ClusterQueueReference]*clusterQueue,
	afsUsageLedger *queueafs.AfsUsageLedger,
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
) error {
	for _, cq := range clusterQueues {
		if snap.InactiveClusterQueueSets.Has(cq.Name) {
			continue
		}
		cqSnapshot, err := c.snapshotClusterQueue(ctx, cq, afsUsageLedger)
		if err != nil {
			return err
		}
		snap.AddClusterQueue(cqSnapshot)
		if cq.HasParent() {
			snap.UpdateClusterQueueEdge(cq.Name, cq.Parent().Name)
		}
		if !features.Enabled(features.TopologyAwareScheduling) {
			continue
		}
		for tasFlv, s := range tasSnapshots {
			if cq.flavorInUse(tasFlv) {
				cqSnapshot.TASFlavors[tasFlv] = s
			}
		}
	}
	return nil
}

func (c *Cache) setupTAS(ctx context.Context, snap *Snapshot) error {
	// Set up native NodeFeasibilityEvaluator
	snap.NativeNodeEvaluator = newNativeNodeEvaluator(snap.nodesSnapshot)

	useSimulator := features.Enabled(features.SchedulerLibraryIntegration)
	useDRAChecker := features.Enabled(features.KueueDRADeviceFeasibility)
	if !useSimulator && !useDRAChecker {
		return nil
	}
	if useSimulator && c.simulatorFactory == nil {
		return errors.New("scheduler-library simulator not configured")
	}

	allNodes := snap.nodesSnapshot.nodes
	assumed := c.assumedWorkloads()

	// Set up SchedulerSimulator
	if useSimulator {
		var err error
		snap.SchedulerSimulator, err = c.simulatorFactory.NewSimulator(
			ctx,
			allNodes,
			c.podTracker,
			simulator.WithAssumedWorkloads(assumed),
		)
		if err != nil {
			return err
		}
	}

	// If DRA supported, wrap eligible objects with the DRA Checker
	if useDRAChecker {
		snap.DRAChecker = schddra.NewChecker(
			c.client,
			&c.draSelectorsCache,
			c.deviceTaintRulesServed,
			schddra.SnapshotState{
				Nodes:              allNodes,
				Pods:               c.podTracker,
				AssumedWorkloads:   assumed,
				Ownership:          podOwnership,
				DRABackedResources: c.draBackedResources,
				Counts:             &c.draCountCache,
			},
		)
		snap.NativeNodeEvaluator = snap.DRAChecker.WrapNodeFeasibilityEvaluator(snap.NativeNodeEvaluator)
		if snap.SchedulerSimulator != nil {
			snap.SchedulerSimulator = snap.DRAChecker.WrapSchedulerSimulator(snap.SchedulerSimulator)
		}
	}

	return nil
}

func (c *Cache) assumedWorkloads() []*kueue.Workload {
	var assumedWorkloads []*kueue.Workload
	for _, cq := range c.hm.ClusterQueues() {
		for _, wInfo := range cq.Workloads {
			if wInfo.Obj != nil {
				assumedWorkloads = append(assumedWorkloads, wInfo.Obj)
			}
		}
	}
	return assumedWorkloads
}

func (c *Cache) snapshotTopologyDomainUsages(
	tasFlvCache *TASFlavorCache, aggregatedDomainUsages map[utiltas.TopologyDomainID]resources.Requests,
) {
	tasFlvCache.RLock()
	defer tasFlvCache.RUnlock()

	if len(tasFlvCache.topology.Levels) == 0 || !utiltas.IsLowestLevelHostname(tasFlvCache.topology.Levels) {
		return
	}
	for domainID, domainUsage := range tasFlvCache.usage {
		if _, ok := aggregatedDomainUsages[domainID]; ok {
			aggregatedDomainUsages[domainID].Add(domainUsage)
		} else {
			aggregatedDomainUsages[domainID] = domainUsage.Clone()
		}
	}
}

// skipInactiveCQReason reports why the CQ should not be considered for
// admitting workloads in this scheduler snapshot. If the CQ can be considered,
// an empty reason is returned.
func skipInactiveCQReason(cq *clusterQueue) inactiveCQReason {
	if !cq.Active() {
		return inactiveCQReasonNotActive
	}
	if cq.HasParent() && hierarchy.HasCycle(cq.Parent()) {
		return inactiveCQReasonHasCycle
	}
	if features.Enabled(features.TopologyAwareScheduling) && len(cq.tasFlavors) > 0 && !cq.isTASSynced {
		// The CQ uses a TAS flavor, but TAS usage is not synced yet.
		return inactiveCQReasonTASUsageNotSynced
	}
	return ""
}

// snapshotClusterQueue creates a copy of ClusterQueue that includes
// references to immutable objects and deep copies of changing ones.
func (c *Cache) snapshotClusterQueue(
	ctx context.Context,
	cq *clusterQueue,
	afsUsageLedger *queueafs.AfsUsageLedger,
) (*ClusterQueueSnapshot, error) {
	log := log.FromContext(ctx)
	cc := &ClusterQueueSnapshot{
		Name:                          cq.Name,
		AssignmentPlanner:             cq.AssignmentPlanner,
		ResourceGroups:                make([]resourcegroups.ResourceGroup, len(cq.ResourceGroups)),
		FlavorFungibility:             cq.FlavorFungibility,
		FairWeight:                    cq.FairWeight,
		AllocatableResourceGeneration: cq.AllocatableResourceGeneration,
		Workloads:                     maps.Clone(cq.Workloads),
		Preemption:                    cq.Preemption,
		NamespaceSelector:             cq.NamespaceSelector,
		Status:                        cq.Status,
		AdmissionChecks:               utilmaps.DeepCopySets(cq.AdmissionChecks),
		ResourceNode:                  cq.resourceNode.Clone(),
		ConcurrentAdmissionPolicy:     cq.ConcurrentAdmissionPolicy,
		TASFlavors:                    make(map[kueue.ResourceFlavorReference]*TASFlavorSnapshot),
		tasOnly:                       cq.isTASOnly(),
		flavorsForProvReqACs:          cq.flavorsWithProvReqAdmissionCheck(),
		hasMultiKueueAC:               cq.hasMultiKueueAdmissionCheck(),
		draBackedResources:            c.draBackedResources,
	}
	if features.Enabled(features.ConfigurablePreemptions) {
		cc.Labels = maps.Clone(cq.Labels)
		cc.PreemptionConfigName = cq.PreemptionConfigName
	}
	for i, rg := range cq.ResourceGroups {
		cc.ResourceGroups[i] = rg.Clone()
	}
	if afs.Enabled(c.admissionFairSharing) {
		if cq.AdmissionScope != nil {
			cc.AdmissionScope = *cq.AdmissionScope.DeepCopy()
		}
		afsEnabled, resourceWeights := afs.ResourceWeights(&cc.AdmissionScope, c.admissionFairSharing)
		if !afsEnabled {
			return cc, nil
		}
		for key, wl := range cc.Workloads {
			usage, err := wl.CalcLocalQueueFSUsage(ctx, c.client, resourceWeights, afsUsageLedger)
			if err != nil {
				return nil, fmt.Errorf("failed to calculate LocalQueue FS usage for LocalQueue %v", client.ObjectKey{Namespace: wl.Obj.Namespace, Name: string(wl.Obj.Spec.QueueName)})
			}
			// The Infos in cc.Workloads are shared with the live cache,
			// which must not be modified while holding only the read
			// lock; store the usage on a snapshot-owned copy instead.
			wlCopy := *wl
			wlCopy.LocalQueueFSUsage = &usage
			cc.Workloads[key] = &wlCopy
			log.V(5).Info("Calculated LocalQueueFSUsage for workload", "workload", klog.KObj(wl.Obj), "localQueue", klog.KRef(wl.Obj.Namespace, string(wl.Obj.Spec.QueueName)), "usage", usage)
		}
	}
	return cc, nil
}

func newCohortSnapshot(name kueue.CohortReference) *CohortSnapshot {
	return &CohortSnapshot{
		Name:   name,
		Cohort: hierarchy.NewCohort[*ClusterQueueSnapshot](),
	}
}

// SimulatePodRemoval removes the Workloads' Pods from the scheduling simulator and
// returns a function that puts them back.
func (s *Snapshot) SimulatePodRemoval(ctx context.Context, log logr.Logger, workloads []*workload.Info) func() {
	// The default simulator reports the same cluster whatever is running, so there is
	// nothing to take out of it and nothing cached to drop.
	if s.SchedulerSimulator == nil || !features.Enabled(features.SchedulerLibraryIntegration) {
		return func() {}
	}
	reverts := make([]func() error, 0, len(workloads))
	for _, w := range workloads {
		revert, err := s.SchedulerSimulator.PreemptWorkload(ctx, workload.Key(w.Obj))
		if err != nil {
			// The simulation still holds this victim's Pods, so it can only be
			// stricter than reality. Log it and keep scheduling.
			log.V(3).Info("Could not remove a preempted Workload from the scheduling simulator",
				"workload", klog.KObj(w.Obj), "error", err)
			continue
		}
		reverts = append(reverts, revert)
	}
	if len(reverts) == 0 {
		return func() {}
	}
	// The simulator reports a different cluster now, so results cached before this
	// no longer hold. The revert changes it back, so they are dropped again there.
	s.forgetSimulatedFeasibility()
	return func() {
		for _, revert := range reverts {
			if err := revert(); err != nil {
				log.V(3).Info("Could not restore a preempted Workload in the scheduling simulator", "error", err)
			}
		}
		s.forgetSimulatedFeasibility()
	}
}

// SimulateRemovals projects the workloads and their Pods out of the snapshot and
// returns the single undo. Freeing their quota is not enough: until the simulator
// is told, it still reports their Pods and the nodes they occupy.
func (s *Snapshot) SimulateRemovals(ctx context.Context, log logr.Logger, workloads []*workload.Info) func() {
	replacements := make([]WorkloadReplacement, 0, len(workloads))
	for _, w := range workloads {
		replacements = append(replacements, WorkloadReplacement{Full: w})
	}
	revertUsage := s.SimulateWorkloadRemoval(replacements)
	revertPods := s.SimulatePodRemoval(ctx, log, workloads)
	return func() {
		revertPods()
		revertUsage()
	}
}

// SimulateResidualTASPodRelease temporarily removes selected residual Pods'
// physical usage from topology capacity and, when enabled, the scheduler
// library and the device check. Select only deleting Pods, Pods awaiting eviction/deactivation cleanup, or Pods
// provably owned by wl. The device check also gives back the devices of claims
// being deallocated, even when no Pod is selected. The result
// may justify deferred admission, never admission while the Pods remain bound.
// The caller must restore before using the snapshot again. onlyDevices
// is whether it released only such devices and no Pod.
func (s *Snapshot) SimulateResidualTASPodRelease(ctx context.Context, log logr.Logger, wl *workload.Info) (revert func(), found, onlyDevices bool) {
	if !features.Enabled(features.TASResidualPodAccounting) || wl == nil || wl.Obj == nil {
		return func() {}, false, false
	}
	owner := newTASReservationOwnerIndex(wl.Obj)
	ref := workload.Key(wl.Obj)
	sliceRef := workload.Reference("")
	if name := wl.Obj.Annotations[kueue.WorkloadSliceNameAnnotation]; name != "" {
		sliceRef = workload.NewReference(wl.Obj.Namespace, name)
	}
	selected := make(map[string]resources.Requests)
	var podRefs []simulator.PodRef
	for _, pod := range s.residualTASPods {
		owned := (pod.workload == ref || (sliceRef != "" && pod.sliceWorkload == sliceRef)) && owner.owns(pod)
		if !pod.deleting && !pod.releasing && !owned {
			continue
		}
		if selected[pod.node] == nil {
			selected[pod.node] = resources.NewRequests()
		}
		selected[pod.node].Add(pod.usage)
		selected[pod.node].Add(resources.OnePodRequest)
		podRefs = append(podRefs, simulator.PodRef{Key: pod.podKey, UID: pod.podUID})
	}
	revertDevices, freedDevices, err := s.releaseFreeingDevices(ctx, wl.Obj)
	if err != nil {
		log.V(3).Info("Could not simulate the release of devices whose claims are being deallocated", "error", err)
		return func() {}, false, false
	}
	if len(selected) == 0 {
		return revertDevices, freedDevices, freedDevices
	}

	var revertSimPods func() error
	if s.SchedulerSimulator != nil {
		revertSimPods, err = s.SchedulerSimulator.PreemptPods(ctx, podRefs)
		if err != nil {
			log.V(3).Info("Could not simulate residual TAS Pod release", "error", err)
			revertDevices()
			return func() {}, false, false
		}
	}

	// The device check also holds the devices of these Pods, so it releases them too.
	var revertDRAPods func()
	if s.DRAChecker != nil {
		revertDRAPods = s.DRAChecker.PreemptPods(podRefs)
	}

	needsFeasibilitySync := revertDRAPods != nil || revertSimPods != nil
	if needsFeasibilitySync {
		s.forgetSimulatedFeasibility()
	}

	seen := make(map[*TASFlavorSnapshot]struct{})
	for _, cq := range s.ClusterQueues() {
		for _, flavor := range cq.TASFlavors {
			if _, found := seen[flavor]; found {
				continue
			}
			seen[flavor] = struct{}{}
		}
	}
	adjust := func(release bool) {
		for flavor := range seen {
			for node, usage := range selected {
				if domainID, found := flavor.nodeToDomain[node]; found {
					flavor.adjustNonTASUsage(domainID, usage, release)
				}
			}
		}
	}
	adjust(true)

	return func() {
		adjust(false)
		revertDevices()
		if revertDRAPods != nil {
			revertDRAPods()
		}
		if revertSimPods != nil {
			if err := revertSimPods(); err != nil {
				log.V(3).Info("Could not restore residual TAS Pods in the scheduling simulator", "error", err)
			}
		}
		if needsFeasibilitySync {
			s.forgetSimulatedFeasibility()
		}
	}, true, false
}

// releaseFreeingDevices gives back the devices whose claims are being deallocated, for
// a preemptor deciding whether to wait for its victims. Without it the preemptor would
// choose more victims for devices that are about to be free.
func (s *Snapshot) releaseFreeingDevices(ctx context.Context, wl *kueue.Workload) (revert func(), released bool, err error) {
	if s.DRAChecker == nil {
		return func() {}, false, nil
	}
	takeBack, released, err := s.DRAChecker.ReleaseFreeingDevices(ctx, wl)
	if err != nil || !released {
		return func() {}, false, err
	}
	s.forgetSimulatedFeasibility()
	return func() {
		takeBack()
		s.forgetSimulatedFeasibility()
	}, true, nil
}

// TakeFreeDevices takes, for the rest of the cycle, the devices of the Pods in psas that
// are free now. A Workload that preempts takes them, while its victims keep theirs.
func (s *Snapshot) TakeFreeDevices(ctx context.Context, wl *kueue.Workload, psas []kueue.PodSetAssignment) {
	if s.DRAChecker == nil || wl == nil {
		return
	}
	took, err := s.DRAChecker.ReserveFreePods(ctx, workload.Key(wl), devicePlacements(s.DRAChecker, wl, psas))
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Could not take the free devices of a preempting Workload", "workload", klog.KObj(wl))
	}
	if took {
		// The devices left changed, so the cached feasibility no longer holds.
		s.forgetSimulatedFeasibility()
	}
}

// ReplaceDevices takes the devices of the Pods in psas for the rest of the cycle, in
// place of what wl and the replaced Workloads hold, because wl may be placed again. It
// returns false when the Pods do not fit, and then nothing changes.
func (s *Snapshot) ReplaceDevices(ctx context.Context, wl *kueue.Workload, psas []kueue.PodSetAssignment, replaced ...workload.Reference) bool {
	if s.DRAChecker == nil || wl == nil {
		return true
	}
	revert, fits, err := s.DRAChecker.ReplacePods(ctx, workload.Key(wl), replaced, devicePlacements(s.DRAChecker, wl, psas))
	if err != nil {
		// Placement resolved the same claims on the same device state, so this is not expected.
		ctrl.LoggerFrom(ctx).Error(err, "Could not take the devices of a Workload", "workload", klog.KObj(wl))
		return true
	}
	if fits && revert != nil {
		// The devices left changed, so the cached feasibility no longer holds.
		s.forgetSimulatedFeasibility()
	}
	return fits
}

// DevicesFit reports whether ReplaceDevices would find the devices of the Pods in psas
// free. It changes nothing, so the cached feasibility still holds. A check that fails
// reports no fit, as placement does, so the Workload is not admitted without its devices.
func (s *Snapshot) DevicesFit(ctx context.Context, wl *kueue.Workload, psas []kueue.PodSetAssignment, replaced ...workload.Reference) bool {
	if s.DRAChecker == nil || wl == nil {
		return true
	}
	fits, err := s.DRAChecker.PodsFit(ctx, workload.Key(wl), replaced, devicePlacements(s.DRAChecker, wl, psas))
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Could not check the devices of a Workload", "workload", klog.KObj(wl))
		return false
	}
	return fits
}

// UsesDevices reports whether a Pod of wl takes devices that the device check counts.
func (s *Snapshot) UsesDevices(wl *kueue.Workload) bool {
	if s.DRAChecker == nil {
		return false
	}
	return slices.ContainsFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool { return s.DRAChecker.UsesDevices(&ps.Template.Spec) })
}

// devicePlacements places the Pods of each PodSet assignment on its nodes. The leader of
// a PodSet group takes its devices first, as it does when TAS counts them.
func devicePlacements(checker *schddra.Checker, wl *kueue.Workload, psas []kueue.PodSetAssignment) []schddra.DevicePlacement {
	nodeCounts := make(map[kueue.PodSetReference]map[string]int32, len(psas))
	groups := make(map[utiltas.PodSetGroupKey]FlavorTASRequests, len(psas))
	var groupsOrder []utiltas.PodSetGroupKey
	for _, psa := range psas {
		ps := utilpodset.FindPodSetByName(wl.Spec.PodSets, psa.Name)
		if ps == nil || !checker.UsesDevices(&ps.Template.Spec) {
			continue
		}
		counts := utiltas.NodePodCounts(utiltas.InternalFrom(psa.TopologyAssignment))
		if len(counts) == 0 {
			continue
		}
		nodeCounts[ps.Name] = counts
		key := utiltas.GroupKeyForPodSet(ps)
		if _, found := groups[key]; !found {
			groupsOrder = append(groupsOrder, key)
		}
		groups[key] = append(groups[key], TASPodSetRequests{PodSet: ps, Count: ptr.Deref(psa.Count, ps.Count)})
	}
	var placements []schddra.DevicePlacement
	for _, key := range groupsOrder {
		leader, workers := findLeaderAndWorkers(groups[key])
		if leader != nil {
			placements = append(placements, schddra.NewDevicePlacement(leader.PodSet, wl.Namespace, nodeCounts[leader.PodSet.Name]))
		}
		placements = append(placements, schddra.NewDevicePlacement(workers.PodSet, wl.Namespace, nodeCounts[workers.PodSet.Name]))
	}
	return placements
}

// podOwnership tells the device check whether a Pod belongs to an admitted Workload,
// by the rule TAS uses for the Pods of released reservations.
func podOwnership(wl *kueue.Workload) schddra.PodMatcher {
	owner := newTASReservationOwnerIndex(wl)
	return func(pod *corev1.Pod) (covers, owns bool) {
		value := newTASPodUsageValue(pod)
		return owner.covers(value), owner.owns(value)
	}
}
