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

package config

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/classical"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/config/filters"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/limits"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	cmputil "sigs.k8s.io/kueue/pkg/util/cmp"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	"sigs.k8s.io/kueue/pkg/workload"
)

// triggers lists the triggers in the order in which FindCandidates applies them.
var triggers = []kueuealpha.PreemptionConfigActivationTrigger{
	kueuealpha.Always,
	kueuealpha.InsufficientQuota,
	kueuealpha.QuotaFeasibleAndInsufficientTopology,
}

// PreemptionEvaluator selects the preemption candidates according to the configuration.
//
// FindCandidates is its entry point, yielding the candidates selected by the rules
// of the PreemptionConfig, while HasRules lets callers check upfront whether it may
// yield any candidate at all. A nil PreemptionEvaluator holds no rule, and therefore
// never yields any candidate.
type PreemptionEvaluator struct {
	ctx       context.Context
	log       logr.Logger
	clock     clock.Clock
	config    kueuealpha.PreemptionConfig
	preemptor *workload.Info
	// candidatesOrdering orders the candidates of a trigger from the most to the
	// least preferred one.
	candidatesOrdering func(a, b *workload.Info) int
	// preemptionLimiter enforces the PreemptionLimits applying to the PreemptionConfig.
	// It is nil when the ConfigurablePreemptionLimits feature is disabled.
	preemptionLimiter *limits.PreemptionLimiter
	// retryAt is the earliest time a skipped candidate may become eligible.
	retryAt *time.Time
	// blockingLimit holds information about the preemption limit blocking the
	// selection of some candidates. If multiple PreemptionLimits are blocking
	// selection, it contains the limit expected to unlock candidates at the
	// earliest possible time (breaking ties by lexicographically smallest limit
	// name). If selection is blocked and the limit is not expected to elapse at
	// any point, RetryAt is nil; otherwise retryAt <= blockingLimit.RetryAt.
	blockingLimit *policy.BlockingPreemptionLimit
}

// NewPreemptionEvaluator returns the PreemptionEvaluator of the given preemptor for the
// given PreemptionConfig, which yields the candidates of each trigger in the order defined
// by candidatesOrdering, within the PreemptionLimits enforced by preemptionLimiter.
func NewPreemptionEvaluator(
	ctx context.Context,
	log logr.Logger,
	clock clock.Clock,
	config kueuealpha.PreemptionConfig,
	preemptionLimiter *limits.PreemptionLimiter,
	preemptor *workload.Info,
	candidatesOrdering func(a, b *workload.Info) int,
) *PreemptionEvaluator {
	return &PreemptionEvaluator{
		ctx:                ctx,
		log:                log,
		clock:              clock,
		config:             config,
		preemptionLimiter:  preemptionLimiter,
		preemptor:          preemptor,
		candidatesOrdering: candidatesOrdering,
	}
}

// NewEvaluatorForPreemptionConfig returns the PreemptionEvaluator of the given preemptor for
// the PreemptionConfig with the given name, within the given limitsSnapshot. It returns nil if
// the PreemptionConfig cannot be read, or if ConfigurablePreemptionLimits is enabled and
// limitsSnapshot is nil or a PreemptionLimit in it is invalid.
func NewEvaluatorForPreemptionConfig(
	ctx context.Context,
	log logr.Logger,
	clock clock.Clock,
	cl client.Client,
	limitsSnapshot *limits.PreemptionLimitsSnapshot,
	preemptionExpectations *expectations.Store,
	preemptionConfigName string,
	preemptor *workload.Info,
	candidatesOrdering func(a, b *workload.Info) int,
) *PreemptionEvaluator {
	preemptionConfig := &kueuealpha.PreemptionConfig{}
	if err := cl.Get(ctx, client.ObjectKey{Name: preemptionConfigName}, preemptionConfig); err != nil {
		log.Error(err, "Failed to get PreemptionConfig", "preemptionConfigName", preemptionConfigName)
		return nil
	}
	var preemptionLimiter *limits.PreemptionLimiter
	if features.Enabled(features.ConfigurablePreemptionLimits) {
		// Fail closed so preemptions cannot exceed unreadable or invalid limits.
		if limitsSnapshot == nil {
			return nil
		}
		var err error
		preemptionLimiter, err = limits.NewPreemptionLimiter(log, limitsSnapshot, preemptionConfig, preemptionExpectations)
		if err != nil {
			log.Error(err, "Invalid PreemptionLimit, skipping configurable preemptions", "preemptionConfigName", preemptionConfigName)
			return nil
		}
	}
	return NewPreemptionEvaluator(ctx, log, clock, *preemptionConfig, preemptionLimiter, preemptor, candidatesOrdering)
}

// HasRules returns whether the PreemptionConfig holds any rule at all. It only
// inspects the configuration, without evaluating any candidate, so callers can
// cheaply tell whether FindCandidates may yield any candidate before running it.
func (p *PreemptionEvaluator) HasRules() bool {
	return p != nil && p.hasRulesFor(triggers...)
}

// RetryAt returns the earliest time a candidate skipped so far may become eligible,
// or nil if waiting alone would not make any eligible.
func (p *PreemptionEvaluator) RetryAt() *time.Time {
	if p == nil {
		return nil
	}
	return p.retryAt
}

// BlockingLimit returns the recorded BlockingPreemptionLimit, or nil if no
// candidate was skipped because of a PreemptionLimit.
func (p *PreemptionEvaluator) BlockingLimit() *policy.BlockingPreemptionLimit {
	if p == nil {
		return nil
	}
	return p.blockingLimit
}

// FindCandidates evaluates candidates across applicable PreemptionConfig
// triggers and yields them.
// Returns (interrupted = true) if at any point the yield method returns false.
// An evaluation error is logged and stops evaluation of subsequent triggers.
//
// Triggers are applied as a fallback in the order the API defines them: the Always
// trigger first, as a baseline, then InsufficientQuota while the quota is not sufficient,
// and finally QuotaFeasibleAndInsufficientTopology once the quota is sufficient but no
// topology assignment can be found.
//
// Whatever the trigger, candidates must use one of the flavor resources needing
// preemption, which frees the quota the preemptor needs, or hold TAS capacity on
// nodes of the flavors needing preemption, which frees node capacity in their
// topologies.
//
// Because candidates are removed from the snapshot as they are evaluated, subsequent
// fit checks observe the updated snapshot state, and the evaluator only returns
// candidates still admitted in the snapshot.
//
// Candidates exceeding the budget of a PreemptionLimit are skipped. The budget is
// shared by all the triggers of a call, and starts afresh at each call.
//
// With the WithFastFail option, no candidate is yielded if the candidates of all
// the triggers together cannot help, see allCandidatesLeadToNoFit.
func (p *PreemptionEvaluator) FindCandidates(
	snapshot *schdcache.Snapshot,
	frsNeedPreemption sets.Set[resources.FlavorResource],
	workloadQuotaFits func() bool,
	yield func(*policy.Target) bool,
	opts ...FindCandidatesOption,
) (interrupted bool) {
	var options findCandidatesOptions
	for _, opt := range opts {
		opt(&options)
	}
	yield = policy.YieldFromSnapshot(snapshot, yield)

	if !p.HasRules() {
		return
	}

	allCandidates := &allCandidatesCache{evaluator: p, snapshot: snapshot, frsNeedPreemption: frsNeedPreemption}
	if options.workloadFits != nil && p.allCandidatesLeadToNoFit(snapshot, allCandidates, options.workloadFits) {
		return
	}

	budget := p.preemptionLimiter.NewBudget()
	candidates, err := p.orderedCandidates(snapshot, kueuealpha.Always, allCandidates)
	if err != nil {
		return
	}
	if p.iterateOverCandidates(snapshot, candidates, budget, yield) {
		return true
	}

	if !p.hasConditionalRules() {
		// We iterated over all initial candidates.
		// Without conditional rules no more candidates can be yielded.
		return
	}

	if !workloadQuotaFits() {
		candidates, err = p.orderedCandidates(snapshot, kueuealpha.InsufficientQuota, allCandidates)
		if err != nil {
			return
		}
		if p.iterateOverCandidates(snapshot, candidates, budget, yield) {
			return true
		}
	}

	// The topology trigger requires a feasible quota, so it is only applied once
	// the quota fits while the workload still doesn't fit (meaning topology is
	// what keeps the workload out).
	if workloadQuotaFits() {
		candidates, err = p.orderedCandidates(snapshot, kueuealpha.QuotaFeasibleAndInsufficientTopology, allCandidates)
		if err != nil {
			return
		}
		if p.iterateOverCandidates(snapshot, candidates, budget, yield) {
			return true
		}
	}

	return
}

// FindCandidatesOption configures a single FindCandidates call.
type FindCandidatesOption func(*findCandidatesOptions)

type findCandidatesOptions struct {
	workloadFits func() bool
}

// WithFastFail makes FindCandidates yield no candidate when workloadFits reports
// that the preemptor does not fit even with the candidates of all the triggers
// removed from the snapshot.
//
// Callers must only pass this option when the fit of the preemptor is evidently
// monotonic, or when missing a preemption is acceptable. See
// https://github.com/kubernetes-sigs/kueue/tree/main/keps/13396-configurable-preemptions#skipping-candidates-that-cannot-help
func WithFastFail(workloadFits func() bool) FindCandidatesOption {
	return func(o *findCandidatesOptions) {
		o.workloadFits = workloadFits
	}
}

// allCandidatesCache holds all candidates for all triggers (ignoring limits and trigger conditions).
// This is a lazy cache (computed on demand), so that:
// - a single entity is responsible for determining the candidates
// - no extra work happens when the fail-fast check is skipped and some triggers are never reached
type allCandidatesCache struct {
	evaluator         *PreemptionEvaluator
	snapshot          *schdcache.Snapshot
	frsNeedPreemption sets.Set[resources.FlavorResource]
	byTrigger         map[kueuealpha.PreemptionConfigActivationTrigger]*triggerCandidates
}

func (c *allCandidatesCache) getFor(trigger kueuealpha.PreemptionConfigActivationTrigger) *triggerCandidates {
	selected, ok := c.byTrigger[trigger]
	if !ok {
		candidates, retryAt, err := c.evaluator.candidatesFor(c.snapshot, c.frsNeedPreemption, trigger)
		// Keeping the error rather than reporting it here: the one-by-one
		// evaluation reports it if it reaches the failing trigger, and may
		// still succeed if it doesn't.
		selected = &triggerCandidates{candidates: candidates, retryAt: retryAt, err: err}
		if c.byTrigger == nil {
			c.byTrigger = map[kueuealpha.PreemptionConfigActivationTrigger]*triggerCandidates{}
		}
		c.byTrigger[trigger] = selected
	}
	return selected
}

// allCandidatesLeadToNoFit returns true only if workloadFits reports that the
// preemptor does not fit once _all candidates of all the triggers_ are removed
// from the snapshot.
// PreemptionLimits and conditions of the triggers are ignored.
// (As long as fitting is monotonic, "not fit with all removed" implies "no fit for any subset").
// The snapshot is restored before returning.
//
// The check is skipped (returning "fit") in the following cases:
// - when the candidates of some trigger could not be selected
// - when there's just 1 candidate (so pre-checking would save no time).
//
// A "no fit" answer only holds until a workload excluded by a time constraint
// becomes a candidate, so the earliest such time is recorded in that case.
func (p *PreemptionEvaluator) allCandidatesLeadToNoFit(
	snapshot *schdcache.Snapshot,
	allCandidates *allCandidatesCache,
	workloadFits func() bool,
) bool {
	union := sets.New[*workload.Info]()
	for _, trigger := range triggers {
		selected := allCandidates.getFor(trigger)
		if selected.err != nil {
			return false
		}
		for _, candidate := range selected.candidates {
			union.Insert(candidate.WlInfo)
		}
	}
	if union.Len() < 2 {
		return false
	}
	for wlInfo := range union {
		snapshot.RemoveWorkload(wlInfo)
	}
	fits := workloadFits()
	for wlInfo := range union {
		snapshot.AddWorkload(wlInfo)
	}
	if fits {
		return false
	}
	p.log.V(5).Info("Skipping the candidates of the PreemptionConfig, as the preemptor does not fit even without all of them",
		"candidatesCount", union.Len())
	for _, selected := range allCandidates.byTrigger {
		p.retryAt = cmputil.EarliestTime(p.retryAt, selected.retryAt)
	}
	return true
}

func (p *PreemptionEvaluator) iterateOverCandidates(
	snapshot *schdcache.Snapshot,
	candidates []*configurableCandidate,
	budget *limits.PreemptionLimitBudget,
	yield func(*policy.Target) bool,
) (interrupted bool) {
	preemptorCQ := snapshot.ClusterQueue(p.preemptor.ClusterQueue)
	for _, candidate := range candidates {
		targetCQ := snapshot.ClusterQueue(candidate.WlInfo.ClusterQueue)
		consumedLimits, blockingLimit, withinLimits := budget.TryConsume(p.preemptor, candidate.WlInfo, preemptorCQ, targetCQ)
		if !withinLimits {
			p.retryAt = cmputil.EarliestTime(p.retryAt, blockingLimit.RetryAt)
			p.blockingLimit = p.blockingLimit.Earlier(blockingLimit)
			continue
		}
		if !yield(&policy.Target{
			WorkloadInfo: candidate.WlInfo,
			Reason:       kueue.ConfigurablePreemptionReason,
			WorkloadCq:   targetCQ,
			ConfigurablePreemptionReasonData: &policy.ConfigurablePreemptionReasonData{
				ConfigName:                candidate.ConfigName,
				RuleNameToSelectorIndexes: candidate.RuleNameToSelectorIndexes,
				ConsumedLimits:            consumedLimits,
			},
		}) {
			return true
		}
	}
	return
}

// hasRulesFor returns whether any rule of the PreemptionConfig is activated by one of
// the given triggers. It only inspects the configuration, never the snapshot, and is
// therefore cheap enough to guard the candidate evaluation.
func (p *PreemptionEvaluator) hasRulesFor(triggers ...kueuealpha.PreemptionConfigActivationTrigger) bool {
	for _, rule := range p.config.Spec.Rules {
		if slices.Contains(triggers, rule.ActivationPolicy.Trigger) {
			return true
		}
	}
	return false
}

// hasConditionalRules returns whether the PreemptionConfig holds any rule of a
// trigger which is only reached once the preceding ones are not enough. It inspects
// the configuration only, and therefore lets FindCandidates skip the fit checks
// guarding the evaluation of those triggers.
func (p *PreemptionEvaluator) hasConditionalRules() bool {
	return p.hasRulesFor(kueuealpha.InsufficientQuota, kueuealpha.QuotaFeasibleAndInsufficientTopology)
}

// configurableCandidate represents a workload selected for configurable preemption
// together with the configuration rules and selectors that selected it.
type configurableCandidate struct {
	WlInfo                    *workload.Info
	ConfigName                policy.PreemptionConfigReference
	RuleNameToSelectorIndexes map[policy.PreemptionConfigRuleReference][]int
}

type triggerCandidates struct {
	candidates []*configurableCandidate
	retryAt    *time.Time
	err        error
}

// orderedCandidates returns the candidates selected by the rules of the
// PreemptionConfig activated by the given trigger, ordered from the most to the least
// preferred one.
// Only the candidates still admitted in the snapshot are returned, so a trigger
// evaluated after some workloads have been preempted never returns those again.
// Returns an error if a matching rule cannot be evaluated.
func (p *PreemptionEvaluator) orderedCandidates(
	snapshot *schdcache.Snapshot,
	trigger kueuealpha.PreemptionConfigActivationTrigger,
	allCandidates *allCandidatesCache,
) ([]*configurableCandidate, error) {
	selected := allCandidates.getFor(trigger)
	if selected.err != nil {
		p.log.Error(selected.err, "Failed to get candidates for preemption", "trigger", trigger)
		return nil, selected.err
	}
	p.retryAt = cmputil.EarliestTime(p.retryAt, selected.retryAt)
	// The cache can hold candidates selected before the earlier triggers were
	// evaluated. Leave out the ones preempted since, and take the others as
	// they are in the snapshot now, as partial preemption can shrink them.
	candidates := make([]*configurableCandidate, 0, len(selected.candidates))
	for _, candidate := range selected.candidates {
		cq := snapshot.ClusterQueue(candidate.WlInfo.ClusterQueue)
		if wlInfo, admitted := cq.Workloads[workload.Key(candidate.WlInfo.Obj)]; admitted {
			candidate.WlInfo = wlInfo
			candidates = append(candidates, candidate)
		}
	}
	slices.SortFunc(candidates, func(a, b *configurableCandidate) int {
		return p.candidatesOrdering(a.WlInfo, b.WlInfo)
	})
	return candidates, nil
}

// candidatesFor returns the workloads selected as preemption candidates by the rules of the
// PreemptionConfig activated by the given trigger, deduplicated across the rules and
// selectors of the trigger.
// It also returns the earliest time at which a workload it skipped may become a
// candidate, or nil if waiting alone would not make any eligible.
func (p *PreemptionEvaluator) candidatesFor(
	snapshot *schdcache.Snapshot,
	flavorsNeedPreemption sets.Set[resources.FlavorResource],
	trigger kueuealpha.PreemptionConfigActivationTrigger,
) ([]*configurableCandidate, *time.Time, error) {
	now := p.clock.Now()
	var (
		candidates []*configurableCandidate
		errs       []error
	)
	neededFlavors := sets.New[kueue.ResourceFlavorReference]()
	for fr := range flavorsNeedPreemption {
		neededFlavors.Insert(fr.Flavor)
	}
	// Several rules, or several selectors of a rule, can select the same workload.
	// Therefore, we need to keep track of the UIDs of the selected workloads
	// to avoid duplicates. Additionally map's value is used as index of already recorded candidate
	// for effective look up to add another selector's index in case of another match.
	seen := map[types.UID]int{}
	var retryAt *time.Time
	for _, rule := range p.config.Spec.Rules {
		if rule.ActivationPolicy.Trigger != trigger {
			continue
		}
		matches, err := matchesPreemptor(&rule, p.preemptor)
		if err != nil {
			errs = append(errs, fmt.Errorf("preemptionConfig %q rule %q: %w", p.config.Name, rule.Name, err))
			continue
		}
		if !matches {
			continue
		}

		ruleReference := policy.PreemptionConfigRuleReference(rule.Name)
		retryAtByUID := map[types.UID]*time.Time{}
		for selectorIndex, selector := range rule.CandidateSelectors {
			filter, buildErrs := filters.NewCandidateFilters(p.log, now, &selector, p.preemptor, snapshot)
			if len(buildErrs) > 0 {
				for _, bErr := range buildErrs {
					errs = append(errs, fmt.Errorf("preemptionConfig %q rule %q candidateSelectors[%d]: %w", p.config.Name, rule.Name, selectorIndex, bErr))
				}
				continue
			}

			p.addMatchingCandidates(&filter, snapshot, flavorsNeedPreemption, neededFlavors, ruleReference, seen, retryAtByUID, &candidates, selectorIndex)
		}
		// A workload selected by another rule may still be selected by this one later.
		for uid, workloadRetryAt := range retryAtByUID {
			if index, found := seen[uid]; !found || len(candidates[index].RuleNameToSelectorIndexes[ruleReference]) == 0 {
				retryAt = cmputil.EarliestTime(retryAt, workloadRetryAt)
			}
		}
	}

	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}

	return candidates, retryAt, nil
}

func (p *PreemptionEvaluator) addMatchingCandidates(
	filter *filters.CandidateFilters,
	snapshot *schdcache.Snapshot,
	flavorsNeedPreemption sets.Set[resources.FlavorResource],
	neededFlavors sets.Set[kueue.ResourceFlavorReference],
	ruleReference policy.PreemptionConfigRuleReference,
	seen map[types.UID]int,
	retryAtByUID map[types.UID]*time.Time,
	candidates *[]*configurableCandidate,
	selectorIndex int,
) {
	for _, targetCq := range snapshot.ClusterQueues() {
		if !matchesClusterQueue(filter, targetCq) {
			continue
		}

		for _, wlInfo := range targetCq.Workloads {
			if !classical.WorkloadUsesResources(wlInfo, flavorsNeedPreemption) &&
				!snapshot.UsesTASNodesOf(wlInfo, neededFlavors) {
				continue
			}
			retryAt, matches := matchesWorkload(filter, wlInfo)
			if !matches {
				if retryAt != nil {
					retryAtByUID[wlInfo.Obj.UID] = cmputil.EarliestTime(retryAtByUID[wlInfo.Obj.UID], retryAt)
				}
				continue
			}
			candidate := p.ensureCandidate(seen, candidates, wlInfo)

			indexes := candidate.RuleNameToSelectorIndexes[ruleReference]
			candidate.RuleNameToSelectorIndexes[ruleReference] = append(indexes, selectorIndex)
		}
	}
}

func (p *PreemptionEvaluator) ensureCandidate(
	seen map[types.UID]int,
	candidates *[]*configurableCandidate,
	wlInfo *workload.Info,
) *configurableCandidate {
	if existingIndex, found := seen[wlInfo.Obj.UID]; found {
		return (*candidates)[existingIndex]
	}

	seen[wlInfo.Obj.UID] = len(*candidates)
	candidate := &configurableCandidate{
		WlInfo:                    wlInfo,
		ConfigName:                policy.PreemptionConfigReference(p.config.Name),
		RuleNameToSelectorIndexes: map[policy.PreemptionConfigRuleReference][]int{},
	}

	*candidates = append(*candidates, candidate)
	return candidate
}

func matchesClusterQueue(filter *filters.CandidateFilters, cq *schdcache.ClusterQueueSnapshot) bool {
	for _, cqFilter := range filter.CQFilters {
		if !cqFilter.Matches(cq) {
			return false
		}
	}
	return true
}

// matchesWorkload reports whether wl matches all workload filters.
//
// When unmatched, retryAt is the earliest time all failing time filters may match,
// or nil if waiting alone cannot make wl match.
func matchesWorkload(filter *filters.CandidateFilters, wl *workload.Info) (retryAt *time.Time, matches bool) {
	for _, wlFilter := range filter.WLFilters {
		if !wlFilter.Matches(wl) {
			return nil, false
		}
	}
	var candidateRetryAt *time.Time
	for _, timeFilter := range filter.WLTimeFilters {
		filterRetryAt, filterMatches := timeFilter.Matches(wl)
		if filterMatches {
			continue
		}
		if filterRetryAt == nil {
			return nil, false
		}
		if candidateRetryAt == nil || filterRetryAt.After(*candidateRetryAt) {
			candidateRetryAt = filterRetryAt
		}
	}
	return candidateRetryAt, candidateRetryAt == nil
}

func matchesPreemptor(rule *kueuealpha.PreemptionConfigPreemptionRule, preemptor *workload.Info) (bool, *filters.FilterBuildError) {
	matches, err := workloadMatchesSelector(rule.PreemptorSelector, preemptor)
	if err != nil || !matches {
		return false, err
	}
	return workloadMatchesPriorityClassSelector(rule.PreemptorPriorityClassSelector, preemptor)
}

func workloadMatchesPriorityClassSelector(selector *kueuealpha.PreemptionConfigPriorityClassSelector, wlInfo *workload.Info) (bool, *filters.FilterBuildError) {
	if selector == nil {
		return true, nil
	}
	filter, err := filters.NewPriorityClassFilter(*selector)
	if err != nil {
		return false, &filters.FilterBuildError{
			Filter: filters.FilterPreemptorPriorityClassSelector,
			Reason: err.Reason,
			Err:    err.Err,
		}
	}
	return filter.Matches(wlInfo), nil
}

// workloadMatchesSelector returns whether the labels of the workload match the
// selector. A nil selector accepts every workload, which differs from
// LabelSelectorAsSelector(nil), matching none.
func workloadMatchesSelector(selector *metav1.LabelSelector, wlInfo *workload.Info) (bool, *filters.FilterBuildError) {
	if selector == nil {
		return true, nil
	}
	labelSelector, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return false, &filters.FilterBuildError{
			Filter: filters.FilterPreemptorSelector,
			Reason: filters.ReasonInvalidSelector,
			Err:    err,
		}
	}

	return labelSelector.Matches(labels.Set(wlInfo.Obj.Labels)), nil
}
