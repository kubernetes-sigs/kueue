# KEP-13396: Expressing `spec.preemption` as a `PreemptionConfig`

<!-- toc -->
- [Selectors](#selectors)
- [Classical Preemption](#classical-preemption)
- [Fair Sharing Preemption](#fair-sharing-preemption)
  - [Nominal-Quota Reclaim Only](#nominal-quota-reclaim-only)
- [Preemption Reasons](#preemption-reasons)
- [Differences from <code>spec.preemption</code>](#differences-from-specpreemption)
<!-- /toc -->

A `PreemptionConfig` composed of `BuiltIn` rules executes the same classical or Fair Sharing preemption algorithms as `ClusterQueue.spec.preemption`.
This document provides the equivalent rules and passes for every `spec.preemption` configuration.
For migration guidance, see [Expressing `spec.preemption` in a `PreemptionConfig`](README.md#expressing-specpreemption-in-a-preemptionconfig-since-v022).

- **Manual migration:** Kueue does not automatically generate `PreemptionConfig` objects. Administrators create the `PreemptionConfig`, reference it from the `ClusterQueue`, and set all `spec.preemption` policies to `Never`.
- **Active preemption mode:** Global Fair Sharing determines which translation applies—[Fair Sharing Preemption](#fair-sharing-preemption) when enabled, and [Classical Preemption](#classical-preemption) otherwise.
- **Common rule configuration:** All translated rules use `algorithm: BuiltIn` and `activationPolicy.trigger: Always`.
- **Omitting unused rules and passes:** Include a rule only when the corresponding `spec.preemption` setting is enabled, and omit any pass whose `ruleNames` list would be empty. If no rules are defined, the ClusterQueue performs no preemption, matching existing behavior.

## Selectors

Both classical and Fair Sharing translations build their rules from two common selector groups.

**Within the same ClusterQueue (`withinClusterQueue`):**

| `withinClusterQueue` | Candidate selectors |
| -------------------- | ------------------- |
| `Never` | None (omit the `local` rule). |
| `LowerPriority` | `{scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThan}}` |
| `LowerOrNewerEqualPriority` | The `LowerPriority` selector, plus `{scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThanOrEqual}, timeConstraints: {sinceQueueOrder: {comparison: LessThan}}}` to also match equal-priority workloads with a newer queue-order timestamp. |

**Across other ClusterQueues in the cohort tree (`reclaimWithinCohort`):**

This base selector matches workloads in other ClusterQueues that are borrowing from a shared ancestor Cohort:

| `reclaimWithinCohort` | Base selector |
| --------------------- | ------------- |
| `Never` | None (omit cross-ClusterQueue rules). |
| `Any` | `{scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromSharedCohort}` |
| `LowerPriority` | The `Any` selector extended with `priority: {mode: Boosted, comparison: LessThan}`. |

## Classical Preemption

| Rule | Selector | Included when |
| ---- | -------- | ------------- |
| `local` | The within-ClusterQueue selectors above. | `withinClusterQueue` is not `Never`. |
| `reclaim` | The cross-ClusterQueue base selector above. | `reclaimWithinCohort` is not `Never`. |
| `hierarchical-reclaim` | The base selector with `quota: BorrowingFromPreemptorSubtree`. | `reclaimWithinCohort` is not `Never`. |
| `borrow` | The base selector with `priority: {mode: Boosted, comparison: LessThan}`, setting `priority.maxValue` to `borrowWithinCohort.maxPriorityThreshold` when specified. | `borrowWithinCohort.policy` is `LowerPriority`. |

Classical preemption runs up to two attempts, each represented as a pass:

| Pass | `preemptorBorrowing` | Rules | Behavior |
| ---- | -------------------- | ----- | -------- |
| `borrowing` | `Allowed` | `local`, `hierarchical-reclaim`, `borrow` | Permits the preemptor ClusterQueue to borrow. Across other ClusterQueues, selects only hierarchical reclaim candidates and, when the `borrow` rule is included, lower-priority candidates up to `maxPriorityThreshold`. |
| `non-borrowing` | `Forbidden` | `local`, `reclaim` | Selects any candidate allowed by `reclaimWithinCohort`, succeeding only if the preemptor ClusterQueue remains within its nominal quota. |

- **Pass order:** The `borrowing` pass is always evaluated before `non-borrowing`.
- **Without cohort reclaim:** When `reclaimWithinCohort` is `Never`, omit `spec.passes`; the implicit default pass evaluates `local` alone.

Example for `withinClusterQueue: LowerPriority`, `reclaimWithinCohort: Any`, and the default `borrowWithinCohort.policy: Never`:

```yaml
spec:
  rules:
    - name: local
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThan}}
    - name: reclaim
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromSharedCohort}
    - name: hierarchical-reclaim
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromPreemptorSubtree}
  passes:
    - {name: borrowing, preemptorBorrowing: Allowed, ruleNames: [local, hierarchical-reclaim]}
    - {name: non-borrowing, preemptorBorrowing: Forbidden, ruleNames: [local, reclaim]}
```

For a variant that also enables `borrowWithinCohort`, see [Isolated Preemption Passes](README.md#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022) in the main KEP.

## Fair Sharing Preemption

| Rule | Selector | Included when |
| ---- | -------- | ------------- |
| `local` | The within-ClusterQueue selectors above. | `withinClusterQueue` is not `Never`. |
| `reclaim` | The cross-ClusterQueue base selector above. | `reclaimWithinCohort` is not `Never`. |

- Omit `spec.passes`; the implicit default pass evaluates both rules.
- Global `fairSharing.preemptionStrategies` and Fair Sharing feature gates apply unchanged, just as they do for `spec.preemption`.
- `borrowWithinCohort` is not used by Fair Sharing preemption and has no corresponding rule.

Example for `withinClusterQueue: LowerPriority` and `reclaimWithinCohort: Any`:

```yaml
spec:
  rules:
    - name: local
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinClusterQueue, priority: {mode: Boosted, comparison: LessThan}}
    - name: reclaim
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromSharedCohort}
```

### Nominal-Quota Reclaim Only

Keeping global Fair Sharing enabled for admission ordering while limiting cross-ClusterQueue preemption strictly to reclaiming nominal quota at both the ClusterQueue and Cohort levels ([Issue #17630](https://github.com/kubernetes-sigs/kueue/issues/17630)) requires configuring the `ReclaimOnly` strategy in global `fairSharing.preemptionStrategies`.
On `BuiltIn` rules, `quota: BorrowingFromPreemptorSubtree` is evaluated once before the search and is not dynamically updated after each simulated eviction, so it cannot enforce nominal-quota-only reclaim on its own.

With `ReclaimOnly` configured globally, the standard Fair Sharing `BuiltIn` rule (`quota: BorrowingFromSharedCohort`) automatically applies it:

```yaml
spec:
  rules:
    - name: reclaim
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromSharedCohort}
```

Note: This relies on the built-in Fair Sharing `ReclaimOnly` strategy until Fair Sharing support is introduced for the `Configurable` algorithm (see [Fair Sharing Checks on Configurable Rules](FUTURE_WORK.md#fair-sharing-checks-on-configurable-rules)).

## Preemption Reasons

Because preemption reasons are assigned by the built-in algorithm rather than by rule names, victims retain the existing `spec.preemption` reasons (`InClusterQueue`, `InCohortReclamation`, `InCohortReclaimWhileBorrowing`, and `InCohortFairSharing`), preserving compatibility with existing conditions, events, and metrics.

## Differences from `spec.preemption`

The only behavioral difference is the fixed evaluation order of the two classical passes, as detailed in [Known Differences from `spec.preemption`](README.md#known-differences-from-specpreemption).
This gap must be either closed or explicitly accepted prior to Beta graduation.
