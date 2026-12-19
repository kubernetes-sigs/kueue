# KEP-14190: Scheduler Configuration

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: team priorities must not determine cross-ClusterQueue order](#story-1-team-priorities-must-not-determine-cross-clusterqueue-order)
    - [Story 2: preserve ordering during an upgrade](#story-2-preserve-ordering-during-an-upgrade)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Validation](#validation)
  - [Handling](#handling)
  - [Interaction with the feature gate](#interaction-with-the-feature-gate)
  - [Implementation](#implementation)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Bool field mirroring the feature gate](#bool-field-mirroring-the-feature-gate)
  - [Per Cohort or per ClusterQueue setting](#per-cohort-or-per-clusterqueue-setting)
  - [Graduate the feature gate to GA](#graduate-the-feature-gate-to-ga)
  - [Recommend fair sharing or admission fair sharing only](#recommend-fair-sharing-or-admission-fair-sharing-only)
  - [Keep the feature gate](#keep-the-feature-gate)
  - [Add the field to the <code>fairSharing</code> section](#add-the-field-to-the-fairsharing-section)
<!-- /toc -->

## Summary

Add an optional `scheduler` section to the Kueue Configuration API for
cluster-wide scheduler behavior. This KEP adds one field to it,
`crossClusterQueuePriority`, which controls whether workload priority is
respected or ignored when ordering workloads across different ClusterQueues.
Without Fair Sharing, nominated entries are ordered globally across all
ClusterQueues (regardless of cohort membership); with Fair Sharing, priority
applies as a tie-breaker after nominal-subtree preference and Dominant Resource
Share (DRS) within the cohort tournament. The field replaces the
`PrioritySortingWithinCohort` feature gate, which is deprecated and then
removed.

## Motivation

Kueue uses some feature gates as long-lived configuration knobs. Feature gates
are meant to be temporary, so this blocks their graduation and removal.

`PrioritySortingWithinCohort` (Beta, enabled by default since v0.6) is one of
them. It was added in [#1283](https://github.com/kubernetes-sigs/kueue/issues/1283)
so that teams sharing a cohort cannot get ahead of each other by raising
priorities. Graduating it to GA ([#9259](https://github.com/kubernetes-sigs/kueue/pull/9259))
was dropped because some users still disable it on clusters that do not use
fair sharing ([#9402](https://github.com/kubernetes-sigs/kueue/issues/9402),
[#7133](https://github.com/kubernetes-sigs/kueue/issues/7133)). In these
clusters each ClusterQueue belongs to a different team, and priorities are not
comparable across ClusterQueues.

More scheduler settings are expected
([#14190](https://github.com/kubernetes-sigs/kueue/issues/14190)), and they need
a place in the Configuration API.

### Goals

- Add a `scheduler` section to the Configuration API for cluster-wide scheduler
  behavior.
- Provide a permanent way to ignore priority ordering across ClusterQueues
  (globally when Fair Sharing is disabled, and within cohorts when Fair Sharing
  is enabled).
- Deprecate and remove the `PrioritySortingWithinCohort` feature gate without
  breaking users who disable it.

### Non-Goals

- Define other scheduler settings, such as the inadmissible workloads requeue
  interval ([#14190](https://github.com/kubernetes-sigs/kueue/issues/14190)),
  the fair sharing refill budget ([KEP-14596](/keps/14596-fair-sharing-refill)),
  or the number of workloads popped per ClusterQueue
  ([#14477](https://github.com/kubernetes-sigs/kueue/issues/14477)). They can be
  added to the `scheduler` section later.
- Per Cohort or per ClusterQueue ordering settings.
- Change the ordering of workloads within a single ClusterQueue's heap, except
  for preserving existing gate-disabled equivalence: when `Ignore` is selected,
  the scheduler iterator skips priority comparison across all nominated
  entries, so multiple ready second-pass workloads nominated from the same
  ClusterQueue are also compared by queue order timestamp rather than priority.
- Move the Configuration from a ConfigMap to a CRD
  ([#5646](https://github.com/kubernetes-sigs/kueue/issues/5646)).

## Proposal

Add `scheduler.crossClusterQueuePriority` with two values:

- `Respect` (default): the current behavior with the feature gate enabled.
- `Ignore`: the current behavior with the feature gate disabled.

Deprecate the `PrioritySortingWithinCohort` feature gate in v0.22 and remove it
in v0.24.

### User Stories

#### Story 1: team priorities must not determine cross-ClusterQueue order

As an administrator of a cluster without fair sharing, where each team owns a
separate ClusterQueue (in a shared cohort or standalone), I want workloads
competing for quota across ClusterQueues to be considered by queue order
timestamp rather than letting one team jump ahead with higher priority values.

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
scheduler:
  crossClusterQueuePriority: Ignore
```

#### Story 2: preserve ordering during an upgrade

As an administrator who disables the `PrioritySortingWithinCohort` feature gate
today, I want to upgrade Kueue without behavior changes and have time to move to
the configuration field.

During the deprecation window (v0.22–v0.23), the administrator can migrate by
adding `crossClusterQueuePriority: Ignore` alongside the existing gate override,
and then remove `PrioritySortingWithinCohort: false` before upgrading to v0.24
while retaining `Ignore`:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  PrioritySortingWithinCohort: false
scheduler:
  crossClusterQueuePriority: Ignore
```

### Notes/Constraints/Caveats

The field controls priority comparison and preserves the gate-disabled
preemption timestamp adjustment. Ordering steps before priority comparison
remain unchanged:

- without fair sharing: workloads with quota already reserved, preemptor
  workloads when `PrioritizePreemptorWorkloads` is enabled, and workloads that
  fit within nominal quota (ordered globally across all ClusterQueues);
- with fair sharing: quota-reserved entries take precedence within each
  ClusterQueue; across ClusterQueues, the tournament compares preemptor status
  when `PrioritizePreemptorWorkloads` is enabled, non-borrowing subtree
  preference when `FairSharingPrioritizeNonBorrowing` is enabled, and Dominant
  Resource Share (DRS) before priority.

When priority comparison is skipped, the iterator falls back to the queue order
timestamp (creation timestamp, or eviction timestamp when configured/applicable).
With `Ignore`, a workload preempted to reclaim quota borrowed in the cohort
(reason `InCohortReclaimWhileBorrowing`) is ordered after its preemptor. This
prevents the preemption loop described in
[#2821](https://github.com/kubernetes-sigs/kueue/issues/2821) and matches the
current behavior with the gate disabled.

### Risks and Mitigations

- Users who disable the gate may miss the deprecation. The gate keeps working
  for two releases, setting it logs a deprecation warning, and the release note
  includes an `ACTION REQUIRED` section.
- **Scope creep into `scheduler`:** Contributors may attempt to place
  per-ClusterQueue, per-Cohort, or per-integration settings under `scheduler`.
  **Mitigation:** Restrict `scheduler` strictly to cluster-wide scheduler
  behavior; settings scoped to an integration, Cohort, or ClusterQueue belong
  in those APIs, as with `scheduling.quotaReleaseStrategy`
  ([#13224](https://github.com/kubernetes-sigs/kueue/pull/13224), reverted in
  [#15371](https://github.com/kubernetes-sigs/kueue/pull/15371)).
- The Configuration is decoded in strict mode, so an older Kueue fails to start
  when the `scheduler` section is set. Users need to remove it before
  downgrading.

## Design Details

### API

```go
type Configuration struct {
	// ...

	// Scheduler provides configuration options for the Kueue scheduler.
	// +optional
	Scheduler *Scheduler `json:"scheduler,omitempty"`
}

// CrossClusterQueuePriority defines whether workload priority is respected or
// ignored when ordering workloads across different ClusterQueues.
type CrossClusterQueuePriority string

const (
	// CrossClusterQueuePriorityRespect orders workloads by higher effective
	// priority first, breaking ties by the queue order timestamp.
	CrossClusterQueuePriorityRespect CrossClusterQueuePriority = "Respect"

	// CrossClusterQueuePriorityIgnore ignores workload priority across
	// ClusterQueues and falls back directly to the queue order timestamp.
	CrossClusterQueuePriorityIgnore CrossClusterQueuePriority = "Ignore"
)

type Scheduler struct {
	// CrossClusterQueuePriority defines whether workload priority is used when
	// ordering workloads across different ClusterQueues.
	// When Fair Sharing is disabled, this applies globally across all
	// ClusterQueues. When Fair Sharing is enabled, this applies as a tie-breaker
	// after nominal-subtree preference and Dominant Resource Share (DRS) within
	// the cohort.
	// Possible values are:
	// - Respect (default): higher priority workloads go first. Ties are broken
	//   by the queue order timestamp.
	// - Ignore: priority is ignored across ClusterQueues, falling back to the
	//   queue order timestamp. A workload preempted to reclaim quota borrowed in
	//   the cohort is ordered after its preemptor.
	// Ordering steps applied before priority—such as preferring workloads with
	// quota reserved, preemptor workloads, workloads that fit within nominal
	// quota, or the dominant resource share when fair sharing is enabled—are not
	// affected.
	// Defaults to Respect.
	// +optional
	CrossClusterQueuePriority *CrossClusterQueuePriority `json:"crossClusterQueuePriority,omitempty"`
}
```

Defaulting sets `scheduler.crossClusterQueuePriority` to `Respect` when
`scheduler` is configured or defaulted, so the logged configuration shows the
defaulted field value. At startup, `kueue-controller-manager` also logs the
effective priority mode after applying any `PrioritySortingWithinCohort`
feature-gate override.

### Validation

- When `scheduler.crossClusterQueuePriority` is set, validation accepts only
  `Respect` and `Ignore` and rejects any other value (including an empty string)
  as unsupported.
- Validation continues to accept `Respect` (explicit or defaulted) when
  `PrioritySortingWithinCohort` is disabled so existing gate-disabled setups can
  upgrade without validation failures.
- **Mutability:** Configuration is loaded from the ConfigMap at
  `kueue-controller-manager` startup and is immutable during a running process;
  changing `scheduler.crossClusterQueuePriority` requires restarting
  `kueue-controller-manager`.

### Handling

- **Omitted `scheduler` section or omitted `crossClusterQueuePriority`:**
  defaults to `Respect`; effective behavior is `Respect` unless
  `PrioritySortingWithinCohort` is disabled.
- **`Respect` (effective):** orders workloads across ClusterQueues by higher
  effective priority first, breaking ties by queue order timestamp.
- **`Ignore` (effective) or `PrioritySortingWithinCohort=false`:** skips
  cross-ClusterQueue priority comparison (falling back directly to queue order
  timestamp) and orders workloads preempted with reason
  `InCohortReclaimWhileBorrowing` after their preemptor.
- **User-visible results and restarts:** `kueue-controller-manager` logs the
  defaulted configuration at startup along with the effective priority mode
  (and a deprecation warning if `PrioritySortingWithinCohort` is set). Changes
  to `scheduler.crossClusterQueuePriority` or the feature gate take effect on
  the next `kueue-controller-manager` startup.

### Interaction with the feature gate

The effective priority handling is computed at startup:

| `PrioritySortingWithinCohort` | `crossClusterQueuePriority` | Effective behavior |
|-------------------------------|-----------------------------|--------------------|
| enabled (default)             | `Respect` (default)         | `Respect`          |
| enabled (default)             | `Ignore`                    | `Ignore`           |
| disabled                      | `Respect`                   | `Ignore`           |
| disabled                      | `Ignore`                    | `Ignore`           |

Disabling either one selects `Ignore`, so users who disable the gate keep their
behavior after upgrading.

Gate lifecycle:

- v0.22: the gate is marked `Deprecated` and stays enabled by default. Setting
  it logs a deprecation warning.
- v0.24: the gate is removed.

### Implementation

The effective value is stored in `workload.Ordering`, which already carries
`PodsReadyRequeuingTimestamp` from the Configuration and is used by the
scheduler, the queue manager and preemption. The code that reads the feature
gate today reads the value from there instead:

- the classical iterator in `pkg/scheduler/scheduler.go`;
- the fair sharing iterator in `pkg/scheduler/fair_sharing_iterator.go`;
- `Ordering.GetQueueOrderTimestamp` in `pkg/workload/workload.go`.

`cmd/kueue/main.go` computes the effective value and passes it to the scheduler
and the queue manager, in the same way as `PodsReadyRequeuingTimestamp`.

No new feature gate is added, because the field exposes behavior that has been
Beta since v0.6.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- `apis/config/v1beta2`: defaulting of `scheduler.crossClusterQueuePriority`.
- `pkg/config`: loading and validation of the `scheduler` section.
- `pkg/scheduler`: ordering cases that toggle the feature gate today use the
  field, plus the combinations from the interaction table above.
- `pkg/workload`: `GetQueueOrderTimestamp` with both values.

#### Integration tests

- `test/integration/singlecluster/scheduler`: the scenarios for
  `borrowWithinCohort` with the gate disabled run with
  `crossClusterQueuePriority: Ignore`. One scenario keeps using the gate until
  it is removed.

#### e2e tests

Not needed. The behavior is internal to the Kueue scheduler and is covered by
integration tests.

### Graduation Criteria

The field is added to the v1beta2 Configuration API in v0.22 without a feature
gate.

The `PrioritySortingWithinCohort` feature gate is deprecated in v0.22 and
removed in v0.24.

## Implementation History

- 2026-10-06: KEP proposed.
- 2026-12-10: Retargeted to v0.22, updated field to `scheduler.crossClusterQueuePriority` (`Respect` | `Ignore`), and clarified global/cohort/second-pass semantics per review feedback.

## Drawbacks

Users who disable the gate need to update their configuration within two
releases.

## Alternatives

### Bool field mirroring the feature gate

`scheduler.prioritySortingWithinCohort: false` maps one to one to the gate. Not
chosen because the Kubernetes API conventions recommend enums over booleans,
which leaves room for more priority modes later.

### Per Cohort or per ClusterQueue setting

Suggested in [#1283](https://github.com/kubernetes-sigs/kueue/issues/1283). Not
chosen because the gate has always been cluster-wide and no user asked for mixed
behavior. A more specific setting can be added later and take precedence over
the global one.

### Graduate the feature gate to GA

Attempted in [#9259](https://github.com/kubernetes-sigs/kueue/pull/9259). Not
chosen because it removes the option for users who cannot use fair sharing.

### Recommend fair sharing or admission fair sharing only

Fair sharing orders ClusterQueues by dominant resource share, which also stops
teams from using priority to get ahead. It remains the recommended setup, but
some users cannot enable it.

### Keep the feature gate

Not chosen because feature gates are temporary by design.

### Add the field to the `fairSharing` section

Not chosen because the setting mainly matters when fair sharing is disabled.
