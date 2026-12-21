# KEP-13396: Configurable Preemptions - Future Work

<!-- toc -->
- [Configurable Candidate Ordering](#configurable-candidate-ordering)
  - [Proposed API for Custom Ordering](#proposed-api-for-custom-ordering)
  - [Examples with Custom Ordering](#examples-with-custom-ordering)
    - [Story 1 - Defragmentation with Explicit Priority Ordering](#story-1---defragmentation-with-explicit-priority-ordering)
    - [Story 2 - Hero Workload with Explicit Priority Ordering](#story-2---hero-workload-with-explicit-priority-ordering)
- [Fair Sharing Checks on Configurable Rules](#fair-sharing-checks-on-configurable-rules)
  - [Proposed API for Fair Sharing Selectors](#proposed-api-for-fair-sharing-selectors)
  - [Fair Sharing DRS Ordering](#fair-sharing-drs-ordering)
  - [Dynamically Adjusted Candidate Generation (DACG)](#dynamically-adjusted-candidate-generation-dacg)
  - [Post-Backfill Fair Sharing Re-Verification](#post-backfill-fair-sharing-re-verification)
  - [Alternatives Considered for Fair Sharing Selectors](#alternatives-considered-for-fair-sharing-selectors)
- [Minimum Trigger Duration (MinTriggerRequiredDuration)](#minimum-trigger-duration-mintriggerrequiredduration)
  - [Proposed API for Minimum Trigger Duration](#proposed-api-for-minimum-trigger-duration)
  - [Examples with Minimum Trigger Duration](#examples-with-minimum-trigger-duration)
    - [Story 1 - Grace Period for Topology Defragmentation](#story-1---grace-period-for-topology-defragmentation)
- [Per-Node DRA Device Feasibility Trigger (InsufficientDRADevices)](#per-node-dra-device-feasibility-trigger-insufficientdradevices)
  - [Future Evolution](#future-evolution)
<!-- /toc -->

## Configurable Candidate Ordering

As of v0.22, candidates of Configurable rules use the [default candidate ordering](README.md#default-candidate-ordering).

In future iterations, we plan to reintroduce the `Ordering` field in `PreemptionConfigSpec` to allow cluster administrators to configure custom multi-key ordering comparator chains (including `QueueOrderTimestamp`, so equal-priority preemption with Fair Sharing and defragmentation can tie-break by newest queue-order timestamp).
Ordering only ranks candidates that already pass the selectors; the selectors prevent preemption loops, for example [`timeConstraints.sinceQueueOrder`](README.md#proposed-api-preemptionconfig).

### Proposed API for Custom Ordering

```go
type PreemptionConfigSpec struct {
  // Rules to select preemption candidates.
  Rules []PreemptionConfigPreemptionRule

  // Ordering of preemption candidates evaluated sequentially as a multi-key comparator chain.
  // Workloads already marked for eviction (`isEvicted`) are always prioritized first implicitly,
  // so this criterion is omitted from the configurable ordering list.
  // The order is always deterministic, as the Workload UID is used as the final tie-breaker.
  // If not set, candidates will be ordered by default like this:
  // 1. Priority (Ascending: lowest priority first)
  // 2. AdmissionTimestamp (Descending: most recently admitted first, protecting long-running workloads)
  // 3. UID (Ascending: deterministic tie-breaker)
  // +optional
  Ordering []PreemptionConfigOrder `json:"ordering,omitempty"`
}

// PreemptionConfigOrderingField specifies the criterion used to sort candidate workloads during preemption evaluation.
// Note: PreemptionConfigOrderingField is a predefined enum of sorting keys, not arbitrary fields of the Workload struct.
// Supported values are:
// - "Priority": orders workloads by effective priority (accounting for priority boost if enabled).
//   - Ascending (default): lowest priority first.
//   - Descending: highest priority first.
//
// - "AdmissionTimestamp": orders workloads by the timestamp when quota was reserved (admitted).
//   - Ascending (default): oldest admitted workloads first (FIFO preemption).
//   - Descending: most recently admitted workloads first (LIFO preemption, protecting long-running workloads, matching classical Kueue).
//
// - "ClusterQueueDRS": orders workloads based on their ClusterQueue's Dominant Resource Share.
//   - Ascending (default): workloads from ClusterQueues with lower Dominant Resource Share first.
//   - Descending: workloads from ClusterQueues with higher Dominant Resource Share first (preempting heavy borrowers first).
//
// - "IsOtherCQ": orders workloads based on whether they belong to a different ClusterQueue than the preemptor.
//   - Ascending (default): workloads from the same ClusterQueue first, followed by other ClusterQueues.
//   - Descending: workloads from other ClusterQueues first, followed by the same ClusterQueue.
//
// - "IsOtherCohort": orders workloads based on whether they belong to a different Cohort than the preemptor.
//   - Ascending (default): workloads from the same direct Cohort first, followed by other Cohorts.
//   - Descending: workloads from other Cohorts first, followed by the same Cohort.
//
// - "IsDRSLessThanInitialShare": orders workloads based on whether preemption of the workload is fair according to the DRSLessThanInitialShare strategy.
//   - Ascending (default): workloads from ClusterQueues exceeding their initial share first (prioritizing preemption of borrowing workloads).
//   - Descending: workloads from ClusterQueues within their initial share first.
//
// - "IsDRSLessThanOrEqualToFinalShare": orders workloads based on whether preemption of the workload is fair according to the DRSLessThanOrEqualToFinalShare strategy.
//   - Ascending (default): workloads from ClusterQueues exceeding their final share first (protecting workloads within fair share).
//   - Descending: workloads from ClusterQueues within or equal to their final share first.
//
// - "LocalQueueDRS": orders workloads based on their LocalQueue's Dominant Resource Share (fair sharing usage).
//   - Ascending (default): workloads from LocalQueues with lower Dominant Resource Share first.
//   - Descending: workloads from LocalQueues with higher Dominant Resource Share first (preempting heavy LocalQueue borrowers first).
//
// - "QueueOrderTimestamp": orders workloads by their queue-order timestamp (GetQueueOrderTimestamp).
//   - Ascending (default): oldest queue-order timestamp first.
//   - Descending: newest queue-order timestamp first (a tie-break among eligible candidates when combining equal-priority preemption with Fair Sharing and defragmentation).
//
// +kubebuilder:validation:Enum=Priority;AdmissionTimestamp;QueueOrderTimestamp;ClusterQueueDRS;IsOtherCQ;IsOtherCohort;IsDRSLessThanInitialShare;IsDRSLessThanOrEqualToFinalShare;LocalQueueDRS
type PreemptionConfigOrderingField string

const (
  // Priority orders candidates by effective priority (accounting for priority boost if enabled).
  // Ascending order places lowest priority candidates first.
  Priority PreemptionConfigOrderingField = "Priority"

  // AdmissionTimestamp orders candidates by the time quota was reserved.
  // Ascending order places oldest admitted candidates first and most recently admitted last.
  AdmissionTimestamp PreemptionConfigOrderingField = "AdmissionTimestamp"

  // QueueOrderTimestamp orders candidates by their queue-order timestamp.
  // Descending order places candidates that entered the queue more recently first.
  QueueOrderTimestamp PreemptionConfigOrderingField = "QueueOrderTimestamp"

  // ClusterQueueDRS orders candidates based on their ClusterQueue's Dominant Resource Share.
  // Ascending order places candidates from ClusterQueues with lower Dominant Resource Share first.
  ClusterQueueDRS PreemptionConfigOrderingField = "ClusterQueueDRS"

  // IsOtherCQ orders candidates based on whether their ClusterQueue differs from the preemptor.
  // Ascending order places workloads from the same ClusterQueue first.
  IsOtherCQ PreemptionConfigOrderingField = "IsOtherCQ"

  // IsOtherCohort orders candidates based on whether their direct Cohort differs from the preemptor.
  // Ascending order places workloads from the same Cohort first.
  IsOtherCohort PreemptionConfigOrderingField = "IsOtherCohort"

  // IsDRSLessThanInitialShare orders candidates based on whether preemption is fair according to DRSLessThanInitialShare.
  // Ascending order places workloads whose ClusterQueue exceeds initial share first.
  IsDRSLessThanInitialShare PreemptionConfigOrderingField = "IsDRSLessThanInitialShare"

  // IsDRSLessThanOrEqualToFinalShare orders candidates based on whether preemption is fair according to DRSLessThanOrEqualToFinalShare.
  // Ascending order places workloads whose ClusterQueue exceeds final share first.
  IsDRSLessThanOrEqualToFinalShare PreemptionConfigOrderingField = "IsDRSLessThanOrEqualToFinalShare"

  // LocalQueueDRS orders candidates based on their LocalQueue's Dominant Resource Share (fair sharing usage).
  // Ascending order places candidates from LocalQueues with lower Dominant Resource Share first.
  LocalQueueDRS PreemptionConfigOrderingField = "LocalQueueDRS"
)

// OrderingDirection specifies the sort direction for a candidate ordering criterion.
// Possible values are:
// - "Ascending": sort in natural ascending order (default).
// - "Descending": sort in reverse/descending order.
//
// +kubebuilder:validation:Enum=Ascending;Descending
type OrderingDirection string

const (
  // Ascending sorts candidate workloads in natural order (e.g., lowest priority first, oldest admission first, or same CQ/Cohort first).
  Ascending OrderingDirection = "Ascending"

  // Descending sorts candidate workloads in reverse order (e.g., highest priority first, newest admission first, or other CQ/Cohort first).
  Descending OrderingDirection = "Descending"
)

// PreemptionConfigOrder specifies a single sorting criterion and direction for ordering preemption candidates.
// Multiple PreemptionConfigOrder criteria are evaluated sequentially as a multi-key comparator chain,
// with ties broken by Workload UID for deterministic ordering.
type PreemptionConfigOrder struct {
  // OrderingField specifies the field to sort preemption candidates by.
  //
  // +kubebuilder:validation:Required
  OrderingField PreemptionConfigOrderingField `json:"orderingField"`

  // Direction specifies whether to sort preemption candidates in ascending or descending order.
  // Defaults to "Ascending" if not specified.
  //
  // +kubebuilder:default=Ascending
  // +optional
  Direction OrderingDirection `json:"direction,omitempty"`
}
```

As defined by [current ordering](https://github.com/kubernetes-sigs/kueue/blob/24f6f99135979076a8d56ca7fc407990b98c66af/pkg/scheduler/preemption/common/ordering.go#L34-L41),
the order is currently based on:

0. Workloads already marked for preemption first.
1. Workloads from other ClusterQueues in the cohort before the ones in the same ClusterQueue as the preemptor.
2. (AdmissionFairSharing only) Workloads with lower LocalQueue's usage first.
3. Workloads with lower priority first.
4. Workloads admitted more recently first.

Therefore, the proposed custom ordering fields were designed to cover and generalize this well.

Because DRS values depend on the dynamic state of the cluster, workloads selected for preemption directly affect the relative ordering of remaining candidates when DRS-based ordering fields (such as `ClusterQueueDRS`, `LocalQueueDRS`, or share-based criteria) are used. Custom DRS-based ordering therefore builds on [Dynamically Adjusted Candidate Generation (DACG)](#dynamically-adjusted-candidate-generation-dacg).
Every custom ordering key must be defined for every candidate so all queue heads compare consistently.

### Examples with Custom Ordering

In future work, users would be able to configure explicit candidate ordering in `PreemptionConfig` manifests:

#### Story 1 - Defragmentation with Explicit Priority Ordering

```yaml
spec:
  rules:
    - name: defrag-smaller-tpu-workloads
      activationPolicy:
        trigger: "QuotaFeasibleAndInsufficientTopology"
      candidateSelectors:
        - priority:
            mode: "Boosted"
            comparison: "LessThanOrEqual"
          scope: "AnyClusterQueue"
          numericLabels:
            - key: "tpus-count"
              comparison: "LessThan"
              fallbackValue: 0
  ordering:
    - orderingField: "Priority"
      direction: "Ascending"
```

#### Story 2 - Hero Workload with Explicit Priority Ordering

```yaml
spec:
  rules:
    - name: hero-preemption
      activationPolicy:
        trigger: "Always"
      candidateSelectors:
        - priority:
            mode: "Boosted"
            comparison: "LessThan"
          scope: "AnyClusterQueue"
  ordering:
    - orderingField: "Priority"
      direction: "Ascending"
```

## Fair Sharing Checks on Configurable Rules

In v0.22, Fair Sharing preemption is available in a `PreemptionConfig` through [BuiltIn rules](README.md#built-in-algorithm-rules-algorithm-builtin-since-v022), and the candidates of Configurable rules are not share-checked.
A future iteration can add a `fairSharing` selector, so that a Configurable rule (for example a defragmentation rule) only selects workloads that pass a Fair Sharing share check with its own strategy.
The design below was proposed for v0.22 before BuiltIn rules (see [Reusing the Built-in Algorithms](README.md#reusing-the-built-in-algorithms)).
Global `fairSharing.preemptionStrategies` would not apply to `fairSharing` selectors: each selector sets its own `strategy`.

### Proposed API for Fair Sharing Selectors

```go
type PreemptionConfigPreemptionCandidateSelector struct {
  // ... other candidate selector fields ...

  // fairSharing filters candidates using Fair Sharing Dominant Resource Share (DRS) checks.
  // Requires quota to be set in this candidate selector and global Fair Sharing to be enabled
  // in Kueue's configuration.
  // Compares shares at the branches just below the Lowest Common Ancestor (AlmostLCA) of the
  // preemptor and candidate, re-checked after each simulated eviction.
  // If not specified, no Fair Sharing constraints are enforced.
  //
  // +optional
  FairSharing *PreemptionConfigFairSharingConstraint `json:"fairSharing,omitempty"`
}

// PreemptionConfigFairSharingStrategy chooses how Dominant Resource Shares (DRS) are compared
// to decide whether preempting a candidate is fair.
// For every value, shares are re-read before each candidate, so several workloads from one
// ClusterQueue can be selected while the check holds.
// Values match Kueue's global fairSharing.preemptionStrategies (see KEP-1714):
// - "LessThanOrEqualToFinalShare": fair if the preemptor's branch share (after admission) is
//   less than or equal to the candidate's branch share (after eviction).
// - "LessThanInitialShare": fair if the preemptor's branch share (after admission) is strictly
//   less than the candidate's branch share (before eviction).
//
// +enum
// +kubebuilder:validation:Enum=LessThanOrEqualToFinalShare;LessThanInitialShare
type PreemptionConfigFairSharingStrategy string

const (
  // PreemptionConfigFairSharingLessThanOrEqualToFinalShare allows preemption when the preemptor's
  // post-admission share is less than or equal to the candidate's post-eviction share.
  PreemptionConfigFairSharingLessThanOrEqualToFinalShare PreemptionConfigFairSharingStrategy = "LessThanOrEqualToFinalShare"

  // PreemptionConfigFairSharingLessThanInitialShare allows preemption when the preemptor's
  // post-admission share is strictly less than the candidate's pre-eviction share.
  PreemptionConfigFairSharingLessThanInitialShare PreemptionConfigFairSharingStrategy = "LessThanInitialShare"
)

// PreemptionConfigFairSharingConstraint defines Fair Sharing (DRS) filtering for candidates.
type PreemptionConfigFairSharingConstraint struct {
  // strategy selects the DRS comparison strategy at AlmostLCA(preemptor, candidate).
  //
  // +required
  Strategy PreemptionConfigFairSharingStrategy `json:"strategy,omitempty"`
}
```

### Fair Sharing DRS Ordering

**Fair Sharing DRS ordering** is added in front of the [default candidate ordering](README.md#default-candidate-ordering) for any trigger tier where global Fair Sharing is enabled and a matching rule has a `fairSharing` selector.
In that tier, every candidate is ranked by its **DRS path (highest first)** before the standard rules:

- **One order for every candidate:** All candidates in the tier use this same key, including workloads in the preemptor's own ClusterQueue and workloads matched by non-`fairSharing` selectors.
  Workloads from the most over-share part of the Cohort tree go first; Fair Sharing candidates are not grouped ahead of or behind other candidates.
  Using one ordering keeps candidate selection deterministic.
- **What the DRS path is:** The list of Dominant Resource Shares (DRS) along the path from just below the root Cohort down to the candidate's ClusterQueue.
  These values include the incoming workload's usage in the preemptor's ClusterQueue and update after each simulated eviction.
- **How two paths are compared:** Walk both paths from the top (below the root Cohort); the first level with a higher DRS wins.
  If one path ends at a ClusterQueue while the other goes into a sub-Cohort with the same DRS, the sub-Cohort comes first.
  Equal paths (such as two workloads in the same ClusterQueue) fall through to the standard rules.
- **Outside the Cohort tree:** Candidates from another Cohort tree rank last on the DRS key.

Tiers with no `fairSharing` selector use only the standard rules.

### Dynamically Adjusted Candidate Generation (DACG)

This section describes the algorithm that implements the `fairSharing` selector and the DRS ordering above.
It is not part of the API: another implementation that selects the same victims would be equally valid.

Because `quota` checks, `fairSharing` checks, and DRS paths change after every simulated eviction, the evaluator cannot sort a flat list once.
Instead, it picks candidates one by one from **Per-Selector, Per-ClusterQueue Priority Queues** (min-heaps).
Building the heaps takes `O(n)` and each pick takes `O(log(n/c) + c)` (up to the number of selectors and Cohort tree depth), where `n` is candidate workloads and `c` is ClusterQueues. This avoids a full `O(n log n)` sort when only a few victims are needed.

1. **Build a min-heap per queue:** Group workloads by `(CandidateSelector, ClusterQueue)` using only static selector fields.
   Every workload in a queue shares the same DRS path, so its internal order is fixed (the standard ordering).
   Build a min-heap for each queue once when the tier starts; workloads are popped lazily as needed.
2. **Pick the best head:** Read current DRS values from the simulated state and pick in two steps, using the tier's [DRS ordering](#fair-sharing-drs-ordering).
   First pick the best front workload among the active queues of each ClusterQueue, then pick the top one among those per-ClusterQueue winners.
   With AdmissionFairSharing, LocalQueue usage is compared only between workloads of one ClusterQueue, so comparing all heads at once could depend on the comparison order.
3. **Run dynamic checks:** Before accepting the picked workload, check its queue's dynamic rules:

   | Queue selector | Dynamic check on the picked workload | If the check fails |
   | -------------- | ------------------------------------ | ------------------ |
   | No `quota` | None. | — |
   | `quota: BorrowingFromSharedCohort` | The workload uses a resource needed by the preemptor that its ClusterQueue, and every Cohort below the LCA with the preemptor, is still borrowing. | Drop the queue if its ClusterQueue, or any of its ancestor Cohorts below the LCA with the preemptor, no longer borrows any needed resource; otherwise skip this workload. Both are permanent because borrowing only goes down during a search. |
   | `fairSharing: LessThanOrEqualToFinalShare` | The selector's `quota` check, then the share check with this workload removed. | Park the whole queue if the preemptor's branch share is above the candidate's branch share before eviction, because no workload in the queue can pass; otherwise park this workload. |
   | `fairSharing: LessThanInitialShare` | The selector's `quota` check, then the share check on current shares. | Park the whole queue. |

   Validation already forbids `quota` and `fairSharing` on the preemptor's own ClusterQueue, so own-queue workloads are never gated.
   If a check fails, pick again.
4. **Wake parked candidates:** Parked workloads and queues are kept, not discarded.
   Whenever a victim is picked from the preemptor's own ClusterQueue or from a ClusterQueue sharing a Cohort with it below the root, the preemptor's share (and the usage of its ancestor Cohorts) can drop, so parked items return to their original spot and can be tried again ([issue #14122](https://github.com/kubernetes-sigs/kueue/issues/14122)).
5. **Keep selectors separate and avoid duplicates:** Dropping or parking one queue never affects other queues for the same ClusterQueue, so a workload can still be picked through another selector.
   The evaluator tracks already-picked workloads and skips them in other queues.
   The eviction message records every rule and selector whose checks the workload passed when picked.
6. **Backfill and verify:** Once the preemptor fits, reverse-order backfilling puts back every victim the preemptor does not need.
   Then each remaining victim that was picked only through `fairSharing` selectors is checked again in the final state (incoming workload admitted, remaining victims evicted).
   It must pass the share check of at least one of those selectors.
   If a victim fails, none of the selected victims is preempted (including victims from earlier tiers), as in `spec.preemption` Fair Sharing ([issue #14543](https://github.com/kubernetes-sigs/kueue/issues/14543)).
   This holds even if the victim set before backfilling passed every check.
   The preemptor then stays pending, unless the `FairSharingPreemptWithinClusterQueueFallback` retry finds victims.
   Victims that also passed a selector without `fairSharing` are not checked; see [Post-Backfill Fair Sharing Re-Verification](#post-backfill-fair-sharing-re-verification).
   `FairSharingVerifyFinalTargets` controls this step, and `FairSharingPreemptWithinClusterQueueFallback` the retry.

The dynamic checks reuse the same share math, strategies, and per-resource borrowing logic as `spec.preemption` Fair Sharing; only the candidate loop is new.

### Post-Backfill Fair Sharing Re-Verification

The verification after backfilling (DACG step 6) covers victims picked only through `fairSharing` selectors ([issue #14543](https://github.com/kubernetes-sigs/kueue/issues/14543)).
A victim that also passed a selector without `fairSharing` is not verified.
In the future, we should look into whether such victims need a share check too, weighing stricter fairness against cluster utilization.

### Alternatives Considered for Fair Sharing Selectors

**Splitting `quota` and `fairSharing`.**
We considered one combined `quota` enum holding both borrowing values and DRS strategies (such as `DRSLessThanOrEqualToFinalShare` and `DRSLessThanInitialShare`):
- _Drawbacks_: Mixes borrowing state with Fair Sharing strategies, breaks consistency with Kueue's existing `PreemptionStrategy` names, and creates an enum explosion if new borrowing modes are added later.
- _Advantages_: One field in YAML instead of two.

**Global Fair Sharing interaction.**
We considered **implicit inheritance**: automatically appending rules from global `fairSharing.preemptionStrategies` when a `PreemptionConfig` has no `fairSharing` selectors in a Fair Sharing cluster:
- _Drawbacks_: Adds hidden behavior, makes it impossible to opt a ClusterQueue out of Fair Sharing preemption, and conflicts with `PreemptionConfig` being the single source of truth in Beta.
- _Advantages_: Less risk of turning off Fair Sharing preemption by mistake during migration (addressed instead by the webhook warning).

## Minimum Trigger Duration (MinTriggerRequiredDuration)

In many production environments, administrators want to avoid premature or "flapping" preemptions caused by transient quota shortages or temporary topology fragmentation that might resolve naturally within a short window (e.g., as short jobs complete or as autoscaling nodes join). By requiring that a trigger condition (such as `QuotaFeasibleAndInsufficientTopology` or `InsufficientQuota`) persists for a minimum duration before evaluating candidate preemptions, clusters can grant a grace window for normal placement or natural workload completions before resorting to disruptive evictions.

In the initial Alpha release, preemption evaluation triggers immediately upon observing the trigger condition without timer-based requeueing, keeping the execution flow synchronous with scheduling passes and avoiding timer management complexity. In future iterations, `PreemptionConfigActivationPolicy` will be extended with `minTriggerRequiredDuration`.

### Proposed API for Minimum Trigger Duration

```go
type PreemptionConfigActivationPolicy struct {

  // trigger specifies the condition (InsufficientQuota, Always, or QuotaFeasibleAndInsufficientTopology)
  // that must be observed on the preemptor workload for this rule to apply.
  Trigger PreemptionConfigActivationTrigger `json:"trigger"`

  // MinTriggerRequiredDuration specifies how long the trigger condition must be observed before
  // preempting workloads specified by candidateSelectors. 0s indicates that preemptions can be started immediately.
  // Defaults to 0s.
  //
  // +optional
  // +kubebuilder:default="0s"
  MinTriggerRequiredDuration metav1.Duration `json:"minTriggerRequiredDuration,omitempty"`
}
```

When `minTriggerRequiredDuration` is configured with a duration greater than `0s`:

- When an active trigger is first observed on an unadmitted workload, its observation timestamp is stored in the in-memory cache, and the workload is moved to `inadmissibleWorkloads`.
- An in-memory timer is scheduled to requeue the workload back to the active queue once the required duration elapses.
- During scheduling cycles, `PreemptionEvaluator` validates whether `now - inMemoryObserved >= minTriggerRequiredDuration` before considering the rule eligible for candidate selection.

### Examples with Minimum Trigger Duration

#### Story 1 - Grace Period for Topology Defragmentation

Delay defragmentation preemption by 30 seconds to give running workloads time to finish or allow the cluster autoscaler to provision a suitable topology domain before evicting smaller workloads:

```yaml
spec:
  rules:
    - name: defrag-smaller-tpu-workloads
      activationPolicy:
        trigger: "QuotaFeasibleAndInsufficientTopology"
        minTriggerRequiredDuration: "30s"
      candidateSelectors:
        - priority:
            mode: "Boosted"
            comparison: "LessThanOrEqual"
          scope: "AnyClusterQueue"
          numericLabels:
            - key: "tpus-count"
              comparison: "LessThan"
              fallbackValue: 0
```

Alternative - Persisting trigger conditions directly on the Workload API object via status condition patches (`Workload.Status.Conditions`).
Ruled out because:

- **Informer Watch Latency & Desync**: Writing a condition to etcd via `PatchAdmissionStatus()` and waiting for the informer watch event to update the scheduler's local cache introduces significant latency (tens of milliseconds) compared to the sub-millisecond scheduling cycle. If a workload is requeued immediately for evaluation in the next cycle, the scheduler pops the stale, unpatched object from cache, leading to scheduling failures, high latency, or race conditions.
- **Duplicate API Patches & Conflicts**: Because informer watch delivery is asynchronous, re-queuing the workload immediately while the watch event is in flight causes the scheduler to re-evaluate the workload repeatedly against stale cache state, generating duplicate status patch requests and triggering API server conflict errors (`409 Conflict`).
- **Inadmissible Trapping vs. Infinite Busy-Loops**: If workloads requiring preemption were marked inadmissible after setting the condition, they would become stuck in `inadmissibleWorkloads` indefinitely because informer condition updates only update inadmissible workloads in place without re-queuing them to the active heap (unless an unrelated cluster event triggers `QueueInadmissibleWorkloads`). Conversely, keeping them in the active queue without conditions causes infinite busy-loops when preemption candidates do not exist in the cluster.
- **etcd Churn & Scalability**: Updating status conditions in etcd on every unadmitted scheduling pass creates severe write amplification and API server pressure, particularly in busy clusters with high workload arrival rates and short scheduling intervals.
- **Conclusion**: Maintaining triggers and observation timestamps in-memory within the queue management and scheduler cache eliminates informer watch latency, avoids etcd write churn and duplicate API patches, and allows immediate requeuing to the active heap (while laying the groundwork for timer-based requeuing for deferred `MinTriggerRequiredDuration` rules in future iterations).

## Per-Node DRA Device Feasibility Trigger (InsufficientDRADevices)

Dynamic Resource Allocation (DRA) enables fine-grained hardware device requests via ResourceClaims. While aggregate device counts defined via `ResourceClaimTemplates` are already mapped to Kueue flavors and protected by `InsufficientQuota`, per-node device feasibility presents unique challenges for preemption:

1. **Lack of Device Allocation Tracking in Kueue**:
   ResourceClaims are bound to specific physical devices by `kube-scheduler` and DRA device drivers during Pod scheduling, not by Kueue. Consequently, Kueue does not track device-to-workload bindings or device identities in its in-memory cache.

2. **The Problem with Blind Preemption**:
   Preemption triggers require causal determinism: evicting candidate workloads must reliably satisfy the preemptor's unmet requirement. If Kueue triggers preemption for a workload failing per-node device feasibility without knowing which running workloads occupy the required devices, it would have to select candidates blindly. Evicting a candidate that does not hold the needed device would disrupt workloads without allowing the preemptor to admit, leading to cascading, fruitless evictions.

3. **Separation from Topology-Aware Scheduling (TAS)**:
   Per-node device feasibility constraints are fundamentally distinct from TAS topology domains (racks, blocks). Folding device feasibility under `InsufficientTopology` would break the semantic clarity of TAS rules and cause rules written for rack/block defragmentation to trigger unwanted evictions on device constraint failures.

### Future Evolution

Once Kueue or the Kubernetes DRA ecosystem supports tracking ResourceClaim allocation status and device identities, a dedicated trigger can be introduced:

```go
const (
  // InsufficientDRADevices indicates that aggregate quota is available, but per-node
  // DRA device feasibility constraints cannot be satisfied without preempting workloads
  // holding the required device instances.
  InsufficientDRADevices PreemptionConfigActivationTrigger = "InsufficientDRADevices"
)
```

With device identity modeling, the preemption simulation will be able to verify that evicting a specific workload frees the exact device(s) or device topology needed by the incoming claim before any eviction is executed.

To make the candidates selection more efficient the selectors and ordering may be also extended to choose only workloads that hold the required device as candidates or to prioritize preemption of those.
