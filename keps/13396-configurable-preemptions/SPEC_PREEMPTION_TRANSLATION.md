# KEP-13396: Expressing `spec.preemption` as a `PreemptionConfig`

<!-- toc -->
- [Selectors](#selectors)
- [Classical Preemption](#classical-preemption)
- [Fair Sharing Preemption](#fair-sharing-preemption)
  - [Nominal-Quota Reclaim Only](#nominal-quota-reclaim-only)
- [Preemption Reasons](#preemption-reasons)
- [Differences From <code>spec.preemption</code>](#differences-from-specpreemption)
<!-- /toc -->

A `PreemptionConfig` made of BuiltIn rules runs the same classical or Fair Sharing preemption as `spec.preemption`.
This file gives the rules and passes for every `spec.preemption` setting.
[Expressing `spec.preemption` in a `PreemptionConfig`](README.md#expressing-specpreemption-in-a-preemptionconfig-since-v022) explains how an admin moves a ClusterQueue.

- Kueue does not generate these configs: the admin creates the `PreemptionConfig`, references it from the ClusterQueue, and sets the `spec.preemption` policies to `Never`.
- Global Fair Sharing decides which section applies: [Fair Sharing](#fair-sharing-preemption) when it is enabled, [classical](#classical-preemption) otherwise.
- All rules use `algorithm: BuiltIn` and the `Always` trigger.
- A rule is needed only when its setting asks for it, and a pass without rules is left out.
  With no rules at all, the ClusterQueue does not preempt, as today.

## Selectors

Both sections build their rules from the same two selectors.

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
| `Never` | None, so no rule for other ClusterQueues is needed. |
| `Any` | `{scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromSharedCohort}` |
| `LowerPriority` | The `Any` selector with `priority: {mode: Boosted, comparison: LessThan}` added. |

## Classical Preemption

| Rule | Selector | Needed when |
| ---- | -------- | ----------- |
| `local` | The own-ClusterQueue selectors. | `withinClusterQueue` is not `Never`. |
| `reclaim` | The base selector. | `reclaimWithinCohort` is not `Never`. |
| `hierarchical-reclaim` | The base selector with `quota: BorrowingFromPreemptorSubtree`. | `reclaimWithinCohort` is not `Never`. |
| `borrow` | The base selector with `priority: {mode: Boosted, comparison: LessThan}`, and with `maxValue` set to `maxPriorityThreshold` if there is one. | `borrowWithinCohort.policy` is `LowerPriority`. |

Classical preemption makes up to two attempts, and each becomes a pass:

| Pass | `preemptorBorrowing` | Rules | What it does |
| ---- | -------------------- | ----- | ------------ |
| `borrowing` | `Allowed` | `local`, `hierarchical-reclaim`, `borrow` | Lets the preemptor ClusterQueue borrow. In other ClusterQueues, it takes only hierarchical reclaim candidates and, with the `borrow` rule, lower-priority candidates up to the threshold. |
| `non-borrowing` | `Forbidden` | `local`, `reclaim` | Takes any candidate that `reclaimWithinCohort` allows, as long as the preemptor ClusterQueue ends within its nominal quota. |

- **Order:** `borrowing` runs first, for every setting.
- **No reclaim:** when `reclaimWithinCohort` is `Never`, there are no passes, and the default single pass runs `local`.

Example for `withinClusterQueue: LowerPriority`, `reclaimWithinCohort: Any`, and the default `borrowWithinCohort`:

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

The README shows the [same config with `borrowWithinCohort`](README.md#isolated-preemption-passes-specpasses-and-non-borrowing-reclaim-since-v022).

## Fair Sharing Preemption

| Rule | Selector | Needed when |
| ---- | -------- | ----------- |
| `local` | The own-ClusterQueue selectors. | `withinClusterQueue` is not `Never`. |
| `reclaim` | The base selector. | `reclaimWithinCohort` is not `Never`. |

- There are no passes: the default single pass runs both rules.
- The global `fairSharing.preemptionStrategies` and the Fair Sharing feature gates apply as they do for `spec.preemption`.
- `borrowWithinCohort` does not apply to Fair Sharing, so it has no rule.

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

To keep global Fair Sharing enabled for admission ordering while limiting cross-ClusterQueue preemption to reclaiming nominal quota at both the ClusterQueue and Cohort levels ([Issue #17630](https://github.com/kubernetes-sigs/kueue/issues/17630)), use a `BuiltIn` rule with `quota: BorrowingFromPreemptorSubtree` (in the default `preemptorBorrowing: Allowed` pass, so hierarchical reclaim is permitted):

```yaml
spec:
  rules:
    - name: reclaim
      algorithm: BuiltIn
      activationPolicy: {trigger: Always}
      candidateSelectors:
        - {scope: WithinCohortTree, excludeScope: WithinClusterQueue, quota: BorrowingFromPreemptorSubtree}
```

- Note: This uses the regular Fair Sharing `BuiltIn` preemption strategy for now, until Fair Sharing is supported in the `Configurable` algorithm (see [Fair Sharing Checks on Configurable Rules](FUTURE_WORK.md#fair-sharing-checks-on-configurable-rules)).

## Preemption Reasons

The built-in algorithm assigns the preemption reasons, so victims keep the reasons that `spec.preemption` uses today (`InClusterQueue`, `InCohortReclamation`, `InCohortReclaimWhileBorrowing`, and `InCohortFairSharing`).
A reason does not depend on the name of the rule that selected the victim.

## Differences From `spec.preemption`

The only difference is the fixed order of the two classical passes, described in [Known Differences from `spec.preemption`](README.md#known-differences-from-specpreemption).
It has to be closed or explicitly accepted before Beta.
