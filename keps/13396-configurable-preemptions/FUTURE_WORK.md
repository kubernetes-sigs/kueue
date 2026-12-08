# KEP-13396: Configurable Preemptions - Future Work

<!-- toc -->
- [Configurable Candidate Ordering](#configurable-candidate-ordering)
  - [Proposed API for Custom Ordering](#proposed-api-for-custom-ordering)
  - [Examples with Custom Ordering](#examples-with-custom-ordering)
    - [Story 1 - Defragmentation with Explicit Priority Ordering](#story-1---defragmentation-with-explicit-priority-ordering)
    - [Story 2 - Hero Workload with Explicit Priority Ordering](#story-2---hero-workload-with-explicit-priority-ordering)
- [Isolated Preemption Passes (<code>spec.passes</code>) and Non-Borrowing Reclaim](#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim)
  - [Proposed API for Isolated Passes](#proposed-api-for-isolated-passes)
- [Hierarchical Subtree Reclaim (<code>BorrowingFromPreemptorSubtree</code>)](#hierarchical-subtree-reclaim-borrowingfrompreemptorsubtree)
- [Queue-Order Time Constraint (<code>timeConstraints.sinceQueueOrder</code>)](#queue-order-time-constraint-timeconstraintssincequeueorder)
- [Post-Backfill Fair Sharing Re-Verification](#post-backfill-fair-sharing-re-verification)
- [Minimum Trigger Duration (MinTriggerRequiredDuration)](#minimum-trigger-duration-mintriggerrequiredduration)
  - [Proposed API for Minimum Trigger Duration](#proposed-api-for-minimum-trigger-duration)
  - [Examples with Minimum Trigger Duration](#examples-with-minimum-trigger-duration)
    - [Story 1 - Grace Period for Topology Defragmentation](#story-1---grace-period-for-topology-defragmentation)
- [Per-Node DRA Device Feasibility Trigger (InsufficientDRADevices)](#per-node-dra-device-feasibility-trigger-insufficientdradevices)
  - [Future Evolution](#future-evolution)
<!-- /toc -->

## Configurable Candidate Ordering

As of v0.22, candidates use the [default candidate ordering](README.md#default-candidate-ordering): the standard ordering, preceded by the Fair Sharing DRS path for tiers that have a `fairSharing` selector.

In future iterations, we plan to reintroduce the `Ordering` field in `PreemptionConfigSpec` to allow cluster administrators to configure custom multi-key ordering comparator chains (including `QueueOrderTimestamp`, so equal-priority preemption with Fair Sharing and defragmentation can tie-break by newest queue-order timestamp).
Ordering only ranks candidates that already pass the selectors; the selectors prevent preemption loops, for example [`timeConstraints.sinceQueueOrder`](#queue-order-time-constraint-timeconstraintssincequeueorder).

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

Because DRS values depend on the dynamic state of the cluster, workloads selected for preemption directly affect the relative ordering of remaining candidates when DRS-based ordering fields (such as `ClusterQueueDRS`, `LocalQueueDRS`, or share-based criteria) are used. Custom DRS-based ordering therefore builds on the Dynamically Adjusted Candidate Generation (DACG) design added in v0.22 (see [README.md](README.md#dynamically-adjusted-candidate-generation-dacg-since-v022)).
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

## Isolated Preemption Passes (`spec.passes`) and Non-Borrowing Reclaim

In v0.22, trigger tiers (`Always` → `InsufficientQuota` → `QuotaFeasibleAndInsufficientTopology`) are cumulative: victims chosen in an earlier tier stay evicted when the next tier runs.
Some policies instead need an all-or-nothing attempt that rolls back if the final state breaks a rule—for example:

- **Non-borrowing reclaim:** Reclaim borrowed quota only if the preemptor ends up within nominal quota.
  The built-in policies check this at different levels:
  - `reclaimWithinCohort` with `borrowWithinCohort: Never`: the preemptor ClusterQueue must end up within its own nominal quota, except for candidates it can take through [hierarchical subtree reclaim](#hierarchical-subtree-reclaim-borrowingfrompreemptorsubtree).
  - `FairSharingPreemptWithinNominal`: the preemptor's branch just below its Lowest Common Ancestor with the candidate (AlmostLCA) must be within nominal quota on the requested resources, counting the incoming workload.
    In a flat cohort, that branch is the preemptor ClusterQueue.
- **Outcome-constrained runs:** e.g. Preempt lower-priority workloads of the same topology shape; otherwise roll back and fall back to normal Fair Sharing and defragmentation.

### Proposed API for Isolated Passes

Keep `spec.rules` flat (preserving `v1alpha1` compatibility) and add an optional ordered list of isolated passes (`spec.passes`, capped with `MaxItems` to bound scheduler latency).
If `spec.passes` is omitted, a single default pass runs all `spec.rules` with `preemptorBorrowing: Allowed`:

```go
type PreemptionConfigSpec struct {
  Rules []PreemptionConfigPreemptionRule `json:"rules,omitempty"`

  // passes is an optional ordered list of isolated preemption attempts.
  // First pass that admits the workload and satisfies its pass-level constraints wins;
  // on failure, all simulated evictions roll back before the next pass starts.
  // When omitted, a single default pass runs all Rules with preemptorBorrowing: Allowed.
  //
  // +optional
  // +listType=map
  // +listMapKey=name
  // +kubebuilder:validation:MaxItems=8
  Passes []PreemptionConfigPass `json:"passes,omitempty"`
}

type PreemptionConfigPass struct {
  // name identifies this pass.
  // +required
  Name string `json:"name"`

  // ruleNames references entries in spec.rules[].name (no rule duplication across passes).
  // CEL validation verifies that every referenced name exists in spec.rules and is unique within the pass.
  // +required
  RuleNames []string `json:"ruleNames,omitempty"`

  // preemptorBorrowing specifies whether the preemptor ClusterQueue is allowed to borrow
  // in the final post-preemption state.
  // - Allowed (default): pass succeeds once cohort quota fits, even if the preemptor CQ borrows.
  // - Forbidden: pass succeeds only if the preemptor CQ's final usage (with the incoming workload)
  //   fits within its nominal quota on all requested resources.
  //
  // +optional
  PreemptorBorrowing *PreemptorBorrowingPolicy `json:"preemptorBorrowing,omitempty"`
}

// PreemptorBorrowingPolicy specifies whether the preemptor ClusterQueue can borrow
// in the final post-preemption state of a pass.
//
// +enum
// +kubebuilder:validation:Enum=Allowed;Forbidden
type PreemptorBorrowingPolicy string

const (
  PreemptorBorrowingAllowed   PreemptorBorrowingPolicy = "Allowed"
  PreemptorBorrowingForbidden PreemptorBorrowingPolicy = "Forbidden"
)
```

## Hierarchical Subtree Reclaim (`BorrowingFromPreemptorSubtree`)

In v0.22, `quota: Borrowing` checks whether the candidate ClusterQueue (and every Cohort below the LCA) is borrowing a needed resource.
In classical hierarchical `reclaimWithinCohort`, a preemptor ClusterQueue can also reclaim lent quota when one of its ancestor Cohorts below the LCA is within nominal quota, even if the ClusterQueue itself is borrowing.
To match this, `PreemptionConfigQuotaConstraint` can later add `BorrowingFromPreemptorSubtree`:

```go
const (
  // PreemptionConfigQuotaBorrowingFromPreemptorSubtree requires the candidate ClusterQueue
  // (and its ancestor Cohorts below the LCA) to borrow a needed resource, and at least one
  // ancestor Cohort of the preemptor below the LCA to stay within nominal quota on that resource.
  PreemptionConfigQuotaBorrowingFromPreemptorSubtree PreemptionConfigQuotaConstraint = "BorrowingFromPreemptorSubtree"
)
```

Like `Borrowing`, DACG refreshes this check per pick and parks candidates that can pass again if an eviction in the preemptor's subtree brings that subtree below nominal quota.

## Queue-Order Time Constraint (`timeConstraints.sinceQueueOrder`)

In v0.21 ([#17559](https://github.com/kubernetes-sigs/kueue/pull/17559)), `PreemptionConfigTimeConstraints` added `execution` and `sinceCreation`.
To match `withinClusterQueue: LowerOrNewerEqualPriority`, we need to compare each workload's queue-order timestamp (which reflects PodsReady-timeout and AdmissionCheck requeues) instead of `metadata.creationTimestamp`.
`PreemptionConfigTimeConstraints` can add `sinceQueueOrder` for this:

```go
type PreemptionConfigTimeConstraints struct {
  Execution       *PreemptionConfigDurationConstraint `json:"execution,omitempty"`
  SinceCreation   *PreemptionConfigDurationConstraint `json:"sinceCreation,omitempty"`

  // sinceQueueOrder filters candidates by the time elapsed since their queue-order timestamp.
  // For example, comparison: LessThan selects candidates that entered the queue more recently
  // than the preemptor.
  // Matching LowerOrNewerEqualPriority takes two selectors, because fields in one selector are ANDed:
  // - priority: {mode: Boosted, comparison: LessThan}
  // - priority: {mode: Boosted, comparison: LessThanOrEqual} with
  //   sinceQueueOrder: {comparison: LessThan}
  //
  // +optional
  SinceQueueOrder *PreemptionConfigDurationConstraint `json:"sinceQueueOrder,omitempty"`
}
```

## Post-Backfill Fair Sharing Re-Verification

In v0.22, reverse-order backfilling keeps a victim evicted if putting it back would break `fairSharing` for the remaining victims ([issue #14543](https://github.com/kubernetes-sigs/kueue/issues/14543)).
In the future, we should look into full post-backfill verification (like `FairSharingVerifyFinalTargets`), weighing stricter fairness against cluster utilization, including cases where a remaining victim also matches a non-`fairSharing` selector.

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
