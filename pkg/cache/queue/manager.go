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

package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	utilindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/dra"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	"sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

var (
	ErrLocalQueueDoesNotExistOrInactive = errors.New("localQueue doesn't exist or inactive")
	ErrClusterQueueDoesNotExist         = errors.New("clusterQueue doesn't exist")
	errClusterQueueAlreadyExists        = errors.New("clusterQueue already exists")
	errWorkloadIsInadmissible           = errors.New("workload is inadmissible and can't be added to a LocalQueue")
)

// Option configures the manager.
type Option func(*Manager)

// WithClock allows to specify a custom clock
func WithClock(c clock.WithDelayedExecution) Option {
	return func(m *Manager) {
		m.clock = c
	}
}

func WithAdmissionFairSharing(cfg *config.AdmissionFairSharing) Option {
	return func(m *Manager) {
		m.admissionFairSharingConfig = cfg
	}
}

func WithPreemptionExpectations(preemptionExpectations *expectations.Store) Option {
	return func(m *Manager) {
		m.preemptionExpectations = preemptionExpectations
	}
}

// WithPodsReadyRequeuingTimestamp sets the timestamp that is used for ordering
// workloads that have been requeued due to the PodsReady condition.
func WithPodsReadyRequeuingTimestamp(ts config.RequeuingTimestamp) Option {
	return func(m *Manager) {
		m.workloadOrdering.PodsReadyRequeuingTimestamp = ts
	}
}

// WithExcludedResourcePrefixes sets the list of excluded resource prefixes
func WithExcludedResourcePrefixes(excludedPrefixes []string) Option {
	return func(m *Manager) {
		m.workloadInfoOptions = append(m.workloadInfoOptions, workload.WithExcludedResourcePrefixes(excludedPrefixes))
	}
}

// WithResourceTransformations sets the resource transformations.
func WithResourceTransformations(transforms []config.ResourceTransformation) Option {
	return func(m *Manager) {
		m.workloadInfoOptions = append(m.workloadInfoOptions, workload.WithResourceTransformations(transforms))
	}
}

// WithRoleTracker sets the roleTracker for HA metrics.
func WithRoleTracker(tracker *roletracker.RoleTracker) Option {
	return func(m *Manager) {
		m.roleTracker = tracker
	}
}

// WithCustomLabels sets the custom labels for metrics.
func WithCustomLabels(cl *metrics.CustomLabels) Option {
	return func(m *Manager) {
		m.customLabels = cl
	}
}

// WithLocalQueueMetrics sets the configuration for local queue metrics.
func WithLocalQueueMetrics(value *metrics.LocalQueueMetricsConfig) Option {
	return func(m *Manager) {
		m.lqMetrics = value
	}
}

func WithResourceMetrics(enabled bool) Option {
	return func(m *Manager) {
		m.resourceMetricsEnabled = enabled
	}
}

// WithResourceFormatter sets the formatter used for resource quantities exposed by the queue manager.
func WithResourceFormatter(formatter *resources.ResourceFormatter) Option {
	return func(m *Manager) {
		m.resourceFormatter = formatter
	}
}

func WithDRABackedResources(cache *dra.ExtendedResourceCache) Option {
	return func(m *Manager) {
		m.draBackedResources = cache
	}
}

// SetDRAReconcileChannel sets the DRA reconcile channel after manager creation.
func (m *Manager) SetDRAReconcileChannel(ch chan<- event.TypedGenericEvent[*kueue.Workload]) {
	m.draReconcileChannel = ch
	if ch != nil {
		ctrl.Log.WithName("queue-manager").V(1).Info("DRA reconcile channel connected")
	}
}

type TopologyUpdateWatcher interface {
	NotifyTopologyUpdate(oldTopology, newTopology *kueue.Topology)
}

type Manager struct {
	sync.RWMutex
	cond sync.Cond

	clock         clock.WithDelayedExecution
	client        client.Client
	statusChecker StatusChecker
	localQueues   map[queue.LocalQueueReference]*LocalQueue
	// Tracks Workload's LocalQueue assignment throughout its whole lifetime (including running and finished).
	workloadAssignedQueues map[workload.Reference]queue.LocalQueueReference
	finishedWorkloads      map[workload.Reference]queue.LocalQueueReference

	// Tracks unadmitted workload statuses and counts.
	unadmittedWorkloads *unadmittedWorkloads

	workloadOrdering workload.Ordering

	workloadInfoOptions []workload.InfoOption

	hm hierarchy.Manager[*ClusterQueue, *cohort]

	topologyUpdateWatchers []TopologyUpdateWatcher

	admissionFairSharingConfig *config.AdmissionFairSharing
	secondPassQueue            *secondPassQueue

	AfsUsageLedger         *queueafs.AfsUsageLedger
	workloadUpdateWatchers []WorkloadUpdateWatcher

	draReconcileChannel chan<- event.TypedGenericEvent[*kueue.Workload]
	draBackedResources  *dra.ExtendedResourceCache

	roleTracker            *roletracker.RoleTracker
	customLabels           *metrics.CustomLabels
	lqMetrics              *metrics.LocalQueueMetricsConfig
	resourceMetricsEnabled bool
	resourceFormatter      *resources.ResourceFormatter

	requeuer inadmissibleRequeuer

	// preemptionExpectations track the preemptions initated by scheduler,
	// but for which scheduler does not yet observed the Evicted condition.
	// Once the Evicted condition is observed by scheduler the expectation
	// can be removed - the expectation is satisfied.
	preemptionExpectations *expectations.Store

	// parentLabels keeps the Workload custom label values of the ConcurrentAdmission Parents, for the pending metrics.
	parentLabels *parentLabels
	// variantsOfParent and parentsOfVariant index the ConcurrentAdmission Variants under their Parents while they have a LocalQueue in workloadAssignedQueues.
	// A Parent label change recounts the LocalQueues of its Variants, which can differ from the LocalQueue of the Parent, for example after the Parent moved while Kueue was not running.
	// They are kept only with Workload custom labels, because only the pending breakdown needs them.
	variantsOfParent map[workload.Reference]sets.Set[workload.Reference]
	parentsOfVariant map[workload.Reference][]workload.Reference
}

// NewManager is a factory for cache.queue.Manager. For tests,
// NewManagerForUnitTests or integration.NewManager should be used.
func NewManager(client client.Client, checker StatusChecker, requeuer inadmissibleRequeuer, options ...Option) *Manager {
	m := &Manager{
		clock:                  realClock,
		client:                 client,
		statusChecker:          checker,
		localQueues:            make(map[queue.LocalQueueReference]*LocalQueue),
		workloadAssignedQueues: make(map[workload.Reference]queue.LocalQueueReference),
		finishedWorkloads:      make(map[workload.Reference]queue.LocalQueueReference),
		unadmittedWorkloads:    newUnadmittedWorkloads(),
		workloadOrdering: workload.Ordering{
			PodsReadyRequeuingTimestamp: config.EvictionTimestamp,
		},
		workloadInfoOptions: []workload.InfoOption{},
		hm:                  hierarchy.NewManager(newCohort),

		topologyUpdateWatchers: make([]TopologyUpdateWatcher, 0),
		secondPassQueue:        newSecondPassQueue(),
		AfsUsageLedger:         queueafs.NewAfsUsageLedger(),
		requeuer:               requeuer,
		resourceFormatter:      resources.NewResourceFormatter(),
		parentLabels:           newParentLabels(),
		variantsOfParent:       make(map[workload.Reference]sets.Set[workload.Reference]),
		parentsOfVariant:       make(map[workload.Reference][]workload.Reference),
	}
	for _, option := range options {
		option(m)
	}
	m.requeuer.setManager(m)
	m.cond.L = &m.RWMutex
	return m
}

func (m *Manager) AddTopologyUpdateWatcher(watcher TopologyUpdateWatcher) {
	m.topologyUpdateWatchers = append(m.topologyUpdateWatchers, watcher)
}

func (m *Manager) NotifyTopologyUpdateWatchers(oldTopology, newTopology *kueue.Topology) {
	for _, watcher := range m.topologyUpdateWatchers {
		watcher.NotifyTopologyUpdate(oldTopology, newTopology)
	}
}

func (m *Manager) AddFinishedWorkload(wl *kueue.Workload) {
	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsVariant(wl) {
		return
	}
	m.Lock()
	defer m.Unlock()
	m.addFinishedWorkloadWithoutLock(wl)
}

func (m *Manager) addFinishedWorkloadWithoutLock(wl *kueue.Workload) {
	wlKey := workload.Key(wl)

	if !workload.IsFinished(wl) {
		return
	}

	qKey := queue.KeyFromWorkload(wl)

	m.finishedWorkloads[wlKey] = qKey

	q := m.localQueues[qKey]
	if q == nil {
		return
	}
	q.finishedWorkloads.Insert(wlKey)
	reportLQFinishedWorkloads(m, q)

	cq := m.hm.ClusterQueue(q.ClusterQueue)
	if cq == nil {
		return
	}
	cq.finishedWorkloads.Insert(wlKey)
	reportCQFinishedWorkloads(cq, m.roleTracker, m.customLabels)
}

func (m *Manager) deleteFinishedWorkloadWithoutLock(wlKey workload.Reference) {
	qKey, ok := m.finishedWorkloads[wlKey]
	if !ok {
		return
	}

	delete(m.finishedWorkloads, wlKey)

	q := m.localQueues[qKey]
	if q == nil {
		return
	}

	q.finishedWorkloads.Delete(wlKey)
	reportLQFinishedWorkloads(m, q)

	cq := m.hm.ClusterQueue(q.ClusterQueue)
	if cq == nil {
		return
	}
	cq.finishedWorkloads.Delete(wlKey)
	reportCQFinishedWorkloads(cq, m.roleTracker, m.customLabels)
}

// AddOrUpdateCohort adds the Cohort or updates its parent, and requeues the
// inadmissible workloads of its tree. When the Cohort moves to another tree,
// the tree it leaves is requeued too, since its quota is freed there.
func (m *Manager) AddOrUpdateCohort(ctx context.Context, cohort *kueue.Cohort) {
	m.Lock()
	defer m.Unlock()
	cohortName := kueue.CohortReference(cohort.Name)

	oldRoot, hadRoot := hierarchy.RootCohortName(m.hm.Cohort(cohortName))
	m.hm.AddCohort(cohortName)
	m.hm.UpdateCohortEdge(cohortName, cohort.Spec.ParentName)
	newRoot, hasRoot := hierarchy.RootCohortName(m.hm.Cohort(cohortName))
	if hasRoot {
		m.requeuer.notifyCohort(newRoot)
	}
	if hadRoot && oldRoot != newRoot {
		m.requeuer.notifyCohort(oldRoot)
	}
}

// DeleteCohort removes the explicit Cohort and requeues inadmissible workloads
// in the tree it left and in its implicit replacement, if they still exist.
func (m *Manager) DeleteCohort(cohortName kueue.CohortReference) {
	m.Lock()
	defer m.Unlock()

	c := m.hm.Cohort(cohortName)
	if c == nil || !c.IsExplicit() {
		return
	}
	var parentName kueue.CohortReference
	if parent := c.Parent(); parent != nil {
		parentName = parent.GetName()
	}

	m.hm.DeleteCohort(cohortName)

	parentRoot, hasParentRoot := hierarchy.RootCohortName(m.hm.Cohort(parentName))
	if hasParentRoot {
		m.requeuer.notifyCohort(parentRoot)
	}
	if replacementRoot, ok := hierarchy.RootCohortName(m.hm.Cohort(cohortName)); ok && (!hasParentRoot || replacementRoot != parentRoot) {
		m.requeuer.notifyCohort(replacementRoot)
	}
}

func (m *Manager) AddClusterQueue(ctx context.Context, cq *kueue.ClusterQueue) error {
	m.Lock()
	defer m.Unlock()

	if cq := m.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)); cq != nil {
		return errClusterQueueAlreadyExists
	}

	var afsUsageLedger *queueafs.AfsUsageLedger
	if afs.Enabled(m.admissionFairSharingConfig) {
		afsUsageLedger = m.AfsUsageLedger
	}
	cqImpl, err := newClusterQueue(ctx, cq, m.customLabels, m.workloadOrdering, m.admissionFairSharingConfig, afsUsageLedger, withParentLabels(m.parentLabels))
	if err != nil {
		return err
	}
	m.hm.AddClusterQueue(cqImpl)
	m.hm.UpdateClusterQueueEdge(kueue.ClusterQueueReference(cq.Name), cq.Spec.CohortName)

	// Iterate through existing queues, as queues corresponding to this cluster
	// queue might have been added earlier.
	var queues kueue.LocalQueueList
	if err := m.client.List(ctx, &queues, client.MatchingFields{utilindexer.QueueClusterQueueKey: cq.Name}); err != nil {
		return fmt.Errorf("listing queues pointing to the cluster queue: %w", err)
	}
	addedWorkloads := false
	for _, q := range queues.Items {
		qImpl := m.localQueues[queue.Key(&q)]
		if qImpl != nil {
			// Seed the cached weight before pushing workloads so the heap
			// orders them under the correct weight from the first push.
			cqImpl.addLocalQueue(queue.Key(&q), afs.LQWeightAsFloat64(&q))
			added := cqImpl.AddFromLocalQueue(qImpl, m.roleTracker, m.customLabels)
			addedWorkloads = addedWorkloads || added
			if features.Enabled(features.UnadmittedWorkloadsObservability) {
				log := ctrl.LoggerFrom(ctx)
				for _, wInfo := range qImpl.items {
					m.updateUnadmittedWorkloadWithoutLock(log, wInfo.Obj)
				}
			}
		}
	}

	notifyRetryInadmissibleWithoutLock(m, sets.New(cqImpl.name))
	reportPendingWorkloads(m, cqImpl.name)
	// The loop above skips statuses that did not change while the ClusterQueue was absent,
	// so re-report the counts retained for it.
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		m.resyncUnadmittedWorkloadsMetricsLocked(cqImpl.name)
	}

	if addedWorkloads {
		m.Broadcast()
	}
	return nil
}

func (m *Manager) ConcurrentAdmissionEnabledFor(wl *kueue.Workload) bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false
	}
	cqName, _ := m.ClusterQueueForWorkload(wl)
	return m.ConcurrentAdmissionEnabled(cqName)
}

func (m *Manager) ConcurrentAdmissionEnabled(cqName kueue.ClusterQueueReference) bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false
	}
	m.RLock()
	defer m.RUnlock()
	return m.ConcurrentAdmissionEnabledWithoutLock(cqName)
}

func (m *Manager) ConcurrentAdmissionEnabledWithoutLock(cqName kueue.ClusterQueueReference) bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false
	}
	cq := m.hm.ClusterQueue(cqName)
	if cq == nil {
		return false
	}
	return cq.ConcurrentAdmissionEnabled()
}

func (m *Manager) IsConcurrentAdmissionParentWithoutLock(wl *kueue.Workload) bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false
	}
	// The label doesn't depend on the ClusterQueue, which might not be added
	// yet, for example while Kueue restarts.
	if concurrentadmission.IsParent(wl) {
		return true
	}
	cqName, _ := m.ClusterQueueNameForWorkloadWithoutLock(wl)
	return m.ConcurrentAdmissionEnabledWithoutLock(cqName) && !concurrentadmission.IsVariant(wl)
}

// UpdateClusterQueue updates the ClusterQueue and its place in the Cohort
// tree. With requeueInadmissibleWorkloads, it requeues the inadmissible
// workloads of its tree, and of the tree it left if it moved.
func (m *Manager) UpdateClusterQueue(cq *kueue.ClusterQueue, requeueInadmissibleWorkloads bool) error {
	m.Lock()
	defer m.Unlock()
	cqName := kueue.ClusterQueueReference(cq.Name)

	cqImpl := m.hm.ClusterQueue(cqName)
	if cqImpl == nil {
		return ErrClusterQueueDoesNotExist
	}

	oldActive := cqImpl.Active()
	if err := cqImpl.Update(cq); err != nil {
		return err
	}
	oldRoot, hadRoot := hierarchy.RootCohortName(cqImpl.Parent())
	m.hm.UpdateClusterQueueEdge(cqName, cq.Spec.CohortName)

	if requeueInadmissibleWorkloads {
		// Broadcast occurs after inadmissible workloads are requeued.
		// Immediate broadcast is no-op, as there are no workloads
		// to process.
		notifyRetryInadmissibleWithoutLock(m, sets.New(cqName))
		// A ClusterQueue that moved to another tree frees the quota it used
		// in the tree it left.
		if newRoot, _ := hierarchy.RootCohortName(cqImpl.Parent()); hadRoot && oldRoot != newRoot {
			m.requeuer.notifyCohort(oldRoot)
		}
	}
	becameActive := !oldActive && cqImpl.Active()
	// CQ readiness changes the metric classification even if no workload moves.
	reportPendingWorkloads(m, cqName)
	if becameActive {
		m.Broadcast()
	}
	return nil
}

// UpdateLocalQueueAfsUsage commits a sample and restores heap order for a
// registered LocalQueue before scheduling can pop another Workload.
// update must only compute the new ledger entry.
func (m *Manager) UpdateLocalQueueAfsUsage(
	log logr.Logger,
	lqKey queue.LocalQueueReference,
	update func(queueafs.UsageLedgerEntry, bool) queueafs.UsageLedgerEntry,
) (queueafs.UsageLedgerEntry, error) {
	m.Lock()
	defer m.Unlock()

	entry := m.AfsUsageLedger.Update(lqKey, update)
	lq := m.localQueues[lqKey]
	if lq == nil {
		return entry, nil
	}

	cq := m.hm.ClusterQueue(lq.ClusterQueue)
	if cq == nil {
		return entry, ErrClusterQueueDoesNotExist
	}
	cq.RebuildHeap(log, string(lqKey))
	return entry, nil
}

func (m *Manager) DeleteClusterQueue(log logr.Logger, cq *kueue.ClusterQueue) {
	m.Lock()
	defer m.Unlock()
	cqImpl := m.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name))
	if cqImpl == nil {
		return
	}
	cqName := kueue.ClusterQueueReference(cq.Name)
	m.hm.DeleteClusterQueue(cqName)
	clearCQMetrics(cqName)
	for _, lq := range m.localQueues {
		if lq.ClusterQueue == cqName {
			reportLQPendingWorkloads(m, lq)
			if features.Enabled(features.UnadmittedWorkloadsObservability) {
				for _, wInfo := range lq.items {
					m.updateUnadmittedWorkloadWithoutLock(log, wInfo.Obj)
				}
			}
		}
	}
}

func (m *Manager) DefaultLocalQueueExist(namespace string) bool {
	m.RLock()
	defer m.RUnlock()

	_, ok := m.localQueues[queue.DefaultQueueKey(namespace)]
	return ok
}

// addLocalQueueLocked registers the local queue under the manager lock and
// returns the DRA reconcile channel and any workloads that need DRA reconciling.
// Callers must send events to the channel after this returns (outside any lock).
func (m *Manager) addLocalQueueLocked(ctx context.Context, q *kueue.LocalQueue) ([]*kueue.Workload, error) {
	m.Lock()
	defer m.Unlock()

	key := queue.Key(q)
	if _, ok := m.localQueues[key]; ok {
		return nil, fmt.Errorf("queue %q already exists", q.Name)
	}
	qImpl := newLocalQueue(q)
	m.localQueues[key] = qImpl

	cq := m.hm.ClusterQueue(qImpl.ClusterQueue)
	if cq != nil {
		cq.addLocalQueue(key, afs.LQWeightAsFloat64(q))
	}

	// Iterate through existing workloads, as workloads corresponding to this
	// queue might have been added earlier.
	var workloads kueue.WorkloadList
	if err := m.client.List(ctx, &workloads, client.MatchingFields{utilindexer.WorkloadQueueKey: q.Name}, client.InNamespace(q.Namespace)); err != nil {
		return nil, fmt.Errorf("listing workloads that match the queue: %w", err)
	}
	var draWorkloads []*kueue.Workload
	for _, w := range workloads.Items {
		m.assignWorkload(&w, qImpl.Key)

		if features.Enabled(features.UnadmittedWorkloadsObservability) {
			m.updateUnadmittedWorkloadWithoutLock(ctrl.LoggerFrom(ctx), &w)
		}

		if workload.IsFinished(&w) {
			m.addFinishedWorkloadWithoutLock(&w)
		}

		if !workload.IsAdmissible(&w) {
			continue
		}

		// Parents are not queued, only their Variants are; see AddOrUpdateWorkload.
		if m.IsConcurrentAdmissionParentWithoutLock(&w) {
			continue
		}

		wInfo := workload.NewInfoFromClient(ctx, m.client, &w, m.workloadInfoOptions...)
		if dra.NeedsDRAReconcile(wInfo, m.draBackedResources) {
			// Collect DRA workloads to send outside the lock; DeepCopy keeps a
			// stable pointer since the range variable is reused each iteration.
			draWorkloads = append(draWorkloads, w.DeepCopy())
			continue
		}

		qImpl.AddOrUpdate(wInfo)
	}

	if cq != nil {
		if cq.AddFromLocalQueue(qImpl, m.roleTracker, m.customLabels) {
			m.Broadcast()
		}
		reportCQPendingWorkloads(m, cq)
	}
	reportLQPendingWorkloads(m, qImpl)

	return draWorkloads, nil
}

func (m *Manager) AddLocalQueue(ctx context.Context, q *kueue.LocalQueue) error {
	draWorkloads, err := m.addLocalQueueLocked(ctx, q)
	if err != nil {
		return err
	}

	if !features.Enabled(features.KueueDRAIntegration) {
		return nil
	}

	for _, wl := range draWorkloads {
		log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(wl))
		m.draReconcileChannel <- event.TypedGenericEvent[*kueue.Workload]{Object: wl}
		log.V(4).Info("Sent DRA workload to reconcile channel due to LocalQueue creation")
	}

	return nil
}

func (m *Manager) UpdateLocalQueue(log logr.Logger, q *kueue.LocalQueue) error {
	m.Lock()
	defer m.Unlock()
	qImpl, ok := m.localQueues[queue.Key(q)]
	if !ok {
		return ErrLocalQueueDoesNotExistOrInactive
	}
	cqChanged := qImpl.ClusterQueue != q.Spec.ClusterQueue
	if cqChanged {
		oldCQ := m.hm.ClusterQueue(qImpl.ClusterQueue)
		if oldCQ != nil {
			oldCQ.DeleteFromLocalQueue(log, qImpl, m.roleTracker, m.customLabels)
			oldCQ.deleteLocalQueue(queue.Key(q))
			reportCQPendingWorkloads(m, oldCQ)
		}
		newCQ := m.hm.ClusterQueue(q.Spec.ClusterQueue)
		if newCQ != nil {
			// Seed the weight before pushing so the heap uses it from the start.
			newCQ.addLocalQueue(queue.Key(q), afs.LQWeightAsFloat64(q))
			newCQ.AddFromLocalQueue(qImpl, m.roleTracker, m.customLabels)
			reportCQPendingWorkloads(m, newCQ)
			m.Broadcast()
		}
	}
	qImpl.update(q)
	if cqChanged {
		reportLQPendingWorkloads(m, qImpl)
	}
	// Sync the cached weight with the spec and reheapify if it changed.
	if newCQ := m.hm.ClusterQueue(q.Spec.ClusterQueue); newCQ != nil {
		newCQ.UpdateLocalQueueWeight(queue.Key(q), afs.LQWeightAsFloat64(q))
	}
	if cqChanged && features.Enabled(features.UnadmittedWorkloadsObservability) {
		for _, wInfo := range qImpl.items {
			m.updateUnadmittedWorkloadWithoutLock(log, wInfo.Obj)
		}
	}
	return nil
}

func (m *Manager) DeleteLocalQueue(log logr.Logger, q *kueue.LocalQueue) {
	m.Lock()
	defer m.Unlock()
	key := queue.Key(q)
	qImpl := m.localQueues[key]
	if qImpl == nil {
		return
	}
	cq := m.hm.ClusterQueue(qImpl.ClusterQueue)
	if cq != nil {
		cq.DeleteFromLocalQueue(log, qImpl, m.roleTracker, m.customLabels)
		cq.deleteLocalQueue(key)
		reportCQPendingWorkloads(m, cq)
	}
	// Drop it first so that removing its Workloads below cannot report its metrics again.
	delete(m.localQueues, key)
	if m.lqMetrics.IsEnabled() {
		clearLQMetrics(key)
	}
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		for _, wInfo := range qImpl.items {
			m.removeUnadmittedWorkloadWithoutLock(log, workload.Key(wInfo.Obj))
		}
	}
}

func (m *Manager) PendingWorkloads(q *kueue.LocalQueue) (int32, error) {
	m.RLock()
	defer m.RUnlock()

	qImpl, ok := m.localQueues[queue.Key(q)]
	if !ok {
		return 0, ErrLocalQueueDoesNotExistOrInactive
	}

	return int32(qImpl.pendingCount()), nil
}

func (m *Manager) Pending(cq *kueue.ClusterQueue) (int, error) {
	m.RLock()
	defer m.RUnlock()

	cqImpl := m.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name))
	if cqImpl == nil {
		return 0, ErrClusterQueueDoesNotExist
	}

	return cqImpl.PendingTotal(), nil
}

func (m *Manager) QueueForWorkloadExists(wl *kueue.Workload) bool {
	m.RLock()
	defer m.RUnlock()
	_, ok := m.localQueues[queue.KeyFromWorkload(wl)]
	return ok
}

// ClusterQueueForWorkload returns the name of the ClusterQueue where the
// workload has quota reserved, or where it should be queued, and whether it exists.
// Returns empty string if the workload has no quota reserved and its queue doesn't exist.
func (m *Manager) ClusterQueueForWorkload(wl *kueue.Workload) (kueue.ClusterQueueReference, bool) {
	m.RLock()
	defer m.RUnlock()
	return m.ClusterQueueNameForWorkloadWithoutLock(wl)
}

func (m *Manager) ClusterQueueNameForWorkloadWithoutLock(wl *kueue.Workload) (kueue.ClusterQueueReference, bool) {
	// The LocalQueue of a workload with quota reserved might be held or deleted.
	if workload.HasQuotaReservation(wl) && wl.Status.Admission != nil {
		cqName := wl.Status.Admission.ClusterQueue
		return cqName, m.hm.ClusterQueue(cqName) != nil
	}
	q, ok := m.localQueues[queue.KeyFromWorkload(wl)]
	if !ok {
		return "", false
	}
	ok = m.hm.ClusterQueue(q.ClusterQueue) != nil
	return q.ClusterQueue, ok
}

// ClusterQueueForWorkloadWithoutLock returns the ClusterQueue where the
// workload should be queued, or nil if it doesn't exist.
func (m *Manager) ClusterQueueForWorkloadWithoutLock(wl *kueue.Workload) *ClusterQueue {
	q, ok := m.localQueues[queue.KeyFromWorkload(wl)]
	if !ok {
		return nil
	}
	return m.hm.ClusterQueue(q.ClusterQueue)
}

func (m *Manager) GetNoFitReason(wl *kueue.Workload) (string, bool) {
	m.RLock()
	defer m.RUnlock()
	cq := m.ClusterQueueForWorkloadWithoutLock(wl)
	if cq == nil {
		return "", false
	}
	wlKey := workload.Key(wl)
	return cq.GetNoFitReason(wlKey)
}

// AddOrUpdateWorkload adds or updates workload to the corresponding queue.
// Returns whether the queue existed.
func (m *Manager) AddOrUpdateWorkload(ctx context.Context, log logr.Logger, w *kueue.Workload, opts ...workload.InfoOption) error {
	m.Lock()
	defer m.Unlock()
	return m.AddOrUpdateWorkloadWithoutLock(ctx, log, w, opts...)
}

func (m *Manager) AddOrUpdateWorkloadWithoutLock(ctx context.Context, log logr.Logger, w *kueue.Workload, opts ...workload.InfoOption) error {
	wlKey := workload.Key(w)
	qKey := queue.KeyFromWorkload(w)
	assignedQueue, ok := m.workloadAssignedQueues[wlKey]
	queueChanged := ok && assignedQueue != qKey

	if m.IsConcurrentAdmissionParentWithoutLock(w) {
		// Only the Variants of a Parent are queued. A Workload that moved from
		// a LocalQueue without ConcurrentAdmission is still queued there.
		if queueChanged {
			m.deleteAndForgetWorkloadWithoutLock(log, wlKey)
		}
		return nil
	}
	if !workload.IsAdmissible(w) {
		return errWorkloadIsInadmissible
	}

	if queueChanged {
		m.deleteAndForgetWorkloadWithoutLock(log, wlKey)
	}

	q := m.localQueues[qKey]
	if q == nil {
		return ErrLocalQueueDoesNotExistOrInactive
	}
	allOptions := append(m.workloadInfoOptions, opts...)
	wInfo := workload.NewInfoFromClient(ctrl.LoggerInto(ctx, log), m.client, w, allOptions...)

	cq := m.hm.ClusterQueue(q.ClusterQueue)
	// Rebuilding the Info would drop the flavor scan progress an earlier cycle recorded, so
	// carry it over. Any update to the Workload lands here, and on a busy cluster those
	// arrive constantly, which would otherwise send the scan back to the first flavor every
	// time. The progress still expires on its own, since it keeps the scheduling cycle it
	// was recorded in and FlavorScanState.IsOutdated discards it once it is older than that.
	if features.Enabled(features.FlavorFungibilityPreserveScanProgress) && cq != nil {
		if tracked := cq.trackedInfo(wlKey); tracked != nil && tracked.FlavorScanState != nil &&
			tracked.FlavorScanState.MatchesSchedulingShape(wInfo.SchedulingHash) {
			wInfo.FlavorScanState = tracked.FlavorScanState.Clone()
		}
	}
	m.addWorkload(wInfo, q)

	if cq == nil {
		reportLQPendingWorkloads(m, q)
		return ErrClusterQueueDoesNotExist
	}
	cq.PushOrUpdate(wInfo)
	m.preemptionExpectations.ObservedUID(log, client.ObjectKeyFromObject(w), w.UID)
	reportLQPendingWorkloads(m, q)
	reportCQPendingWorkloads(m, cq)
	m.Broadcast()
	log.V(5).Info("Added/updated workload in queues; Broadcast successful.")
	return nil
}

// UpdateConcurrentAdmissionParentLabels records the Workload custom label values of the Parent wl, under which the pending metrics count its Variants.
// When they change, it reports the pending workloads of the queues that hold a Variant of wl.
// A Workload that is no longer a Parent loses its recorded values, as on deletion.
func (m *Manager) UpdateConcurrentAdmissionParentLabels(wl *kueue.Workload) {
	if !features.Enabled(features.ConcurrentAdmission) || !m.customLabels.KindConfigured(config.SourceKindWorkload) {
		return
	}
	if !concurrentadmission.IsParent(wl) {
		// Disabling ConcurrentAdmission for a ClusterQueue removes the Parent marker before it deletes the Variants.
		// Until then the Variants count like those of a deleted Parent, so a later label change of the former Parent does not apply to them.
		// The read-locked lookup keeps the updates of every other Workload off the write lock.
		key := workload.Key(wl)
		if _, known := m.parentLabels.get(key); !known || !m.parentLabels.delete(key) {
			return
		}
		m.Lock()
		defer m.Unlock()
		m.reportParentQueues(key)
		return
	}
	// parentLabels has its own lock, so an update that leaves the label values unchanged, such as a status update, does not take the manager lock.
	// Storing before the manager lock is safe: every recount reads the stored values and replaces what the Parent was counted under,
	// so a recount that runs in between already uses the new values, and the one below repeats it.
	if !m.parentLabels.store(m.customLabels, wl) {
		return
	}
	m.Lock()
	defer m.Unlock()
	m.reportParentQueues(workload.Key(wl))
}

// reportParentQueues recounts the Parent key after its label values changed, and reports the pending workloads, in the LocalQueues of its Variants and their ClusterQueues.
// A deleted LocalQueue, and a ClusterQueue that counts no pending Variant of the Parent, are skipped, so the first sight of a Parent only recounts the Variants seen before it, as after a restart.
// Must be called with the lock held.
func (m *Manager) reportParentQueues(key workload.Reference) {
	queues := sets.New[queue.LocalQueueReference]()
	for variant := range m.variantsOfParent[key] {
		queues.Insert(m.workloadAssignedQueues[variant])
	}
	for lqRef := range queues {
		// A Variant stays assigned to its LocalQueue after the LocalQueue is deleted.
		q := m.localQueues[lqRef]
		if q == nil {
			continue
		}
		cq := m.hm.ClusterQueue(q.ClusterQueue)
		if cq == nil {
			// A LocalQueue whose ClusterQueue does not exist yet reports from its own items.
			if q.variantsPerParent[key] != 0 {
				reportLQPendingWorkloads(m, q)
			}
			continue
		}
		// The ClusterQueue counts the inflight Variants too, which may have left the LocalQueue items.
		if !cq.hasPendingVariantsOf(key) {
			continue
		}
		cq.refreshParent(key, lqRef)
		reportCQPendingWorkloads(m, cq)
		reportLQPendingWorkloads(m, q)
	}
}

// RequeueWorkload requeues the workload ensuring that the queue and the
// workload still exist in the client cache and not admitted. It won't
// requeue if the workload is already in the queue (possible if the workload was updated).
// Either way the workload is no longer inflight in the ClusterQueue it was popped from.
// The quotaReservedReason parameter represents the WorkloadQuotaReserved condition reason
// computed by the scheduler during this cycle. It must be passed explicitly because info.Obj
// has not yet been patched with the updated condition when RequeueWorkload is called.
func (m *Manager) RequeueWorkload(ctx context.Context, info *workload.Info, reason RequeueReason, quotaReservedReason QuotaReservedReason) bool {
	requeued, draWorkload := m.requeueWorkloadLocked(ctx, info, reason, quotaReservedReason)
	if draWorkload != nil {
		m.draReconcileChannel <- event.TypedGenericEvent[*kueue.Workload]{Object: draWorkload}
		ctrl.LoggerFrom(ctx).V(4).Info("Sent DRA workload to reconcile channel due to a generation change while inflight",
			"workload", klog.KObj(draWorkload), "generation", draWorkload.Generation)
	}
	return requeued
}

// requeueWorkloadLocked requeues the workload, or returns it for the workload
// controller when its quota charges can no longer describe it.
func (m *Manager) requeueWorkloadLocked(ctx context.Context, info *workload.Info, reason RequeueReason, quotaReservedReason QuotaReservedReason) (bool, *kueue.Workload) {
	m.Lock()
	defer m.Unlock()

	log := ctrl.LoggerFrom(ctx)
	wlKey := workload.Key(info.Obj)

	// The scheduler is giving this workload back. End its checkout first,
	// unconditionally, so every branch below starts from the same state: the
	// queue will accept this workload again. End it while we still remember
	// which queue it was borrowed from; info.Update below forgets that.
	m.forgetInflight(info.ClusterQueue, wlKey)

	var w kueue.Workload
	// Always get the newest workload to avoid requeuing the out-of-date obj.
	err := m.client.Get(ctx, client.ObjectKeyFromObject(info.Obj), &w)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			// The client is cached, so NotFound is the only expected error.
			log.Error(err, "Failed to get the workload to requeue", "workload", klog.KObj(info.Obj))
		}
		return false, nil
	}
	// An inadmissible workload may still have a pending second-pass request.
	if !workload.IsAdmissible(&w) {
		return false, nil
	}

	qKey := queue.KeyFromWorkload(&w)
	if assignedQueue, ok := m.workloadAssignedQueues[wlKey]; ok && assignedQueue != qKey {
		// The workload changed LocalQueue while it was checked out. No reconcile
		// follows this requeue, so its unadmitted record has to be rebuilt under
		// the new queue here.
		m.deleteAndForgetWorkloadWithoutLock(log, wlKey)
		if features.Enabled(features.UnadmittedWorkloadsObservability) {
			m.updateUnadmittedWorkloadWithoutLock(log, &w)
		}
	}
	// The workload became a Parent while it was checked out, for example by
	// moving to a LocalQueue with ConcurrentAdmission. Only its Variants are queued.
	if m.IsConcurrentAdmissionParentWithoutLock(&w) {
		return false, nil
	}

	q := m.localQueues[qKey]
	if q == nil {
		return false, nil
	}
	fresh := workload.NewInfoFromClient(ctx, m.client, &w, m.workloadInfoOptions...)
	options := append(slices.Clone(m.workloadInfoOptions), workload.WithEffectivePodSpecs(fresh.EffectivePodSpecs))
	draRequestsRefreshed := false
	if dra.NeedsDRAReconcile(fresh, m.draBackedResources) {
		// DRA quota charges are resolved by the workload controller and cannot be
		// rebuilt here, because the spec carries resourceClaims rather than the quota
		// keys they translate to. Charges preprocessed for an older generation would
		// admit the workload against a shape nobody asked for, so hand it back and let
		// the controller recompute them. A matching generation is weaker than it looks
		// for extended resources, where a DeviceClass change moves the charge with
		// metadata.generation untouched; the reconcile that follows such a change
		// re-pushes the workload with the current charges.
		if features.Enabled(features.KueueDRAIntegration) && info.Obj.Generation != w.Generation {
			return false, w.DeepCopy()
		}
		// AddOrUpdateWorkload updates the LocalQueue's copy even while the
		// ClusterQueue keeps the workload checked out. DRA preprocessing can
		// therefore refresh TotalRequests during the checkout without changing
		// metadata.generation (for example, after a DeviceClass update). Keep
		// those newer charges when putting the checked-out Info back in the queue.
		if queuedInfo := q.items[wlKey]; queuedInfo != nil && queuedInfo != info {
			draRequestsRefreshed = draRequestsChanged(info, queuedInfo)
			info.TotalRequests = queuedInfo.TotalRequests
			info.SchedulingHash = ""
		}
		options = append(options, workload.WithPreserveTotalRequests())
	}
	// Check before info.Update overwrites info.Obj. Holding m.Lock() across Get
	// and requeue serializes this with AddOrUpdateWorkload so a status change
	// right after Get is still handled by PushOrUpdate. Unlike spec updates,
	// status updates do not bump metadata.generation, so PushOrUpdate cannot
	// detect them via LastEvaluatedGeneration if the update arrived while inflight.
	statusChanged := admissibilityStatusChanged(info.Obj, &w)
	info.Update(log, &w, options...)
	m.addWorkload(info, q)

	cq := m.hm.ClusterQueue(q.ClusterQueue)
	if cq == nil {
		reportLQPendingWorkloads(m, q)
		return false, nil
	}

	var requeueImmediate bool
	if reason != RequeueReasonNamespaceMismatch {
		requeueImmediate = draRequestsRefreshed || statusChanged
	}
	var added bool
	if requeueImmediate {
		added = cq.requeueIfNotPresent(log, info, true /* immediate */, reason, quotaReservedReason)
	} else {
		added = cq.RequeueIfNotPresent(ctx, info, reason, quotaReservedReason)
	}
	reportCQPendingWorkloads(m, cq)
	reportLQPendingWorkloads(m, q)
	if added {
		m.Broadcast()
	}
	return added, nil
}

// forgetInflight releases the claim that Pop took on a workload in the given
// ClusterQueue. Must be called with the lock held.
func (m *Manager) forgetInflight(cqName kueue.ClusterQueueReference, key workload.Reference) {
	if cq := m.hm.ClusterQueue(cqName); cq != nil {
		cq.forgetInflight(key)
		reportCQPendingWorkloads(m, cq)
	}
	// Releasing an inflight claim also changes the LocalQueue pending count.
	if q := m.localQueues[m.workloadAssignedQueues[key]]; q != nil {
		reportLQPendingWorkloads(m, q)
	}
}

// Delete the workload from queue or cluster queue.
// Does not remove the queue assignment caching.
func (m *Manager) DeleteWorkload(log logr.Logger, wlKey workload.Reference) {
	m.Lock()
	defer m.Unlock()
	m.deleteWorkloadWithoutLock(log, wlKey)
}

// Deletes the workload from assigned queue and purges the assigment caching.
// Uses a lock to ensure operation safety.
func (m *Manager) DeleteAndForgetWorkload(log logr.Logger, wlKey workload.Reference) {
	m.Lock()
	defer m.Unlock()
	m.deleteAndForgetWorkloadWithoutLock(log, wlKey)
	// Only a deleted Parent forgets its label values, not one that moved to another LocalQueue.
	// A Parent is not queued, so the deletion above reports at most the queue it is assigned to, and before its label values are forgotten.
	// The queues that count its Variants are reported here.
	if m.parentLabels.delete(wlKey) {
		m.reportParentQueues(wlKey)
	}
}

// Deletes the workload from local/cluster queue and purges queue assignment caching.
func (m *Manager) deleteAndForgetWorkloadWithoutLock(log logr.Logger, wlKey workload.Reference) {
	m.deleteWorkloadWithoutLock(log, wlKey)
	delete(m.workloadAssignedQueues, wlKey)
	m.unindexVariant(wlKey)
	m.deleteFinishedWorkloadWithoutLock(wlKey)
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		m.removeUnadmittedWorkloadWithoutLock(log, wlKey)
	}
}

func (m *Manager) addWorkload(wlInfo *workload.Info, q *LocalQueue) {
	m.assignWorkload(wlInfo.Obj, q.Key)
	q.AddOrUpdate(wlInfo)
}

func (m *Manager) assignWorkload(wl *kueue.Workload, qKey queue.LocalQueueReference) {
	wlKey := workload.Key(wl)
	m.workloadAssignedQueues[wlKey] = qKey
	m.indexVariant(wlKey, wl)
}

// indexVariant indexes wl under its Parent when wl is a ConcurrentAdmission Variant.
// A Variant stays indexed under the Parents it had before, until it is forgotten.
// Its ClusterQueue keeps a checked out copy as it was popped, so it can still count the Variant under an earlier Parent after its owner reference changed.
// Must be called with the lock held.
func (m *Manager) indexVariant(wlKey workload.Reference, wl *kueue.Workload) {
	if !m.customLabels.KindConfigured(config.SourceKindWorkload) {
		return
	}
	parent := parentKeyOfVariant(wl)
	if parent == "" || slices.Contains(m.parentsOfVariant[wlKey], parent) {
		return
	}
	m.parentsOfVariant[wlKey] = append(m.parentsOfVariant[wlKey], parent)
	if m.variantsOfParent[parent] == nil {
		m.variantsOfParent[parent] = sets.New[workload.Reference]()
	}
	m.variantsOfParent[parent].Insert(wlKey)
}

// unindexVariant removes wlKey from the index, and does nothing when wlKey is not indexed.
// Must be called with the lock held.
func (m *Manager) unindexVariant(wlKey workload.Reference) {
	for _, parent := range m.parentsOfVariant[wlKey] {
		m.variantsOfParent[parent].Delete(wlKey)
		if m.variantsOfParent[parent].Len() == 0 {
			delete(m.variantsOfParent, parent)
		}
	}
	delete(m.parentsOfVariant, wlKey)
}

func (m *Manager) deleteWorkloadWithoutLock(log logr.Logger, wlKey workload.Reference) {
	qKey := m.workloadAssignedQueues[wlKey]
	q := m.localQueues[qKey]
	if q == nil {
		return
	}
	q.delete(wlKey)

	cq := m.hm.ClusterQueue(q.ClusterQueue)
	if cq != nil {
		cq.Delete(log, wlKey)
		reportCQPendingWorkloads(m, cq)
	}
	reportLQPendingWorkloads(m, q)

	m.DeleteSecondPassWithoutLock(wlKey)
}

// QueueAssociatedInadmissibleWorkloadsAfter requeues into the heaps all
// previously inadmissible workloads in the same ClusterQueue and cohort (if
// they exist) as the provided admitted workload to the heaps.
// An optional action can be executed at the beginning of the function,
// while holding the lock, to provide atomicity with the operations in the
// queues.
func (m *Manager) QueueAssociatedInadmissibleWorkloadsAfter(ctx context.Context, wlKey workload.Reference, action func()) {
	m.Lock()
	defer m.Unlock()
	if action != nil {
		action()
	}

	qKey, ok := m.workloadAssignedQueues[wlKey]
	if !ok {
		return
	}
	q := m.localQueues[qKey]
	if q == nil {
		return
	}
	cq := m.hm.ClusterQueue(q.ClusterQueue)
	if cq == nil {
		return
	}

	notifyRetryInadmissibleWithoutLock(m, sets.New(cq.name))
}

// CleanUpOnContext tracks the context. When closed, it wakes routines waiting
// on elements to be available. It should be called before doing any calls to
// Heads.
func (m *Manager) CleanUpOnContext(ctx context.Context) {
	<-ctx.Done()
	// Hold the same lock used by cond.Wait to avoid lost wakeups between
	// checking ctx.Done() in Heads and entering Wait.
	m.Lock()
	defer m.Unlock()
	m.Broadcast()
}

// Head represents the head of a queue.
type Head struct {
	workload.Info
	IsPreemptor bool
}

func newHead(wInfo workload.Info, cq *ClusterQueue) Head {
	head := Head{Info: wInfo}
	if cq != nil {
		head.ClusterQueue = cq.GetName()
		head.IsPreemptor = cq.IsPreemptor(&head.Info)
	}
	return head
}

// Heads returns the heads of the queues, along with their associated ClusterQueue.
// It blocks if the queues empty until they have elements or the context terminates.
func (m *Manager) Heads(ctx context.Context) []Head {
	m.Lock()
	defer m.Unlock()
	log := ctrl.LoggerFrom(ctx)
	for {
		workloads := m.heads()
		log.V(3).Info("Obtained ClusterQueue heads", "count", len(workloads))
		if len(workloads) != 0 {
			return workloads
		}
		select {
		case <-ctx.Done():
			return nil
		default:
			m.cond.Wait()
		}
	}
}

// heads returns the heads of the queues and ready second-pass workloads.
// Keep the ready-work sources in sync with HasReadyHeadsForTest.
func (m *Manager) heads() []Head {
	var heads []Head
	for _, wInfo := range m.secondPassQueue.takeAllReady() {
		heads = append(heads, newHead(wInfo, m.getClusterQueueLockless(wInfo.ClusterQueue)))
	}
	for cqName, cq := range m.hm.ClusterQueues() {
		// Cache might be nil in tests, if cache is nil, we'll skip the check.
		if m.statusChecker != nil && !m.statusChecker.ClusterQueueActive(cqName) {
			continue
		}
		if h := m.takePopped(cq, cq.Pop()); h != nil {
			heads = append(heads, *h)
		}
	}
	return heads
}

// takePopped completes a checkout. Popping only takes the workload off the
// ClusterQueue's heap; its LocalQueue keeps a copy, and that copy is what seeds
// a heap when a ClusterQueue is added or a LocalQueue is repointed at another
// one. Those heaps know nothing about this checkout, so drop the LocalQueue's
// copy here, then hand the workload to the scheduler as a Head.
func (m *Manager) takePopped(cq *ClusterQueue, wl *workload.Info) *Head {
	reportCQPendingWorkloads(m, cq)
	if wl == nil {
		return nil
	}
	head := newHead(*wl, cq)
	wlKey := workload.Key(wl.Obj)
	if q := m.localQueues[m.workloadAssignedQueues[wlKey]]; q != nil {
		q.delete(wlKey)
		reportLQPendingWorkloads(m, q)
	}
	return &head
}

// PopFrom checks out the head of the given ClusterQueue for the scheduling
// cycle already in progress (fair sharing refill). Like a Head, the caller must
// end the checkout before the cycle ends.
func (m *Manager) PopFrom(cqName kueue.ClusterQueueReference) *Head {
	m.Lock()
	defer m.Unlock()
	cq := m.activeCQByName(cqName)
	if cq == nil {
		return nil
	}
	return m.takePopped(cq, cq.PopMidCycle())
}

// HasQueuedWorkloads reports whether the ClusterQueue can still hand the running
// cycle another workload. Unlike the pending counts, it ignores workloads that
// are already checked out or waiting as inadmissible.
func (m *Manager) HasQueuedWorkloads(cqName kueue.ClusterQueueReference) bool {
	m.RLock()
	defer m.RUnlock()
	cq := m.activeCQByName(cqName)
	return cq != nil && cq.hasQueuedWorkloads()
}

// activeCQByName finds a ClusterQueue that may still contribute workloads to a
// scheduling cycle. Must be called with the lock held.
func (m *Manager) activeCQByName(cqName kueue.ClusterQueueReference) *ClusterQueue {
	cq := m.hm.ClusterQueue(cqName)
	if cq == nil {
		return nil
	}
	// Cache might be nil in tests, if cache is nil, we'll skip the check.
	if m.statusChecker != nil && !m.statusChecker.ClusterQueueActive(cqName) {
		return nil
	}
	return cq
}

// ForgetInflight ends a scheduler checkout by walking away: the scheduler took
// this workload but found nothing to do with it, so the checkout ends without
// the workload being requeued or deleted. This happens when a popped workload
// turns out to be already accounted in the scheduler cache.
func (m *Manager) ForgetInflight(cqName kueue.ClusterQueueReference, key workload.Reference) {
	m.Lock()
	defer m.Unlock()
	m.forgetInflight(cqName, key)
}

func (m *Manager) Broadcast() {
	m.cond.Broadcast()
}

func (m *Manager) GetClusterQueueNames() []kueue.ClusterQueueReference {
	m.RLock()
	defer m.RUnlock()
	return m.hm.ClusterQueuesNames()
}

func (m *Manager) getClusterQueue(cqName kueue.ClusterQueueReference) *ClusterQueue {
	m.RLock()
	defer m.RUnlock()
	return m.getClusterQueueLockless(cqName)
}

func (m *Manager) getClusterQueueLockless(cqName kueue.ClusterQueueReference) *ClusterQueue {
	return m.hm.ClusterQueue(cqName)
}

func (m *Manager) PendingWorkloadsInfo(cqName kueue.ClusterQueueReference) []*workload.Info {
	cq := m.getClusterQueue(cqName)
	if cq == nil {
		return nil
	}
	return cq.Snapshot()
}

// ClusterQueueFromLocalQueue returns ClusterQueue name and whether it's found,
// given a QueueKey(namespace/localQueueName) as the parameter
func (m *Manager) ClusterQueueFromLocalQueue(localQueueKey queue.LocalQueueReference) (kueue.ClusterQueueReference, bool) {
	m.RLock()
	defer m.RUnlock()
	if lq, ok := m.localQueues[localQueueKey]; ok {
		return lq.ClusterQueue, true
	}
	return "", false
}

// DeleteSecondPassWithoutLock deletes the pending workload from the second
// pass queue. The caller must hold the manager lock.
func (m *Manager) DeleteSecondPassWithoutLock(wlKey workload.Reference) {
	m.secondPassQueue.deleteByKey(wlKey)
}

// QueueSecondPassIfNeeded queues for the second pass of scheduling with exponential
// delay. The pass re-reads the live Workload when the delay elapses.
// On true, the second-pass queue owns the Workload, which still holds its quota
// reservation, so the caller must neither requeue it nor release that reservation.
func (m *Manager) QueueSecondPassIfNeeded(ctx context.Context, w *kueue.Workload, iteration int) bool {
	log := ctrl.LoggerFrom(ctx)
	wlKey := workload.Key(w)
	if workload.NeedsSecondPass(w) {
		if !m.secondPassQueue.prequeueIfAbsent(w) {
			return true
		}
		iteration++
		delay := m.secondPassQueue.nextDelay(iteration)
		log.V(3).Info("Workload pre-queued for second pass (with backoff)", "workload", klog.KObj(w), "delay", delay)
		nsName := client.ObjectKeyFromObject(w)
		// Callers pass the controller or scheduler lifetime, which also owns delayed reads.
		m.clock.AfterFunc(delay, func() {
			m.queueSecondPass(ctx, nsName, iteration)
		})
		return true
	} else if iteration > 0 {
		// Remove the workload from the second-pass queue only after at least one
		// retry iteration, to avoid canceling the initial backoff window.
		// See https://github.com/kubernetes-sigs/kueue/issues/8357.
		log.V(3).Info("Workload removed from second pass queue", "workload", klog.KObj(w))
		m.secondPassQueue.deleteByKey(wlKey)
	}
	return false
}

// queueSecondPass re-reads the live Workload by key and queues it for a second pass if it still needs one.
func (m *Manager) queueSecondPass(ctx context.Context, nsName client.ObjectKey, iteration int) {
	m.Lock()
	defer m.Unlock()
	// A request that finds a pass pending leaves ownership to it, so the pass must
	// see that request's update. The informer stores updates before calling
	// handlers, so holding the queue lock until the decision guarantees this.
	m.secondPassQueue.Lock()
	defer m.secondPassQueue.Unlock()

	log := ctrl.LoggerFrom(ctx)
	wlKey := workload.NewReference(nsName.Namespace, nsName.Name)
	var w kueue.Workload
	// Re-read the live object; the request-time snapshot may be healed or deleted.
	if err := m.client.Get(ctx, nsName, &w); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(3).Info("Workload not found when queuing for second pass; dropping the request", "workload", klog.KRef(nsName.Namespace, nsName.Name))
			m.secondPassQueue.deleteByKeyLocked(wlKey)
			return
		}
		if ctx.Err() != nil {
			m.secondPassQueue.deleteByKeyLocked(wlKey)
			return
		}
		// Keep ownership of the pass: a transient read error retries after backoff.
		log.Error(err, "Failed to re-read workload for second pass; will retry", "workload", klog.KRef(nsName.Namespace, nsName.Name))
		m.retrySecondPassRead(ctx, nsName, iteration+1)
		return
	}
	wInfo := workload.NewInfoFromClient(ctx, m.client, &w, m.workloadInfoOptions...)
	wInfo.SecondPassIteration = iteration
	if m.secondPassQueue.queueLocked(wInfo) {
		log.V(3).Info("Workload queued for second pass of scheduling", "workload", klog.KObj(&w))
		m.Broadcast()
	}
}

// retrySecondPassRead re-arms a delayed second pass after a transient re-read failure.
func (m *Manager) retrySecondPassRead(ctx context.Context, nsName client.ObjectKey, iteration int) {
	delay := m.secondPassQueue.nextDelay(iteration)
	// Clock callbacks may not support registering a timer from inside a callback.
	go m.clock.AfterFunc(delay, func() {
		m.queueSecondPass(ctx, nsName, iteration)
	})
}

func (m *Manager) resyncClusterQueueGaugeMetricsLocked(cq *ClusterQueue) {
	if cq == nil {
		return
	}
	reportCQPendingWorkloads(m, cq)
	reportCQFinishedWorkloads(cq, m.roleTracker, m.customLabels)
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		m.resyncUnadmittedWorkloadsMetricsLocked(cq.name)
	}
}

func (m *Manager) ResyncClusterQueueGaugeMetrics(cqName kueue.ClusterQueueReference) {
	m.RLock()
	defer m.RUnlock()
	m.resyncClusterQueueGaugeMetricsLocked(m.hm.ClusterQueue(cqName))
}

func (m *Manager) resyncLocalQueueGaugeMetricsLocked(lq *LocalQueue) {
	if lq == nil {
		return
	}
	reportLQPendingWorkloads(m, lq)
	reportLQFinishedWorkloads(m, lq)
	if features.Enabled(features.UnadmittedWorkloadsObservability) && m.lqMetrics.IsEnabled() {
		m.resyncLocalQueueUnadmittedWorkloadsMetricsLocked(lq.Key)
	}
}

func (m *Manager) resyncUnadmittedWorkloadsMetricsLocked(cqName kueue.ClusterQueueReference) {
	m.unadmittedWorkloads.resyncCQMetrics(cqName, m)
}

func (m *Manager) resyncLocalQueueUnadmittedWorkloadsMetricsLocked(lqRef queue.LocalQueueReference) {
	m.unadmittedWorkloads.resyncLQMetrics(lqRef, m)
}

func (m *Manager) ResyncLocalQueueGaugeMetrics(lqRef queue.LocalQueueReference) {
	m.RLock()
	defer m.RUnlock()
	m.resyncLocalQueueGaugeMetricsLocked(m.localQueues[lqRef])
}

// ResyncGaugeMetrics re-reports pending and finished workload gauge metrics.
func (m *Manager) ResyncGaugeMetrics() {
	m.RLock()
	defer m.RUnlock()
	for _, cq := range m.hm.ClusterQueues() {
		m.resyncClusterQueueGaugeMetricsLocked(cq)
	}
	if m.lqMetrics.IsEnabled() {
		for _, lq := range m.localQueues {
			m.resyncLocalQueueGaugeMetricsLocked(lq)
		}
	}
}

type WorkloadUpdateWatcher interface {
	NotifyWorkloadUpdate(oldWl, newWl *kueue.Workload)
}

func (m *Manager) NotifyWorkloadUpdateWatchers(oldWorkload, newWorkload *kueue.Workload) {
	for _, watcher := range m.workloadUpdateWatchers {
		watcher.NotifyWorkloadUpdate(oldWorkload, newWorkload)
	}
}

func (m *Manager) AddWorkloadUpdateWatcher(watcher WorkloadUpdateWatcher) {
	m.workloadUpdateWatchers = append(m.workloadUpdateWatchers, watcher)
}

func (m *Manager) UpdateUnadmittedWorkload(log logr.Logger, wl *kueue.Workload) {
	m.RLock()
	defer m.RUnlock()
	m.updateUnadmittedWorkloadWithoutLock(log, wl)
}

func (m *Manager) updateUnadmittedWorkloadWithoutLock(log logr.Logger, wl *kueue.Workload) {
	cqName, _ := m.ClusterQueueNameForWorkloadWithoutLock(wl)
	m.unadmittedWorkloads.update(log, wl, cqName, m)
}

func (m *Manager) RemoveUnadmittedWorkload(log logr.Logger, wlKey workload.Reference) {
	m.RLock()
	defer m.RUnlock()
	m.removeUnadmittedWorkloadWithoutLock(log, wlKey)
}

func (m *Manager) removeUnadmittedWorkloadWithoutLock(log logr.Logger, wlKey workload.Reference) {
	m.unadmittedWorkloads.remove(log, wlKey, m)
}

func (m *Manager) LocalQueueExists(lqRef queue.LocalQueueReference) bool {
	m.RLock()
	defer m.RUnlock()
	return m.LocalQueueExistsWithoutLock(lqRef)
}

func (m *Manager) LocalQueueExistsWithoutLock(lqRef queue.LocalQueueReference) bool {
	_, ok := m.localQueues[lqRef]
	return ok
}
