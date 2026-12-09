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
	"maps"
	"slices"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
)

type cohortMetricPoint struct {
	cohortName      kueue.CohortReference
	flavorResource  resources.FlavorResource
	quotaQty        resources.Amount
	reservationsQty resources.Amount
	lendableQty     resources.Amount
}

func (c *Cache) RecordCohortMetrics(log logr.Logger, cohortName kueue.CohortReference) {
	c.reportCohortMetrics(log, cohortName, false)
}

func (c *Cache) ClearCohortMetrics(log logr.Logger, cohortName kueue.CohortReference) {
	c.reportCohortMetrics(log, cohortName, true)
}

func (c *Cache) reportCohortMetrics(log logr.Logger, cohortName kueue.CohortReference, simulateRemoval bool) {
	if cohortName == "" {
		log.V(4).Info("Cohort name is empty, skipping metrics update")
		return
	}

	log = c.withCohortLogger(log, cohortName)

	if simulateRemoval {
		log.V(4).Info("Clearing metrics for cohort")
	} else {
		log.V(4).Info("Recording metrics for cohort")
	}

	c.RLock()
	defer c.RUnlock()
	for _, p := range c.collectCohortMetricPoints(cohortName, simulateRemoval) {
		c.applyCohortMetricPoint(p)
	}
}

// collectCohortMetricPoints prepares subtree metric points for the target cohort
// and all cohorts on the path from the target to the root.
// When simulateRemoval=true, it computes post-removal subtree values by subtracting
// the target cohort's subtree contribution from each cohort's current subtree totals.
// This is used when clearing metrics so ancestor subtree gauges are updated too,
// rather than left with stale values after the target cohort is removed.
// Caller must hold c.Lock() or c.RLock().
func (c *Cache) collectCohortMetricPoints(cohortName kueue.CohortReference, simulateRemoval bool) []cohortMetricPoint {
	ch := c.hm.Cohort(cohortName)
	if ch == nil || hierarchy.HasCycle(ch) {
		if simulateRemoval {
			return []cohortMetricPoint{{cohortName: cohortName}}
		}
		return nil
	}

	// Memoize subtree reservation and lendable totals across the ancestor walk so
	// each subtree is aggregated once per call instead of being recomputed from
	// each ancestor.
	reservationMemo := newSubtreeReservationMemo()
	lendableMemo := newActiveSubtreeResourcesMemo(nil)
	chSubtreeReservations := reservationMemo.total(ch)
	if simulateRemoval {
		lendableMemo = newActiveSubtreeResourcesMemo(ch)
	}

	var points []cohortMetricPoint
	for ancestor := range ch.PathSelfToRoot() {
		ancestorSubtreeQuota := ancestor.resourceNode.SubtreeQuota
		ancestorSubtreeReservations := reservationMemo.total(ancestor)
		var ancestorSubtreeLendable resources.FlavorResourceQuantities
		if features.Enabled(features.MetricsForCohorts) {
			ancestorSubtreeLendable = lendableMemo.lendable(ancestor)
		}

		if simulateRemoval {
			ancestorSubtreeQuota = ancestorSubtreeQuota.Sub(ch.resourceNode.SubtreeQuota)
			ancestorSubtreeReservations = ancestorSubtreeReservations.Sub(chSubtreeReservations)
		}

		for fr := range flavorResourceKeys(ancestorSubtreeQuota, ancestorSubtreeReservations, ancestorSubtreeLendable) {
			points = append(points, cohortMetricPoint{
				cohortName:      ancestor.Name,
				flavorResource:  fr,
				quotaQty:        ancestorSubtreeQuota[fr],
				reservationsQty: ancestorSubtreeReservations[fr],
				lendableQty:     ancestorSubtreeLendable[fr],
			})
		}
	}
	return points
}

func (c *Cache) withCohortLogger(log logr.Logger, cohortName kueue.CohortReference) logr.Logger {
	return log.WithValues("cohort", klog.KRef("", string(cohortName)))
}

func flavorResourceKeys(quota, reservations, lendable resources.FlavorResourceQuantities) sets.Set[resources.FlavorResource] {
	keys := sets.New[resources.FlavorResource]()
	keys.Insert(slices.Collect(maps.Keys(quota))...)
	keys.Insert(slices.Collect(maps.Keys(reservations))...)
	keys.Insert(slices.Collect(maps.Keys(lendable))...)
	return keys
}

func (c *Cache) applyCohortMetricPoint(p cohortMetricPoint) {
	flavor := p.flavorResource.Flavor
	resource := p.flavorResource.Resource

	if p.quotaQty.CmpInt64(0) <= 0 {
		metrics.ClearCohortSubtreeQuota(p.cohortName, flavor, resource)
	} else {
		metrics.ReportCohortSubtreeQuota(p.cohortName, flavor, resource, p.quotaQty.AsApproximateFloat64(resource), c.customLabels.CohortGet(p.cohortName), c.roleTracker)
	}

	if p.reservationsQty.CmpInt64(0) <= 0 {
		metrics.ClearCohortSubtreeResourceReservations(p.cohortName, flavor, resource)
	} else {
		metrics.ReportCohortSubtreeResourceReservations(
			p.cohortName, flavor, resource,
			p.reservationsQty.AsApproximateFloat64(resource),
			c.customLabels.CohortGet(p.cohortName), c.roleTracker,
		)
	}

	if features.Enabled(features.MetricsForCohorts) {
		if p.lendableQty.CmpInt64(0) <= 0 {
			metrics.ClearCohortLendableUnusedQuota(p.cohortName, flavor, resource)
		} else {
			metrics.ReportCohortLendableUnusedQuota(
				p.cohortName, flavor, resource,
				p.lendableQty.AsApproximateFloat64(resource),
				c.customLabels.CohortGet(p.cohortName), c.roleTracker,
			)
		}
	}
}

type subtreeReservationMemo struct {
	cache map[*cohort]resources.FlavorResourceQuantities
}

func newSubtreeReservationMemo() subtreeReservationMemo {
	return subtreeReservationMemo{
		cache: make(map[*cohort]resources.FlavorResourceQuantities),
	}
}

// total returns aggregated reservations for all clusterQueues reachable from the
// cohort subtree (direct child CQs and descendant cohorts).
func (m subtreeReservationMemo) total(ch *cohort) resources.FlavorResourceQuantities {
	if cached, found := m.cache[ch]; found {
		return cached
	}

	total := make(resources.FlavorResourceQuantities)
	for _, cq := range ch.ChildCQs() {
		accumulateReservations(total, cq.getResourceNode().Usage)
	}

	for _, child := range ch.ChildCohorts() {
		accumulateReservations(total, m.total(child))
	}

	m.cache[ch] = total
	return total
}

type activeSubtreeResourcesMemo struct {
	cache    map[*cohort]resourceNode
	excluded *cohort
}

func newActiveSubtreeResourcesMemo(excluded *cohort) activeSubtreeResourcesMemo {
	return activeSubtreeResourcesMemo{
		cache:    make(map[*cohort]resourceNode),
		excluded: excluded,
	}
}

func (m activeSubtreeResourcesMemo) total(ch *cohort) resourceNode {
	if ch == m.excluded {
		return resourceNode{}
	}
	if cached, found := m.cache[ch]; found {
		return cached
	}

	total := resourceNode{
		Quotas:       ch.resourceNode.Quotas,
		SubtreeQuota: make(resources.FlavorResourceQuantities, len(ch.resourceNode.SubtreeQuota)),
		Usage:        make(resources.FlavorResourceQuantities),
	}
	for fr := range ch.resourceNode.SubtreeQuota {
		total.SubtreeQuota[fr] = resources.NewAmount(0)
	}
	for fr, quota := range ch.resourceNode.Quotas {
		total.SubtreeQuota[fr] = quota.Nominal
	}

	for _, cq := range ch.ChildCQs() {
		if cq.Active() {
			accumulateResourceNode(total, cq.resourceNode)
			continue
		}
		// An inactive CQ lends nothing, so only its usage above its own nominal quota borrows from active lenders.
		for fr, usage := range cq.resourceNode.Usage {
			total.Usage[fr] = total.Usage[fr].Add(usage.Sub(cq.resourceNode.SubtreeQuota[fr]).NonNegative())
		}
	}

	for _, child := range ch.ChildCohorts() {
		accumulateResourceNode(total, m.total(child))
	}

	m.cache[ch] = total
	return total
}

// lendable returns the cohort's unused quota that it can lend, excluding inactive
// ClusterQueues as lenders at every depth.
// When the cohort has a parent, the result is capped by its own lending limit.
func (m activeSubtreeResourcesMemo) lendable(ch *cohort) resources.FlavorResourceQuantities {
	subtree := m.total(ch)
	lendable := make(resources.FlavorResourceQuantities, len(subtree.SubtreeQuota))
	for fr, quota := range subtree.SubtreeQuota {
		avail := quota.Sub(subtree.Usage[fr]).NonNegative()
		if ch.HasParent() {
			if ll := subtree.Quotas[fr].LendingLimit; ll != nil {
				avail = resources.MinAmount(*ll, avail)
			}
		}
		lendable[fr] = avail
	}
	return lendable
}

func accumulateReservations(total, usage resources.FlavorResourceQuantities) {
	for fr, qty := range usage {
		total[fr] = total[fr].Add(qty)
	}
}

func (c *Cache) ReportCohortSubtreeAdmittedWorkload(log logr.Logger, wl *kueue.Workload) {
	c.RLock()
	defer c.RUnlock()

	ancestors, err := c.workloadAncestors(wl)
	if err != nil {
		log.Error(err, "Failed to get ancestors for workload", "workload", klog.KObj(wl))
		return
	}

	wlLabelVals := c.customLabels.MakeValsSet(configapi.SourceKindWorkload, wl.Labels, wl.Annotations)
	for _, ancestor := range ancestors {
		metrics.ReportCohortSubtreeAdmittedWorkload(
			ancestor,
			workloadpatching.PriorityClassName(wl),
			c.customLabels.CombineLabelValues(map[configapi.SourceKind][]string{
				configapi.SourceKindCohort:   c.customLabels.CohortGet(ancestor),
				configapi.SourceKindWorkload: wlLabelVals.OrderedList(),
			}),
			c.roleTracker,
		)
	}
}

// recordCohortInfo records cohort info metrics.
func (c *Cache) recordCohortInfo(cohort *cohort, rootCohort *cohort) {
	if !features.Enabled(features.MetricsForCohorts) {
		return
	}
	newParent := kueue.CohortReference("")
	if cohort.HasParent() {
		newParent = cohort.Parent().GetName()
	}
	newRoot := rootCohort.GetName()
	metrics.ClearCohortInfo(cohort.Name)
	metrics.ReportCohortInfo(cohort.Name, newParent, newRoot, cohort.DynamicQuotaOrchestrator, c.customLabels.CohortGet(cohort.Name), c.roleTracker)
}

// recordCQInfo records CQ info metrics.
func (c *Cache) recordCQInfo(cq *clusterQueue, parentCohort kueue.CohortReference, rootCohort kueue.CohortReference) {
	if !features.Enabled(features.MetricsForCohorts) {
		return
	}
	customLabels := c.customLabels.CQGet(cq.Name)
	metrics.ClearClusterQueueInfo(cq.Name)
	metrics.ReportClusterQueueInfo(cq.Name, parentCohort, rootCohort, cq.DynamicQuotaOrchestrator, customLabels, c.roleTracker)
}

// updateCohortResourceAndInfoMetrics updates subtree resources then records info metrics.
func (c *Cache) updateCohortResourceAndInfoMetrics(cohort *cohort, root *cohort) {
	updateCohortResourceNode(cohort)
	c.recordTreeInfoMetrics(cohort, root)
}

// recordTreeInfoMetrics records cohort and cluster queue info metrics for the subtree.
// It is a no-op when the MetricsForCohorts feature gate is disabled.
func (c *Cache) recordTreeInfoMetrics(cohort *cohort, root *cohort) {
	if !features.Enabled(features.MetricsForCohorts) {
		return
	}
	c.recordCohortInfo(cohort, root)
	for _, child := range cohort.ChildCohorts() {
		c.recordTreeInfoMetrics(child, root)
	}
	for _, child := range cohort.ChildCQs() {
		c.recordCQInfo(child, cohort.GetName(), root.GetName())
	}
}

// updateCohortTreeAndInfoMetricsIfNoCycle updates subtree resources and metrics
// only if there's no cycle.
func (c *Cache) updateCohortTreeAndInfoMetricsIfNoCycle(cohort *cohort) {
	if !hierarchy.HasCycle(cohort) {
		root := cohort.getRootUnsafe()
		c.updateCohortResourceAndInfoMetrics(root, root)
		c.reportTreeAdmittedActiveWorkloads(root)
	}
}

// Moving a node to another parent takes its admitted Workloads from the old
// tree to the new one without the workload event that normally reports the
// subtree gauge.
func (c *Cache) reportMovedAdmittedActiveWorkloads(oldParent, newParent *cohort) {
	if oldParent != nil {
		// An implicit old parent is deleted, or recreated, when its last child detaches.
		oldParent = c.hm.Cohort(oldParent.Name)
	}
	if oldParent == newParent {
		return
	}
	c.reportTreeAdmittedActiveWorkloadsIfNoCycle(oldParent)
	c.reportTreeAdmittedActiveWorkloadsIfNoCycle(newParent)
}

// reportClusterQueueAdmittedActiveWorkloads updates cohort gauges after a
// ClusterQueue parent or custom-label change. A same-parent relabel moves
// incremental per-label counts; a parent change or implicit-parent recreation
// rebuilds the affected trees from children. The current parent is taken from
// cq after the cache edge update; oldParent is the parent captured before it.
func (c *Cache) reportClusterQueueAdmittedActiveWorkloads(cq *clusterQueue, oldParent *cohort) {
	var liveOld *cohort
	if oldParent != nil {
		liveOld = c.hm.Cohort(oldParent.Name)
	}
	newParent := cq.Parent()
	newVals := slices.Clone(cq.GetCustomLabelValues())
	if liveOld == newParent {
		if oldParent == liveOld {
			c.reportRelabeledAdmittedActiveWorkloads(cq, newParent, cq.reportedLabelVals, newVals)
			return
		}
		cq.reportedLabelVals = newVals
		c.reportTreeAdmittedActiveWorkloadsIfNoCycle(newParent)
		return
	}
	cq.reportedLabelVals = newVals
	c.reportTreeAdmittedActiveWorkloadsIfNoCycle(liveOld)
	c.reportTreeAdmittedActiveWorkloadsIfNoCycle(newParent)
}

// reportRelabeledAdmittedActiveWorkloads moves incremental per-label counts
// when a ClusterQueue's custom labels change under the same parent. An old
// series is deleted only when no ClusterQueue in the subtree still uses those
// labels.
func (c *Cache) reportRelabeledAdmittedActiveWorkloads(cq *clusterQueue, parent *cohort, oldVals, newVals []string) {
	if parent == nil || hierarchy.HasCycle(parent) {
		cq.reportedLabelVals = slices.Clone(newVals)
		return
	}
	if !slices.Equal(oldVals, newVals) {
		parent.moveAdmittedLabelCounts(oldVals, newVals, cq.admittedWorkloadsCount)
		for ancestor := range parent.PathSelfToRoot() {
			oldCount := ancestor.admittedCountForLabels(oldVals)
			if oldCount == 0 && !ancestor.subtreeHasClusterQueueWithLabels(oldVals) {
				metrics.DeleteCohortSubtreeAdmittedActiveWorkloads(ancestor.Name, oldVals, c.roleTracker)
			} else {
				metrics.ReportCohortSubtreeAdmittedActiveWorkloads(ancestor.Name, oldCount, oldVals, c.roleTracker)
			}
			metrics.ReportCohortSubtreeAdmittedActiveWorkloads(ancestor.Name, ancestor.admittedCountForLabels(newVals), newVals, c.roleTracker)
		}
	}
	cq.reportedLabelVals = slices.Clone(newVals)
}

// reportTreeAdmittedActiveWorkloadsIfNoCycle rebuilds subtree admitted gauges
// from the root when the cohort is present and has no cycle.
func (c *Cache) reportTreeAdmittedActiveWorkloadsIfNoCycle(cohort *cohort) {
	if cohort != nil && !hierarchy.HasCycle(cohort) {
		c.reportTreeAdmittedActiveWorkloads(cohort.getRootUnsafe())
	}
}

// The gauge carries each ClusterQueue's custom labels, so a Cohort has a
// series per ClusterQueue below it. Clearing from the root down before
// reporting drops the series of ClusterQueues that have moved away.
//
// Per-label totals are accumulated in one bottom-up pass so a rebuild does
// not walk the subtree once per ClusterQueue. The rebuilt tracker replaces
// incremental counts so later Workload events and relabels stay consistent
// after an implicit Cohort is removed and recreated.
func (c *Cache) reportTreeAdmittedActiveWorkloads(cohort *cohort) *metrics.LabelValsTracker {
	metrics.ClearCohortSubtreeAdmittedActiveWorkloads(cohort.Name)
	totals := metrics.NewLabelValsTracker()
	for _, child := range cohort.ChildCohorts() {
		totals.Merge(c.reportTreeAdmittedActiveWorkloads(child))
	}
	for _, cq := range cohort.ChildCQs() {
		vals := cq.appliedCustomLabelValues()
		totals.Add(metrics.ValsSetFrom(vals), cq.admittedWorkloadsCount)
	}
	// updateCohortResourceNode rebuilds admittedWorkloadsCount on its own.
	// Every caller must also run this rebuild, or the per-label counts drift from the total.
	cohort.admittedLabelCounts = metrics.Copy(totals)
	for ls, count := range totals.Iter() {
		metrics.ReportCohortSubtreeAdmittedActiveWorkloads(cohort.Name, count, ls.OrderedList(), c.roleTracker)
	}
	return totals
}
