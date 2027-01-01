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
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	schddra "sigs.k8s.io/kueue/pkg/cache/scheduler/dra"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	utilindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/dra"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	"sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

var (
	ErrCohortNotFound = errors.New("cohort not found")
	ErrCohortHasCycle = errors.New("cohort has a cycle")
	ErrCqNotFound     = errors.New("cluster queue not found")
	errQNotFound      = errors.New("queue not found")
)

const (
	pending     = metrics.CQStatusPending
	active      = metrics.CQStatusActive
	terminating = metrics.CQStatusTerminating
)

// Option configures the reconciler.
type Option func(*Cache)

// WithPodsReadyTracking indicates the cache controller tracks the PodsReady
// condition for admitted workloads, and allows to block admission of new
// workloads until all admitted workloads are in the PodsReady condition.
func WithPodsReadyTracking(f bool) Option {
	return func(c *Cache) {
		c.podsReadyTracking = f
	}
}

// WithDRABackedResources supplies the extended resources a DeviceClass declares, which
// placement needs to tell them from ones a device plugin advertises.
func WithDRABackedResources(cache *dra.ExtendedResourceCache) Option {
	return func(c *Cache) {
		c.draBackedResources = cache
	}
}

func WithSimulatorFactory(s simulator.Factory) Option {
	return func(c *Cache) {
		c.simulatorFactory = s
	}
}

func WithExcludedResourcePrefixes(excludedPrefixes []string) Option {
	return func(c *Cache) {
		c.workloadInfoOptions = append(c.workloadInfoOptions, workload.WithExcludedResourcePrefixes(excludedPrefixes))
	}
}

// WithResourceTransformations sets the resource transformations.
func WithResourceTransformations(transforms []config.ResourceTransformation) Option {
	return func(c *Cache) {
		c.workloadInfoOptions = append(c.workloadInfoOptions, workload.WithResourceTransformations(transforms))
	}
}

func WithFairSharing(enabled bool) Option {
	return func(c *Cache) {
		c.fairSharingEnabled = enabled
	}
}

func WithDeviceTaintRules(served bool) Option {
	return func(c *Cache) {
		c.deviceTaintRulesServed = served
	}
}

func WithAdmissionFairSharing(afs *config.AdmissionFairSharing) Option {
	return func(c *Cache) {
		c.admissionFairSharing = afs
	}
}

func WithResourceMetrics(enabled bool) Option {
	return func(c *Cache) {
		c.resourceMetricsEnabled = enabled
	}
}

// WithResourceFormatter sets the formatter used for resource quantities exposed by the cache.
func WithResourceFormatter(formatter *resources.ResourceFormatter) Option {
	return func(c *Cache) {
		c.resourceFormatter = formatter
		c.tasCache.resourceFormatter = formatter
	}
}

// WithRoleTracker sets the roleTracker for HA metrics.
func WithRoleTracker(tracker *roletracker.RoleTracker) Option {
	return func(c *Cache) {
		c.roleTracker = tracker
	}
}

// WithCustomLabels sets the custom metric labels configuration.
func WithCustomLabels(cl *metrics.CustomLabels) Option {
	return func(c *Cache) {
		c.customLabels = cl
	}
}

// WithLocalQueueMetrics sets the configuration for local queue metrics.
func WithLocalQueueMetrics(value *metrics.LocalQueueMetricsConfig) Option {
	return func(c *Cache) {
		c.lqMetrics = value
	}
}

// Cache keeps track of the Workloads that got admitted through ClusterQueues.
type Cache struct {
	sync.RWMutex
	podsReadyCond sync.Cond

	client                 client.Client
	resourceFlavors        map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor
	podsReadyTracking      bool
	admissionChecks        map[kueue.AdmissionCheckReference]AdmissionCheck
	workloadInfoOptions    []workload.InfoOption
	draDeviceRequestLoader func(context.Context, *kueue.Workload) ([]workload.DRADeviceRequest, error)
	fairSharingEnabled     bool
	admissionFairSharing   *config.AdmissionFairSharing
	resourceMetricsEnabled bool
	resourceFormatter      *resources.ResourceFormatter
	// Tracks Workload's ClusterQueue assignment throughout its presence in the cache, which is when they reserve quota (`QuotaReserved=True`).
	workloadAssignedQueues map[workload.Reference]kueue.ClusterQueueReference

	preemptionConfigs map[string]*kueuealpha.PreemptionConfig

	// draBackedResources is the caller's, shared with the queue manager and written
	// by the DeviceClass handler, which is why it arrives as an option.
	draBackedResources *dra.ExtendedResourceCache
	// draSelectorsCache is the Cache's own, built lazily on first use.
	draSelectorsCache schddra.CELCache
	// draCountCache is the Cache's own, so that the Pod counts of a snapshot serve the next.
	draCountCache schddra.CountCache
	// deviceTaintRulesServed is whether the cluster serves DeviceTaintRules, decided at startup.
	deviceTaintRulesServed bool

	hm hierarchy.Manager[*clusterQueue, *cohort]

	tasCache tasCache

	roleTracker  *roletracker.RoleTracker
	customLabels *metrics.CustomLabels
	lqMetrics    *metrics.LocalQueueMetricsConfig

	podTracker       *podtracker.Tracker
	simulatorFactory simulator.Factory

	// initialSync tracks the event sources that fill this cache, so the
	// scheduler can wait until they have processed their initial lists.
	initialSync []<-chan struct{}
}

func New(client client.Client, options ...Option) *Cache {
	resourceFormatter := resources.NewResourceFormatter()
	cache := &Cache{
		client:                 client,
		resourceFlavors:        make(map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor),
		admissionChecks:        make(map[kueue.AdmissionCheckReference]AdmissionCheck),
		preemptionConfigs:      make(map[string]*kueuealpha.PreemptionConfig),
		workloadAssignedQueues: make(map[workload.Reference]kueue.ClusterQueueReference),
		hm:                     hierarchy.NewManager(newCohort),
		resourceFormatter:      resourceFormatter,
		podTracker:             &podtracker.Tracker{},
	}
	for _, option := range options {
		option(cache)
	}
	cache.tasCache = NewTASCache(client, resourceFormatter)
	cache.podsReadyCond.L = &cache.RWMutex
	return cache
}

func (c *Cache) newClusterQueue(log logr.Logger, cq *kueue.ClusterQueue) (*clusterQueue, error) {
	cqImpl := &clusterQueue{
		Name:                kueue.ClusterQueueReference(cq.Name),
		Workloads:           make(map[workload.Reference]*workload.Info),
		sliceTracker:        newWorkloadSliceTracker(),
		WorkloadsNotReady:   sets.New[workload.Reference](),
		NamespaceSelector:   labels.Nothing(),
		localQueues:         make(map[queue.LocalQueueReference]*LocalQueue),
		podsReadyTracking:   c.podsReadyTracking,
		workloadInfoOptions: c.workloadInfoOptions,
		AdmittedUsage:       make(resources.FlavorResourceQuantities),
		resourceNode:        NewResourceNode(),
		tasCache:            &c.tasCache,
		AdmissionScope:      cq.Spec.AdmissionScope,
		roleTracker:         c.roleTracker,
		lqMetrics:           c.lqMetrics,
		customLabels:        c.customLabels,
		draUsage:            make(map[workload.DRADeviceFlavorKey]resources.Amount),
	}
	c.hm.AddClusterQueue(cqImpl)
	c.hm.UpdateClusterQueueEdge(kueue.ClusterQueueReference(cq.Name), cq.Spec.CohortName)
	if err := cqImpl.updateClusterQueue(log, cq, c.resourceFlavors, c.admissionChecks, nil); err != nil {
		return nil, err
	}
	cqImpl.reportedLabelVals = slices.Clone(cqImpl.GetCustomLabelValues())

	return cqImpl, nil
}

// WaitForPodsReady waits for all admitted workloads to be in the PodsReady condition
// if podsReadyTracking is enabled, otherwise returns immediately.
func (c *Cache) WaitForPodsReady(ctx context.Context) {
	if !c.podsReadyTracking {
		return
	}

	c.Lock()
	defer c.Unlock()

	log := ctrl.LoggerFrom(ctx)
	for {
		if c.podsReadyForAllAdmittedWorkloads(log) {
			return
		}
		log.V(3).Info("Blocking admission as not all workloads are in the PodsReady condition")
		select {
		case <-ctx.Done():
			log.V(5).Info("Context cancelled when waiting for pods to be ready; returning")
			return
		default:
			// wait releases the lock and acquires again when awaken
			c.podsReadyCond.Wait()
		}
	}
}

func (c *Cache) TrackPod(ctx context.Context, pod *corev1.Pod) {
	if _, ok := pod.Annotations[kueue.WorkloadAnnotation]; !ok {
		ctrl.LoggerFrom(ctx).V(3).Info(
			"Missing annotation on Pod object; quality of WAS simulation may be degraded",
			"pod", klog.KObj(pod),
			"annotation", kueue.WorkloadAnnotation,
		)
	}
	c.podTracker.Track(pod)
}

func (c *Cache) UntrackPod(ctx context.Context, key client.ObjectKey) string {
	return c.podTracker.Untrack(key)
}

// DeviceTaintRulesServed reports whether the cluster serves DeviceTaintRules, as decided
// once at startup.
func (c *Cache) DeviceTaintRulesServed() bool {
	return c.deviceTaintRulesServed
}

// PodsReadyTracking reports whether the cache maintains each ClusterQueue's
// admitted-but-not-ready set.
func (c *Cache) PodsReadyTracking() bool {
	return c.podsReadyTracking
}

func (c *Cache) PodsReadyForAllAdmittedWorkloads(log logr.Logger) bool {
	if !c.podsReadyTracking {
		return true
	}
	c.Lock()
	defer c.Unlock()
	return c.podsReadyForAllAdmittedWorkloads(log)
}

func (c *Cache) podsReadyForAllAdmittedWorkloads(log logr.Logger) bool {
	for _, cq := range c.hm.ClusterQueues() {
		if len(cq.WorkloadsNotReady) > 0 {
			log.V(3).Info("There is a ClusterQueue with not ready workloads", "clusterQueue", klog.KRef("", string(cq.Name)))
			return false
		}
	}
	log.V(5).Info("All workloads are in the PodsReady condition")
	return true
}

// CleanUpOnContext tracks the context. When closed, it wakes routines waiting
// on the podsReady condition. It should be called before doing any calls to
// cache.WaitForPodsReady.
func (c *Cache) CleanUpOnContext(ctx context.Context) {
	<-ctx.Done()
	c.Lock()
	defer c.Unlock()
	c.podsReadyCond.Broadcast()
}

func (c *Cache) updateClusterQueues(log logr.Logger) sets.Set[kueue.ClusterQueueReference] {
	cqs := sets.New[kueue.ClusterQueueReference]()

	for _, cq := range c.hm.ClusterQueues() {
		prevStatus := cq.Status
		// We call update on all ClusterQueues irrespective of which CQ actually use this flavor
		// because it is not expensive to do so, and is not worth tracking which ClusterQueues use
		// which flavors.
		cq.UpdateWithFlavors(log, c.resourceFlavors)
		cq.updateWithAdmissionChecks(log, c.admissionChecks)
		curStatus := cq.Status
		if prevStatus == pending && curStatus == active {
			cqs.Insert(cq.Name)
		}
	}
	return cqs
}

// ClusterQueuesForResources returns the names of ClusterQueues whose
// ResourceGroups cover any of the given resource names.
func (c *Cache) ClusterQueuesForResources(resourceNames sets.Set[corev1.ResourceName]) sets.Set[kueue.ClusterQueueReference] {
	if resourceNames.Len() == 0 {
		return nil
	}
	c.RLock()
	defer c.RUnlock()
	result := sets.New[kueue.ClusterQueueReference]()
	for _, cq := range c.hm.ClusterQueues() {
		if resourcegroups.CoversAnyResource(cq.ResourceGroups, resourceNames) {
			result.Insert(cq.Name)
		}
	}
	return result
}

func (c *Cache) TASCache() *tasCache {
	return &c.tasCache
}

func (c *Cache) AddOrUpdateResourceFlavor(log logr.Logger, rf *kueue.ResourceFlavor) sets.Set[kueue.ClusterQueueReference] {
	c.Lock()
	defer c.Unlock()
	c.resourceFlavors[kueue.ResourceFlavorReference(rf.Name)] = rf
	if handleTASFlavor(rf) {
		c.tasCache.AddOrUpdateFlavor(rf)
	}
	return c.updateClusterQueues(log)
}

func (c *Cache) DeleteResourceFlavor(log logr.Logger, rf *kueue.ResourceFlavor) sets.Set[kueue.ClusterQueueReference] {
	c.Lock()
	defer c.Unlock()
	delete(c.resourceFlavors, kueue.ResourceFlavorReference(rf.Name))
	if handleTASFlavor(rf) {
		c.tasCache.DeleteFlavor(kueue.ResourceFlavorReference(rf.Name))
	}
	return c.updateClusterQueues(log)
}

func (c *Cache) AddOrUpdateTopology(log logr.Logger, topology *kueue.Topology) sets.Set[kueue.ClusterQueueReference] {
	c.Lock()
	defer c.Unlock()
	c.tasCache.AddTopology(topology)
	return c.updateClusterQueues(log)
}

func (c *Cache) DeleteTopology(log logr.Logger, name kueue.TopologyReference) sets.Set[kueue.ClusterQueueReference] {
	c.Lock()
	defer c.Unlock()
	c.tasCache.DeleteTopology(name)
	return c.updateClusterQueues(log)
}

func (c *Cache) CloneTASCache() map[kueue.ResourceFlavorReference]*TASFlavorCache {
	c.RLock()
	defer c.RUnlock()
	return c.tasCache.Clone()
}

func (c *Cache) AddOrUpdateAdmissionCheck(log logr.Logger, ac *kueue.AdmissionCheck) sets.Set[kueue.ClusterQueueReference] {
	c.Lock()
	defer c.Unlock()

	newAC := AdmissionCheck{
		Active:     apimeta.IsStatusConditionTrue(ac.Status.Conditions, kueue.AdmissionCheckActive),
		Controller: ac.Spec.ControllerName,
	}
	c.admissionChecks[kueue.AdmissionCheckReference(ac.Name)] = newAC

	return c.updateClusterQueues(log)
}

func (c *Cache) DeleteAdmissionCheck(log logr.Logger, ac *kueue.AdmissionCheck) sets.Set[kueue.ClusterQueueReference] {
	c.Lock()
	defer c.Unlock()
	delete(c.admissionChecks, kueue.AdmissionCheckReference(ac.Name))
	return c.updateClusterQueues(log)
}

func (c *Cache) AdmissionChecksForClusterQueue(cqName kueue.ClusterQueueReference) []AdmissionCheck {
	c.RLock()
	defer c.RUnlock()
	cq := c.hm.ClusterQueue(cqName)
	if cq == nil || len(cq.AdmissionChecks) == 0 {
		return nil
	}
	acs := make([]AdmissionCheck, 0, len(cq.AdmissionChecks))
	for acName := range cq.AdmissionChecks {
		if ac, ok := c.admissionChecks[acName]; ok {
			acs = append(acs, ac)
		}
	}
	return acs
}

func (c *Cache) ClusterQueueActive(name kueue.ClusterQueueReference) bool {
	return c.clusterQueueInStatus(name, active)
}

func (c *Cache) ClusterQueueTerminating(name kueue.ClusterQueueReference) bool {
	return c.clusterQueueInStatus(name, terminating)
}

func (c *Cache) ClusterQueueReadiness(name kueue.ClusterQueueReference) (metav1.ConditionStatus, string, string) {
	c.RLock()
	defer c.RUnlock()
	cq := c.hm.ClusterQueue(name)
	if cq == nil {
		return metav1.ConditionFalse, "NotFound", "ClusterQueue not found"
	}
	if cq.Status == active {
		return metav1.ConditionTrue, "Ready", "Can admit new workloads"
	}
	reason, msg := cq.inactiveReason()
	return metav1.ConditionFalse, reason, msg
}

func (c *Cache) clusterQueueInStatus(name kueue.ClusterQueueReference, status metrics.ClusterQueueStatus) bool {
	c.RLock()
	defer c.RUnlock()

	cq := c.hm.ClusterQueue(name)
	if cq == nil {
		return false
	}
	return cq.Status == status
}

func (c *Cache) TerminateClusterQueue(name kueue.ClusterQueueReference) {
	c.Lock()
	defer c.Unlock()
	if cq := c.hm.ClusterQueue(name); cq != nil {
		cq.Status = terminating
		metrics.ReportClusterQueueStatus(cq.Name, cq.Status, cq.GetCustomLabelValues(), c.roleTracker)
	}
}

// ClusterQueueEmpty indicates whether there's any active workload admitted by
// the provided clusterQueue.
// Return true if the clusterQueue doesn't exist.
func (c *Cache) ClusterQueueEmpty(name kueue.ClusterQueueReference) bool {
	c.RLock()
	defer c.RUnlock()
	cq := c.hm.ClusterQueue(name)
	if cq == nil {
		return true
	}
	return len(cq.Workloads) == 0
}

// SetDRADeviceRequestLoader registers the metrics-only loader used when adding a ClusterQueue.
func (c *Cache) SetDRADeviceRequestLoader(load func(context.Context, *kueue.Workload) ([]workload.DRADeviceRequest, error)) {
	c.Lock()
	defer c.Unlock()
	c.draDeviceRequestLoader = load
}

func (c *Cache) AddClusterQueue(ctx context.Context, cq *kueue.ClusterQueue) error {
	c.Lock()
	load := c.draDeviceRequestLoader
	var restore []*kueue.Workload
	defer func() {
		c.Unlock()
		for _, w := range restore {
			log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(w))
			if !c.DRADeviceRequestsMissing(log, w) {
				continue
			}
			reqs, err := load(ctx, w)
			if err != nil {
				log.V(3).Info("Could not restore DRA reservation metrics for workload", "error", err)
			} else if len(reqs) > 0 {
				c.RestoreDRADeviceRequests(log, w, reqs)
			}
		}
	}()

	if oldCq := c.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)); oldCq != nil {
		return errors.New("ClusterQueue already exists")
	}
	log := ctrl.LoggerFrom(ctx)
	cqImpl, err := c.newClusterQueue(log, cq)
	if err != nil {
		return err
	}

	// On controller restart, an add ClusterQueue event may come after
	// add queue and workload, so here we explicitly list and add existing queues
	// and workloads.
	var queues kueue.LocalQueueList
	if err := c.client.List(ctx, &queues, client.MatchingFields{utilindexer.QueueClusterQueueKey: cq.Name}); err != nil {
		return fmt.Errorf("listing queues that match the clusterQueue: %w", err)
	}
	for _, q := range queues.Items {
		qKey := queueKey(&q)
		qImpl := &LocalQueue{
			key:                qKey,
			reservingWorkloads: 0,
			admittedWorkloads:  0,
			reservedUsage:      make(resources.FlavorResourceQuantities),
			admittedUsage:      make(resources.FlavorResourceQuantities),
			labels:             q.GetLabels(),
			customLabels:       c.customLabels,
		}
		qImpl.customLabels.LQStore(qKey, q.GetLabels(), q.Annotations)
		qImpl.resetFlavorsAndResources(cqImpl.resourceNode.Usage, cqImpl.AdmittedUsage)
		cqImpl.localQueues[qKey] = qImpl
	}
	var workloads kueue.WorkloadList
	if err := c.client.List(ctx, &workloads, client.MatchingFields{utilindexer.WorkloadClusterQueueKey: cq.Name}); err != nil {
		return fmt.Errorf("listing workloads that match the queue: %w", err)
	}
	for i, w := range workloads.Items {
		log := log.WithValues("workload", klog.KObj(&w))
		if !workload.HasActiveQuotaReservation(&w) {
			continue
		}
		updated, err := c.addOrUpdateWorkloadWithoutLock(ctx, log, &workloads.Items[i])
		if err != nil {
			err = fmt.Errorf("adding matching workload %s to ClusterQueue: %w", klog.KObj(&w), err)
			return utillogging.ErrorWithValues(err, "workload", klog.KObj(&w))
		}
		if updated && c.resourceMetricsEnabled && load != nil && workload.HasResourceClaimTemplates(&w) {
			restore = append(restore, &workloads.Items[i])
		}
	}

	parentCohort, rootCohort := cqImpl.parentAndRootCohort()
	c.recordCQInfo(cqImpl, parentCohort, rootCohort)

	return nil
}

func (c *Cache) UpdateClusterQueue(log logr.Logger, cq *kueue.ClusterQueue) error {
	c.Lock()
	defer c.Unlock()
	cqImpl := c.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name))
	if cqImpl == nil {
		return ErrCqNotFound
	}
	oldParent := cqImpl.Parent()
	c.hm.UpdateClusterQueueEdge(kueue.ClusterQueueReference(cq.Name), cq.Spec.CohortName)
	if err := cqImpl.updateClusterQueue(log, cq, c.resourceFlavors, c.admissionChecks, oldParent); err != nil {
		return err
	}
	c.handleParentUpdate(oldParent)
	c.reportClusterQueueAdmittedActiveWorkloads(cqImpl, oldParent)
	for _, qImpl := range cqImpl.localQueues {
		if qImpl == nil {
			return errQNotFound
		}
		qImpl.resetFlavorsAndResources(cqImpl.resourceNode.Usage, cqImpl.AdmittedUsage)
	}

	parentCohort, rootCohort := cqImpl.parentAndRootCohort()
	c.recordCQInfo(cqImpl, parentCohort, rootCohort)

	return nil
}

func (c *Cache) resyncClusterQueueGaugeMetricsLocked(cq *clusterQueue) {
	if cq == nil {
		return
	}
	metrics.ReportClusterQueueStatus(cq.Name, cq.Status, cq.GetCustomLabelValues(), c.roleTracker)
	parentCohort, rootCohort := cq.parentAndRootCohort()
	c.recordCQInfo(cq, parentCohort, rootCohort)
	cq.reportActiveWorkloads()
	cq.resyncAdmittedActiveWorkloads()
	// All LocalQueues in one pass, instead of scanning the workloads once per
	// LocalQueue in resyncLocalQueueGaugeMetricsLocked.
	cq.resyncLocalQueueAdmittedActiveWorkloads(sets.KeySet(cq.localQueues))
	if c.resourceMetricsEnabled {
		cq.reportResourceMetrics(c.fairSharingEnabled)
		cq.reportDRAResourceMetrics()
	}
	for _, lq := range cq.localQueues {
		c.resyncLocalQueueGaugeMetricsLocked(cq, lq)
	}
}

func (c *Cache) ResyncClusterQueueGaugeMetrics(cqName kueue.ClusterQueueReference) {
	c.RLock()
	defer c.RUnlock()
	c.resyncClusterQueueGaugeMetricsLocked(c.hm.ClusterQueue(cqName))
}

func (c *Cache) resyncLocalQueueGaugeMetricsLocked(cq *clusterQueue, lq *LocalQueue) {
	if cq == nil || lq == nil || !lq.shouldExposeMetrics(c.lqMetrics) {
		return
	}
	lq.reportActiveWorkloads(c.roleTracker)
	lq.reportResourceMetrics(cq.resourceNode.Quotas, c.roleTracker)
}

func (c *Cache) ResyncLocalQueueGaugeMetrics(cqName kueue.ClusterQueueReference, lqRef queue.LocalQueueReference) {
	c.RLock()
	defer c.RUnlock()
	cq := c.hm.ClusterQueue(cqName)
	if cq == nil {
		return
	}
	lq, ok := cq.localQueues[lqRef]
	if !ok {
		return
	}
	c.resyncLocalQueueGaugeMetricsLocked(cq, lq)
	cq.resyncLocalQueueAdmittedActiveWorkloads(sets.New(lqRef))
}

func (c *Cache) ResyncCohortGaugeMetrics(log logr.Logger, cohortName kueue.CohortReference) {
	c.RecordCohortMetrics(log, cohortName)
	c.RLock()
	defer c.RUnlock()
	cohort := c.hm.Cohort(cohortName)
	if cohort == nil || hierarchy.HasCycle(cohort) {
		return
	}
	c.recordCohortInfo(cohort, cohort.getRootUnsafe())
	if c.fairSharingEnabled {
		drs := dominantResourceShare(cohort)
		var customLabelValues []string
		if features.Enabled(features.CustomMetricLabels) {
			customLabelValues = c.customLabels.CohortGet(cohort.Name)
		}
		weightedShare := drs.PreciseWeightedShare()
		if drs.ZeroWeightBorrows() {
			weightedShare = math.NaN()
		}
		metrics.ReportCohortWeightedShare(cohort.Name, weightedShare, customLabelValues, c.roleTracker)
	}
}

func (c *Cache) DeleteClusterQueue(cq *kueue.ClusterQueue) {
	c.Lock()
	defer c.Unlock()
	cqName := kueue.ClusterQueueReference(cq.Name)
	curCq := c.hm.ClusterQueue(cqName)
	if curCq == nil {
		return
	}
	// Remove Workload reservations before removing their ClusterQueue. Otherwise
	// TAS usage can outlive the queue and double-count still-bound Pods when
	// their physical usage is added to the next snapshot.
	log := ctrl.Log.WithName("cache")
	for wlKey := range curCq.Workloads {
		if features.Enabled(features.TASResidualPodAccounting) {
			curCq.forgetWorkload(log, wlKey)
			delete(c.workloadAssignedQueues, wlKey)
		}
		// Keep the cleanup unconditional: forgetWorkload only clears this
		// shared label cache when its feature gate is enabled.
		c.customLabels.Delete(config.SourceKindWorkload, string(wlKey))
	}
	if c.lqMetrics.IsEnabled() {
		for _, q := range curCq.localQueues {
			namespace, lqName := queue.MustParseLocalQueueReference(q.key)
			metrics.ClearLocalQueueCacheMetrics(metrics.LocalQueueReference{
				Name:      lqName,
				Namespace: namespace,
			})
		}
	}

	parent := curCq.Parent()

	c.hm.DeleteClusterQueue(cqName)
	metrics.ClearCacheMetrics(cq.Name)
	if features.Enabled(features.MetricsForCohorts) {
		metrics.ClearClusterQueueInfo(cqName)
	}

	if parent != nil {
		if updatedParent := c.hm.Cohort(parent.Name); updatedParent != nil {
			c.updateCohortTreeAndInfoMetricsIfNoCycle(updatedParent)
			parent = updatedParent
		}
		c.handleParentUpdate(parent)
	}
}

func (c *Cache) AddOrUpdateCohort(apiCohort *kueue.Cohort) error {
	c.Lock()
	defer c.Unlock()
	cohortName := kueue.CohortReference(apiCohort.Name)
	c.hm.AddCohort(cohortName)
	cohort := c.hm.Cohort(cohortName)
	wasCyclic := hierarchy.HasCycle(cohort)
	oldParent := cohort.Parent()
	c.hm.UpdateCohortEdge(cohortName, apiCohort.Spec.ParentName)
	err := cohort.updateCohort(apiCohort, oldParent)
	// The old tree loses this subtree even when the new parent closes a cycle.
	c.reportMovedAdmittedActiveWorkloads(oldParent, cohort.Parent())
	if err != nil {
		if errors.Is(err, ErrCohortHasCycle) {
			c.updateClusterQueues(ctrl.Log.WithName("cache"))
		}
		return err
	}
	c.handleParentUpdate(oldParent)
	c.updateCohortTreeAndInfoMetricsIfNoCycle(cohort)
	if wasCyclic {
		c.updateClusterQueues(ctrl.Log.WithName("cache"))
	}

	return nil
}

// DeleteCohort removes the cohort from the cache and updates the SubtreeQuota
// of ancestor cohorts to reflect the removal.
func (c *Cache) DeleteCohort(cohortName kueue.CohortReference) {
	c.Lock()
	defer c.Unlock()

	var parent *cohort
	wasCyclic := false
	if cohort := c.hm.Cohort(cohortName); cohort != nil {
		wasCyclic = hierarchy.HasCycle(cohort)
		metrics.ClearCohortAdmittedWorkloadsMetrics(cohort.Name)
		if features.Enabled(features.MetricsForCohorts) {
			metrics.ClearCohortInfo(cohort.Name)
		}
		parent = cohort.Parent()
	}

	c.hm.DeleteCohort(cohortName)

	// If the cohort still exists after deletion, it means
	// that it has one or more children referencing it.
	// We need to run update algorithm.
	if cohort := c.hm.Cohort(cohortName); cohort != nil {
		updateCohortResourceNode(cohort)
		c.reportTreeAdmittedActiveWorkloads(cohort)
	}

	if parent != nil {
		c.updateCohortTreeAndInfoMetricsIfNoCycle(parent)
	}

	c.handleParentUpdate(parent)
	if wasCyclic {
		c.updateClusterQueues(ctrl.Log.WithName("cache"))
	}
}

func (c *Cache) handleParentUpdate(cachedParent *cohort) {
	if cachedParent == nil {
		return
	}
	if updatedParent := c.hm.Cohort(cachedParent.Name); updatedParent != nil {
		if updatedParent.IsExplicit() {
			return
		}
		if len(updatedParent.ChildCohorts()) > 0 || len(updatedParent.ChildCQs()) > 0 {
			return
		}
	}
	metrics.ClearCohortAdmittedWorkloadsMetrics(cachedParent.Name)
	if features.Enabled(features.MetricsForCohorts) {
		metrics.ClearCohortInfo(cachedParent.Name)
	}
}

func (c *Cache) AddLocalQueue(q *kueue.LocalQueue) error {
	c.Lock()
	defer c.Unlock()
	cq := c.hm.ClusterQueue(q.Spec.ClusterQueue)
	if cq == nil {
		return nil
	}
	return cq.addLocalQueue(q)
}

func (c *Cache) DeleteLocalQueue(q *kueue.LocalQueue) {
	c.Lock()
	defer c.Unlock()
	if cq := c.hm.ClusterQueue(q.Spec.ClusterQueue); cq != nil {
		cq.deleteLocalQueue(q)
	}
	// Clear under the write lock: records that found the LocalQueue have returned, and
	// a re-created one records only after the clear.
	if c.lqMetrics.IsEnabled() {
		metrics.ClearLocalQueueMetrics(metrics.LocalQueueReference{Name: kueue.LocalQueueName(q.Name), Namespace: q.Namespace})
	}
}

// ClusterQueueForLocalQueue returns the name of the ClusterQueue that holds the
// LocalQueue, and whether it was found. Unlike the queue manager, the cache keeps
// LocalQueues whose stopPolicy is Hold or HoldAndDrain.
func (c *Cache) ClusterQueueForLocalQueue(lqKey queue.LocalQueueReference) (kueue.ClusterQueueReference, bool) {
	c.RLock()
	defer c.RUnlock()
	return c.clusterQueueForLocalQueueWithoutLock(lqKey)
}

// RecordClusterQueueMetricsForLocalQueue calls record with the name of the
// ClusterQueue that holds the LocalQueue, or "" when none does. It holds the
// read lock during record, so a ClusterQueue that is removed from the cache
// before its metrics are cleared cannot be recorded again after the clear.
// record must not call the Cache.
func (c *Cache) RecordClusterQueueMetricsForLocalQueue(lqKey queue.LocalQueueReference, record func(kueue.ClusterQueueReference)) {
	c.RLock()
	defer c.RUnlock()
	cqName, _ := c.clusterQueueForLocalQueueWithoutLock(lqKey)
	record(cqName)
}

func (c *Cache) clusterQueueForLocalQueueWithoutLock(lqKey queue.LocalQueueReference) (kueue.ClusterQueueReference, bool) {
	for name, cq := range c.hm.ClusterQueues() {
		if _, ok := cq.localQueues[lqKey]; ok {
			return name, true
		}
	}
	return "", false
}

func (c *Cache) GetCacheLocalQueue(cqName kueue.ClusterQueueReference, lqKey queue.LocalQueueReference) (*LocalQueue, error) {
	c.RLock()
	defer c.RUnlock()
	return c.getCacheLocalQueueWithoutLock(cqName, lqKey)
}

func (c *Cache) getCacheLocalQueueWithoutLock(cqName kueue.ClusterQueueReference, lqKey queue.LocalQueueReference) (*LocalQueue, error) {
	cq := c.hm.ClusterQueue(cqName)
	if cq == nil {
		return nil, ErrCqNotFound
	}
	if cacheLq, ok := cq.localQueues[lqKey]; ok {
		return cacheLq, nil
	}
	return nil, errQNotFound
}

func (c *Cache) ClusterQueueUsesAdmissionFairSharing(cqName kueue.ClusterQueueReference) bool {
	c.RLock()
	defer c.RUnlock()
	cq := c.hm.ClusterQueue(cqName)
	if cq == nil || cq.AdmissionScope == nil {
		return false
	}
	return cq.AdmissionScope.AdmissionMode == kueue.UsageBasedAdmissionFairSharing
}

func (c *Cache) UpdateLocalQueue(oldQ, newQ *kueue.LocalQueue) error {
	if oldQ.Spec.ClusterQueue == newQ.Spec.ClusterQueue {
		c.updateLqMetricLabels(newQ)
		return nil
	}
	c.Lock()
	defer c.Unlock()
	cq := c.hm.ClusterQueue(oldQ.Spec.ClusterQueue)
	if cq != nil {
		cq.deleteLocalQueue(oldQ)
	}
	cq = c.hm.ClusterQueue(newQ.Spec.ClusterQueue)
	if cq != nil {
		return cq.addLocalQueue(newQ)
	}
	return nil
}

func (c *Cache) updateLqMetricLabels(newLq *kueue.LocalQueue) {
	cachedLq, err := c.GetCacheLocalQueue(newLq.Spec.ClusterQueue, queue.Key(newLq))
	if err != nil {
		return
	}
	cachedLq.Lock()
	defer cachedLq.Unlock()
	cachedLq.labels = newLq.GetLabels()
	if features.Enabled(features.CustomMetricLabels) {
		cachedLq.customLabels.LQStore(cachedLq.key, newLq.Labels, newLq.Annotations)
	}
}

func (c *Cache) concurrentAdmissionEnabledForWithoutLock(wl *kueue.Workload) bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false
	}
	if wl.Status.Admission == nil {
		return false
	}
	cq := c.hm.ClusterQueue(wl.Status.Admission.ClusterQueue)
	if cq == nil {
		return false
	}
	return cq.ConcurrentAdmissionEnabled()
}

// ObserveTASWorkloadIntent refreshes residual-Pod eviction intent without changing
// reservations. A pending informer event may lag behind a scheduler assumption.
func (c *Cache) ObserveTASWorkloadIntent(wl *kueue.Workload) {
	if !features.Enabled(features.TopologyAwareScheduling) {
		return
	}
	c.Lock()
	defer c.Unlock()
	c.observeTASWorkloadIntentWithoutLock(wl)
}

func (c *Cache) observeTASWorkloadIntentWithoutLock(wl *kueue.Workload) {
	if !features.Enabled(features.TopologyAwareScheduling) {
		return
	}
	// Concurrent-admission parents aggregate variant status; they don't own a
	// reservation, including while pending with no Admission to identify a CQ.
	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsParent(wl) ||
		c.concurrentAdmissionEnabledForWithoutLock(wl) && !concurrentadmission.IsVariant(wl) {
		return
	}
	c.tasCache.nonTasUsageCache.observeWorkload(wl)
}

func (c *Cache) AddOrUpdateWorkload(ctx context.Context, log logr.Logger, w *kueue.Workload, opts ...workload.InfoOption) bool {
	c.Lock()
	defer c.Unlock()
	if c.concurrentAdmissionEnabledForWithoutLock(w) && !concurrentadmission.IsVariant(w) {
		return false
	}
	updated, err := c.addOrUpdateWorkloadWithoutLock(ctx, log, w, opts...)
	if err != nil {
		log.Error(err, "Failed to update workload in cache")
	}
	return updated
}

// UpdateWorkloadIfUnchanged applies w like AddOrUpdateWorkload, but only if the cache holds it with the same resourceVersion.
// It returns true if it stored w; otherwise false, after removing the workload if w holds no active quota reservation.
func (c *Cache) UpdateWorkloadIfUnchanged(ctx context.Context, log logr.Logger, w *kueue.Workload, opts ...workload.InfoOption) bool {
	c.Lock()
	defer c.Unlock()
	if c.clusterQueueForUnchangedWorkloadWithoutLock(log, w) == nil {
		return false
	}
	updated, err := c.addOrUpdateWorkloadWithoutLock(ctx, log, w, opts...)
	if err != nil {
		log.Error(err, "Failed to update workload in cache")
	}
	return updated
}

// clusterQueueForUnchangedWorkloadWithoutLock returns the ClusterQueue that holds w with the same
// resourceVersion, or nil if the cache does not hold this version of w.
func (c *Cache) clusterQueueForUnchangedWorkloadWithoutLock(log logr.Logger, w *kueue.Workload) *clusterQueue {
	wlKey := workload.Key(w)
	cqName, assigned := c.workloadAssignedQueues[wlKey]
	if !assigned {
		log.V(3).Info("Skipping cache operation as the cache does not hold the workload")
		return nil
	}
	cq := c.hm.ClusterQueue(cqName)
	if cq == nil {
		log.V(3).Info("Skipping cache operation as the assigned ClusterQueue is not cached", "assignedClusterQueue", klog.KRef("", string(cqName)))
		return nil
	}
	cached, found := cq.cachedWorkload(wlKey)
	if !found {
		log.V(3).Info("Skipping cache operation as the workload is missing from its ClusterQueue", "assignedClusterQueue", klog.KRef("", string(cqName)))
		return nil
	}
	if cached.Obj.ResourceVersion != w.ResourceVersion {
		log.V(3).Info("Skipping cache operation as the workload resourceVersion differs", "cachedResourceVersion", cached.Obj.ResourceVersion, "resourceVersion", w.ResourceVersion)
		return nil
	}
	return cq
}

func (c *Cache) addOrUpdateWorkloadWithoutLock(ctx context.Context, log logr.Logger, wl *kueue.Workload, opts ...workload.InfoOption) (bool, error) {
	c.observeTASWorkloadIntentWithoutLock(wl)
	if c.concurrentAdmissionEnabledForWithoutLock(wl) && !concurrentadmission.IsVariant(wl) {
		return false, nil
	}
	wlKey := workload.Key(wl)
	assignedCqName, assigned := c.workloadAssignedQueues[wlKey]

	// Finished or deactivated workloads should not keep ClusterQueues in-use in the cache.
	if !workload.HasActiveQuotaReservation(wl) {
		if assigned {
			c.removeWorkloadWithoutLock(log, wlKey, c.hm.ClusterQueue(assignedCqName))
		}
		return false, nil
	}

	cq := c.hm.ClusterQueue(wl.Status.Admission.ClusterQueue)
	if cq == nil {
		return false, ErrCqNotFound
	}

	if assigned && assignedCqName != cq.Name {
		c.deleteFromQueueIfPresent(log, wlKey, assignedCqName)
	}

	if c.podsReadyTracking {
		c.podsReadyCond.Broadcast()
	}

	c.workloadAssignedQueues[wlKey] = cq.Name
	infoOptions := append(slices.Clone(c.workloadInfoOptions), workload.WithSkipSchedulingHash())
	wi := workload.NewInfoFromClient(ctrl.LoggerInto(ctx, log), c.client, wl, append(infoOptions, opts...)...)
	cq.addOrUpdateWorkload(log, wi)
	c.finalizeDRAResourceMetrics(cq)

	return true, nil
}

// finalizeDRAResourceMetrics publishes the final aggregate, after any subtract/add pair.
func (c *Cache) finalizeDRAResourceMetrics(cq *clusterQueue) {
	if !c.resourceMetricsEnabled || !features.Enabled(features.KueueDRAIntegration) || len(cq.dirtyDRAFlavors) == 0 {
		return
	}
	customLabels := cq.GetCustomLabelValues()
	for key := range cq.dirtyDRAFlavors {
		count := cq.draUsage[key]
		if count.Sign() == 0 && !cq.hasDRAFlavor(key.Flavor) {
			cq.pruneDRAFlavorSeries(key)
		} else {
			metrics.ReportClusterQueueDRADevicesReserved(string(cq.Name), key.DeviceClass, key.Flavor, count.AsApproximateFloat64("devices"), customLabels, cq.roleTracker)
		}
	}
	clear(cq.dirtyDRAFlavors)
}

// ResourceMetricsEnabled reports whether optional resource metrics are exposed.
func (c *Cache) ResourceMetricsEnabled() bool {
	return c.resourceMetricsEnabled
}

// DRADeviceRequestsMissing reports whether this exact cached workload still needs metric data.
func (c *Cache) DRADeviceRequestsMissing(log logr.Logger, w *kueue.Workload) bool {
	if !c.resourceMetricsEnabled || !features.Enabled(features.KueueDRAIntegration) {
		return false
	}
	c.RLock()
	defer c.RUnlock()
	cq := c.clusterQueueForUnchangedWorkloadWithoutLock(log, w)
	if cq == nil {
		return false
	}
	wi, found := cq.cachedWorkload(workload.Key(w))
	return found && wi.Obj.UID == w.UID && len(wi.DRADeviceRequests()) == 0
}

// draReservationWithoutLock identifies the cached reservation independently of resourceVersion.
// A metadata update may advance the version without changing its template references.
func (c *Cache) draReservationWithoutLock(w *kueue.Workload) (*clusterQueue, *workload.Info) {
	if !c.resourceMetricsEnabled || !features.Enabled(features.KueueDRAIntegration) {
		return nil, nil
	}
	key := workload.Key(w)
	cqName, assigned := c.workloadAssignedQueues[key]
	if !assigned {
		return nil, nil
	}
	cq := c.hm.ClusterQueue(cqName)
	if cq == nil {
		return nil, nil
	}
	wi, found := cq.cachedWorkload(key)
	if !found || wi.Obj.UID != w.UID || len(wi.DRADeviceRequests()) != 0 || !workload.SameResourceClaimTemplateReferences(wi.Obj, w) {
		return nil, nil
	}
	return cq, wi
}

// StartDRADeviceRequestsRestore opens a bounded recovery window for changed template
// references. A newer metadata-only cache entry can retain the window, but only the
// exact version is eligible for a lookup immediately.
func (c *Cache) StartDRADeviceRequestsRestore(w *kueue.Workload, deadline time.Time) bool {
	c.Lock()
	defer c.Unlock()
	cq, wi := c.draReservationWithoutLock(w)
	if wi == nil {
		return false
	}
	key := workload.Key(w)
	if cq.draMetricRestoreDeadlines == nil {
		cq.draMetricRestoreDeadlines = make(map[workload.Reference]time.Time)
	}
	if _, exists := cq.draMetricRestoreDeadlines[key]; !exists {
		cq.draMetricRestoreDeadlines[key] = deadline
	}
	return wi.Obj.ResourceVersion == w.ResourceVersion
}

// DRADeviceRequestsRestoreState returns lookup eligibility for the exact version and
// any pending recovery deadline for this reservation and reference set.
func (c *Cache) DRADeviceRequestsRestoreState(w *kueue.Workload) (missing bool, deadline time.Time) {
	c.RLock()
	defer c.RUnlock()
	cq, wi := c.draReservationWithoutLock(w)
	if wi == nil {
		return false, time.Time{}
	}
	return wi.Obj.ResourceVersion == w.ResourceVersion, cq.draMetricRestoreDeadlines[workload.Key(w)]
}

// RestoreDRADeviceRequests updates metrics only, without changing cached quota or scheduling state.
// It reports whether the exact version's recovery is complete, either because data was already
// supplied, because it was restored, or because an empty result left the historical counts unknown.
func (c *Cache) RestoreDRADeviceRequests(log logr.Logger, w *kueue.Workload, reqs []workload.DRADeviceRequest) bool {
	c.Lock()
	defer c.Unlock()
	cq := c.clusterQueueForUnchangedWorkloadWithoutLock(log, w)
	if cq == nil {
		return false
	}
	key := workload.Key(w)
	wi, found := cq.cachedWorkload(key)
	if !found || wi.Obj.UID != w.UID {
		return false
	}
	delete(cq.draMetricRestoreDeadlines, key)
	if len(wi.DRADeviceRequests()) != 0 || len(reqs) == 0 {
		return true
	}
	// Scheduling snapshots share cached Infos. Publish the restored requests on a copy.
	updated := *wi
	updated.SetDRADeviceRequests(reqs)
	if _, charged := cq.Workloads[key]; charged {
		cq.Workloads[key] = &updated
		cq.updateWorkloadDRAUsage(&updated, add)
		c.finalizeDRAResourceMetrics(cq)
	} else {
		// Keep the data for when this covered slice is charged again.
		cq.sliceTracker.cover(key, &updated)
	}
	return true
}

func (c *Cache) deleteFromQueueIfPresent(log logr.Logger, wlKey workload.Reference, cqName kueue.ClusterQueueReference) {
	if cq := c.hm.ClusterQueue(cqName); cq != nil {
		cq.deleteWorkload(log, wlKey)
		c.finalizeDRAResourceMetrics(cq)
	}
}

// removeWorkloadWithoutLock removes the workload from cq, if cq is not nil, and drops its ClusterQueue assignment.
func (c *Cache) removeWorkloadWithoutLock(log logr.Logger, wlKey workload.Reference, cq *clusterQueue) {
	if cq != nil {
		cq.forgetWorkload(log, wlKey)
		c.finalizeDRAResourceMetrics(cq)
	}
	delete(c.workloadAssignedQueues, wlKey)
	if c.podsReadyTracking {
		c.podsReadyCond.Broadcast()
	}
}

// DeleteWorkload removes a reservation. When updated is supplied, the
// Workload still exists and its eviction intent must survive quota release.
func (c *Cache) DeleteWorkload(log logr.Logger, wlKey workload.Reference, updated ...*kueue.Workload) error {
	c.Lock()
	defer c.Unlock()
	if len(updated) != 0 {
		c.observeTASWorkloadIntentWithoutLock(updated[0])
	}
	_, err := c.deleteWorkloadWithoutLock(log, wlKey)
	return err
}

// ForgetWorkload also drops the deleted object's residual-Pod intent without
// modifying intent belonging to a same-name Workload with a different UID.
// It returns the cached copy it removed, or nil if the cache did not hold one.
func (c *Cache) ForgetWorkload(log logr.Logger, wl *kueue.Workload) (*kueue.Workload, error) {
	c.Lock()
	defer c.Unlock()
	if features.Enabled(features.TopologyAwareScheduling) {
		c.tasCache.nonTasUsageCache.deleteWorkload(workload.Key(wl), wl.UID)
	}
	return c.deleteWorkloadWithoutLock(log, workload.Key(wl))
}

func (c *Cache) deleteWorkloadWithoutLock(log logr.Logger, wlKey workload.Reference) (*kueue.Workload, error) {
	cqName, assigned := c.workloadAssignedQueues[wlKey]
	if !assigned {
		return nil, nil
	}

	cq := c.hm.ClusterQueue(cqName)
	if cq == nil {
		return nil, ErrCqNotFound
	}

	var deleted *kueue.Workload
	if wi := cq.Workloads[wlKey]; wi != nil {
		deleted = wi.Obj
	}
	c.removeWorkloadWithoutLock(log, wlKey, cq)
	return deleted, nil
}

// DeleteWorkloadIfUnchanged removes w like DeleteWorkload, but only if the cache holds it with the same resourceVersion.
// It returns true if it removed w.
func (c *Cache) DeleteWorkloadIfUnchanged(log logr.Logger, w *kueue.Workload) bool {
	c.Lock()
	defer c.Unlock()

	cq := c.clusterQueueForUnchangedWorkloadWithoutLock(log, w)
	if cq == nil {
		return false
	}
	c.removeWorkloadWithoutLock(log, workload.Key(w), cq)
	return true
}

func (c *Cache) IsAdded(w workload.Info) bool {
	c.RLock()
	defer c.RUnlock()

	k := workload.Key(w.Obj)
	if cq := c.hm.ClusterQueue(w.ClusterQueue); cq != nil {
		if _, admitted := cq.Workloads[k]; admitted {
			return true
		}
	}
	return false
}

type ClusterQueueUsageStats struct {
	ReservedResources  []kueue.FlavorUsage
	ReservingWorkloads int
	AdmittedResources  []kueue.FlavorUsage
	AdmittedWorkloads  int
	WeightedShare      float64
	ZeroWeightBorrows  bool
}

// Usage reports the reserved and admitted resources and number of workloads holding them in the ClusterQueue.
func (c *Cache) Usage(cqObj *kueue.ClusterQueue) (*ClusterQueueUsageStats, error) {
	c.RLock()
	defer c.RUnlock()

	cq := c.hm.ClusterQueue(kueue.ClusterQueueReference(cqObj.Name))
	if cq == nil {
		return nil, ErrCqNotFound
	}

	stats := &ClusterQueueUsageStats{
		ReservedResources:  c.getUsage(cq.resourceNode.Usage, cq),
		ReservingWorkloads: len(cq.Workloads),
		AdmittedResources:  c.getUsage(cq.AdmittedUsage, cq),
		AdmittedWorkloads:  cq.admittedWorkloadsCount,
	}

	if c.fairSharingEnabled && (!cq.HasParent() || !hierarchy.HasCycle(cq.Parent())) {
		drs := dominantResourceShare(cq)
		stats.WeightedShare = drs.PreciseWeightedShare()
		stats.ZeroWeightBorrows = drs.ZeroWeightBorrows()
	}
	return stats, nil
}

type CohortUsageStats struct {
	WeightedShare     float64
	ZeroWeightBorrows bool
}

func (c *Cache) CohortStats(cohortObj *kueue.Cohort) (*CohortUsageStats, error) {
	c.RLock()
	defer c.RUnlock()

	cohort := c.hm.Cohort(kueue.CohortReference(cohortObj.Name))
	if cohort == nil {
		return nil, ErrCohortNotFound
	}

	stats := &CohortUsageStats{}
	if c.fairSharingEnabled {
		drs := dominantResourceShare(cohort)
		stats.WeightedShare = drs.PreciseWeightedShare()
		stats.ZeroWeightBorrows = drs.ZeroWeightBorrows()
	}

	return stats, nil
}

// ClusterQueueAncestors returns all ancestors (Cohorts), excluding the root,
// for a given ClusterQueue. If the ClusterQueue contains a Cohort cycle, it
// returns ErrCohortHasCycle.
func (c *Cache) ClusterQueueAncestors(cqObj *kueue.ClusterQueue) ([]kueue.CohortReference, error) {
	c.RLock()
	defer c.RUnlock()

	ancestors, err := c.ancestors(cqObj.Spec.CohortName)
	if err != nil {
		return nil, err
	}

	// Exclude the root cohort
	if len(ancestors) > 0 {
		ancestors = ancestors[:len(ancestors)-1]
	}

	return ancestors, nil
}

// workloadAncestors retrieves all ancestor Cohorts for a given Workload.
// The caller MUST hold either c.RLock() or c.Lock() before calling this function.
// This function does not acquire any locks internally and assumes the cache is already locked.
func (c *Cache) workloadAncestors(wl *kueue.Workload) ([]kueue.CohortReference, error) {
	if wl == nil || wl.Status.Admission == nil {
		return nil, nil
	}

	cq := c.hm.ClusterQueue(wl.Status.Admission.ClusterQueue)
	if cq == nil || !cq.HasParent() {
		return nil, nil
	}

	return c.ancestors(cq.Parent().Name)
}

// ancestors retrieves all ancestor Cohorts for a given Cohort, starting with the Cohort itself and ending at the root.
// The caller MUST hold either c.RLock() or c.Lock() before calling this function.
// This function does not acquire any locks internally and assumes the cache is already locked.
func (c *Cache) ancestors(cohortName kueue.CohortReference) ([]kueue.CohortReference, error) {
	if cohortName == "" {
		return nil, nil
	}

	cohort := c.hm.Cohort(cohortName)
	if cohort == nil {
		return nil, nil
	}
	if hierarchy.HasCycle(cohort) {
		return nil, ErrCohortHasCycle
	}

	var ancestors []kueue.CohortReference

	for ancestor := range cohort.PathSelfToRoot() {
		ancestors = append(ancestors, ancestor.Name)
	}

	return ancestors, nil
}

func (c *Cache) getUsage(frq resources.FlavorResourceQuantities, cq *clusterQueue) []kueue.FlavorUsage {
	usage := make([]kueue.FlavorUsage, 0, len(frq))
	for _, rg := range cq.ResourceGroups {
		for _, fName := range rg.Flavors {
			outFlvUsage := kueue.FlavorUsage{
				Name:      fName,
				Resources: make([]kueue.ResourceUsage, 0, len(rg.CoveredResources)),
			}
			for rName := range rg.CoveredResources {
				fr := resources.FlavorResource{Flavor: fName, Resource: rName}
				rQuota := cq.resourceNode.Quotas[fr]
				used := frq[fr]
				rUsage := kueue.ResourceUsage{
					Name:  rName,
					Total: c.resourceFormatter.AmountQuantity(rName, used),
				}
				// Enforce `borrowed=0` if the clusterQueue doesn't belong to a cohort.
				if cq.HasParent() {
					if borrowed := used.Sub(rQuota.Nominal); borrowed.Sign() > 0 {
						rUsage.Borrowed = c.resourceFormatter.AmountQuantity(rName, borrowed)
					}
				}
				outFlvUsage.Resources = append(outFlvUsage.Resources, rUsage)
			}
			// The resourceUsages should be in a stable order to avoid endless creation of update events.
			slices.SortFunc(outFlvUsage.Resources, func(a, b kueue.ResourceUsage) int {
				return cmp.Compare(a.Name, b.Name)
			})
			usage = append(usage, outFlvUsage)
		}
	}
	return usage
}

type LocalQueueUsageStats struct {
	ReservedResources  []kueue.LocalQueueFlavorUsage
	ReservingWorkloads int
	AdmittedResources  []kueue.LocalQueueFlavorUsage
	AdmittedWorkloads  int
}

func (c *Cache) LocalQueueUsage(qObj *kueue.LocalQueue) (*LocalQueueUsageStats, error) {
	c.RLock()
	defer c.RUnlock()

	cqImpl := c.hm.ClusterQueue(qObj.Spec.ClusterQueue)
	if cqImpl == nil {
		return &LocalQueueUsageStats{}, nil
	}
	qImpl, ok := cqImpl.localQueues[queueKey(qObj)]
	if !ok {
		return nil, errQNotFound
	}

	return &LocalQueueUsageStats{
		ReservedResources:  c.filterLocalQueueUsage(qImpl.reservedUsage, cqImpl.ResourceGroups),
		ReservingWorkloads: qImpl.reservingWorkloads,
		AdmittedResources:  c.filterLocalQueueUsage(qImpl.admittedUsage, cqImpl.ResourceGroups),
		AdmittedWorkloads:  qImpl.admittedWorkloads,
	}, nil
}

func handleTASFlavor(rf *kueue.ResourceFlavor) bool {
	return features.Enabled(features.TopologyAwareScheduling) && rf.Spec.TopologyName != nil
}

func (c *Cache) filterLocalQueueUsage(orig resources.FlavorResourceQuantities, resourceGroups []resourcegroups.ResourceGroup) []kueue.LocalQueueFlavorUsage {
	qFlvUsages := make([]kueue.LocalQueueFlavorUsage, 0, len(orig))
	for _, rg := range resourceGroups {
		for _, fName := range rg.Flavors {
			outFlvUsage := kueue.LocalQueueFlavorUsage{
				Name:      fName,
				Resources: make([]kueue.LocalQueueResourceUsage, 0, len(rg.CoveredResources)),
			}
			for rName := range rg.CoveredResources {
				fr := resources.FlavorResource{Flavor: fName, Resource: rName}
				outFlvUsage.Resources = append(outFlvUsage.Resources, kueue.LocalQueueResourceUsage{
					Name:  rName,
					Total: c.resourceFormatter.AmountQuantity(rName, orig[fr]),
				})
			}
			// The resourceUsages should be in a stable order to avoid endless creation of update events.
			slices.SortFunc(outFlvUsage.Resources, func(a, b kueue.LocalQueueResourceUsage) int {
				return cmp.Compare(a.Name, b.Name)
			})
			qFlvUsages = append(qFlvUsages, outFlvUsage)
		}
	}
	return qFlvUsages
}

func (c *Cache) ClusterQueuesUsingFlavor(flavor kueue.ResourceFlavorReference) []kueue.ClusterQueueReference {
	c.RLock()
	defer c.RUnlock()
	var cqs []kueue.ClusterQueueReference

	for _, cq := range c.hm.ClusterQueues() {
		if cq.flavorInUse(flavor) {
			cqs = append(cqs, cq.Name)
		}
	}
	return cqs
}

func (c *Cache) ClusterQueuesUsingTopology(tName kueue.TopologyReference) []kueue.ClusterQueueReference {
	c.RLock()
	defer c.RUnlock()
	var cqs []kueue.ClusterQueueReference

	for _, cq := range c.hm.ClusterQueues() {
		for _, tRef := range cq.tasFlavors {
			if tRef == tName {
				cqs = append(cqs, cq.Name)
			}
		}
	}
	return cqs
}

func (c *Cache) ClusterQueuesUsingAdmissionCheck(ac kueue.AdmissionCheckReference) []kueue.ClusterQueueReference {
	c.RLock()
	defer c.RUnlock()
	var cqs []kueue.ClusterQueueReference

	for _, cq := range c.hm.ClusterQueues() {
		if _, found := cq.AdmissionChecks[ac]; found {
			cqs = append(cqs, cq.Name)
		}
	}
	return cqs
}

func (c *Cache) AddOrUpdatePreemptionConfig(pc *kueuealpha.PreemptionConfig) {
	c.Lock()
	defer c.Unlock()
	c.preemptionConfigs[pc.Name] = pc
}

func (c *Cache) DeletePreemptionConfig(name string) {
	c.Lock()
	defer c.Unlock()
	delete(c.preemptionConfigs, name)
}

func (c *Cache) ClusterQueuesUsingPreemptionConfig(name string) []kueue.ClusterQueueReference {
	c.RLock()
	defer c.RUnlock()
	var cqs []kueue.ClusterQueueReference

	for _, cq := range c.hm.ClusterQueues() {
		if cq.PreemptionConfigName != nil && *cq.PreemptionConfigName == name {
			cqs = append(cqs, cq.Name)
		}
	}
	return cqs
}

func (c *Cache) ClusterQueuesUsingCohort(cohortName kueue.CohortReference) []kueue.ClusterQueueReference {
	c.RLock()
	defer c.RUnlock()
	return c.clusterQueuesUsingCohort(cohortName)
}

// ClusterQueuesInCohortTree returns the ClusterQueues under the root of the
// Cohort's tree. A Cohort in a cycle has no root, so its subtree is returned.
func (c *Cache) ClusterQueuesInCohortTree(cohortName kueue.CohortReference) []kueue.ClusterQueueReference {
	c.RLock()
	defer c.RUnlock()
	if cohort := c.hm.Cohort(cohortName); cohort != nil && !hierarchy.HasCycle(cohort) {
		cohortName = cohort.getRootUnsafe().Name
	}
	return c.clusterQueuesUsingCohort(cohortName)
}

func (c *Cache) clusterQueuesUsingCohort(cohortName kueue.CohortReference) []kueue.ClusterQueueReference {
	var cqs []kueue.ClusterQueueReference

	for _, cq := range c.hm.ClusterQueues() {
		if !cq.HasParent() {
			continue
		}
		for ancestor := range cq.Parent().PathSelfToRoot() {
			if ancestor.Name == cohortName {
				cqs = append(cqs, cq.Name)
				break
			}
		}
	}
	return cqs
}

func (c *Cache) MatchingClusterQueues(nsLabels map[string]string) sets.Set[kueue.ClusterQueueReference] {
	c.RLock()
	defer c.RUnlock()

	cqs := sets.New[kueue.ClusterQueueReference]()
	for _, cq := range c.hm.ClusterQueues() {
		if cq.NamespaceSelector.Matches(labels.Set(nsLabels)) {
			cqs.Insert(cq.Name)
		}
	}
	return cqs
}

// ResyncGaugeMetrics re-reports CQ/LQ status, active workload, resource, and weighted share gauge metrics.
func (c *Cache) ResyncGaugeMetrics(log logr.Logger) {
	c.RLock()
	cqs := c.hm.ClusterQueues()
	cqNames := make([]kueue.ClusterQueueReference, 0, len(cqs))
	for _, cq := range cqs {
		cqNames = append(cqNames, cq.Name)
	}
	cohorts := c.hm.Cohorts()
	cohortNames := make([]kueue.CohortReference, 0, len(cohorts))
	for _, cohort := range cohorts {
		cohortNames = append(cohortNames, cohort.Name)
	}
	c.RUnlock()

	// Reset info metrics to clear stale series for deleted entities;
	// per-entity resyncs below re-emit current series.
	if features.Enabled(features.MetricsForCohorts) {
		metrics.ClusterQueueInfo.Reset()
		metrics.CohortInfo.Reset()
	}

	for _, cqName := range cqNames {
		c.ResyncClusterQueueGaugeMetrics(cqName)
	}
	for _, cohortName := range cohortNames {
		c.ResyncCohortGaugeMetrics(log, cohortName)
	}
}

// Key is the key used to index the queue.
func queueKey(q *kueue.LocalQueue) queue.LocalQueueReference {
	return queue.NewLocalQueueReference(q.Namespace, kueue.LocalQueueName(q.Name))
}

// RecordLocalQueueMetricsForWorkload calls record if LocalQueue metrics should be
// reported for the Workload's LocalQueue. It holds the read lock while recording, so
// no record runs after DeleteLocalQueue returns. record must not call the Cache.
func (c *Cache) RecordLocalQueueMetricsForWorkload(log logr.Logger, wl *kueue.Workload, record func()) {
	if !c.lqMetrics.IsEnabled() {
		return
	}
	if wl.Status.Admission == nil {
		log.V(5).Info("Skip the update for local queue metrics for a workload without admission", "workload", klog.KObj(wl))
		return
	}
	c.RLock()
	defer c.RUnlock()
	lq, err := c.getCacheLocalQueueWithoutLock(wl.Status.Admission.ClusterQueue, queue.KeyFromWorkload(wl))
	if err != nil {
		log.Error(err, "Failed to get LocalQueue for metrics", "localQueue", klog.KRef(wl.Namespace, string(wl.Spec.QueueName)))
		return
	}
	if lq.shouldExposeMetrics(c.lqMetrics) {
		record()
	}
}
