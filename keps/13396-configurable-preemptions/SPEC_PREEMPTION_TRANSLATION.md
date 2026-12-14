# KEP-13396: Translating `spec.preemption` to `PreemptionConfig`

<!-- toc -->
- [Selectors](#selectors)
- [Classical Preemption](#classical-preemption)
- [Fair Sharing Preemption](#fair-sharing-preemption)
- [Preemption Reasons](#preemption-reasons)
- [Differences From <code>spec.preemption</code>](#differences-from-specpreemption)
<!-- /toc -->

With the `ConfigurablePreemptionsTranslateSpecPreemption` feature gate on, the scheduler turns each ClusterQueue's `spec.preemption` into a `PreemptionConfig` and runs that.
This file shows the result for every setting.
[Translating `spec.preemption` to `PreemptionConfig`](README.md#translating-specpreemption-to-preemptionconfig-since-v022) explains how and when the translation runs.

- The generated config is never stored as an API object. The YAML below shows the `spec` it would have.
- Global Fair Sharing decides which translation applies: [Fair Sharing](#fair-sharing-preemption) when it is enabled, [classical](#classical-preemption) otherwise.
- A ClusterQueue that references a `PreemptionConfig` through the annotation is not translated.
  With the gate on, it cannot set a `spec.preemption` policy other than `Never`.
  An omitted or empty `spec.preemption` is fine, because every policy defaults to `Never`.
- A rule is generated only when its setting asks for it, and a pass that would have no rules is left out.
  With no rules at all, the ClusterQueue does not preempt, as today.

## Selectors

Both translations build their rules from the same two selectors.

**Own ClusterQueue**, from `withinClusterQueue`:

| `withinClusterQueue` | Candidate selectors |
| -------------------- | ------------------- |
| `Never` | None. |
| `LowerPriority` | `{scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThan}}` |
| `LowerOrNewerEqualPriority` | The `LowerPriority` selector, plus one for equal priority and a newer queue-order timestamp: `{scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThanOrEqual}, timeConstraints: {sinceQueueOrder: {comparison: LessThan}}}` |

**Other ClusterQueues**, from `reclaimWithinCohort`.
This base selector matches workloads that use a needed resource their ClusterQueue is borrowing:

| `reclaimWithinCohort` | Base selector |
| --------------------- | ------------- |
| `Never` | None, so no rule for other ClusterQueues is generated. |
| `Any` | `{scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing}` |
| `LowerPriority` | The `Any` selector with `priority: {mode: Boosted, comparison: LessThan}` added. |

## Classical Preemption

All rules use the `Always` trigger.

| Rule | Selector | Generated when |
| ---- | -------- | -------------- |
| `within-cluster-queue` | The own-ClusterQueue selectors. | `withinClusterQueue` is not `Never`. |
| `reclaim` | The base selector. | `reclaimWithinCohort` is not `Never`. |
| `subtree-reclaim` | The base selector with `quota: BorrowingFromPreemptorSubtree`. | `reclaimWithinCohort` is not `Never`. |
| `reclaim-while-borrowing` | The base selector with `priority: {mode: Boosted, comparison: LessThan}`, and with `maxValue` set to `maxPriorityThreshold` if there is one. | `borrowWithinCohort.policy` is `LowerPriority`. |

Classical preemption makes up to two attempts, and each becomes a pass:

| Pass | `preemptorBorrowing` | Rules | What it does |
| ---- | -------------------- | ----- | ------------ |
| `non-borrowing` | `Forbidden` | `within-cluster-queue`, `reclaim` | Takes any candidate that `reclaimWithinCohort` allows, as long as the preemptor ClusterQueue ends within its nominal quota. |
| `borrowing` | `Allowed` | `within-cluster-queue`, `subtree-reclaim`, `reclaim-while-borrowing` | Lets the preemptor ClusterQueue borrow. Fewer candidates from other ClusterQueues qualify then: only subtree reclaim and, when generated, lower-priority candidates up to the threshold. |

- **Order:** `non-borrowing` runs first when `borrowWithinCohort.policy` is `Never` (the default), and `borrowing` runs first when it is `LowerPriority`.
- **No reclaim:** when `reclaimWithinCohort` is `Never`, there are no passes, and the default single pass runs `within-cluster-queue`.

Example for `withinClusterQueue: LowerPriority`, `reclaimWithinCohort: Any`, and `borrowWithinCohort: {policy: LowerPriority, maxPriorityThreshold: 100}`:

```yaml
spec:
  rules:
    - name: within-cluster-queue
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThan}}
    - name: reclaim
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing}
    - name: subtree-reclaim
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromPreemptorSubtree}
    - name: reclaim-while-borrowing
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing, priority: {mode: Boosted, comparison: LessThan, maxValue: 100}}
  passes:
    - {name: borrowing, preemptorBorrowing: Allowed, ruleNames: [within-cluster-queue, subtree-reclaim, reclaim-while-borrowing]}
    - {name: non-borrowing, preemptorBorrowing: Forbidden, ruleNames: [within-cluster-queue, reclaim]}
```

With the default `borrowWithinCohort`, `reclaim-while-borrowing` is not generated and `non-borrowing` comes first.

## Fair Sharing Preemption

| Rule | Trigger | Selector | Generated when |
| ---- | ------- | -------- | -------------- |
| `within-cluster-queue` | `Always` | The own-ClusterQueue selectors. | `withinClusterQueue` is not `Never`. |
| `fair-sharing` | `Always` | The base selector with `fairSharing.strategy` set to the first configured strategy. | `reclaimWithinCohort` is not `Never`. |
| `fair-sharing-fallback-quota` | `InsufficientQuota` | The base selector with `fairSharing.strategy: LessThanInitialShare`. | Both strategies are configured (the default). |
| `fair-sharing-fallback-topology` | `QuotaFeasibleAndInsufficientTopology` | Same as `fair-sharing-fallback-quota`. | Same as `fair-sharing-fallback-quota`. |
| `reclaim-within-nominal` | `Always` | The base selector, without `fairSharing`. | `FairSharingPreemptWithinNominal` is on. |

- The two fallback rules run the second strategy when the first is not enough, whether quota is still missing or only topology is short.
- `within-cluster-queue` and `fair-sharing` are in the same tier, so candidates of the preemptor's own ClusterQueue are ranked by DRS together with the others (see [Default Candidate Ordering](README.md#default-candidate-ordering)).
- `borrowWithinCohort` does not apply to Fair Sharing and is ignored.

| Pass | `preemptorBorrowing` | Rules | What it does |
| ---- | -------------------- | ----- | ------------ |
| `reclaim-within-nominal` | `Forbidden` | `reclaim-within-nominal` | Reclaims borrowed quota without a share check. Kept only if the preemptor ClusterQueue ends within its nominal quota. |
| `fair-sharing` | `Allowed` | All other rules. | Fair Sharing preemption. |

Without `reclaim-within-nominal`, there are no passes, and the default single pass runs all rules.

Example for `withinClusterQueue: LowerPriority`, `reclaimWithinCohort: Any`, the default strategies, and `FairSharingPreemptWithinNominal` on:

```yaml
spec:
  rules:
    - name: within-cluster-queue
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThan}}
    - name: fair-sharing
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing, fairSharing: {strategy: LessThanOrEqualToFinalShare}}
    - name: fair-sharing-fallback-quota
      activationPolicy: {trigger: InsufficientQuota}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing, fairSharing: {strategy: LessThanInitialShare}}
    - name: fair-sharing-fallback-topology
      activationPolicy: {trigger: QuotaFeasibleAndInsufficientTopology}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing, fairSharing: {strategy: LessThanInitialShare}}
    - name: reclaim-within-nominal
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: Borrowing}
  passes:
    - {name: reclaim-within-nominal, preemptorBorrowing: Forbidden, ruleNames: [reclaim-within-nominal]}
    - {name: fair-sharing, preemptorBorrowing: Allowed, ruleNames: [within-cluster-queue, fair-sharing, fair-sharing-fallback-quota, fair-sharing-fallback-topology]}
```

## Preemption Reasons

Victims keep the reasons that `spec.preemption` uses today:

| Rule that picked the victim | Reason |
| --------------------------- | ------ |
| `within-cluster-queue` | `InClusterQueue` |
| `reclaim`, `subtree-reclaim`, `reclaim-within-nominal` | `InCohortReclamation` |
| `reclaim-while-borrowing` | `InCohortReclaimWhileBorrowing` |
| `fair-sharing` and its two fallback rules | `InCohortFairSharing` |

One exception, to match classical preemption: a victim picked through `reclaim` gets `InCohortReclaimWhileBorrowing` if it also matches `reclaim-while-borrowing` but not `subtree-reclaim`.

## Differences From `spec.preemption`

Generated configs share the [known differences](README.md#known-differences-from-specpreemption) of `PreemptionConfig`, except for the preemption reason.
Three more come from the translation itself.

**1. Order of the classical attempts.**
Classical preemption decides at the start of the search which attempts run, and in which order.
Passes run in a fixed order.
With `borrowWithinCohort.policy: Never`, this gives:

| State at the start of the search | Classical preemption | Generated config |
| -------------------------------- | -------------------- | ---------------- |
| The preemptor ClusterQueue is below nominal quota in every needed resource, and other ClusterQueues have candidates, none of them through subtree reclaim. | Non-borrowing, then borrowing. | Same. |
| As above, but some candidates qualify through subtree reclaim. | Borrowing, then non-borrowing. | Non-borrowing, then borrowing. |
| Other ClusterQueues have no candidates, or the preemptor ClusterQueue is at or above nominal quota in a needed resource. | Borrowing only. | Non-borrowing, then borrowing. |

In the last two rows the victims can differ.
In the last row, the generated config can preempt more workloads of the preemptor's own ClusterQueue to end within nominal quota, where classical preemption would borrow unused quota.
Closing this difference needs a way to skip or reorder passes based on the state at the start of the search.

**2. Subtree reclaim.**
Classical preemption decides once, before the search, whether the preemptor can reclaim from its subtree.
It also allows this when the preemptor ClusterQueue itself stays within nominal quota with the incoming workload.
`quota: BorrowingFromPreemptorSubtree` is checked again after each simulated eviction and looks only at the preemptor's ancestor Cohorts.
The ClusterQueue case is covered by the `non-borrowing` pass instead.

**3. `FairSharingPreemptWithinNominal`.**
Today the check is made before each pick, on the preemptor's branch below its Lowest Common Ancestor with the candidate.
So it can start to pass after evictions in the preemptor's own ClusterQueue, and it can differ per candidate in a hierarchical cohort.
The `reclaim-within-nominal` pass checks the preemptor ClusterQueue once, at the end, and has no rule for the preemptor's own ClusterQueue.
