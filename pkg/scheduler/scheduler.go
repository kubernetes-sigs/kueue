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
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/assignment"
	"sigs.k8s.io/kueue/pkg/scheduler/assignment/plannerfactory"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/fairsharing"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/limits"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	"sigs.k8s.io/kueue/pkg/util/api"
	cmputil "sigs.k8s.io/kueue/pkg/util/cmp"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	"sigs.k8s.io/kueue/pkg/util/priority"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/util/wait"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	errCouldNotAdmitWL = "Could not admit Workload and assign flavors in apiserver"
)

var (
	realClock                   = clock.RealClock{}
	errAdmissionSnapshotChanged = errors.New("workload changed before first-pass admission")
	plannersWithDevicesSupport  = sets.New(kueue.KueueNative, kueue.KubeSchedulerShallowIntegration)
)

type Scheduler struct {
	queues                              *qcache.Manager
	cache                               *schdcache.Cache
	client                              client.Client
	admissionReader                     client.Reader
	recorder                            events.EventRecorder
	admissionRoutineWrapper             routine.Wrapper
	preemptor                           *preemption.Preemptor
	workloadOrdering                    workload.Ordering
	fairSharing                         *config.FairSharing
	admissionFairSharing                *config.AdmissionFairSharing
	quotaCheckStrategy                  config.QuotaCheckStrategy
	clock                               clock.Clock
	roleTracker                         *roletracker.RoleTracker
	customLabels                        *metrics.CustomLabels
	resourceFormatter                   *resources.ResourceFormatter
	refillBudget                        int
	failedTASReplacementRecoveryTimeout time.Duration

	// schedulingCycle identifies the number of scheduling
	// attempts since the last restart.
	schedulingCycle int64
}

type options struct {
	admissionReader                     client.Reader
	podsReadyRequeuingTimestamp         config.RequeuingTimestamp
	fairSharing                         *config.FairSharing
	admissionFairSharing                *config.AdmissionFairSharing
	quotaCheckStrategy                  config.QuotaCheckStrategy
	clock                               clock.Clock
	roleTracker                         *roletracker.RoleTracker
	preemptionExpectations              *expectations.Store
	preemptionLimitTracker              *limits.PreemptionLimitTracker
	customLabels                        *metrics.CustomLabels
	resourceFormatter                   *resources.ResourceFormatter
	refillBudget                        int
	failedTASReplacementRecoveryTimeout time.Duration
}

// Option configures the reconciler.
type Option func(*options)

var defaultOptions = options{
	podsReadyRequeuingTimestamp: config.EvictionTimestamp,
	clock:                       realClock,
	refillBudget:                defaultRefillBudget,
}

// WithPodsReadyRequeuingTimestamp sets the timestamp that is used for ordering
// workloads that have been requeued due to the PodsReady condition.
func WithPodsReadyRequeuingTimestamp(ts config.RequeuingTimestamp) Option {
	return func(o *options) {
		o.podsReadyRequeuingTimestamp = ts
	}
}

func WithFairSharing(fs *config.FairSharing) Option {
	return func(o *options) {
		if fs != nil {
			o.fairSharing = fs
		}
	}
}

func WithAdmissionFairSharing(afs *config.AdmissionFairSharing) Option {
	return func(o *options) {
		o.admissionFairSharing = afs
	}
}

func WithClock(_ testing.TB, c clock.Clock) Option {
	return func(o *options) {
		o.clock = c
	}
}

// WithRoleTracker sets the role tracker for HA logging.
func WithRoleTracker(tracker *roletracker.RoleTracker) Option {
	return func(o *options) {
		o.roleTracker = tracker
	}
}

// WithPreemptionExpectations sets the store for tracking in-flight preemptions.
func WithPreemptionExpectations(store *expectations.Store) Option {
	return func(o *options) {
		o.preemptionExpectations = store
	}
}

// WithPreemptionLimitTracker sets the tracker for recording confirmed configurable preemptions.
// It is required when the ConfigurablePreemptionLimits feature gate is enabled, and nil otherwise.
func WithPreemptionLimitTracker(tracker *limits.PreemptionLimitTracker) Option {
	return func(o *options) {
		o.preemptionLimitTracker = tracker
	}
}

// WithCustomLabels sets the custom labels for metrics.
func WithCustomLabels(cl *metrics.CustomLabels) Option {
	return func(o *options) {
		o.customLabels = cl
	}
}

func WithQuotaCheckStrategy(qcs config.QuotaCheckStrategy) Option {
	return func(o *options) {
		o.quotaCheckStrategy = qcs
	}
}

// WithResourceFormatter sets the formatter used for resource quantities reported by the scheduler.
func WithResourceFormatter(formatter *resources.ResourceFormatter) Option {
	return func(o *options) {
		o.resourceFormatter = formatter
	}
}

// WithRefillBudget sets the per-cycle cap on the workloads refill may pop.
func WithRefillBudget(budget int) Option {
	return func(o *options) {
		o.refillBudget = budget
	}
}

// WithFailedTASReplacementRecoveryTimeout sets the recovery timeout that
// bounds deferral of a failed TAS replacement. A nil or non-positive timeout
// disables deferral so the scheduler falls back to fail-fast eviction.
func WithFailedTASReplacementRecoveryTimeout(timeout *time.Duration) Option {
	return func(o *options) {
		if timeout != nil {
			o.failedTASReplacementRecoveryTimeout = *timeout
		}
	}
}

// WithAdmissionReader sets the uncached reader used to refresh conflicting
// first-pass admission writes. It defaults to the scheduler client.
func WithAdmissionReader(reader client.Reader) Option {
	return func(o *options) {
		o.admissionReader = reader
	}
}

func New(queues *qcache.Manager, cache *schdcache.Cache, cl client.Client, recorder events.EventRecorder, opts ...Option) *Scheduler {
	options := defaultOptions
	for _, opt := range opts {
		opt(&options)
	}
	if options.admissionReader == nil {
		options.admissionReader = cl
	}
	if options.resourceFormatter == nil {
		options.resourceFormatter = resources.NewResourceFormatter()
	}
	wo := workload.Ordering{
		PodsReadyRequeuingTimestamp: options.podsReadyRequeuingTimestamp,
	}
	s := &Scheduler{
		fairSharing:     options.fairSharing,
		queues:          queues,
		cache:           cache,
		client:          cl,
		admissionReader: options.admissionReader,
		recorder:        recorder,
		preemptor: preemption.New(
			cl,
			wo,
			recorder,
			options.fairSharing,
			afs.Enabled(options.admissionFairSharing),
			options.clock,
			options.roleTracker,
			options.preemptionExpectations,
			options.customLabels,
			options.preemptionLimitTracker,
		),
		admissionRoutineWrapper:             routine.DefaultWrapper,
		workloadOrdering:                    wo,
		clock:                               options.clock,
		admissionFairSharing:                options.admissionFairSharing,
		quotaCheckStrategy:                  options.quotaCheckStrategy,
		roleTracker:                         options.roleTracker,
		customLabels:                        options.customLabels,
		resourceFormatter:                   options.resourceFormatter,
		refillBudget:                        options.refillBudget,
		failedTASReplacementRecoveryTimeout: options.failedTASReplacementRecoveryTimeout,
	}
	return s
}

// Start implements the Runnable interface to run scheduler as a controller.
// The scheduling loop does not start until the event handlers that fill the
// cache have processed their informers' initial lists, so the first cycle
// sees every ClusterQueue, Cohort, ResourceFlavor, Topology, and admitted
// Workload that existed at startup. On a replica that was already running as
// a follower those handlers synced long before it took the lease, so there
// is no wait.
func (s *Scheduler) Start(ctx context.Context) error {
	log := ctrl.LoggerFrom(ctx).WithName("scheduler")
	ctx = ctrl.LoggerInto(ctx, log)
	start := time.Now()
	if err := s.cache.WaitForInitialSync(ctx); err != nil {
		return err
	}
	log.V(1).Info("Cache event handlers synced, starting the scheduling loop", "waited", time.Since(start))
	go wait.UntilWithBackoff(ctx, s.schedule)
	return nil
}

// NeedLeaderElection Implements LeaderElectionRunnable interface to make scheduler
// run in leader election mode
func (s *Scheduler) NeedLeaderElection() bool {
	return true
}

func (s *Scheduler) setAdmissionRoutineWrapper(wrapper routine.Wrapper) {
	s.admissionRoutineWrapper = wrapper
}

// markSkipped marks the entry as skipped for this cycle.
//
// With features.FlavorFungibilityPreserveScanProgress the flavor assignment is kept, so the next cycle
// resumes the flavor scan where this one left off rather than starting over. The contention
// skips - capacity taken by a Workload processed earlier in the cycle, or preemption targets
// claimed by another entry - are not about the flavor itself, so the recorded progress is
// still the best information available. Without the gate the assignment is cleared and the
// next cycle retries every flavor. The refill Fit-only path clears FlavorScanState regardless
// of the gate; see processEntry.
func (e *entry) markSkipped(msg string) {
	e.status = skipped
	e.inadmissibleMsg = msg
	if !features.Enabled(features.FlavorFungibilityPreserveScanProgress) {
		e.FlavorScanState = nil
	}
}

// markPreemptionGated marks the entry as gated pending preemption.
// The flavor assignment is cleared so the next cycle retries all
// flavors.
func (e *entry) markPreemptionGated(msg string) {
	e.status = preemptionGated
	e.inadmissibleMsg = msg
	e.requeueReason = qcache.RequeueReasonPreemptionGated
	e.FlavorScanState = nil
}

func (e *entry) markEvicted() {
	e.status = evicted
}

func (e *entry) markNominated() {
	e.status = nominated
}

func (e *entry) markAssumed() {
	e.status = assumed
}

// recordAssignment stores a flavor assignment, its preemption targets, and
// retains the earliest retry timestamp across in-cycle recomputations,
// appending preemption diagnostics to inadmissibleMsg.
// FlavorScanState aliases the stored assignment's FlavorScanState so it
// tracks any later mutation.
func (e *entry) recordAssignment(r assignmentResult) {
	e.assignment = r.assignment
	e.preemptionTargets = r.targets
	e.retryAt = cmputil.EarliestTime(e.retryAt, r.retryAt)
	e.inadmissibleMsg = appendBlockingLimitMessage(e.assignment.Message(), r.blockingLimit)
	e.inadmissibleMsg = appendCandidateSearchMessage(e.inadmissibleMsg, r.candidateSearchFailed)
	e.FlavorScanState = &e.assignment.FlavorScanState
}

func appendCandidateSearchMessage(msg string, searchFailed bool) string {
	if !searchFailed {
		return msg
	}
	// Workload readers may not have access to the PreemptionConfig. Log details in the preemptor.
	const diagnostic = "an error occurred while searching for preemption candidates. If the problem persists, contact your cluster administrator."
	if msg == "" {
		return diagnostic
	}
	return msg + "; " + diagnostic
}

func appendBlockingLimitMessage(msg string, blockingLimit *policy.BlockingPreemptionLimit) string {
	if blockingLimit == nil {
		return msg
	}
	if msg != "" {
		return msg + "; " + blockingLimit.Message()
	}
	return blockingLimit.Message()
}

// markPreemptionOutcome records the outcome of IssuePreemptions and
// clears the cached flavor assignment so the next cycle reconsiders
// every flavor.
func (e *entry) markPreemptionOutcome(preempted, errors int) {
	e.FlavorScanState = nil
	if preempted != 0 {
		e.inadmissibleMsg += fmt.Sprintf(". Pending the preemption of %d workload(s)", preempted)
		e.requeueReason = qcache.RequeueReasonPendingPreemption
	} else if errors > 0 {
		e.inadmissibleMsg += fmt.Sprintf(". Preempting %d workload(s) failed, will retry.", errors)
		e.requeueReason = qcache.RequeueReasonPreemptionFailed
	}
}

// mayNeedDelayedInadmissibleNotify reports whether a requeued entry could be
// parked in inadmissibleWorkloads and require a delayed retry notification.
func (e *entry) mayNeedDelayedInadmissibleNotify() bool {
	return e.requeueReason == qcache.RequeueReasonPreemptionNoCandidates ||
		e.requeueReason == qcache.RequeueReasonNoFit ||
		e.requeueReason == qcache.RequeueReasonGeneric
}

func (s *Scheduler) reportSkippedPreemptions(p map[kueue.ClusterQueueReference]int) {
	for cqName, count := range p {
		metrics.ReportAdmissionCyclePreemptionSkips(cqName, count, s.customLabels.CQGet(cqName), s.roleTracker)
	}
}

func (s *Scheduler) schedule(ctx context.Context) wait.SpeedSignal {
	s.schedulingCycle++
	log := roletracker.WithReplicaRole(ctrl.LoggerFrom(ctx), s.roleTracker).WithValues("schedulingCycle", s.schedulingCycle)
	ctx = ctrl.LoggerInto(ctx, log)
	cycleStartTime := s.clock.Now()
	log.V(3).Info("Scheduling cycle starts")
	defer func() {
		log.V(3).Info("Scheduling cycle complete", "duration", s.clock.Since(cycleStartTime))
	}()

	// 1. Get the heads from the queues, including their desired clusterQueue.
	// This operation blocks while the queues are empty.
	heads := s.queues.Heads(ctx)
	// If there are no elements, it means that the program is finishing.
	if len(heads) == 0 {
		return wait.KeepGoing
	}
	startTime := s.clock.Now()
	log.V(3).Info("Obtained heads", "headCount", len(heads), "waitDuration", startTime.Sub(cycleStartTime))

	// 2. Take a snapshot of the cache and the PreemptionLimits.
	var snapshotOpts []schdcache.SnapshotOption
	if afs.Enabled(s.admissionFairSharing) {
		snapshotOpts = append(snapshotOpts, schdcache.WithAfsUsageLedger(s.queues.AfsUsageLedger))
	}
	phaseStartTime := s.clock.Now()
	snapshot, err := s.cache.Snapshot(ctx, snapshotOpts...)
	if err != nil {
		log.Error(err, "failed to build snapshot for scheduling")
		s.requeueHeadsAfterSnapshotError(ctx, heads)
		return wait.SlowDown
	}
	logSnapshotIfVerbose(log, snapshot)
	s.preemptor.SnapshotPreemptionLimits()
	log.V(3).Info("Snapshot taken", "duration", s.clock.Since(phaseStartTime))

	// 3. Calculate requirements (resource flavors, borrowing) for admitting workloads.
	phaseStartTime = s.clock.Now()
	entries, inadmissibleEntries := s.nominate(ctx, heads, snapshot)
	log.V(3).Info("Nomination done", "entries", len(entries), "inadmissibleEntries", len(inadmissibleEntries), "duration", s.clock.Since(phaseStartTime))

	// 4. Create iterator which returns ordered entries.
	iterator := makeIterator(ctx, entries, s.workloadOrdering, fairsharing.Enabled(s.fairSharing))

	// 5. Admit entries in the iterator's order. Usage booked in the snapshot
	// by earlier entries counts against later ones.
	phaseStartTime = s.clock.Now()
	preemptedWorkloads := make(preemption.PreemptedWorkloads)
	skippedPreemptions := make(map[kueue.ClusterQueueReference]int)
	refill := s.newRefillPass(iterator, snapshot)
	for iterator.hasNext() {
		e := iterator.pop()
		s.processEntry(ctx, e, snapshot, preemptedWorkloads, skippedPreemptions)
		refill.afterEntryProcessed(ctx, e)
	}

	// 6. Requeue the heads that were not scheduled.
	result := metrics.AdmissionResultInadmissible
	for i := range entries {
		if s.finishEntry(ctx, log, &entries[i]) {
			result = metrics.AdmissionResultSuccess
		}
	}
	for _, e := range refill.refilledEntries() {
		if s.finishEntry(ctx, log, e) {
			result = metrics.AdmissionResultSuccess
		}
	}
	for i := range inadmissibleEntries {
		s.finishEntry(ctx, log, &inadmissibleEntries[i])
	}
	for _, e := range refill.refilledInadmissible() {
		s.finishEntry(ctx, log, e)
	}

	log.V(3).Info("Workload processing done", "duration", s.clock.Since(phaseStartTime))
	s.reportSkippedPreemptions(skippedPreemptions)
	metrics.AdmissionAttempt(result, s.clock.Since(startTime), s.roleTracker)
	if result != metrics.AdmissionResultSuccess {
		return wait.SlowDown
	}
	return wait.KeepGoing
}

// requeueHeadsAfterSnapshotError puts back the workloads popped by Heads, which
// nothing else does. The failure is transient, so they are requeued to be retried
// rather than parked as inadmissible; second-pass workloads return after a backoff
// step, as they do on the other failure paths of a cycle.
func (s *Scheduler) requeueHeadsAfterSnapshotError(ctx context.Context, heads []qcache.Head) {
	log := ctrl.LoggerFrom(ctx)
	for i := range heads {
		wl := &heads[i].Info
		if s.queues.QueueSecondPassIfNeeded(ctx, wl.Obj, wl.SecondPassIteration) {
			continue
		}
		if !s.queues.RequeueWorkload(ctx, wl, qcache.RequeueReasonSnapshotFailed, "") {
			log.V(3).Info("Popped head was not requeued after a failed snapshot",
				"workload", klog.KObj(wl.Obj), "clusterQueue", klog.KRef("", string(wl.ClusterQueue)))
		}
	}
}

// finishEntry concludes an entry's scheduling cycle and reports whether the
// entry counts as a successful admission attempt. Assumed and evicted entries
// need no requeue: assumed workloads are admitted, and evicted ones are
// finalized by the workload controller. Inflight claims are held only by
// workloads popped from a ClusterQueue's active heap. Evicted entries are
// admitted second-pass workloads. They are never popped, so there is no claim
// to release. All other entries are requeued.
func (s *Scheduler) finishEntry(ctx context.Context, log logr.Logger, e *entry) bool {
	logAdmissionAttemptIfVerbose(log, e)
	if e.status == assumed || e.status == evicted {
		return true
	}
	s.requeueAndUpdate(ctx, *e)
	return false
}

// processEntry runs the admission pipeline for a single entry: TAS replacement,
// preempt-mode pre-checks, fits/overlap checks, preemption issuance, pods-ready
// gating, workload-slice replacement, and admission. State (entry status,
// preempted set, skipped-preemption counters, snapshot usage) is mutated in place.
func (s *Scheduler) processEntry(
	ctx context.Context,
	e *entry,
	snapshot *schdcache.Snapshot,
	preemptedWorkloads preemption.PreemptedWorkloads,
	skippedPreemptions map[kueue.ClusterQueueReference]int,
) {
	cq := snapshot.ClusterQueue(e.ClusterQueue)
	log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(e.Obj), "clusterQueue", klog.KRef("", string(e.ClusterQueue)))
	if cq.HasParent() {
		log = log.WithValues("parentCohort", klog.KRef("", string(cq.Parent().GetName())), "rootCohort", klog.KRef("", string(cq.Parent().Root().GetName())))
	}
	ctx = ctrl.LoggerInto(ctx, log)
	log.V(3).Info("Attempting to schedule workload")

	if s.skipForAdmittedVariant(log, e, snapshot, cq) {
		return
	}

	// The assignment was computed during nomination, but it may need to be refreshed.
	// For example, TAS nominations for workloads from different CQs are computed
	// independently, making them likely to choose conflicting topology domains.
	// We may also recompute in case of overlapping preemption targets with another workload.
	// Recompute when needed so CQs considered later in the cycle don't repeatedly
	// lose to earlier CQs and starve for prolonged periods.
	fits, err := s.updateAssignmentIfNeeded(ctx, log, e, snapshot, cq, preemptedWorkloads)
	if err != nil {
		log.Error(err, "Failed to re-compute the assignment")
		return
	}
	mode := e.assignment.RepresentativeMode()

	if deferRefilledEntry(log, e, mode) {
		return
	}

	if shouldFailFastTASReplacement(e.Obj, mode) {
		if s.tryDeferFailedTASReplacement(ctx, log, e, snapshot) {
			return
		}
		s.handleFailedTASReplacement(ctx, log, e)
		return
	}

	if mode == flavorassigner.NoFit {
		e.requeueReason = qcache.RequeueReasonNoFit
		log.V(3).Info("Skipping workload as FlavorAssigner assigned NoFit mode")
		e.quotaReservedReason = e.assignment.NoFitReason
		return
	}

	if mode == flavorassigner.Preempt && s.blockPreempt(log, e, snapshot, cq) {
		return
	}

	// If the workload only fits because of other preemptions in this cycle,
	// we must wait for those preemptions to complete.
	if mode == flavorassigner.DeferredFit {
		deferUntilPreemptionsComplete(ctx, log, e, snapshot, cq)
		return
	}

	if skipOverlappingOrNoLongerFits(e, fits, mode, cq.Name, preemptedWorkloads, skippedPreemptions) {
		return
	}
	preemptedWorkloads.Insert(e.preemptionTargets)
	bookUsage(ctx, log, snapshot, cq, e)

	// Filter out the old workload slice from the preemption targets.
	// The old workload slice is initially included in the preemption targets because it is treated
	// as a preemptible target during flavor assignment. However, it should be evicted rather than preempted.
	// Note: it is valid for either or both preemptionTargets and oldWorkloadSlice to be nil.
	preemptionTargets, oldWorkloadSlice := workloadslicing.FindReplacedSliceTarget(e.Obj, e.preemptionTargets)

	if mode == flavorassigner.Preempt {
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads
		s.issuePreemptions(ctx, log, e, preemptionTargets)
		return
	}

	s.waitForPodsReadyIfNeeded(ctx, log, e)

	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsVariant(e.Obj) {
		if lessFavorableSibling := s.findAdmittedLessFavorableSibling(&e.Info, snapshot); lessFavorableSibling != nil {
			e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads
			s.issueMigration(ctx, log, e, lessFavorableSibling)
			return
		}
	}

	e.markNominated()
	if err := s.admit(ctx, e, cq, oldWorkloadSlice); err != nil {
		e.inadmissibleMsg = fmt.Sprintf("Failed to admit workload: %v", err)
	}
}

// skipForAdmittedVariant reports whether a ConcurrentAdmission variant must
// not be processed because a more favorable variant is already admitted, or a
// less favorable variant is admitted and migrating from it is not allowed.
func (s *Scheduler) skipForAdmittedVariant(log logr.Logger, e *entry, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot) bool {
	if !features.Enabled(features.ConcurrentAdmission) || !concurrentadmission.IsVariant(e.Obj) {
		return false
	}
	if moreFavorableSibling := s.findAdmittedMoreFavorableSibling(&e.Info, snapshot); moreFavorableSibling != nil {
		log.V(3).Info("Skipping workload as a more favorable variant is already admitted", "moreFavorableVariant", klog.KObj(moreFavorableSibling.Obj))
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
		e.markSkipped("A more favorable variant is already admitted")
		return true
	}
	if lessFavorableSibling := s.findAdmittedLessFavorableSibling(&e.Info, snapshot); lessFavorableSibling != nil && !s.isMigrationAllowed(cq, e, log) {
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
		return true
	}
	return false
}

// deferRefilledEntry defers a refilled entry to the next scheduling cycle
// unless its assignment mode is Fit, and reports whether it did.
//
// A refilled entry acts only on Fit: capacity reserved mid-cycle for
// workloads this cycle will not admit adds usage to the shared snapshot,
// and refill's nomination does not compensate for in-flight preemption
// victims the way fits and the recompute paths do, so any mode short of Fit
// may be an artifact of reserved rather than consumed capacity.
func deferRefilledEntry(log logr.Logger, e *entry, mode flavorassigner.FlavorAssignmentMode) bool {
	if !e.refilled || mode == flavorassigner.Fit {
		return false
	}
	msg := "Workload was evaluated mid-cycle and is deferred to the next scheduling cycle"
	// The assignment message is empty when the mode is DeferredFit.
	if detail := e.assignment.Message(); detail != "" {
		msg += ": " + detail
	}
	e.markSkipped(msg)
	e.requeueReason = qcache.RequeueReasonDeferredMidCycle
	e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForQuota
	// The scan progress was shaped by the transient reservations, so the
	// next cycle re-evaluates every flavor, as for overlapping preemptions.
	e.FlavorScanState = nil
	log.V(3).Info("Refilled workload cannot act on its assignment; deferring to the next cycle", "mode", mode)
	return true
}

// blockPreempt reports whether an entry in Preempt mode cannot issue
// preemptions, because there are no preemption candidates or its
// preemption gate is closed.
func (s *Scheduler) blockPreempt(log logr.Logger, e *entry, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot) bool {
	if len(e.preemptionTargets) == 0 {
		e.requeueReason = qcache.RequeueReasonPreemptionNoCandidates
		e.quotaReservedReason = e.assignment.BlockedPreemptionReason(cq, e.Obj)
		s.reserveCapacityForUnreclaimablePreempt(log, e, snapshot, cq)
		return true
	}
	if (features.Enabled(features.ConcurrentAdmission) || features.Enabled(features.MultiKueueOrchestratedPreemption)) && workload.HasClosedPreemptionGate(e.Obj) {
		gatedMsg := "Workload requires preemption, but it's gated"
		log.V(3).Info("Workload requires preemption, but it is gated")
		e.quotaReservedReason = kueue.PreemptionGated
		e.markPreemptionGated(gatedMsg)
		return true
	}
	return false
}

// deferUntilPreemptionsComplete keeps an entry in DeferredFit mode pending
// until the preemptions it depends on complete, and books its usage in the
// snapshot.
func deferUntilPreemptionsComplete(ctx context.Context, log logr.Logger, e *entry, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot) {
	setDeferredFitMessage(e)
	e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads
	e.requeueReason = qcache.RequeueReasonPendingPreemption
	bookUsage(ctx, log, snapshot, cq, e)
}

// setDeferredFitMessage sets the inadmissible message for an entry in
// DeferredFit mode and resets its flavor scan state when every flavor
// should be retried.
func setDeferredFitMessage(e *entry) {
	switch {
	case e.assignment.WaitingForDeallocatingDevices:
		e.inadmissibleMsg = "Workload will fit after the ResourceClaim controller deallocates the devices of Pods that are gone"
	case e.assignment.WaitingForResidualTASPods:
		e.inadmissibleMsg = "Workload will fit after bound Pods from released TAS reservations terminate or are deleted"
	case e.waitingForOverlappingPreemptions:
		e.inadmissibleMsg = "Workload has overlapping preemption targets with another workload, but will fit after these preemptions complete"
		// Retry every flavor after overlapping preemptions change the cluster
		// state. Residual waits retain progress to explore alternate flavors.
		e.FlavorScanState = nil
	case e.waitingForOtherPreemptionsBlockedByPreemptionLimits:
		e.inadmissibleMsg = "Workload's preemption targets exceed remaining preemption limits, but it will fit after earlier preemptions complete"
		e.FlavorScanState = nil
	default:
		if e.inadmissibleMsg == "" {
			e.inadmissibleMsg = "Workload will fit after earlier preemptions complete"
		}
		e.FlavorScanState = nil
	}
}

// skipOverlappingOrNoLongerFits reports whether an entry is skipped because
// its preemption targets overlap with those of another entry in this cycle,
// or because it no longer fits after processing another entry. Skipped
// preemptions are counted per ClusterQueue.
func skipOverlappingOrNoLongerFits(
	e *entry,
	fits bool,
	mode flavorassigner.FlavorAssignmentMode,
	cqName kueue.ClusterQueueReference,
	preemptedWorkloads preemption.PreemptedWorkloads,
	skippedPreemptions map[kueue.ClusterQueueReference]int,
) bool {
	// We skip multiple-preemptions per cohort if any of the targets are overlapping.
	if preemptedWorkloads.HasAny(e.preemptionTargets) {
		e.markSkipped("Workload has overlapping preemption targets with another workload")
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForQuota
		skippedPreemptions[cqName]++
		return true
	}
	if !fits {
		e.markSkipped("Workload no longer fits after processing another workload")
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForQuota
		if mode == flavorassigner.Preempt {
			skippedPreemptions[cqName]++
		}
		return true
	}
	return false
}

func shouldFailFastTASReplacement(wl *kueue.Workload, mode flavorassigner.FlavorAssignmentMode) bool {
	return features.Enabled(features.TASFailedNodeReplacementFailFast) &&
		workload.HasTopologyAssignmentWithUnhealthyNode(wl) &&
		mode != flavorassigner.Fit
}

// tryDeferFailedTASReplacement reports whether a failed TAS replacement should
// be deferred instead of fail-fast evicted. If in-flight evictions (workloads
// already marked Evicted, but still holding usage in the snapshot) may free a
// suitable placement shortly, we simulate their removal, recompute the
// assignment, and defer with PendingPreemption semantics when the replacement
// then fits. Otherwise fail-fast eviction is preserved.
func (s *Scheduler) tryDeferFailedTASReplacement(ctx context.Context, log logr.Logger, e *entry, snapshot *schdcache.Snapshot) bool {
	if !features.Enabled(features.TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions) {
		return false
	}
	if s.failedTASReplacementRecoveryTimeout <= 0 {
		return false
	}
	victims := inFlightEvictionVictims(snapshot)
	if len(victims) == 0 {
		return false
	}
	log.V(3).Info("Checking whether in-flight evictions free a suitable placement for the failed TAS replacement", "victims", len(victims))
	// To get the projected cluster state after the in-flight evictions complete,
	// simulate the removal of their workloads and their Pods. The simulation is
	// reverted below as the snapshot is shared across the scheduling cycle.
	revertRemoval := snapshot.SimulateRemovals(ctx, log, snapshot.ClusterQueue(e.ClusterQueue), victims)
	// Clear the flavor scan state so that the recomputation starts from the
	// first flavor again, mirroring updateAssignmentIfNeeded.
	e.FlavorScanState = nil
	e.NominationMapping = e.readResourceToFlavorMapping()
	result, err := s.getAssignments(ctx, log, &e.Info, snapshot)
	e.NominationMapping = nil
	revertRemoval()
	if err != nil {
		log.Error(err, "Failed to recompute the assignment for the deferred replacement check")
		return false
	}
	if result.assignment.RepresentativeMode() != flavorassigner.Fit {
		return false
	}
	e.recordAssignment(result)
	e.assignment.SetRepresentativeMode(flavorassigner.DeferredFit)
	e.inadmissibleMsg = "Workload has an unhealthy node, but will fit after in-flight evictions complete"
	e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads
	e.requeueReason = qcache.RequeueReasonPendingPreemption
	// Clear the flavor scan state to force a full re-evaluation of all flavors
	// in the next cycle, mirroring the DeferredFit branch.
	e.FlavorScanState = nil
	// Unlike the DeferredFit branch, we deliberately do not book the recomputed
	// usage in the shared snapshot. The capacity freed by the in-flight
	// evictions may already be claimed by a pending preemptor (the workload the
	// victims were preempted for); booking it would invalidate that preemptor's
	// current plan and make it pick additional preemption targets later in the
	// same cycle. Nothing is lost by not booking: until the evictions complete,
	// the victims still hold their usage, and a workload that can only fit by
	// taking them as its own preemption targets is left waiting for those
	// evictions instead of being admitted in the same cycle.
	log.V(3).Info("Deferring failed TAS replacement; waiting for in-flight evictions to free capacity")
	return true
}

// inFlightEvictionVictims returns the workloads that are marked Evicted but
// still hold usage in the snapshot, i.e. the victims of in-flight evictions
// that are expected to free capacity once they complete.
func inFlightEvictionVictims(snapshot *schdcache.Snapshot) []*workload.Info {
	var victims []*workload.Info
	for _, cq := range snapshot.ClusterQueues() {
		for _, w := range cq.Workloads {
			usage := w.Usage()
			if workload.IsEvicted(w.Obj) && (len(usage.Quota.Assigned) > 0 || len(usage.TAS) > 0) {
				victims = append(victims, w)
			}
		}
	}
	return victims
}

func (s *Scheduler) handleFailedTASReplacement(ctx context.Context, log logr.Logger, e *entry) {
	if err := s.evictWorkloadAfterFailedTASReplacement(ctx, log, e.Obj.DeepCopy()); client.IgnoreNotFound(err) != nil {
		log.Error(err, "Failed to evict workload")
		return
	}
	e.markEvicted()
}

// reserveCapacityForUnreclaimablePreempt is called when an entry needs preemption
// but has no candidate targets. If the ClusterQueue cannot always reclaim its
// nominal capacity, or if the workload is an active preemptor waiting for evictions
// to complete, we reserve up to the borrowing limit so that lower-priority
// workloads in another Cohort cannot admit before us.
func (s *Scheduler) reserveCapacityForUnreclaimablePreempt(log logr.Logger, e *entry, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot) {
	log.V(3).Info("Workload requires preemption, but there are no candidate workloads allowed for preemption", "preemption", cq.Preemption)
	if !preemption.CanAlwaysReclaim(cq) || (features.Enabled(features.PrioritizePreemptorWorkloads) && e.IsPreemptor) {
		snapshot.AddUsage(cq, resourcesToReserve(log, e, cq))
	}
}

// issueMigration evicts victim of migration to a more favorable ResourceFlavor.
func (s *Scheduler) issueMigration(ctx context.Context, log logr.Logger, e *entry, migrationVictim *workload.Info) {
	e.FlavorScanState = nil
	e.requeueReason = qcache.RequeueReasonPendingMigration
	e.inadmissibleMsg += ". Pending the migration of 1 workload(s)"
	if workload.IsEvicted(migrationVictim.Obj) {
		log.V(4).Info("Migration ongoing", "targetWorkload", klog.KObj(migrationVictim.Obj), "evictorWorkload", klog.KObj(e.Obj))
		return
	}
	log.V(4).Info("Migrating to more favorable resource flavor", "targetWorkload", klog.KObj(migrationVictim.Obj), "evictorWorkload", klog.KObj(e.Obj))
	wlCopy := migrationVictim.Obj.DeepCopy()
	message := fmt.Sprintf("Evicted to accommodate a workload (UID: %s) due to migration to more favorable resource flavor", e.Obj.UID)
	err := workload.Evict(
		ctx, s.client, s.recorder, wlCopy, kueue.WorkloadEvictedByFlavorMigration, message, "", s.clock, s.cache.RecordLocalQueueMetricsForWorkload, s.roleTracker, s.customLabels,
		workload.WithEvictLooseOnApply(), workload.WithEvictRetryOnConflict(),
	)
	if err != nil {
		log.Error(err, "Failed to evict workload for migration")
	}
}

func (s *Scheduler) issuePreemptions(ctx context.Context, log logr.Logger, e *entry, preemptionTargets []*preemption.Target) {
	preempted, errors, err := s.preemptor.IssuePreemptions(ctx, s.cache, &e.Info, preemptionTargets, e.clusterQueueSnapshot)
	if err != nil {
		log.Error(err, "Failed to preempt workloads")
	}
	e.markPreemptionOutcome(preempted, errors)
}

// waitForPodsReadyIfNeeded blocks admission until all currently admitted
// workloads are in the PodsReady condition. Active only when WaitForPodsReady
// is enabled with BlockAdmission=true.
//
// Workloads taking a second pass are exempt. They already hold a quota reservation and
// consume no new quota, so the one-at-a-time sequencing the block provides for fresh
// admissions cannot prevent anything on their behalf - the capacity is already
// committed to them and unavailable to everyone else. Worse, such a workload is itself
// among the admitted-but-not-ready workloads the block waits on, so blocking would trip
// on the very workload being evaluated and unset its own reservation - and, for a
// failed-node replacement, its admission along with it.
func (s *Scheduler) waitForPodsReadyIfNeeded(ctx context.Context, log logr.Logger, e *entry) {
	if workload.NeedsSecondPass(e.Obj) {
		return
	}
	if s.cache.PodsReadyForAllAdmittedWorkloads(log) {
		return
	}
	log.V(5).Info("Waiting for all admitted workloads to be in the PodsReady condition")
	wl := e.Obj.DeepCopy()
	if err := workloadpatching.PatchAdmissionStatus(ctx, s.client, wl, s.clock, func(wl *kueue.Workload) (bool, error) {
		reason := workload.UnadmittedWorkloadReasonWithFallback(
			kueue.WorkloadQuotaReservedReasonWaitingForPodsReady,
			//nolint:staticcheck // SA1019: intentional deprecated fallback
			kueue.WorkloadWaiting,
		)
		return workload.UnsetQuotaReservationWithCondition(wl, reason, "waiting for all admitted workloads to be in PodsReady condition", s.clock.Now()), nil
	}, workloadpatching.WithLooseOnApply(), workloadpatching.WithRetryOnConflict()); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(3).Info("Workload status not updated because it was deleted")
		} else {
			log.Error(err, "Could not update Workload status")
		}
	}
	s.cache.WaitForPodsReady(ctx)
	log.V(5).Info("Finished waiting for all admitted workloads to be in the PodsReady condition")
}

type entryStatus string

const (
	// indicates if the workload was nominated for admission.
	nominated entryStatus = "nominated"
	// indicates if the workload was skipped in this cycle.
	skipped entryStatus = "skipped"
	// indicates if the workload was preemptionGated in this cycle.
	preemptionGated entryStatus = "preemptionGated"
	// indicates if the workload was evicted in this cycle.
	evicted entryStatus = "evicted"
	// indicates if the workload was assumed to have been admitted.
	assumed entryStatus = "assumed"
	// indicates that the workload was never nominated for admission.
	notNominated entryStatus = ""
)

// entry holds requirements for a workload to be admitted by a clusterQueue.
type entry struct {
	// qcache.Head holds the workload from the API as well as resource usage
	// and flavors assigned, along with queue-specific metadata.
	qcache.Head
	assignment           flavorassigner.Assignment
	status               entryStatus
	inadmissibleMsg      string
	requeueReason        qcache.RequeueReason
	preemptionTargets    []*preemption.Target
	retryAt              *time.Time
	clusterQueueSnapshot *schdcache.ClusterQueueSnapshot
	quotaReservedReason  string
	skipStatusUpdate     bool
	// waitingForOverlappingPreemptions marks an entry deferred because its
	// recomputed assignment relies on earlier overlapping preemptions completing.
	waitingForOverlappingPreemptions bool
	// waitingForOtherPreemptionsBlockedByPreemptionLimits marks an entry deferred
	// because its planned preemption targets exceeded remaining PreemptionLimits
	// and its recomputed assignment relies on earlier in-cycle preemptions completing.
	waitingForOtherPreemptionsBlockedByPreemptionLimits bool
	// refilled marks an entry popped mid-cycle rather than nominated as a
	// ClusterQueue head; such entries are admitted only on Fit.
	refilled bool
}

// assignmentUsage is what admitting the entry adds to the snapshot while any
// slice it replaces is still counted, which is what fair sharing ranks it by.
func (e *entry) assignmentUsage(log logr.Logger) workload.Usage {
	return netUsage(log, e, e.assignment.Usage.Quota.Assigned)
}

// bookedUsage is the usage the entry takes in the cycle's snapshot. A workload
// slice replacement counts in full instead, as it already does for TAS, and the
// slice it replaces is returned so that it is taken out along with it.
func (e *entry) bookedUsage(log logr.Logger) (workload.Usage, *workload.Info) {
	usage := e.assignmentUsage(log)
	target := workloadslicing.ReplacedSliceTarget(e.Obj, e.preemptionTargets)
	if target == nil || usage.Quota.Assigned == nil {
		return usage, nil
	}
	full := usage.Quota.Assigned.Clone()
	for fr, q := range target.WorkloadInfo.ResourceUsage().Assigned {
		full[fr] = full[fr].Add(q)
	}
	usage.Quota.Assigned = full
	return usage, target.WorkloadInfo
}

func (e *entry) checkFits(log logr.Logger, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot, preemptedWorkloads preemption.PreemptedWorkloads) schdcache.FitsCheck {
	usage, _ := e.bookedUsage(log)
	return fits(snapshot, cq, &usage, preemptedWorkloads, e.preemptionTargets)
}

// checkFitsWithDevices is checkFits that, with KueueDRADeviceFeasibility on, also treats
// devices taken earlier in this cycle as a placement that no longer fits.
func (e *entry) checkFitsWithDevices(
	ctx context.Context,
	log logr.Logger,
	snapshot *schdcache.Snapshot,
	cq *schdcache.ClusterQueueSnapshot,
	preemptedWorkloads preemption.PreemptedWorkloads,
) schdcache.FitsCheck {
	fitsCheck := e.checkFits(log, snapshot, cq, preemptedWorkloads)
	if fitsCheck == schdcache.FitsCheckOk && features.Enabled(features.KueueDRADeviceFeasibility) && !e.devicesFit(ctx, log, snapshot, cq, preemptedWorkloads) {
		return schdcache.FitsCheckNoTAS
	}
	return fitsCheck
}

// bookUsage commits the entry's usage to the cycle's snapshot. For a workload
// slice replacement this completes the move from the replaced slice, which
// stays in its ClusterQueue so that another replacement of the same slice
// still conflicts with this one.
func bookUsage(ctx context.Context, log logr.Logger, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot, e *entry) {
	usage, replaced := e.bookedUsage(log)
	if replaced != nil {
		snapshot.ReleaseWorkloadUsage(replaced)
		// Without slice-aware placement the replacement's topology assignment
		// ignores the Pods the replaced slice keeps running, so they still
		// occupy their domains.
		if !features.Enabled(features.ElasticJobsViaWorkloadSlicesWithTAS) {
			snapshot.AddUsage(cq, workload.Usage{TAS: replaced.TASUsage()})
		}
	}
	snapshot.AddUsage(cq, usage)
	// TAS usage does not carry devices, so they are taken on their own.
	if features.Enabled(features.KueueDRADeviceFeasibility) && !e.takeDevices(ctx, log, snapshot, cq) {
		// devicesFit checked the assignment, so this is not expected.
		log.Info("Booked a Workload whose devices do not fit what is left in the cycle")
	}
}

func (e *entry) readResourceToFlavorMapping() workload.PodSetResourcesToFlavors {
	flavors := make(workload.PodSetResourcesToFlavors, len(e.assignment.PodSets))
	for _, ps := range e.assignment.PodSets {
		flavors[ps.Name] = make(workload.ResourceToFlavor)
		for resName, flavor := range ps.Flavors {
			flavors[ps.Name][resName] = flavor.Name
		}
	}
	return flavors
}

// nominate returns the workloads with their requirements (resource flavors, borrowing) if
// they were admitted by the clusterQueues in the snapshot. The second return value
// is the list of inadmissibleEntries.
func (s *Scheduler) nominate(ctx context.Context, heads []qcache.Head, snap *schdcache.Snapshot) ([]entry, []entry) {
	log := ctrl.LoggerFrom(ctx)
	entries := make([]entry, 0, len(heads))
	var inadmissibleEntries []entry
	for _, h := range heads {
		log := log.WithValues("workload", klog.KObj(h.Obj), "clusterQueue", klog.KRef("", string(h.ClusterQueue)))
		if s.dropIfAlreadyAccounted(log, h) {
			continue
		}
		if e, nominated := s.nominateWorkload(ctx, log, h, snap); nominated {
			entries = append(entries, e)
		} else {
			inadmissibleEntries = append(inadmissibleEntries, e)
		}
	}
	return entries, inadmissibleEntries
}

// dropIfAlreadyAccounted reports whether a popped workload leaves the cycle
// because the cache already accounts for it. It is the only exit where a popped
// workload is neither requeued nor deleted, so nothing else would release its
// inflight claim.
func (s *Scheduler) dropIfAlreadyAccounted(log logr.Logger, h qcache.Head) bool {
	if workload.NeedsSecondPass(h.Obj) || !s.cache.IsAdded(h.Info) {
		return false
	}
	log.V(3).Info("Workload skipped from admission because it's already accounted in cache, and it does not need second pass")
	s.queues.ForgetInflight(h.ClusterQueue, workload.Key(h.Obj))
	return true
}

// nominateWorkload computes the requirements (resource flavors, borrowing,
// preemption targets) for admitting a single workload against the snapshot, and
// reports whether it was nominated. A workload that was not carries the reason
// in the entry's inadmissibleMsg and is requeued by the cycle.
func (s *Scheduler) nominateWorkload(ctx context.Context, log logr.Logger, h qcache.Head, snap *schdcache.Snapshot) (entry, bool) {
	e := entry{Head: h}
	e.clusterQueueSnapshot = snap.ClusterQueue(h.ClusterQueue)
	if workload.HasRetryChecks(h.Obj) || workload.HasRejectedChecks(h.Obj) {
		e.inadmissibleMsg = "The workload has failed admission checks"
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
	} else if snap.InactiveClusterQueueSets.Has(h.ClusterQueue) {
		e.inadmissibleMsg = fmt.Sprintf("ClusterQueue %s is inactive", h.ClusterQueue)
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonSuspended
	} else if e.clusterQueueSnapshot == nil {
		e.inadmissibleMsg = fmt.Sprintf("ClusterQueue %s not found", h.ClusterQueue)
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonMisconfigured
	} else if err := workload.ValidateAdmissibility(ctx, s.client, &h.Info, e.clusterQueueSnapshot.NamespaceSelector); err != nil {
		e.inadmissibleMsg = err.Error()
		if errors.Is(err, workload.ErrInternal) {
			log.Error(err, "Failed to validate workload admissibility")
			e.skipStatusUpdate = true
		} else {
			e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonMisconfigured
			if errors.Is(err, workload.ErrNamespaceMismatch) {
				e.requeueReason = qcache.RequeueReasonNamespaceMismatch
			}
		}
	} else if predecessor := replacementWithConflictingCluster(&e.Info, snap); predecessor != nil {
		// An incompatible replacement cannot reserve quota or issue preemptions.
		// Let the queue handle it as an un-nominated workload while the conflict persists.
		e.inadmissibleMsg = fmt.Sprintf("A workload assigned to cluster %q cannot replace a Workload assigned to cluster %q",
			workload.ClusterName(e.Obj), workload.ClusterName(predecessor.Obj))
		e.requeueReason = qcache.RequeueReasonReplacementClusterMismatch
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonMisconfigured
		e.FlavorScanState = nil
	} else if result, err := s.getAssignments(ctx, log, &e.Info, snap); err != nil {
		log.Error(err, "Failed to compute the initial assignment")
		e.inadmissibleMsg = appendCandidateSearchMessage(err.Error(), result.candidateSearchFailed)
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonAssignmentError
		e.retryAt = cmputil.EarliestTime(e.retryAt, result.retryAt)
	} else {
		e.recordAssignment(result)
		return e, true
	}
	return e, false
}

func replacementWithConflictingCluster(wl *workload.Info, snap *schdcache.Snapshot) *workload.Info {
	if wl.Obj.Status.ClusterName != nil {
		_, predecessor := workloadslicing.ReplacedWorkloadSlice(wl, snap)
		if predecessor != nil && hasReplacementClusterMismatch(wl.Obj.Status.ClusterName, predecessor.Obj.Status.ClusterName) {
			return predecessor
		}
	}
	return nil
}

func hasReplacementClusterMismatch(assigned, inherited *string) bool {
	return assigned != nil && inherited != nil && *assigned != *inherited
}

func (s *Scheduler) updateAssignmentIfNeeded(
	ctx context.Context,
	log logr.Logger,
	e *entry,
	snapshot *schdcache.Snapshot,
	cq *schdcache.ClusterQueueSnapshot,
	preemptedWorkloads preemption.PreemptedWorkloads) (bool, error) {
	fitsCheck := e.checkFitsWithDevices(ctx, log, snapshot, cq, preemptedWorkloads)
	if e.assignment.WaitingForResidualTASPods && fitsCheck == schdcache.FitsCheckNoTAS {
		return false, nil
	}

	targetsOverlap := preemptedWorkloads.HasAny(e.preemptionTargets)
	needsTASRecompute := fitsCheck == schdcache.FitsCheckNoTAS && features.Enabled(features.TASRecomputeAssignmentWithinSchedulingCycle)
	needsOverlapRecompute := targetsOverlap && features.Enabled(features.RecomputeAssignmentUponPreemptionTargetsOverlap)
	// Overlapping targets stay on the overlap path to preserve flavor stickiness.
	needsLimitsRecompute := features.Enabled(features.ConfigurablePreemptionLimits) &&
		!targetsOverlap && !s.preemptor.WithinPreemptionLimits(e.preemptionTargets)

	var revertRemoval func()
	switch {
	case needsOverlapRecompute:
		// The recompute can only turn a Fit into a DeferredFit, and refill
		// requeues every mode but Fit anyway, so an entry that is not already
		// fitting has nothing to gain from it. One that is fitting still needs
		// it: the rewrite is how refill defers it.
		if e.refilled && e.assignment.RepresentativeMode() != flavorassigner.Fit {
			return schdcache.FitsCheckOk == fitsCheck, nil
		}
		log.V(3).Info("Re-computing the assignment as preemption targets overlap")
		revertRemoval = simulateOtherPreemptions(ctx, log, snapshot, cq, preemptedWorkloads)
	case needsLimitsRecompute:
		// A refilled entry acts only on Fit, so defer non-Fit entries to the
		// next cycle instead of recomputing preemptions mid-cycle.
		if e.refilled && e.assignment.RepresentativeMode() != flavorassigner.Fit {
			return schdcache.FitsCheckOk == fitsCheck, nil
		}
		log.V(3).Info("Re-computing the assignment as preemption targets exceed remaining preemption limits")
		revertRemoval = simulateOtherPreemptions(ctx, log, snapshot, cq, preemptedWorkloads)
	case needsTASRecompute:
		log.V(3).Info("Re-computing the assignment as it doesn't fit for TAS")
	default:
		// Short-circuit, nothing to recompute.
		return schdcache.FitsCheckOk == fitsCheck, nil
	}
	// Clear the flavor scan state so that we can start from the first flavor again and
	// reach all flavors from the nomination. Preserve the nomination's scan state across
	// this in-cycle recompute when quota still accepts the nominated flavor, so that a
	// workload whose TAS placement is invalidated mid-cycle resumes the next cycle with
	// its nomination scan state intact.
	nominationScanState := e.assignment.FlavorScanState
	e.FlavorScanState = nil
	// NominationMapping skips flavors that were not picked during nomination, so leave
	// it unset on limits recompute to allow falling back to another flavor.
	if !needsLimitsRecompute {
		e.NominationMapping = e.readResourceToFlavorMapping()
	}
	result, err := s.getAssignments(ctx, log, &e.Info, snapshot)
	if revertRemoval != nil {
		revertRemoval()
	}
	// clear the assignment flavors as they are only used within a single scheduling cycle
	e.NominationMapping = nil

	if err != nil {
		e.markSkipped(appendCandidateSearchMessage(err.Error(), result.candidateSearchFailed))
		e.quotaReservedReason = kueue.WorkloadQuotaReservedReasonAssignmentError
		return false, err
	}

	e.recordAssignment(result)
	if !needsLimitsRecompute {
		e.assignment.FlavorScanState.RestoreAfterRecompute(nominationScanState)
	}
	if needsOverlapRecompute && e.assignment.RepresentativeMode() == flavorassigner.Fit {
		e.assignment.SetRepresentativeMode(flavorassigner.DeferredFit)
		e.waitingForOverlappingPreemptions = true
	}
	// The recomputed Fit assumed earlier preemptions completed. Defer it unless the
	// assignment already fits (quota and TAS capacity) while those victims still run.
	if needsLimitsRecompute &&
		e.assignment.RepresentativeMode() == flavorassigner.Fit &&
		e.checkFitsWithDevices(ctx, log, snapshot, cq, nil) != schdcache.FitsCheckOk {
		e.assignment.SetRepresentativeMode(flavorassigner.DeferredFit)
		e.waitingForOtherPreemptionsBlockedByPreemptionLimits = true
	}
	fitsCheck = e.checkFitsWithDevices(ctx, log, snapshot, cq, preemptedWorkloads)
	log.V(3).Info("Re-computed assignment", "newMode", e.assignment.RepresentativeMode(), "fitsCheck", fitsCheck)

	// Determine the overlap recomputation result for metrics reporting.
	if needsOverlapRecompute {
		var overlapRecomputeResult metrics.PreemptionTargetRecomputationResult
		switch {
		case e.assignment.RepresentativeMode() == flavorassigner.DeferredFit:
			overlapRecomputeResult = metrics.PreemptionTargetRecomputationResultDeferredFit
		case len(e.preemptionTargets) > 0 && fitsCheck == schdcache.FitsCheckOk && !preemptedWorkloads.HasAny(e.preemptionTargets):
			overlapRecomputeResult = metrics.PreemptionTargetRecomputationResultNewTargets
		default:
			overlapRecomputeResult = metrics.PreemptionTargetRecomputationResultSkipped
		}
		metrics.ReportPreemptionTargetRecomputation(e.ClusterQueue, overlapRecomputeResult, s.customLabels.CQGet(e.ClusterQueue), s.roleTracker)
	}

	return schdcache.FitsCheckOk == fitsCheck, nil
}

func fits(snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot, usage *workload.Usage, preemptedWorkloads preemption.PreemptedWorkloads,
	newTargets []*preemption.Target) schdcache.FitsCheck {
	defer simulatePreemptions(snapshot, preemptedWorkloads, newTargets)()
	return cq.Fits(*usage)
}

// simulatePreemptions removes the Workloads preempted earlier in the cycle and the new
// targets from the snapshot, and returns the function that puts them back.
func simulatePreemptions(snapshot *schdcache.Snapshot, preemptedWorkloads preemption.PreemptedWorkloads, newTargets []*preemption.Target) (revert func()) {
	merged := preemptedWorkloads.MergeWithTargets(newTargets)
	return snapshot.SimulateWorkloadRemoval(preemption.WorkloadReplacements(merged.Workloads()))
}

// resourcesToReserve calculates how much of the available resources in cq/cohort assignment should be reserved.
func resourcesToReserve(log logr.Logger, e *entry, cq *schdcache.ClusterQueueSnapshot) workload.Usage {
	return netUsage(log, e, quotaResourcesToReserve(e, cq))
}

// netUsage calculates the net usage for quota and TAS to reserve
func netUsage(log logr.Logger, e *entry, netQuota resources.FlavorResourceQuantities) workload.Usage {
	result := workload.Usage{}
	if features.Enabled(features.TopologyAwareScheduling) {
		result.TAS = e.assignment.ComputeTASNetUsage(log, e.clusterQueueSnapshot, &e.Info, e.Obj.Status.Admission)
	}
	if !workload.HasQuotaReservation(e.Obj) {
		result.Quota.Assigned = netQuota
	}
	return result
}

func quotaResourcesToReserve(e *entry, cq *schdcache.ClusterQueueSnapshot) resources.FlavorResourceQuantities {
	if e.assignment.RepresentativeMode() != flavorassigner.Preempt {
		return e.assignment.Usage.Quota.Assigned
	}
	reservedUsage := make(resources.FlavorResourceQuantities)
	for fr, usage := range e.assignment.Usage.Quota.Assigned {
		cqQuota := cq.QuotaFor(fr)
		if e.assignment.Borrowing > 0 {
			if cqQuota.BorrowingLimit == nil {
				reservedUsage[fr] = usage
			} else {
				reservedUsage[fr] = resources.MaxAmount(resources.NewAmount(0), resources.MinAmount(usage, cqQuota.Nominal.Add(*cqQuota.BorrowingLimit).Sub(cq.ResourceNode.Usage[fr])))
			}
		} else {
			reservedUsage[fr] = resources.MaxAmount(resources.NewAmount(0), resources.MinAmount(usage, cqQuota.Nominal.Sub(cq.ResourceNode.Usage[fr])))
		}
	}
	return reservedUsage
}

func (s *Scheduler) evictWorkloadAfterFailedTASReplacement(ctx context.Context, log logr.Logger, wl *kueue.Workload) error {
	unhealthyNodes := workload.UnhealthyNodeNames(wl)
	unhealthyNodesCsv := strings.Join(unhealthyNodes, ",")
	log.V(4).Info("Evicting workload after failed try to find a node replacement; TASFailedNodeReplacementFailFast enabled", "unhealthyNodes", unhealthyNodes)
	msg := fmt.Sprintf("Workload was evicted as there was no replacement for unhealthy node(s): %s", unhealthyNodesCsv)
	if err := workload.Evict(
		ctx, s.client, s.recorder, wl, kueue.WorkloadEvictedDueToNodeFailures, msg, "", s.clock, s.cache.RecordLocalQueueMetricsForWorkload, s.roleTracker, s.customLabels,
		workload.WithEvictLooseOnApply(), workload.WithEvictRetryOnConflict(),
	); err != nil {
		return fmt.Errorf("failed to evict workload after failed try to find a replacement for unhealthy nodes: %s, %w", unhealthyNodesCsv, err)
	}
	// A conflict retry that reads the workload without a quota reservation
	// makes Evict write and report nothing.
	if wl.Status.Admission == nil {
		log.V(4).Info("Skipped TAS no-replacement metric; workload has no quota reservation")
		return nil
	}
	cqName := wl.Status.Admission.ClusterQueue
	metrics.ReportTASNodeReplacement(cqName, metrics.TASNodeReplacementResultNoReplacement, s.customLabels.CQGet(cqName), s.roleTracker)
	return nil
}

// simulateOtherPreemptions projects the victims of preemptions already decided this cycle
// out of the snapshot and returns the single undo.
func simulateOtherPreemptions(ctx context.Context, log logr.Logger, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot, preemptedWorkloads preemption.PreemptedWorkloads) func() {
	targets := slices.Collect(maps.Values(preemptedWorkloads))
	targetWorkloads := make([]*workload.Info, 0, len(targets))
	for _, t := range targets {
		targetWorkloads = append(targetWorkloads, t.WorkloadInfo)
	}
	return snapshot.SimulateRemovals(ctx, log, cq, targetWorkloads)
}

// admit sets the admitting clusterQueue and flavors into the workload of
// the entry, and asynchronously updates the object in the apiserver after
// assuming it in the cache.
// Note: this does not necessarily make the workload "admitted".
func (s *Scheduler) admit(ctx context.Context, e *entry, cq *schdcache.ClusterQueueSnapshot, oldWorkloadSlice *preemption.Target) error {
	log := ctrl.LoggerFrom(ctx)
	admission := &kueue.Admission{
		ClusterQueue:      e.ClusterQueue,
		PodSetAssignments: e.assignment.ToAPI(log, e.Obj),
	}

	// A MultiKueue replacement must run in the same cluster as its predecessor.
	var inheritedCluster *string
	if features.Enabled(features.ElasticJobsViaWorkloadSlices) && oldWorkloadSlice != nil {
		inheritedCluster = oldWorkloadSlice.WorkloadInfo.Obj.Status.ClusterName
	}

	consideredStr := flavorassigner.FormatFlavorAssignmentAttemptsForEvents(e.assignment)
	cacheWl, err := s.assumeWorkload(ctx, log, e, cq, admission, inheritedCluster)
	if err != nil {
		return err
	}

	newWorkload := e.Obj.DeepCopy()
	s.admissionRoutineWrapper.Run(func() {
		err := s.patchWorkloadAdmission(ctx, log, newWorkload, cq, admission, inheritedCluster)
		if err == nil {
			// Make sure the preemption expectation for an assumed workload is satisfied.
			// See: https://github.com/kubernetes-sigs/kueue/issues/11480
			s.preemptor.SatisfyPreemptionExpectation(log, newWorkload)

			// Record metrics and events for quota reservation and admission
			s.recordWorkloadAdmissionMetrics(log, newWorkload, e.Obj, admission, consideredStr)
			if e.assignment.ZeroCountFlavorFallback != "" && !workload.HasQuotaReservation(e.Obj) {
				s.recorder.Eventf(newWorkload, nil, corev1.EventTypeWarning, "ZeroCountFlavorFallback", "ZeroCountFlavorFallback", api.TruncateEventMessage(e.assignment.ZeroCountFlavorFallback))
			}

			log.V(3).Info("Saved Workload admission status", "admitted", workload.IsAdmitted(newWorkload), "assignments", admission.PodSetAssignments)
			if features.Enabled(features.ElasticJobsViaWorkloadSlices) && oldWorkloadSlice != nil {
				// Finish the old slice only after the replacement admission succeeds.
				// The job reconciler handles recovery if finishing the old slice fails.
				if err := s.replaceWorkloadSlice(ctx, oldWorkloadSlice.WorkloadInfo.ClusterQueue, e.Obj, oldWorkloadSlice.WorkloadInfo.Obj.DeepCopy()); err != nil {
					log.Error(err, "Failed to finish old workload slice after admitting replacement; job reconciler will handle recovery")
				}
			}
			return
		}
		if !workload.NeedsSecondPass(e.Obj) || apierrors.IsNotFound(err) {
			// The write may have been committed even though the client observed an error.
			// If so, its event may already have replaced the assumed entry with the
			// admitted Workload, which must stay in the cache.
			if s.cache.DeleteWorkloadIfUnchanged(log, cacheWl) {
				s.queues.NotifyWorkloadUpdateWatchers(cacheWl, nil)
			}
		} else {
			// The workload still holds its reservation, so put back the version this pass read; this is skipped if an event already replaced or removed the entry.
			s.cache.UpdateWorkloadIfUnchanged(ctx, log, e.Obj.DeepCopy(), workload.WithEffectivePodSpecs(e.EffectivePodSpecs))
		}
		if s.shouldApplyEntryPenalty(e) {
			s.updateEntryPenalty(log, e, subtract)
		}
		if apierrors.IsNotFound(err) {
			log.V(3).Info("Workload not admitted because it was deleted")
			return
		}

		if apierrors.IsConflict(err) || errors.Is(err, errAdmissionSnapshotChanged) {
			log.V(3).Info("Skipped admission write for a workload whose state changed during scheduling")
			s.recorder.Eventf(e.Obj, nil, corev1.EventTypeWarning, "OutdatedScheduleCycle", "OutdatedScheduleCycle",
				api.TruncateEventMessage("Skipped admission write because the workload changed while it was being scheduled"))
		} else {
			log.Error(err, errCouldNotAdmitWL)
		}
		s.requeueAndUpdate(ctx, *e)
	})

	return nil
}

func (s *Scheduler) patchWorkloadAdmission(
	ctx context.Context,
	log logr.Logger,
	wl *kueue.Workload,
	cq *schdcache.ClusterQueueSnapshot,
	admission *kueue.Admission,
	inheritedCluster *string,
) error {
	patch := func(current *kueue.Workload) error {
		replacedNodeName := workload.FirstUnhealthyNodeName(current)
		// Count a replacement only when the write moves the workload off the
		// unhealthy node it was assigned to.
		replacingAssignedNode := utiltas.HasTASAssignmentOnNode(current.Status.Admission, replacedNodeName)
		err := workloadpatching.PatchAdmissionStatus(ctx, s.client, current, s.clock, func(current *kueue.Workload) (bool, error) {
			if hasReplacementClusterMismatch(current.Status.ClusterName, inheritedCluster) {
				return false, errAdmissionSnapshotChanged
			}
			s.prepareWorkload(log, current, cq, admission, inheritedCluster)
			updateUnhealthyNodesAfterTASReplacement(log, current, replacedNodeName)
			return true, nil
		}, workloadpatching.WithStrictPatch(), workloadpatching.WithStrictApply())
		if err == nil && admission != nil && replacingAssignedNode && !utiltas.HasTASAssignmentOnNode(admission, replacedNodeName) {
			metrics.ReportTASNodeReplacement(admission.ClusterQueue, metrics.TASNodeReplacementResultReplaced, s.customLabels.CQGet(admission.ClusterQueue), s.roleTracker)
		}
		return err
	}
	if workload.NeedsSecondPass(wl) {
		// Second-pass recovery is tied to this exact status snapshot.
		return patch(wl)
	}

	// Start with the evaluated version. On conflict, reuse the assignment
	// only if the same Workload still has the evaluated spec and can be
	// admitted. Job ownership, annotations, Ready check updates, and
	// reclaimable pod counts can change placement without advancing the
	// generation. The retry must also be strict, since another update
	// can land after the read.
	current := wl
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if current == nil {
			latest := &kueue.Workload{}
			if err := s.admissionReader.Get(ctx, client.ObjectKeyFromObject(wl), latest); err != nil {
				return err
			}
			if latest.UID != wl.UID || latest.Generation != wl.Generation ||
				latest.Labels[controllerconstants.JobUIDLabel] != wl.Labels[controllerconstants.JobUIDLabel] ||
				!maps.Equal(latest.Annotations, wl.Annotations) {
				return errAdmissionSnapshotChanged
			}
			if !apiequality.Semantic.DeepEqual(readyPodSetUpdates(latest), readyPodSetUpdates(wl)) {
				return errAdmissionSnapshotChanged
			}
			if features.Enabled(features.ReclaimablePods) &&
				!workload.ReclaimablePodsAreEqual(latest.Status.ReclaimablePods, wl.Status.ReclaimablePods) {
				return errAdmissionSnapshotChanged
			}
			if !latest.DeletionTimestamp.IsZero() || !workload.IsAdmissible(latest) ||
				workload.HasRetryChecks(latest) || workload.HasRejectedChecks(latest) ||
				apimeta.IsStatusConditionFalse(latest.Status.Conditions, kueue.WorkloadRequeued) {
				return errAdmissionSnapshotChanged
			}
			if state := latest.Status.RequeueState; state != nil && state.RequeueAt != nil && s.clock.Now().Before(state.RequeueAt.Time) {
				return errAdmissionSnapshotChanged
			}
			current = latest
		}
		if err := patch(current); err != nil {
			current = nil
			return err
		}
		*wl = *current
		return nil
	})
}

func readyPodSetUpdates(wl *kueue.Workload) map[kueue.PodSetReference][]kueue.PodSetUpdate {
	var updates map[kueue.PodSetReference][]kueue.PodSetUpdate
	for _, check := range wl.Status.AdmissionChecks {
		if check.State != kueue.CheckStateReady {
			continue
		}
		for _, update := range check.PodSetUpdates {
			if apiequality.Semantic.DeepEqual(update, kueue.PodSetUpdate{Name: update.Name}) {
				continue
			}
			if updates == nil {
				updates = make(map[kueue.PodSetReference][]kueue.PodSetUpdate)
			}
			// The placement code merges the updates in check order for each PodSet.
			updates[update.Name] = append(updates[update.Name], update)
		}
	}
	return updates
}

func updateUnhealthyNodesAfterTASReplacement(log logr.Logger, wl *kueue.Workload, replacedNodeName string) {
	if !features.Enabled(features.TopologyAwareScheduling) || !workload.HasUnhealthyNodes(wl) {
		return
	}
	if features.Enabled(features.TASReplaceMultipleFailedNodes) && replacedNodeName != "" {
		// A PodSet group is re-placed as a whole, so one admission can move away
		// from several unhealthy nodes at once. Drop every node the new
		// assignment no longer uses; a node that is still assigned is kept for a
		// later pass.
		wl.Status.UnhealthyNodes = slices.DeleteFunc(wl.Status.UnhealthyNodes, func(n kueue.UnhealthyNode) bool {
			return n.Name == replacedNodeName || !utiltas.HasTASAssignmentOnNode(wl.Status.Admission, n.Name)
		})
		log.V(5).Info("Dropping the unhealthy nodes the new topology assignment no longer uses",
			"replacedNode", replacedNodeName,
			"remainingUnhealthyNodes", len(wl.Status.UnhealthyNodes))
		return
	}
	log.V(5).Info("Clearing the topology assignment recovery field from the workload status after successful recovery")
	wl.Status.UnhealthyNodes = nil
}

func (s *Scheduler) prepareWorkload(log logr.Logger, wl *kueue.Workload, cq *schdcache.ClusterQueueSnapshot, admission *kueue.Admission, inheritedCluster *string) {
	if inheritedCluster != nil {
		wl.Status.ClusterName = inheritedCluster
		wl.Status.NominatedClusterNames = nil
	}
	workload.SetQuotaReservation(wl, admission, s.clock)
	if workload.HasAllRequiredChecks(log, wl, cq.AdmissionChecks) {
		// sync Admitted, ignore the result since an API update is always done.
		_ = workload.SyncAdmittedCondition(wl, s.clock.Now())
	}
}

func (s *Scheduler) assumeWorkload(ctx context.Context, log logr.Logger, e *entry, cq *schdcache.ClusterQueueSnapshot, admission *kueue.Admission, inheritedCluster *string) (*kueue.Workload, error) {
	cacheWl := e.Obj.DeepCopy()
	s.prepareWorkload(log, cacheWl, cq, admission, inheritedCluster)
	if workload.NeedsSecondPass(e.Obj) {
		// A missing cache entry or another resourceVersion means the cache and this pass saw different versions, so retry the pass instead of overwriting the entry.
		if !s.cache.UpdateWorkloadIfUnchanged(ctx, log, cacheWl, workload.WithEffectivePodSpecs(e.EffectivePodSpecs)) {
			return nil, errors.New("the workload changed while it was being scheduled")
		}
	} else if added := s.cache.AddOrUpdateWorkload(ctx, log, cacheWl, workload.WithEffectivePodSpecs(e.EffectivePodSpecs)); !added {
		return nil, fmt.Errorf("workload %s/%s could not be added to the cache", cacheWl.Namespace, cacheWl.Name)
	}

	e.markAssumed()
	log.V(3).Info("Workload assumed in the cache")

	if s.shouldApplyEntryPenalty(e) {
		s.updateEntryPenalty(log, e, add)
		// Trigger LocalQueue reconciler to apply any pending penalties
		s.queues.NotifyWorkloadUpdateWatchers(e.Obj, cacheWl)
	}
	return cacheWl, nil
}

// entryInterator defines order that entries are returned.
// pop->nil IFF hasNext->False
type entryIterator interface {
	pop() *entry
	hasNext() bool
}

func makeIterator(ctx context.Context, entries []entry, workloadOrdering workload.Ordering, enableFairSharing bool) entryIterator {
	if enableFairSharing {
		return makeFairSharingIterator(ctx, entries, workloadOrdering)
	}
	return makeClassicalIterator(ctrl.LoggerFrom(ctx), entries, workloadOrdering)
}

// classicalIterator returns entries ordered on:
// 1. entries with quota already reserved first, as such workloads may
// be considered for a second pass.
// 2. request under nominal quota before borrowing.
// 3. higher priority first, when PrioritySortingWithinCohort is enabled.
// 4. FIFO on eviction or creation timestamp.
//
// Ordering on DominantResourceShare when Fair Sharing is enabled is
// implemented separately by fairSharingIterator.
type classicalIterator struct {
	entries []entry
}

func (co *classicalIterator) hasNext() bool {
	return len(co.entries) > 0
}

func (co *classicalIterator) pop() *entry {
	head := &co.entries[0]
	co.entries = co.entries[1:]
	return head
}

// compareEntries defines the classical admission order. Fair sharing also
// uses it to order the entries within each ClusterQueue.
func compareEntries(log logr.Logger, workloadOrdering workload.Ordering, a, b *entry) int {
	// First process workloads which already have quota reserved. Such workload
	// may be considered if this is their second pass.
	aHasQuota := workload.HasQuotaReservation(a.Obj)
	bHasQuota := workload.HasQuotaReservation(b.Obj)
	if aHasQuota != bHasQuota {
		if aHasQuota {
			return -1
		}
		return 1
	}

	// 1. Process workloads pending preemption if the feature is enabled.
	if features.Enabled(features.PrioritizePreemptorWorkloads) {
		if a.IsPreemptor != b.IsPreemptor {
			if a.IsPreemptor {
				return -1
			}
			return 1
		}
	}

	// 2. Request under nominal quota.
	aBorrows := a.assignment.Borrows()
	bBorrows := b.assignment.Borrows()
	if aBorrows != bBorrows {
		return cmp.Compare(aBorrows, bBorrows)
	}

	// 3. Higher priority first if not disabled.
	if features.Enabled(features.PrioritySortingWithinCohort) {
		p1 := priority.EffectivePriority(log, a.Obj)
		p2 := priority.EffectivePriority(log, b.Obj)
		if p1 != p2 {
			return cmp.Compare(p2, p1)
		}
	}

	// 4. FIFO.
	aComparisonTimestamp := workloadOrdering.GetQueueOrderTimestamp(a.Obj)
	bComparisonTimestamp := workloadOrdering.GetQueueOrderTimestamp(b.Obj)
	if aComparisonTimestamp.Before(bComparisonTimestamp) {
		return -1
	}
	if bComparisonTimestamp.Before(aComparisonTimestamp) {
		return 1
	}
	return 0
}

func makeClassicalIterator(log logr.Logger, entries []entry, workloadOrdering workload.Ordering) *classicalIterator {
	slices.SortFunc(entries, func(a, b entry) int {
		return compareEntries(log, workloadOrdering, &a, &b)
	})
	return &classicalIterator{
		entries: entries,
	}
}

func (s *Scheduler) requeueAndUpdate(ctx context.Context, e entry) {
	log := ctrl.LoggerFrom(ctx)
	if e.status != notNominated && e.requeueReason == qcache.RequeueReasonGeneric {
		// Failed after nomination is the only reason why a workload would be requeued downstream.
		e.requeueReason = qcache.RequeueReasonFailedAfterNomination
	}

	// A workload only needs a second pass once it holds a quota reservation, which
	// a checked-out workload never does, so returning here leaves no checkout open.
	if s.queues.QueueSecondPassIfNeeded(ctx, e.Obj, e.SecondPassIteration) {
		log.V(3).
			Info("Workload re-queued for second pass", "workload", klog.KObj(e.Obj), "clusterQueue", klog.KRef("", string(e.ClusterQueue)), "localQueue", klog.KRef(e.Obj.Namespace, string(e.Obj.Spec.QueueName)), "requeueReason", e.requeueReason, "status", e.status)
		s.recorder.Eventf(e.Obj, nil, corev1.EventTypeWarning, "SecondPassFailed", "SecondPassFailed", "%s", api.TruncateEventMessage(e.inadmissibleMsg))
		return
	}

	// RequeueWorkload resets e.ClusterQueue for non-admitted workloads.
	cqName := e.ClusterQueue
	mismatch := e.requeueReason == qcache.RequeueReasonReplacementClusterMismatch
	// RequeueWorkload refreshes e.Info in place with the newest workload, so
	// remember the snapshot this verdict was computed on; a refresh to a newer
	// version makes the verdict stale.
	verdictRV := e.Obj.ResourceVersion
	added := s.queues.RequeueWorkload(ctx, &e.Info, e.requeueReason, qcache.QuotaReservedReason(e.quotaReservedReason))
	if added && e.mayNeedDelayedInadmissibleNotify() && e.retryAt != nil {
		qcache.NotifyRetryInadmissibleAfter(s.queues, sets.New(cqName), e.retryAt.Sub(s.clock.Now()))
	}
	log.V(3).
		Info("Workload re-queued", "workload", klog.KObj(e.Obj), "clusterQueue", klog.KRef("", string(e.ClusterQueue)), "localQueue", klog.KRef(e.Obj.Namespace, string(e.Obj.Spec.QueueName)), "requeueReason", e.requeueReason, "added", added, "status", e.status)
	if e.status == notNominated || e.status == skipped || e.status == preemptionGated {
		if e.skipStatusUpdate {
			log.V(3).Info("Skipping Workload status update", "workload", klog.KObj(e.Obj), "reason", e.inadmissibleMsg)
			return
		}
		if mismatch && e.Obj.ResourceVersion != verdictRV {
			// RequeueWorkload refreshed the checked-out snapshot with a newer
			// object, so this verdict is stale. The workload is already requeued
			// and will be judged again; drop the write instead of landing the
			// stale conditions and event on the new version.
			log.V(3).Info("Workload status not updated because the requeue refreshed the checked-out snapshot", "workload", klog.KObj(e.Obj))
			return
		}
		wl := e.Obj.DeepCopy()
		condReason := workload.UnadmittedWorkloadReasonWithFallback(e.quotaReservedReason, "Pending")
		// The replacement-cluster mismatch write must not restore an assignment
		// another controller cleared concurrently, so it uses a strict patch and
		// treats a conflict as stale. Other status writes keep tolerating
		// concurrent changes.
		patchOpts := []workloadpatching.PatchStatusOption{workloadpatching.WithLooseOnApply(), workloadpatching.WithRetryOnConflict()}
		if mismatch {
			patchOpts = []workloadpatching.PatchStatusOption{workloadpatching.WithStrictPatch(), workloadpatching.WithStrictApply()}
		}
		if err := workloadpatching.PatchAdmissionStatus(ctx, s.client, wl, s.clock, func(wl *kueue.Workload) (bool, error) {
			updated := workload.UnsetQuotaReservationWithCondition(wl, condReason, e.inadmissibleMsg, s.clock.Now())
			if workload.PropagateResourceRequests(wl, &e.Info, s.resourceFormatter) {
				updated = true
			}
			if e.status == preemptionGated && workload.SetBlockedOnPreemptionGatesCondition(wl, s.clock.Now(), kueue.PreemptionGated, e.inadmissibleMsg) {
				updated = true
			}
			return updated, nil
		}, patchOpts...); err != nil {
			if apierrors.IsNotFound(err) {
				log.V(3).Info("Workload status not updated because it was deleted")
				return
			}
			if mismatch && apierrors.IsConflict(err) {
				// The Workload changed since the scheduler read it. It is already
				// requeued, so drop this stale snapshot instead of restoring fields
				// another controller may have cleared.
				log.V(3).Info("Workload status not updated because it changed")
				return
			}
			log.Error(err, "Could not update Workload status")
		}
		s.recorder.Eventf(e.Obj, nil, corev1.EventTypeWarning, condReason, condReason, "%s", api.TruncateEventMessage(e.inadmissibleMsg))
	}
}

// recordWorkloadAdmissionMetrics records metrics and events for workload admission process
func (s *Scheduler) recordWorkloadAdmissionMetrics(log logr.Logger, newWorkload, originalWorkload *kueue.Workload, admission *kueue.Admission, consideredFlavors string) {
	waitTime := workload.QueuedWaitTime(newWorkload, s.clock)

	s.recordQuotaReservationMetrics(log, newWorkload, originalWorkload, admission, waitTime, consideredFlavors)
	s.recordWorkloadAdmissionEvents(log, newWorkload, originalWorkload, admission, waitTime)
}

// recordQuotaReservationMetrics records metrics and events for quota reservation
func (s *Scheduler) recordQuotaReservationMetrics(log logr.Logger, newWorkload, originalWorkload *kueue.Workload, admission *kueue.Admission, waitTime time.Duration, consideredFlavors string) {
	if workload.HasQuotaReservation(originalWorkload) {
		return
	}

	quotaReservedEventMessage := fmt.Sprintf("Quota reserved in ClusterQueue %s, wait time since queued was %.0fs", admission.ClusterQueue, waitTime.Seconds())
	if consideredFlavors != "" {
		quotaReservedEventMessage += fmt.Sprintf("; Flavors considered: %s", consideredFlavors)
	}

	s.recorder.Eventf(newWorkload, nil, corev1.EventTypeNormal, "QuotaReserved", "QuotaReserved", api.TruncateEventMessage(quotaReservedEventMessage))

	priorityClassName := workloadpatching.PriorityClassName(newWorkload)
	metrics.QuotaReservedWorkload(admission.ClusterQueue, priorityClassName, waitTime, s.customLabels.CQGet(admission.ClusterQueue), s.roleTracker)
	lqRef := metrics.LQRefFromWorkload(newWorkload)
	s.cache.RecordLocalQueueMetricsForWorkload(log, newWorkload, func() {
		metrics.LocalQueueQuotaReservedWorkload(lqRef, priorityClassName, waitTime, s.customLabels.LQGet(utilqueue.KeyFromWorkload(newWorkload)), s.roleTracker)
	})
}

// recordWorkloadAdmissionEvents records metrics and events for workload admission
func (s *Scheduler) recordWorkloadAdmissionEvents(log logr.Logger, newWorkload, originalWorkload *kueue.Workload, admission *kueue.Admission, waitTime time.Duration) {
	if !workload.IsAdmitted(newWorkload) || workload.HasUnhealthyNodes(originalWorkload) {
		return
	}

	quotaReservedWaitTime := workload.QuotaReservedWaitTime(newWorkload, s.clock)

	s.recorder.Eventf(newWorkload, nil, corev1.EventTypeNormal, "Admitted", "Admitted",
		"Admitted by ClusterQueue %s, wait time since reservation was %.0fs",
		admission.ClusterQueue, quotaReservedWaitTime.Seconds())

	priorityClassName := workloadpatching.PriorityClassName(newWorkload)
	// The workload label values are derived on the fly instead of being stored in
	// the custom labels storage, since these metrics are not gauges and nothing
	// would clear the stored entry afterwards.
	wlLabelVals := s.customLabels.MakeValsSet(config.SourceKindWorkload, newWorkload.Labels, newWorkload.Annotations)
	cqWlCustomLabels := s.customLabels.CombineLabelValues(map[config.SourceKind][]string{
		config.SourceKindClusterQueue: s.customLabels.CQGet(admission.ClusterQueue),
		config.SourceKindWorkload:     wlLabelVals.OrderedList(),
	})
	s.cache.ReportCohortSubtreeAdmittedWorkload(log, newWorkload)
	metrics.AdmittedWorkload(admission.ClusterQueue, priorityClassName, waitTime, cqWlCustomLabels, s.roleTracker)
	if len(newWorkload.Status.AdmissionChecks) > 0 {
		metrics.ReportAdmissionChecksWaitTime(admission.ClusterQueue, priorityClassName, quotaReservedWaitTime, s.customLabels.CQGet(admission.ClusterQueue), s.roleTracker)
	}
	s.cache.RecordLocalQueueMetricsForWorkload(log, newWorkload, func() {
		lqRef := metrics.LQRefFromWorkload(newWorkload)
		lqCustomLabels := s.customLabels.LQGet(utilqueue.KeyFromWorkload(newWorkload))
		// Derive the Workload values from the admitted Workload: the stored ones
		// belong to the cache, and a later event may have changed or removed them.
		wlLabelVals := s.customLabels.MakeValsSet(config.SourceKindWorkload, newWorkload.Labels, newWorkload.Annotations)
		lqCustomLabelsValues := s.customLabels.CombineLabelValues(map[config.SourceKind][]string{
			config.SourceKindLocalQueue: lqCustomLabels,
			config.SourceKindWorkload:   wlLabelVals.OrderedList(),
		})
		metrics.LocalQueueAdmittedWorkload(lqRef, priorityClassName, waitTime, lqCustomLabelsValues, s.roleTracker)
		if len(newWorkload.Status.AdmissionChecks) > 0 {
			metrics.ReportLocalQueueAdmissionChecksWaitTime(lqRef, priorityClassName, quotaReservedWaitTime, lqCustomLabels, s.roleTracker)
		}
	})
}

// replaceWorkloadSlice handles the replacement of a workload slice by deactivating the old slice and
// marking it as finished. It logs the replacement operation, records an event, and reports metrics.
//
// This function performs the following steps:
//  1. Checks if the old workload slice is already finished by inspecting the "Finished" condition in its status.
//     If the slice is already finished, the function logs a message and returns early.
//  2. If the old slice is not finished, it deactivates the old slice and marks it with a "Finished" condition,
//     indicating that the slice was replaced to accommodate the new workload slice.
//  3. The function logs details about the replacement, including the reason for the removal and the associated message.
//  4. An event is recorded for the old slice to indicate that the slice was aggregated (replaced) by the new slice.
//  5. The function reports metrics for the aggregation of workload slices for the old queue.
func (s *Scheduler) replaceWorkloadSlice(ctx context.Context, oldQueue kueue.ClusterQueueReference, newSlice, oldSlice *kueue.Workload) error {
	log := ctrl.LoggerFrom(ctx)
	if workload.IsFinished(oldSlice) {
		log.V(3).Info("Workload slice already finished", "previousWorkloadSlice", klog.KObj(oldSlice), "workloadSlice", klog.KObj(newSlice))
		return nil
	}
	reason := kueue.WorkloadSliceReplaced
	message := fmt.Sprintf("Replaced to accommodate a workload (UID: %s, JobUID: %s) due to workload slice aggregation", newSlice.UID, newSlice.Labels[controllerconstants.JobUIDLabel])
	if err := workload.Finish(ctx, s.client, oldSlice, reason, message, s.clock); err != nil {
		return fmt.Errorf("failed to replace workload slice: %w", err)
	}

	log.V(3).Info("Replaced", "previousWorkloadSlice", klog.KObj(oldSlice), "workloadSlice", klog.KObj(newSlice),
		"reason", reason, "message", message, "previousClusterQueue", klog.KRef("", string(oldQueue)))
	s.recorder.Eventf(oldSlice, nil, corev1.EventTypeNormal, reason, "Replaced", message)
	metrics.ReportReplacedWorkloadSlices(oldQueue, s.customLabels.CQGet(oldQueue), s.roleTracker)
	return nil
}

type usageOp int

const (
	// add penalty
	add usageOp = iota
	// subtract penalty
	subtract
)

// filterByNames returns a new Resources containing only resources whose names
// are in the allowed set.
func filterByNames(requests queueafs.Usage, allowed sets.Set[corev1.ResourceName]) queueafs.Usage {
	filtered := make(queueafs.Usage, len(requests))
	for name, qty := range requests {
		if allowed.Has(name) {
			filtered[name] = qty
		}
	}
	return filtered
}

// shouldApplyEntryPenalty gates both the entry-penalty push at assume time and
// its rollback on a failed admission patch, so the two always pair up.
func (s *Scheduler) shouldApplyEntryPenalty(e *entry) bool {
	if !afs.Enabled(s.admissionFairSharing) {
		return false
	}
	// Only UsageBasedAdmissionFairSharing ClusterQueues settle, so a penalty pushed
	// for any other ClusterQueue would never be consolidated and would inflate the
	// LocalQueue's usage until restart.
	if e.clusterQueueSnapshot.AdmissionScope.AdmissionMode != kueue.UsageBasedAdmissionFairSharing {
		return false
	}
	// A second scheduling pass (delayed topology, node-failure replacement)
	// re-assumes an already-reserved workload whose penalty was pushed on the first
	// pass. One reservation contributes at most one push, mirroring netUsage, which
	// books no additional quota for an already-reserved workload.
	return !workload.HasQuotaReservation(e.Obj)
}

func (s *Scheduler) updateEntryPenalty(log logr.Logger, e *entry, op usageOp) {
	lqKey := utilqueue.NewLocalQueueReference(e.Obj.Namespace, e.Obj.Spec.QueueName)
	lqObjRef := klog.KRef(e.Obj.Namespace, string(e.Obj.Spec.QueueName))
	wlKey := queueafs.WorkloadReference(workload.Key(e.Obj))

	switch op {
	case add:
		totalRequests := e.SumTotalRequests()
		if flavorassigner.IgnoreUndeclaredResources(s.quotaCheckStrategy) {
			totalRequests = filterByNames(totalRequests, resourcegroups.AllCoveredResources(e.clusterQueueSnapshot.ResourceGroups))
		}
		penalty := afs.CalculateEntryPenalty(totalRequests, s.admissionFairSharing)
		s.queues.AfsUsageLedger.PushPenalty(lqKey, wlKey, penalty, s.clock.Now())
		log.V(5).Info("Entry penalty added to localQueue", "localQueue", lqObjRef, "penalty", penalty)
	case subtract:
		removed := s.queues.AfsUsageLedger.SubPenalty(lqKey, wlKey)
		log.V(5).Info("Entry penalty subtracted from localQueue", "localQueue", lqObjRef, "penalty", removed)
	}
}

// findAdmittedLessFavorableSibling returns an admitted Sibling Workload that has a
// less favorable Resource Flavor assignment than the provided Workload.
func (s *Scheduler) findAdmittedLessFavorableSibling(wl *workload.Info, snap *schdcache.Snapshot) *workload.Info {
	return s.findAdmittedSibling(wl, snap, func(siblingIdx, wlIdx int) bool {
		return siblingIdx > wlIdx // larger index means less favorable
	})
}

// findAdmittedMoreFavorableSibling returns an admitted Sibling Workload that has a
// more favorable Resource Flavor assignment than the provided Workload.
func (s *Scheduler) findAdmittedMoreFavorableSibling(wl *workload.Info, snap *schdcache.Snapshot) *workload.Info {
	return s.findAdmittedSibling(wl, snap, func(siblingIdx, wlIdx int) bool {
		return wlIdx > siblingIdx
	})
}

// findAdmittedSibling is a helper that finds an admitted Sibling Workload matching the comparison criteria.
//
// A Sibling is a Workload belonging to the same Parent Workload (part of the
// Concurrent Admission feature). Favorability is determined by the order of
// Resource Flavors defined in the ClusterQueue
func (s *Scheduler) findAdmittedSibling(wl *workload.Info, snap *schdcache.Snapshot, compareFunc func(siblingIdx, wlIdx int) bool) *workload.Info {
	if !features.Enabled(features.ConcurrentAdmission) {
		return nil
	}
	parentUID := concurrentadmission.GetParentWorkloadUID(wl.Obj)
	if parentUID == "" {
		return nil
	}
	cq := snap.ClusterQueue(wl.ClusterQueue)
	if cq == nil || len(cq.ResourceGroups) == 0 {
		return nil
	}
	flavors := cq.ResourceGroups[0].Flavors
	wlFlavorIdx, err := resolveFlavorIndex(wl, flavors)
	if err != nil {
		return nil
	}
	return s.findAdmittedSiblingMatching(wl, cq, parentUID, func(sibling *workload.Info) bool {
		siblingFlavorIdx, err := resolveFlavorIndex(sibling, flavors)
		if err != nil {
			return false
		}
		return compareFunc(siblingFlavorIdx, wlFlavorIdx)
	})
}

func (s *Scheduler) findAdmittedSiblingMatching(wl *workload.Info, cq *schdcache.ClusterQueueSnapshot, parentUID types.UID, match func(sibling *workload.Info) bool) *workload.Info {
	for _, otherWl := range cq.Workloads {
		if otherWl.Obj.UID == wl.Obj.UID {
			continue
		}
		if concurrentadmission.GetParentWorkloadUID(otherWl.Obj) != parentUID {
			continue
		}
		if !workload.IsAdmitted(otherWl.Obj) {
			continue
		}
		ok := match(otherWl)
		if ok {
			return otherWl
		}
	}
	return nil
}

// isMigrationAllowed checks whether the ClusterQueue's ConcurrentAdmissionPolicy
// permits migrating to the Variant's flavor. Migration is disallowed in
// RetainFirstAdmission mode and for flavors less preferred than LastAcceptableFlavorName.
func (s *Scheduler) isMigrationAllowed(cq *schdcache.ClusterQueueSnapshot, e *entry, log klog.Logger) bool {
	if cq.ConcurrentAdmissionPolicy == nil {
		return true
	}
	if ptr.Deref(cq.ConcurrentAdmissionPolicy.Migration.Mode, "") == kueue.ConcurrentAdmissionRetainFirstAdmission {
		log.V(3).Info("Skipping migration as ConcurrentAdmissionPolicy uses RetainFirstAdmission mode")
		e.inadmissibleMsg = "Migration is disabled by RetainFirstAdmission mode"
		return false
	}
	if cq.ConcurrentAdmissionPolicy.Migration.Constraints == nil || cq.ConcurrentAdmissionPolicy.Migration.Constraints.LastAcceptableFlavorName == nil {
		return true
	}
	lastAcceptableFlavor := *cq.ConcurrentAdmissionPolicy.Migration.Constraints.LastAcceptableFlavorName
	flavors := cq.ResourceGroups[0].Flavors
	// the lastAcceptableFlavor will always be present as it's validated with CQ webhook
	lastAcceptableIdx := slices.Index(flavors, lastAcceptableFlavor)
	wlFlavorIdx, err := resolveFlavorIndex(&e.Info, flavors)
	if err != nil {
		log.Error(err, "Workload migration failed")
		return false
	}
	if wlFlavorIdx > lastAcceptableIdx {
		log.V(3).Info("Skipping migration as target flavor is below LastAcceptableFlavorName",
			"targetFlavor", concurrentadmission.GetVariantFlavor(e.Obj), "lastAcceptableFlavor", lastAcceptableFlavor)
		e.inadmissibleMsg = "Target flavor is below LastAcceptableFlavorName"
		return false
	}
	return true
}

func resolveFlavorIndex(wl *workload.Info, flavors []kueue.ResourceFlavorReference) (int, error) {
	flavor := concurrentadmission.GetVariantFlavor(wl.Obj)
	if flavor == "" {
		return -1, errors.New("missing variant flavor annotation")
	}
	idx := slices.Index(flavors, flavor)
	if idx == -1 {
		return -1, fmt.Errorf("flavor %s not found in ClusterQueue flavors", flavor)
	}
	return idx, nil
}

// assignmentResult is the outcome of computing the assignment of a workload.
type assignmentResult struct {
	assignment flavorassigner.Assignment
	// targets are the workloads to preempt for the assignment to fit.
	targets []*preemption.Target
	// retryAt is the earliest time at which a preemption candidate skipped
	// during the computation may become eligible. It is set even when the
	// workload can fit.
	retryAt *time.Time
	// blockingLimit is the PreemptionLimit which blocked preemption candidates
	// during the computation. It is set only when the workload cannot fit.
	blockingLimit *policy.BlockingPreemptionLimit
	// candidateSearchFailed is reported only when no assignment plan can fit.
	candidateSearchFailed bool
}

// getAssignments computes the assignment of the workload, and adds what the
// Preemptor recorded about the preemption candidates it skipped on the way.
func (s *Scheduler) getAssignments(ctx context.Context, log logr.Logger, wl *workload.Info, snap *schdcache.Snapshot) (assignmentResult, error) {
	plan, err := s.computeAssignmentPlan(ctx, log, wl, snap)
	// Always drain the Preemptor so what it recorded for a skipped flavor doesn't
	// leak across calls. Keep retryAt even when the workload fits (plan.CanFit())
	// or fails with an assignment error so the earliest re-evaluation time across
	// all tried flavors is preserved: a CanFit workload can still be rejected
	// during TAS overlap re-evaluation.
	result := assignmentResult{retryAt: s.preemptor.TakeRetryAt()}
	blockingLimit := s.preemptor.TakeBlockingLimit()
	candidateSearchFailed := s.preemptor.TakeCandidateSearchFailed()
	if err != nil {
		result.candidateSearchFailed = candidateSearchFailed
		return result, err
	}
	result.assignment, result.targets = *plan.Assignment, plan.PreemptionTargets
	// A limit which blocked a flavor that the workload does not end up needing
	// explains nothing, so report it only when the workload cannot fit.
	if !plan.CanFit() {
		result.blockingLimit = blockingLimit
		result.candidateSearchFailed = candidateSearchFailed
	}
	return result, nil
}

// computeAssignmentPlan runs the flavor assigner and the assignment planner of
// the ClusterQueue for the workload, falling back to partial admission when the
// workload cannot fit in full.
func (s *Scheduler) computeAssignmentPlan(ctx context.Context, log logr.Logger, wl *workload.Info, snap *schdcache.Snapshot) (assignment.Plan, error) {
	cq := snap.ClusterQueue(wl.ClusterQueue)
	// The flavor scan resumes from the progress recorded in FlavorScanState, so it has to be
	// dropped once it no longer describes the current state. Deciding that here rather than
	// inside the assigner keeps it to one place per Workload per cycle: the assigner runs
	// again for each reduced pod count when partial admission is in play.
	if wl.FlavorScanState != nil && wl.FlavorScanState.IsOutdated(cq.AllocatableResourceGeneration, s.schedulingCycle, wl.SchedulingHash) {
		log.V(5).Info("Clearing Workload's flavor scan state because it was outdated",
			"clusterQueueResourceGeneration", cq.AllocatableResourceGeneration,
			"flavorScanStateResourceGeneration", wl.FlavorScanState.AllocatableResourceGeneration)
		wl.FlavorScanState = nil
	}

	slicePreemptTargets, replaceableWorkloadSlice := workloadslicing.ReplacedWorkloadSlice(wl, snap)
	flvAssigner := flavorassigner.New(
		wl, cq, snap.ResourceFlavors, fairsharing.Enabled(s.fairSharing), preemption.NewOracle(s.preemptor, snap),
		replaceableWorkloadSlice, s.quotaCheckStrategy, s.resourceFormatter, s.schedulingCycle,
	)

	planner, err := plannerfactory.NewPlanner(log, wl, cq, snap, s.preemptor, flvAssigner)
	if err != nil {
		return assignment.Plan{}, fmt.Errorf("failed to resolve assignment planner for workload %s: %w", client.ObjectKeyFromObject(wl.Obj), err)
	}

	initialAssignment := flvAssigner.AssignFlavors(ctx, log, nil)
	assignmentPlan := planner.Plan(ctx, &initialAssignment)

	if !assignmentPlan.CanFit() && assignmentPlan.Error == nil && workload.MinCountsUsable(wl.Obj) {
		// bestPA is tracked here, not returned by fitsFn(), so it can't drift from
		// the counts Reduce returns.
		var bestPartialPlan *assignment.Plan
		fitsFn := func(nextCounts workload.PodSetsCounts) bool {
			initialAssignment := flvAssigner.AssignFlavors(ctx, log, nextCounts)
			if partialPlan := planner.Plan(ctx, &initialAssignment); partialPlan.CanFit() {
				// A reduced count may fit only by evicting another victim. Keep
				// waiting for residual Pods unless it fits without preemption.
				if assignmentPlan.Assignment.WaitingForResidualTASPods &&
					partialPlan.Assignment.RepresentativeMode() == flavorassigner.Preempt {
					return false
				}
				bestPartialPlan = &partialPlan
				return true
			}
			return false
		}
		// Only an admitted predecessor can already be running these PodSets. A predecessor
		// that only holds quota may still be waiting for admission checks and needs the baseline back.
		mustGrow := replaceableWorkloadSlice != nil && workload.IsAdmitted(replaceableWorkloadSlice.Obj)
		reducer := flavorassigner.NewOrderedPodSetReducer(effectiveReducerPodSets(wl.Obj.Spec.PodSets, replaceableWorkloadSlice, mustGrow), fitsFn)
		if _, found := reducer.Reduce(mustGrow); found {
			assignmentPlan = *bestPartialPlan
		}
	}

	if assignmentPlan.CanFit() {
		assignmentPlan.PreemptionTargets = append(slicePreemptTargets, assignmentPlan.PreemptionTargets...)
	}
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		assignmentPlan.Assignment.ResolveNoFitReason(cq)
	}
	return assignmentPlan, assignmentPlan.Error
}

// effectiveReducerPodSets swaps in the live predecessor's granted count (by PodSet name) as the
// baseline, capped at the new count, while that predecessor is around.
func effectiveReducerPodSets(podSets []kueue.PodSet, replaceableWorkloadSlice *workload.Info, mustGrow bool) []kueue.PodSet {
	if !mustGrow {
		return podSets
	}
	liveGrants := workload.ExtractGrantedPodSetCounts(replaceableWorkloadSlice.Obj)
	if len(liveGrants) == 0 {
		return podSets
	}
	effective := slices.Clone(podSets)
	for i := range effective {
		if effective[i].MinCount == nil {
			continue
		}
		if grant, ok := liveGrants[effective[i].Name]; ok {
			grant = min(grant, effective[i].Count)
			effective[i].MinCount = &grant
		}
	}
	return effective
}

// devicesFit reports whether the devices of the entry's assignment are still free after
// the Workloads booked earlier in this cycle, which Fits cannot tell. An entry that
// preempts is checked with its victims, and those of the entries before it, removed, so
// that it does not preempt Workloads whose devices it then cannot get.
func (e *entry) devicesFit(ctx context.Context, log logr.Logger, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot, preemptedWorkloads preemption.PreemptedWorkloads) bool {
	switch e.assignment.RepresentativeMode() {
	case flavorassigner.Fit:
	case flavorassigner.Preempt:
		defer simulatePreemptions(snapshot, preemptedWorkloads, e.preemptionTargets)()
	default:
		return true
	}
	psas := e.deviceAssignments(log, snapshot, cq)
	return psas == nil || snapshot.DevicesFit(ctx, e.Obj, psas, e.replacedSlices()...)
}

// takeDevices takes the devices of the entry's assignment for the rest of the cycle. An
// entry that preempts, or waits for devices to be freed, takes only the devices that are
// free now, because the others are still held.
func (e *entry) takeDevices(ctx context.Context, log logr.Logger, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot) bool {
	switch e.assignment.RepresentativeMode() {
	case flavorassigner.Fit:
		psas := e.deviceAssignments(log, snapshot, cq)
		return psas == nil || snapshot.ReplaceDevices(ctx, e.Obj, psas, e.replacedSlices()...)
	case flavorassigner.Preempt, flavorassigner.DeferredFit:
		if psas := e.deviceAssignments(log, snapshot, cq); psas != nil {
			snapshot.TakeFreeDevices(ctx, e.Obj, psas)
		}
	}
	return true
}

// deviceAssignments returns the entry's assignment for the device check, or nil when the
// check does not apply because another assignment planner places without it.
func (e *entry) deviceAssignments(log logr.Logger, snapshot *schdcache.Snapshot, cq *schdcache.ClusterQueueSnapshot) []kueue.PodSetAssignment {
	if !plannersWithDevicesSupport.Has(cq.AssignmentPlanner) || !snapshot.UsesDevices(e.Obj) {
		return nil
	}
	return e.assignment.ToAPI(log, e.Obj)
}

// replacedSlices returns the slice that the entry replaces. The replacement takes over
// its devices, as its assignment covers them.
func (e *entry) replacedSlices() []workload.Reference {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesWithTAS) {
		return nil
	}
	if target := workloadslicing.ReplacedSliceTarget(e.Obj, e.preemptionTargets); target != nil {
		return []workload.Reference{workload.Key(target.WorkloadInfo.Obj)}
	}
	return nil
}
