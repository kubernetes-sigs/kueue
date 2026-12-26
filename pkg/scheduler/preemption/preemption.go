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
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/classical"
	configurable "sigs.k8s.io/kueue/pkg/scheduler/preemption/config"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/fairsharing"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/limits"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	cmputil "sigs.k8s.io/kueue/pkg/util/cmp"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	"sigs.k8s.io/kueue/pkg/util/logging"
	"sigs.k8s.io/kueue/pkg/util/priority"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/routine"
	"sigs.k8s.io/kueue/pkg/workload"
)

const parallelPreemptions = 8

// PendingWorkloadsProvider returns the pending workloads currently queued in cqName
// (sorted in queue head order) along with the ClusterQueue's queueing strategy.
type PendingWorkloadsProvider func(cqName kueue.ClusterQueueReference) ([]*workload.Info, kueue.QueueingStrategy)

type Preemptor struct {
	clock clock.Clock

	client   client.Client
	recorder events.EventRecorder

	workloadOrdering   workload.Ordering
	enableFairSharing  bool
	fsStrategies       []fairsharing.Strategy
	pendingWorkloads   PendingWorkloadsProvider
	quotaCheckStrategy config.QuotaCheckStrategy
	resourceFormatter  *resources.ResourceFormatter

	enabledAfs             bool
	roleTracker            *roletracker.RoleTracker
	customLabels           *metrics.CustomLabels
	preemptionExpectations *expectations.Store
	preemptionLimitTracker *limits.PreemptionLimitTracker
	// limitsSnapshot holds the PreemptionLimits enforced in the current scheduling cycle.
	limitsSnapshot *limits.PreemptionLimitsSnapshot
	// retryAt holds the earliest retry time from failed attempts until TakeRetryAt clears it.
	retryAt *time.Time
	// blockingLimit holds information about the PreemptionLimit blocking candidate
	// selection across exhausted strategy iterations (keeping the limit expected to
	// unlock candidates at the earliest possible time) until TakeBlockingLimit clears it.
	blockingLimit *policy.BlockingPreemptionLimit
	// candidateSearchFailed records whether any candidate search failed since the last reset.
	candidateSearchFailed bool
}

// PreemptionStrategy represents a singular set of ordered potential preemption candidates.
// One strategy maps to a single, isolated attempt at finding a possible preemption result.
type PreemptionStrategy struct {
	// candidates is a dynamic iterator over preemption candidates
	// in order of decreasig preemption appeal.
	candidates iter.Seq[*Target]
	// allowBorrowing determines wheteher borrowing is enabled in the scope of this strategy.
	allowBorrowing bool
	// pCtx represents the active preemption context.
	// The context is shared across all iterations of this strategy's candidates.
	// Warning: Eeach time a candidate is yielded, it is preempted from the active context.
	pCtx *preemptionCtx
	// verify checks whether the final target set satisfies this strategy's invariants.
	// If nil, any target set that fits is valid. It returns whether the target set is valid
	// and an optional failure reason.
	verify func(targets []*Target) (bool, string)
	// targetsByKey indexes candidates yielded via Candidates() by their workload key.
	targetsByKey map[workload.Reference]*Target
}

var _ simulator.PreemptionFilter = (*PreemptionStrategy)(nil)

type strategyOption func(*PreemptionStrategy)

func withVerify(verify func(targets []*Target) (bool, string)) strategyOption {
	return func(ps *PreemptionStrategy) {
		ps.verify = verify
	}
}

func newPreemptionStrategy(
	candidates iter.Seq[*Target],
	allowBorrowing bool,
	pCtx *preemptionCtx,
	opts ...strategyOption,
) PreemptionStrategy {
	ps := PreemptionStrategy{
		candidates:     candidates,
		allowBorrowing: allowBorrowing,
		pCtx:           pCtx,
		targetsByKey:   make(map[workload.Reference]*Target),
	}
	for _, opt := range opts {
		opt(&ps)
	}

	return ps
}

// Candidates returns a lazy sequence of candidate workload keys for this strategy.
func (ps *PreemptionStrategy) Candidates() iter.Seq[workload.Reference] {
	return func(yield func(workload.Reference) bool) {
		for target := range ps.candidates {
			wlKey := workload.Key(target.WorkloadInfo.Obj)
			ps.targetsByKey[wlKey] = target
			if !yield(wlKey) {
				return
			}
		}
	}
}

func (ps *PreemptionStrategy) PreemptWorkload(wlKey workload.Reference) {
	if t, ok := ps.targetsByKey[wlKey]; ok {
		if _, inSnapshot := t.WorkloadCq.Workloads[wlKey]; inSnapshot {
			ps.pCtx.snapshot.RemoveWorkload(t.WorkloadInfo)
		}
	}
}

func (ps *PreemptionStrategy) UnpreemptWorkload(wlKey workload.Reference) {
	if t, ok := ps.targetsByKey[wlKey]; ok {
		if _, inSnapshot := t.WorkloadCq.Workloads[wlKey]; !inSnapshot {
			ps.pCtx.snapshot.AddWorkload(t.WorkloadInfo)
		}
	}
}

func (ps *PreemptionStrategy) MayFit() bool {
	return workloadQuotaFits(ps.pCtx, ps.allowBorrowing)
}

// Reset restores any workloads still preempted in the strategy back to the snapshot.
func (ps *PreemptionStrategy) Reset() {
	for wlKey := range ps.targetsByKey {
		ps.UnpreemptWorkload(wlKey)
	}
}

// GetTargets checks whether the given preemptedWorkloads satisfy quota and strategy
// verification, and restores the snapshot before returning the corresponding targets.
func (ps *PreemptionStrategy) GetTargets(preemptedWorkloads []workload.Reference) ([]*Target, error) {
	ps.Reset()
	if len(preemptedWorkloads) == 0 {
		ps.pCtx.log.V(5).Info("No workloads preempted during simulation",
			"preemptingWorkload", klog.KObj(ps.pCtx.preemptor.Obj))
		return nil, nil
	}
	defer ps.Reset()
	targets := make([]*Target, 0, len(preemptedWorkloads))
	for _, wlKey := range preemptedWorkloads {
		t, ok := ps.targetsByKey[wlKey]
		if !ok {
			return nil, fmt.Errorf("preempted workload %q is not a candidate in this preemption strategy", wlKey)
		}
		ps.PreemptWorkload(wlKey)
		targets = append(targets, t)
	}
	if !ps.MayFit() {
		if logV := ps.pCtx.log.V(5); logV.Enabled() {
			logV.Info("Discarding preemption targets: insufficient quota",
				"preemptingWorkload", klog.KObj(ps.pCtx.preemptor.Obj),
				"targets", logging.GetObjectReferences(targets))
		}
		return nil, nil
	}
	if ps.verify != nil {
		if valid, reason := ps.verify(targets); !valid {
			if logV := ps.pCtx.log.V(5); logV.Enabled() {
				logV.Info("Discarding preemption targets: strategy verification failed",
					"preemptingWorkload", klog.KObj(ps.pCtx.preemptor.Obj),
					"targets", logging.GetObjectReferences(targets),
					"reason", reason)
			}
			return nil, nil
		}
	}
	if logV := ps.pCtx.log.V(5); logV.Enabled() {
		logV.Info("Preemption target search succeeded",
			"preemptingWorkload", klog.KObj(ps.pCtx.preemptor.Obj),
			"targets", logging.GetObjectReferences(targets))
	}
	return targets, nil
}

type preemptionCtx struct {
	log                        logr.Logger
	clock                      clock.Clock
	client                     client.Client
	workloadOrdering           workload.Ordering
	pendingWorkloads           PendingWorkloadsProvider
	quotaCheckStrategy         config.QuotaCheckStrategy
	resourceFormatter          *resources.ResourceFormatter
	skipAncestorInflationCheck bool
	preemptor                  workload.Info
	replacedWorkload           *workload.Info
	preemptorCQ                *schdcache.ClusterQueueSnapshot
	snapshot                   *schdcache.Snapshot
	workloadUsage              workload.Usage
	requestedQuota             resources.FlavorResourceQuantities
	tasRequests                schdcache.WorkloadTASRequests
	assignment                 flavorassigner.Assignment
	frsNeedPreemption          sets.Set[resources.FlavorResource]
	configurableEvaluator      *configurable.PreemptionEvaluator
	nodeFeasibilityEvaluator   simulator.NodeFeasibilityEvaluator
	// shrinkingPlan is the plan whose shrink pass is walking the candidates of
	// a strategy right now, nil otherwise. A candidate that the strategy offers
	// to that pass is not evicted: it shrinks, or stays as it is if it cannot
	// shrink.
	shrinkingPlan *partialPlan
}

type strategyOptions struct {
	nodeFeasibilityEvaluator simulator.NodeFeasibilityEvaluator
}

// StrategyOption configures preemption strategy evaluation.
type StrategyOption func(*strategyOptions)

// WithNodeFeasibilityEvaluator sets the NodeFeasibilityEvaluator used when evaluating
// topology feasibility during preemption.
func WithNodeFeasibilityEvaluator(evaluator simulator.NodeFeasibilityEvaluator) StrategyOption {
	return func(o *strategyOptions) {
		o.nodeFeasibilityEvaluator = evaluator
	}
}

func New(
	cl client.Client,
	workloadOrdering workload.Ordering,
	recorder events.EventRecorder,
	fs *config.FairSharing,
	enabledAfs bool,
	clock clock.Clock,
	tracker *roletracker.RoleTracker,
	preemptionExpectations *expectations.Store,
	customLabels *metrics.CustomLabels,
	preemptionLimitTracker *limits.PreemptionLimitTracker,
) *Preemptor {
	p := &Preemptor{
		clock:                  clock,
		client:                 cl,
		recorder:               recorder,
		workloadOrdering:       workloadOrdering,
		enableFairSharing:      fairsharing.Enabled(fs),
		fsStrategies:           parseStrategies(fs),
		enabledAfs:             enabledAfs,
		roleTracker:            tracker,
		customLabels:           customLabels,
		preemptionExpectations: preemptionExpectations,
		preemptionLimitTracker: preemptionLimitTracker,
	}
	return p
}

// WithPendingWorkloads configures the lookup and quota-check settings used during
// fair-sharing preemption verification to inspect waiting workloads in sibling queues.
func (p *Preemptor) WithPendingWorkloads(
	provider PendingWorkloadsProvider,
	quotaCheckStrategy config.QuotaCheckStrategy,
	resourceFormatter *resources.ResourceFormatter,
) *Preemptor {
	p.pendingWorkloads = provider
	p.quotaCheckStrategy = quotaCheckStrategy
	p.resourceFormatter = resourceFormatter
	return p
}

// VulnerableAncestors returns the set of ancestor Cohorts along cq's path to root
// (excluding root itself) at or above which admitting wl with usage would leave an
// enclosing Cohort vulnerable to immediate fair-sharing counter-preemption by a
// runnable waiting workload in a sibling subtree. Evaluates each ancestor at most
// once in a single top-down pass.
func (p *Preemptor) VulnerableAncestors(
	ctx context.Context,
	log logr.Logger,
	wl workload.Info,
	cq *schdcache.ClusterQueueSnapshot,
	assignment flavorassigner.Assignment,
	usage workload.Usage,
	snapshot *schdcache.Snapshot,
	replacedWorkload *workload.Info,
) sets.Set[kueue.CohortReference] {
	if !features.Enabled(features.FairSharingVerifyFinalTargets) {
		return nil
	}
	if !p.enableFairSharing || p.pendingWorkloads == nil || !cq.HasParent() {
		return nil
	}
	var ancestors []*schdcache.CohortSnapshot
	for cohort := range cq.PathParentToRoot() {
		if !cohort.HasParent() {
			break
		}
		ancestors = append(ancestors, cohort)
	}
	if len(ancestors) == 0 {
		return nil
	}

	pCtx := &preemptionCtx{
		log:                log,
		clock:              p.clock,
		client:             p.client,
		workloadOrdering:   p.workloadOrdering,
		pendingWorkloads:   p.pendingWorkloads,
		quotaCheckStrategy: p.quotaCheckStrategy,
		resourceFormatter:  p.resourceFormatter,
		preemptor:          wl,
		replacedWorkload:   replacedWorkload,
		preemptorCQ:        cq,
		snapshot:           snapshot,
		assignment:         assignment,
		workloadUsage:      usage,
	}
	revert := cq.SimulateUsageAddition(usage)
	defer revert()

	// Walk top-down (closest to root first): if an ancestor at index i is
	// vulnerable, every lower ancestor 0..i is also vulnerable at or above.
	for i, cohort := range slices.Backward(ancestors) {
		afterDRS := cohort.DominantResourceShare()
		if !afterDRS.IsBorrowing() {
			continue
		}
		anc := ancestorSubtree{
			name:      string(cohort.GetName()),
			almostLCA: cohort,
			parentLCA: cohort.Parent(),
			cohort:    cohort,
		}
		if counterWl, _ := findCounterPreemptingSiblingWorkload(ctx, p, pCtx, anc, afterDRS, p.fsStrategies); counterWl != nil {
			vulnerable := sets.New[kueue.CohortReference]()
			for j := 0; j <= i; j++ {
				vulnerable.Insert(ancestors[j].GetName())
			}
			return vulnerable
		}
	}
	return nil
}

// HasStrongerWaitingSibling reports whether admitting wl with usage into cq
// would leave cq or any of its ancestor Cohorts immediately beaten by a runnable
// waiting workload in a sibling subtree (either via counter-preemption or via
// equal-DRS admission tie-breaking). Used to reduce partial-admission counts to a
// share that will not immediately lose admission or be counter-preempted.
func (p *Preemptor) HasStrongerWaitingSibling(
	ctx context.Context,
	log logr.Logger,
	wl workload.Info,
	cq *schdcache.ClusterQueueSnapshot,
	assignment flavorassigner.Assignment,
	usage workload.Usage,
	snapshot *schdcache.Snapshot,
	replacedWorkload *workload.Info,
) bool {
	if !features.Enabled(features.FairSharingVerifyFinalTargets) {
		return false
	}
	if !p.enableFairSharing || p.pendingWorkloads == nil || !cq.HasParent() {
		return false
	}

	pCtx := &preemptionCtx{
		log:                log,
		clock:              p.clock,
		client:             p.client,
		workloadOrdering:   p.workloadOrdering,
		pendingWorkloads:   p.pendingWorkloads,
		quotaCheckStrategy: p.quotaCheckStrategy,
		resourceFormatter:  p.resourceFormatter,
		preemptor:          wl,
		replacedWorkload:   replacedWorkload,
		preemptorCQ:        cq,
		snapshot:           snapshot,
		assignment:         assignment,
		workloadUsage:      usage,
	}
	revert := cq.SimulateUsageAddition(usage)
	defer revert()

	var ancestors []ancestorSubtree
	ancestors = append(ancestors, ancestorSubtree{
		name:      string(cq.Name),
		almostLCA: cq,
		parentLCA: cq.Parent(),
		cq:        cq,
	})
	for cohort := range cq.PathParentToRoot() {
		if !cohort.HasParent() {
			break
		}
		ancestors = append(ancestors, ancestorSubtree{
			name:      string(cohort.GetName()),
			almostLCA: cohort,
			parentLCA: cohort.Parent(),
			cohort:    cohort,
		})
	}

	for _, anc := range slices.Backward(ancestors) {
		afterDRS := anc.almostLCA.DominantResourceShare()
		if !afterDRS.IsBorrowing() {
			continue
		}
		if wl, _ := findStrongerWaitingSiblingForFit(ctx, p, pCtx, anc, afterDRS, p.fsStrategies); wl != nil {
			return true
		}
	}
	return false
}

type Target = policy.Target

// ensures that Target implements ObjectRefProvider interface at compile time
var _ logging.ObjectRefProvider = (*Target)(nil)

func WorkloadReplacements(targets []*Target) []schdcache.WorkloadReplacement {
	replacements := make([]schdcache.WorkloadReplacement, 0, len(targets))
	for _, target := range targets {
		replacement := schdcache.WorkloadReplacement{Full: target.WorkloadInfo}
		if target.PartialPreemption != nil {
			replacement.Reduced = target.PartialPreemption.ReducedInfo
		}
		replacements = append(replacements, replacement)
	}
	return replacements
}

func (p *Preemptor) GetPreemptionStrategyIterator(
	ctx context.Context,
	wl workload.Info,
	snapshot *schdcache.Snapshot,
	assignment flavorassigner.Assignment,
	opts ...StrategyOption,
) iter.Seq[PreemptionStrategy] {
	return p.getPreemptionStrategyIterator(ctx, p.buildContext(ctx, wl, assignment, snapshot, opts...))
}

func (p *Preemptor) getPreemptionStrategyIterator(ctx context.Context, preemptionCtx *preemptionCtx) iter.Seq[PreemptionStrategy] {
	var strategies iter.Seq[PreemptionStrategy]
	if p.enableFairSharing {
		strategies = fairPreemptionStrategy(ctx, p, preemptionCtx, p.fsStrategies)
	} else {
		strategies = classicalPreemptionStrategy(ctx, p, preemptionCtx)
	}
	return func(yield func(PreemptionStrategy) bool) {
		for strategy := range strategies {
			if !yield(strategy) {
				return
			}
		}
		// Early exit means a strategy was accepted, so nothing needs a retry.
		p.retryAt = cmputil.EarliestTime(p.retryAt, preemptionCtx.configurableEvaluator.RetryAt())
		p.blockingLimit = p.blockingLimit.Earlier(preemptionCtx.configurableEvaluator.BlockingLimit())
	}
}

// GetTargetsWithStrategy returns the workloads to evict using the provided preemption strategies.
func (p *Preemptor) GetTargetsWithStrategy(ctx context.Context, strategies iter.Seq[PreemptionStrategy]) []*Target {
	return p.getTargets(ctx, strategies)
}

func (p *Preemptor) buildContext(
	ctx context.Context,
	wl workload.Info,
	assignment flavorassigner.Assignment,
	snapshot *schdcache.Snapshot,
	opts ...StrategyOption,
) *preemptionCtx {
	options := &strategyOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(options)
		}
	}
	log := log.FromContext(ctx)
	cq := snapshot.ClusterQueue(wl.ClusterQueue)

	var tasRequests schdcache.WorkloadTASRequests
	if features.Enabled(features.TopologyAwareScheduling) {
		tasRequests = assignment.WorkloadsTopologyRequests(log, &wl, cq)
	}

	requestedQuota := assignment.TotalRequestsFor(log, &wl)

	return &preemptionCtx{
		log:                log,
		clock:              p.clock,
		client:             p.client,
		workloadOrdering:   p.workloadOrdering,
		pendingWorkloads:   p.pendingWorkloads,
		quotaCheckStrategy: p.quotaCheckStrategy,
		resourceFormatter:  p.resourceFormatter,
		preemptor:          wl,
		preemptorCQ:        cq,
		snapshot:           snapshot,
		tasRequests:        tasRequests,
		assignment:         assignment,
		frsNeedPreemption:  flavorResourcesNeedPreemption(assignment),
		workloadUsage: workload.Usage{
			Quota: workload.ResourceUsage{
				Assigned: quotaToAdd(&wl, requestedQuota),
			},
			TAS: wl.TASUsage(),
		},
		requestedQuota:           requestedQuota,
		configurableEvaluator:    p.newConfigurableEvaluator(ctx, log, cq, &wl),
		nodeFeasibilityEvaluator: options.nodeFeasibilityEvaluator,
	}
}

// SnapshotPreemptionLimits takes the snapshot of the PreemptionLimits enforced in the
// current scheduling cycle, from the PreemptionLimitTracker only, so that the
// PreemptionLimits are consistent with their recorded preemptions.
func (p *Preemptor) SnapshotPreemptionLimits() {
	p.limitsSnapshot = nil
	if !features.Enabled(features.ConfigurablePreemptionLimits) || p.preemptionLimitTracker == nil {
		return
	}
	p.limitsSnapshot = p.preemptionLimitTracker.Snapshot(p.clock.Now())
}

// WithinPreemptionLimits reports whether the configurable preemptions in targets
// fit within the remaining PreemptionLimits in the current snapshot.
func (p *Preemptor) WithinPreemptionLimits(targets []*Target) bool {
	preemptions := make([]policy.ConsumedLimits, 0, len(targets))
	for _, target := range targets {
		if data := target.ConfigurablePreemptionReasonData; data != nil {
			preemptions = append(preemptions, data.ConsumedLimits)
		}
	}
	return p.limitsSnapshot.WithinLimits(preemptions)
}

// TakeRetryAt returns and clears the earliest retry timestamp from failed
// preemption attempts since the last call, or nil if none.
func (p *Preemptor) TakeRetryAt() *time.Time {
	retryAt := p.retryAt
	p.retryAt = nil
	return retryAt
}

// TakeBlockingLimit returns and clears the recorded BlockingPreemptionLimit
// from failed preemption attempts since the last call, or nil if none.
func (p *Preemptor) TakeBlockingLimit() *policy.BlockingPreemptionLimit {
	blockingLimit := p.blockingLimit
	p.blockingLimit = nil
	return blockingLimit
}

// TakeCandidateSearchFailed reports whether any candidate search failed since
// the last call and clears the flag.
func (p *Preemptor) TakeCandidateSearchFailed() bool {
	failed := p.candidateSearchFailed
	p.candidateSearchFailed = false
	return failed
}

// quotaToAdd returns the usage that admitting wl adds to the snapshot. A preemptor
// taking a second pass keeps its quota reservation, which the snapshot already
// counts, so it adds no usage and only its topology assignment has to fit.
func quotaToAdd(wl *workload.Info, requestedQuota resources.FlavorResourceQuantities) resources.FlavorResourceQuantities {
	if !workload.NeedsSecondPass(wl.Obj) {
		return requestedQuota
	}
	quota := make(resources.FlavorResourceQuantities, len(requestedQuota))
	for fr := range requestedQuota {
		// The flavor-resource stays in the map with a zero amount: the borrowing
		// checks loop over this map and add each amount to the usage of the
		// ClusterQueue, so a missing entry would skip the check.
		quota[fr] = resources.NewAmount(0)
	}
	return quota
}

// Resolved once per attempt: both algorithms evaluate several triggers, and the
// PreemptionConfig must not be re-read for each of them.
// Returns nil if the ConfigurablePreemptions feature is disabled, or the ClusterQueue
// references no PreemptionConfig or one that is not in the snapshot.
func (p *Preemptor) newConfigurableEvaluator(ctx context.Context, log logr.Logger, cq *schdcache.ClusterQueueSnapshot, preemptor *workload.Info) *configurable.PreemptionEvaluator {
	if !features.Enabled(features.ConfigurablePreemptions) || cq == nil || cq.PreemptionConfigName == nil {
		return nil
	}
	if cq.PreemptionConfig == nil {
		log.Error(nil, "PreemptionConfig not found, skipping configurable preemptions", "preemptionConfigName", *cq.PreemptionConfigName)
		p.candidateSearchFailed = true
		return nil
	}
	evaluator, err := configurable.NewEvaluatorForPreemptionConfig(ctx, log, p.clock, cq.PreemptionConfig, p.limitsSnapshot, p.preemptionExpectations,
		preemptor, p.candidatesOrdering(log, cq.Name))
	if err != nil {
		log.Error(err, "Failed to initialize configurable preemption evaluator", "preemptionConfigName", *cq.PreemptionConfigName)
		p.candidateSearchFailed = true
	}
	return evaluator
}

// candidatesOrdering returns the order in which the preemption candidates are
// considered for a preemptor of the given ClusterQueue.
func (p *Preemptor) candidatesOrdering(log logr.Logger, cq kueue.ClusterQueueReference) func(a, b *workload.Info) int {
	return func(a, b *workload.Info) int {
		return policy.CandidatesOrdering(log, p.enabledAfs, a, b, cq, p.clock.Now())
	}
}

var HumanReadablePreemptionReasons = map[string]string{
	kueue.InClusterQueueReason:                "prioritization in the ClusterQueue",
	kueue.InCohortReclamationReason:           "reclamation within the cohort",
	kueue.InCohortFairSharingReason:           "Fair Sharing within the cohort",
	kueue.InCohortReclaimWhileBorrowingReason: "reclamation within the cohort while borrowing",
	kueue.ConfigurablePreemptionReason:        "the configured preemption rules",
	"":                                        "UNKNOWN",
}

func priorityInfo(log logr.Logger, w *kueue.Workload) (effectivePri int64, basePri, boost int32) {
	basePri = priority.Priority(w)
	effectivePri = priority.EffectivePriority(log, w)
	boost = priority.PriorityBoost(w)
	return effectivePri, basePri, boost
}

func preemptionMessage(preemptor *kueue.Workload, reason, preemptorPath, preempteePath string) string {
	wUID := cmp.Or(string(preemptor.UID), "UNKNOWN")
	uid := preemptor.Labels[constants.JobUIDLabel]
	jUID := cmp.Or(uid, "UNKNOWN")
	preemptorMsgPath := cmp.Or(preemptorPath, "UNKNOWN")
	preempteeMsgPath := cmp.Or(preempteePath, "UNKNOWN")
	return fmt.Sprintf(
		"Preempted to accommodate a workload (UID: %s, JobUID: %s) due to %s; preemptor path: %s; preemptee path: %s",
		wUID,
		jUID,
		HumanReadablePreemptionReasons[reason],
		preemptorMsgPath,
		preempteeMsgPath,
	)
}

// targetDeleted reports whether err means that the target was deleted after
// the snapshot, for example with its Deployment. Such a target needs no
// preemption: the cache drops it on its Delete event, which also requeues the
// inadmissible Workloads.
func targetDeleted(log logr.Logger, err error, target *Target, preemptor *workload.Info) bool {
	if !apierrors.IsNotFound(err) {
		return false
	}
	log.V(3).Info("Preemption target was already deleted",
		"targetWorkload", klog.KObj(target.WorkloadInfo.Obj),
		"preemptingWorkload", klog.KObj(preemptor.Obj))
	return true
}

func (p *Preemptor) SatisfyPreemptionExpectation(log logr.Logger, wl *kueue.Workload) {
	targetKey := types.NamespacedName{Name: wl.Name, Namespace: wl.Namespace}
	p.preemptionExpectations.ObservedUID(log, targetKey, wl.UID)
}

// IssuePreemptions marks the target workloads as evicted.
func (p *Preemptor) IssuePreemptions(
	ctx context.Context,
	cache *schdcache.Cache,
	preemptor *workload.Info,
	targets []*Target,
	snap *schdcache.ClusterQueueSnapshot,
) (preempted int, failedPreemptions int, exampleError error) {
	log := ctrl.LoggerFrom(ctx)
	errCh := routine.NewErrorChannel()
	ctx, cancel := context.WithCancel(ctx)
	var successfullyPreempted atomic.Int64
	var preemptionErrors atomic.Int64
	// recordedAt holds the timestamp recorded for each target whose preemption counts against PreemptionLimits.
	recordedAt := make([]*time.Time, len(targets))
	defer cancel()
	workqueue.ParallelizeUntil(ctx, parallelPreemptions, len(targets), func(i int) {
		target := targets[i]
		targetKey := types.NamespacedName{Name: target.WorkloadInfo.Obj.Name, Namespace: target.WorkloadInfo.Obj.Namespace}
		if target.PartialPreemption != nil {
			pp := target.PartialPreemption
			if currentRetained, ok := workload.PreemptionRetainedCount(target.WorkloadInfo.Obj, pp.PodSet); ok && currentRetained <= pp.RetainedCount {
				log.V(3).Info("Partial preemption ongoing", "targetWorkload", klog.KObj(target.WorkloadInfo.Obj), "preemptingWorkload", klog.KObj(preemptor.Obj))
			} else if err := p.partiallyPreempt(ctx, preemptor, target); err != nil && !targetDeleted(log, err, target, preemptor) {
				errCh.SendErrorWithCancel(err, cancel)
				preemptionErrors.Add(1)
				return
			}
			successfullyPreempted.Add(1)
			return
		}
		if workload.IsEvicted(target.WorkloadInfo.Obj) {
			log.V(3).Info("Preemption ongoing", "targetWorkload", klog.KObj(target.WorkloadInfo.Obj), "preemptingWorkload", klog.KObj(preemptor.Obj))
			successfullyPreempted.Add(1)
			p.preemptionExpectations.ObservedUID(log, targetKey, target.WorkloadInfo.Obj.UID)
			return
		}
		if !p.preemptionExpectations.Satisfied(log, targetKey) {
			log.V(3).Info("Preemption already issued, waiting for observation",
				"targetWorkload", klog.KObj(target.WorkloadInfo.Obj),
				"preemptingWorkload", klog.KObj(preemptor.Obj))
			successfullyPreempted.Add(1)
			return
		}

		preemptorPath := buildCQPath(string(preemptor.ClusterQueue), snap)
		preempteePath := buildCQPath(string(target.WorkloadInfo.ClusterQueue), target.WorkloadCq)

		p.preemptionExpectations.ExpectUIDs(log, targetKey, []types.UID{target.WorkloadInfo.Obj.UID})

		message, underlyingCause := messageAndUnderlyingCause(log, target, preemptor, preemptorPath, preempteePath)

		wlCopy := target.WorkloadInfo.Obj.DeepCopy()
		err := workload.Evict(
			ctx, p.client, p.recorder, wlCopy, kueue.WorkloadEvictedByPreemption, message, underlyingCause, p.clock, cache.RecordLocalQueueMetricsForWorkload, p.roleTracker, p.customLabels,
			workload.WithEvictCustomPrepare(func(wl *kueue.Workload) {
				workload.SetPreemptedCondition(wl, p.clock.Now(), target.Reason, message)
			}),
			workload.WithEvictLooseOnApply(), workload.WithEvictRetryOnConflict(),
		)
		if err != nil {
			p.preemptionExpectations.ObservedUID(log, targetKey, target.WorkloadInfo.Obj.UID)
			if targetDeleted(log, err, target, preemptor) {
				successfullyPreempted.Add(1)
				return
			}
			errCh.SendErrorWithCancel(err, cancel)
			preemptionErrors.Add(1)
			return
		}
		if wlCopy.Status.Admission == nil {
			// Evict retried and found the target without a quota reservation, so it did not evict it.
			log.V(3).Info("Preemption skipped, the target has no quota reservation", "targetWorkload", klog.KObj(target.WorkloadInfo.Obj), "preemptingWorkload", klog.KObj(preemptor.Obj))
			successfullyPreempted.Add(1)
			p.preemptionExpectations.ObservedUID(log, targetKey, target.WorkloadInfo.Obj.UID)
			return
		}
		recordedAt[i] = p.recordConsumedLimitsInTracker(target)
		preemptorEffPri, preemptorBase, preemptorBoost := priorityInfo(log, preemptor.Obj)
		targetEffPri, targetBase, targetBoost := priorityInfo(log, target.WorkloadInfo.Obj)
		log.V(3).Info("Preempted", "targetWorkload", klog.KObj(target.WorkloadInfo.Obj), "preemptingWorkload", klog.KObj(preemptor.Obj), "preemptorUID", string(preemptor.Obj.UID),
			"preemptorJobUID", preemptor.Obj.Labels[constants.JobUIDLabel], "reason", target.Reason, "message", message, "targetClusterQueue", klog.KRef("", string(target.WorkloadInfo.ClusterQueue)),
			"preemptorPath", preemptorPath, "preempteePath", preempteePath,
			"preemptorEffectivePriority", preemptorEffPri, "preemptorBoost", preemptorBoost,
			"targetEffectivePriority", targetEffPri, "targetBoost", targetBoost)
		p.recorder.Eventf(target.WorkloadInfo.Obj, nil, corev1.EventTypeNormal, "Preempted", "Preempted",
			message+fmt.Sprintf("; preemptor effective priority: %d (base: %d, boost: %d); preemptee effective priority: %d (base: %d, boost: %d)",
				preemptorEffPri, preemptorBase, preemptorBoost, targetEffPri, targetBase, targetBoost))
		p.recorder.Eventf(preemptor.Obj, nil, corev1.EventTypeNormal, "PreemptedWorkload", "PreemptedWorkload",
			"Preempted workload %s (UID: %s) in ClusterQueue %s; preemptor effective priority: %d (base: %d, boost: %d); preemptee effective priority: %d (base: %d, boost: %d)",
			klog.KObj(target.WorkloadInfo.Obj), target.WorkloadInfo.Obj.UID, target.WorkloadInfo.ClusterQueue,
			preemptorEffPri, preemptorBase, preemptorBoost, targetEffPri, targetBase, targetBoost)
		workload.ReportPreemption(preemptor.ClusterQueue, target.Reason, target.WorkloadInfo.ClusterQueue, p.roleTracker, p.customLabels)
		successfullyPreempted.Add(1)
	})
	p.recordConsumedLimitsInSnapshot(targets, recordedAt)
	return int(successfullyPreempted.Load()), int(preemptionErrors.Load()), errCh.ReceiveError()
}

func (p *Preemptor) recordConsumedLimitsInTracker(target *Target) *time.Time {
	if !features.Enabled(features.ConfigurablePreemptionLimits) || target.ConfigurablePreemptionReasonData == nil || p.preemptionLimitTracker == nil {
		return nil
	}
	ts := p.clock.Now()
	p.preemptionLimitTracker.Record(ts, target.ConfigurablePreemptionReasonData.ConsumedLimits)
	return &ts
}

// recordConsumedLimitsInSnapshot updates the cycle limitsSnapshot with the
// preemptions recorded in the tracker during IssuePreemptions. limitsSnapshot is
// not synchronized (scheduling is single-threaded), so this must run after
// ParallelizeUntil finishes.
func (p *Preemptor) recordConsumedLimitsInSnapshot(targets []*Target, recordedAt []*time.Time) {
	if p.limitsSnapshot == nil {
		return
	}
	for i, target := range targets {
		if recordedAt[i] != nil {
			p.limitsSnapshot.Record(*recordedAt[i], target.ConfigurablePreemptionReasonData.ConsumedLimits)
		}
	}
}

func messageAndUnderlyingCause(
	log logr.Logger,
	target *Target,
	preemptor *workload.Info,
	preemptorPath string,
	preempteePath string,
) (string, kueue.EvictionUnderlyingCause) {
	if target.Reason == kueue.ConfigurablePreemptionReason {
		if target.ConfigurablePreemptionReasonData != nil {
			message := target.ConfigurablePreemptionReasonData.EvictionMessage(preemptor.Obj)
			underlyingCause := kueue.EvictionUnderlyingCause(target.ConfigurablePreemptionReasonData.ConfigName)

			return message, underlyingCause
		}
		// Not expected: the configurable preemption evaluator always sets this data, so
		// reaching this point means an invariant is broken. Fall back to the default message.
		log.V(1).Info("Configurable preemption reason data is missing; using default message",
			"targetWorkload", klog.KObj(target.WorkloadInfo.Obj),
			"preemptingWorkload", klog.KObj(preemptor.Obj))
	}

	message := preemptionMessage(preemptor.Obj, target.Reason, preemptorPath, preempteePath)
	return message, ""
}

type preemptionAttemptOpts struct {
	borrowing bool
}

// getTargets iterates over preemption strategies, each providing an ordered
// list of preemption candidates.
// It uses the context provided by the strategy, from which the yielded
// candidates are already removed, to determine if the workload fits after
// preempting the candidates so far.
// Once the Workload fits, the heuristic tries to add Workloads back, in the
// reverse order in which they were removed, while the incoming Workload still
// fits.
// With partial preemption, a partialPlan first makes room by shrinking victims.
func (p *Preemptor) getTargets(ctx context.Context, strategies iter.Seq[PreemptionStrategy]) []*Target {
	for strategy := range strategies {
		if targets := strategy.searchTargets(ctx, newPartialPlan(strategy)); len(targets) > 0 {
			return targets
		}
	}
	log.FromContext(ctx).V(5).Info("Preemption target search found no suitable targets")
	return nil
}

// searchTargets restores the snapshot before returning. A nil plan uses the
// original whole-eviction algorithm.
func (ps *PreemptionStrategy) searchTargets(ctx context.Context, plan *partialPlan) []*Target {
	if planned := plan.shrinkPass(ctx); planned != nil {
		return planned
	}
	var targets []*Target
	for candidate := range ps.candidates {
		targets = append(targets, candidate)
		if !workloadFits(ctx, ps.pCtx, ps.allowBorrowing) {
			continue
		}
		walked := plan.walkOrder(targets)
		targets = fillBackWorkloads(ctx, ps.pCtx, targets, ps.allowBorrowing)
		if planned := plan.evictionPass(ctx, walked); planned != nil {
			return planned
		}
		if !ps.accepts(ctx, targets) {
			break
		}
		restoreSnapshot(ps.pCtx.snapshot, targets)
		return targets
	}
	restoreSnapshot(ps.pCtx.snapshot, targets)
	return nil
}

// accepts tells whether the targets satisfy the invariants of the strategy, and
// logs the outcome of the search. The snapshot has to hold the state that the
// targets lead to.
func (ps *PreemptionStrategy) accepts(ctx context.Context, targets []*Target) bool {
	log := log.FromContext(ctx)
	if ps.verify != nil {
		if valid, reason := ps.verify(targets); !valid {
			if logV := log.V(5); logV.Enabled() {
				logV.Info("Discarding preemption targets: strategy verification failed",
					"preemptingWorkload", klog.KObj(ps.pCtx.preemptor.Obj),
					"targets", logging.GetObjectReferences(targets),
					"reason", reason)
			}
			return false
		}
	}
	if logV := log.V(5); logV.Enabled() {
		logV.Info("Preemption target search succeeded",
			"preemptingWorkload", klog.KObj(ps.pCtx.preemptor.Obj),
			"targets", logging.GetObjectReferences(targets))
	}
	return true
}

func restoreSnapshot(snapshot *schdcache.Snapshot, targets []*Target) {
	for _, t := range targets {
		snapshot.AddWorkload(t.WorkloadInfo)
	}
}

// fillBackWorkloads checks in the reverse order if any of the workloads can be added back.
func fillBackWorkloads(ctx context.Context, preemptionCtx *preemptionCtx, targets []*Target, allowBorrowing bool) []*Target {
	for i := len(targets) - 2; i >= 0; i-- {
		preemptionCtx.snapshot.AddWorkload(targets[i].WorkloadInfo)
		if workloadFits(ctx, preemptionCtx, allowBorrowing) {
			// O(1) deletion: copy the last element into index i and reduce size.
			targets[i] = targets[len(targets)-1]
			targets = targets[:len(targets)-1]
		} else {
			preemptionCtx.snapshot.RemoveWorkload(targets[i].WorkloadInfo)
		}
	}
	return targets
}

// parseStrategies converts the configured FairSharing preemption strategies into
// the functions to be used by the algorithm.
// This function takes advantage of the properties of the preemption algorithm and
// the fair sharing strategies.
// The number of functions returned might not match the input slice.
func parseStrategies(fs *config.FairSharing) []fairsharing.Strategy {
	if fs == nil || len(fs.PreemptionStrategies) == 0 {
		return []fairsharing.Strategy{fairsharing.LessThanOrEqualToFinalShare, fairsharing.LessThanInitialShare}
	}
	fsStrategies := make([]fairsharing.Strategy, len(fs.PreemptionStrategies))
	for i, strategy := range fs.PreemptionStrategies {
		switch strategy {
		case config.LessThanOrEqualToFinalShare:
			fsStrategies[i] = fairsharing.LessThanOrEqualToFinalShare
		case config.LessThanInitialShare:
			fsStrategies[i] = fairsharing.LessThanInitialShare
		}
	}
	return fsStrategies
}

// fsStrategyUnsatisfiable reports whether, given the preemptor's and the
// target's shares before any workload is removed, no candidate workload in
// the target ClusterQueue can pass either FairSharing strategy. When it
// returns true the per-candidate simulation in iterateWithFirstFsStrategy can
// be skipped, because every candidate is guaranteed to fail.
//
// A DominantResourceShare of +Inf means the node borrows while having a fair
// weight of 0, which the API defines as an infinite share. It cannot arise any
// other way, since a non-zero weight is validated to be greater than 10^-9.
// CompareDRS ranks such a node above every node that is not itself borrowing
// on a zero weight, so it returns 1. Both fair sharing strategies require the
// comparison to be <= 0 or < 0, so both fail:
//
//   - LessThanInitialShare compares against targetOldShare directly, which
//     this function already has.
//   - LessThanOrEqualToFinalShare compares against the target's share after
//     the candidate's usage is removed. Removing usage never changes the
//     target node's fair weight, and the lendable capacity the usage is
//     compared against is derived from quota alone, so the target's share
//     after removal is at most its share before removal. A target whose share
//     is not +Inf before removal is therefore not +Inf after removal either,
//     and CompareDRS returns 1 for it as well.
func fsStrategyUnsatisfiable(preemptorNewShare fairsharing.PreemptorNewShare, targetOldShare fairsharing.TargetOldShare) bool {
	return schdcache.DRS(preemptorNewShare).ZeroWeightBorrows() &&
		!schdcache.DRS(targetOldShare).ZeroWeightBorrows()
}

func flavorResourcesNeedPreemption(assignment flavorassigner.Assignment) sets.Set[resources.FlavorResource] {
	resPerFlavor := sets.New[resources.FlavorResource]()
	for _, ps := range assignment.PodSets {
		for res, flvAssignment := range ps.Flavors {
			if flvAssignment.Mode == flavorassigner.Preempt {
				resPerFlavor.Insert(resources.FlavorResource{Flavor: flvAssignment.Name, Resource: res})
			}
		}
	}
	return resPerFlavor
}

func findCandidatesForPolicy(
	log logr.Logger,
	wl *kueue.Workload,
	workloadsToFilter map[workload.Reference]*workload.Info,
	preemptionPolicy kueue.PreemptionPolicy,
	frsNeedPreemption sets.Set[resources.FlavorResource],
	workloadOrdering workload.Ordering,
) []*workload.Info {
	var candidates []*workload.Info
	for _, candidateWl := range workloadsToFilter {
		if !policy.SatisfiesPreemptionPolicy(
			log,
			wl,
			candidateWl.Obj,
			workloadOrdering,
			preemptionPolicy) {
			continue
		}

		if !classical.WorkloadUsesResources(candidateWl, frsNeedPreemption) {
			continue
		}
		candidates = append(candidates, candidateWl)
	}
	return candidates
}

// findCandidates obtains candidates for preemption within the ClusterQueue and
// cohort that respect the preemption policy and are using a resource that the
// preempting workload needs.
func (p *Preemptor) findCandidates(log logr.Logger, wl *kueue.Workload, cq *schdcache.ClusterQueueSnapshot, frsNeedPreemption sets.Set[resources.FlavorResource]) []*workload.Info {
	var candidates []*workload.Info

	if cq.Preemption.WithinClusterQueue != kueue.PreemptionPolicyNever {
		newCandidates := findCandidatesForPolicy(log, wl, cq.Workloads, cq.Preemption.WithinClusterQueue, frsNeedPreemption, p.workloadOrdering)
		candidates = append(candidates, newCandidates...)
	}

	if cq.HasParent() && cq.Preemption.ReclaimWithinCohort != kueue.PreemptionPolicyNever {
		for _, cohortCQ := range cq.Parent().Root().SubtreeClusterQueues() {
			if cq == cohortCQ || !cqIsBorrowing(cohortCQ, frsNeedPreemption) {
				// Can't reclaim quota from itself or ClusterQueues that are not borrowing.
				continue
			}
			newCandidates := findCandidatesForPolicy(log, wl, cohortCQ.Workloads, cq.Preemption.ReclaimWithinCohort, frsNeedPreemption, p.workloadOrdering)
			candidates = append(candidates, newCandidates...)
		}
	}
	return candidates
}

func cqIsBorrowing(cq *schdcache.ClusterQueueSnapshot, frsNeedPreemption sets.Set[resources.FlavorResource]) bool {
	if !cq.HasParent() {
		return false
	}
	for fr := range frsNeedPreemption {
		if cq.Borrowing(fr) {
			return true
		}
	}
	return false
}

// workloadFits determines if the workload can be admitted given the simulated usage
// of the snapshot: the quota must be available in the ClusterQueue and its cohort, if
// it belongs to one, and a topology assignment must be found if the workload requires
// one.
func workloadFits(ctx context.Context, preemptionCtx *preemptionCtx, allowBorrowing bool) bool {
	return workloadQuotaFits(preemptionCtx, allowBorrowing) && workloadTopologyFits(ctx, preemptionCtx)
}

// workloadQuotaFits determines if the quota requested by the workload is available in
// the ClusterQueue and its cohort, if it belongs to one.
func workloadQuotaFits(preemptionCtx *preemptionCtx, allowBorrowing bool) bool {
	for fr, v := range preemptionCtx.workloadUsage.Quota.Assigned {
		if !allowBorrowing && preemptionCtx.preemptorCQ.BorrowingWith(fr, v) {
			return false
		}
		if v.Cmp(preemptionCtx.preemptorCQ.Available(fr)) > 0 {
			return false
		}
	}
	return true
}

// workloadTopologyFits determines if a topology assignment can be found for the
// workload, given the simulated usage of the snapshot. It always succeeds if the
// workload has no topology requests.
func workloadTopologyFits(ctx context.Context, preemptionCtx *preemptionCtx) bool {
	tasResult := preemptionCtx.assignment.FindTopologyAssignments(
		ctx,
		preemptionCtx.preemptorCQ,
		preemptionCtx.tasRequests,
		schdcache.WithWorkloadInfo(&preemptionCtx.preemptor),
		schdcache.WithNodeFeasibilityEvaluator(preemptionCtx.nodeFeasibilityEvaluator),
		schdcache.WithDRAChecker(preemptionCtx.snapshot.DRAChecker),
	)
	return tasResult.Failure() == nil
}

// queueUnderNominalInResourcesNeedingPreemption checks whether the
// preemptor CQ's usage is strictly below nominal quota (usage < nominal)
// for all flavor-resources needing preemption.
func queueUnderNominalInResourcesNeedingPreemption(preemptionCtx *preemptionCtx) bool {
	for fr := range preemptionCtx.frsNeedPreemption {
		if preemptionCtx.preemptorCQ.QuotaFor(fr).Nominal.Cmp(preemptionCtx.preemptorCQ.ResourceNode.Usage[fr]) <= 0 {
			return false
		}
	}
	return true
}

// requestedFlavorResources returns the flavor-resources with a positive
// request assigned to the incoming workload.
func requestedFlavorResources(preemptionCtx *preemptionCtx) sets.Set[resources.FlavorResource] {
	frs := sets.New[resources.FlavorResource]()
	for fr, request := range preemptionCtx.requestedQuota {
		if request.CmpInt64(0) > 0 {
			frs.Insert(fr)
		}
	}
	return frs
}

// buildCQPath constructs a path like "/parent/.../cq" for a given ClusterQueue snapshot.
func buildCQPath(cqName string, cqSnap *schdcache.ClusterQueueSnapshot) string {
	parts := []string{cqName}
	for ancestor := range cqSnap.PathParentToRoot() {
		parts = append(parts, string(ancestor.GetName()))
	}
	// Reverse the slice since we want parent first
	slices.Reverse(parts)
	return "/" + strings.Join(parts, "/")
}
