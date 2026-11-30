# KEP-6796: Staged WaitForPodsReady for JobSet DependsOn

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories (Optional)](#user-stories-optional)
    - [Story 1](#story-1)
    - [Story 2](#story-2)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Overview](#overview)
  - [Workload API and condition lifecycle](#workload-api-and-condition-lifecycle)
  - [JobSet stage dependency evaluation](#jobset-stage-dependency-evaluation)
  - [Timeout and <code>blockAdmission</code> interaction](#timeout-and-blockadmission-interaction)
  - [Compatibility and edge cases](#compatibility-and-edge-cases)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Return <code>PodsReady=True</code> when the currently active stage is ready](#return-podsreadytrue-when-the-currently-active-stage-is-ready)
  - [Update <code>PodsReady=False</code> message without new condition reasons](#update-podsreadyfalse-message-without-new-condition-reasons)
  - [Keep <code>blockAdmission</code> active during <code>WaitForDependency</code>](#keep-blockadmission-active-during-waitfordependency)
  - [Encode a stage frontier in <code>Condition.Message</code> or <code>WorkloadStatus</code>](#encode-a-stage-frontier-in-conditionmessage-or-workloadstatus)
<!-- /toc -->

## Summary

Extend `WaitForPodsReady` ([KEP-349](../349-all-or-nothing/README.md)) to support sequential
stage dependencies in `JobSet` (`spec.replicatedJobs[*].dependsOn` with `Ready` or `Complete`),
guarded by the alpha `WaitForPodsReadyStagedStartup` feature gate (disabled by default).

While downstream stages wait on `dependsOn`, Kueue keeps `PodsReady=False` and sets
`PodsReady=True` only once every `ReplicatedJob` is ready or succeeded, preserving
`recoveryTimeout` for post-startup failures. When all currently unblocked stages are ready, Kueue
sets `PodsReady` reason `WaitForDependency` (pausing the startup timer and releasing scheduler
`blockAdmission`), and transitions to `WaitForStageStart` with a fresh `waitForPodsReady.timeout`
budget (re-engaging `blockAdmission`) whenever a dependent stage unblocks.

## Motivation

`JobSet` uses `dependsOn` (`Ready` or `Complete`) to orchestrate multi-stage workflows such as
dataset preparation, leader initialization, and post-training evaluation
([kubernetes-sigs/kueue#6796](https://github.com/kubernetes-sigs/kueue/issues/6796)).

Today, Kueue evaluates `JobSet` readiness across all `ReplicatedJobs` from the moment of
admission. While Stage 1 runs and Stage 2 waits on `dependsOn`, `PodsReady` stays `False` /
`WaitForStart`. Once `waitForPodsReady.timeout` (for example, 5m) elapses, Kueue evicts and
requeues healthy Workloads in a loop unless operators inflate `timeout` beyond the total runtime
of all prerequisite stages.

An earlier attempt ([#7889](https://github.com/kubernetes-sigs/kueue/pull/7889), reverted in
[#8294](https://github.com/kubernetes-sigs/kueue/pull/8294)) reported `PodsReady=True` as soon as
the active stage was ready, which caused downstream stage startups to be treated as pod failures
under `recoveryTimeout` and broke `blockAdmission` (see
[Alternatives](#return-podsreadytrue-when-the-currently-active-stage-is-ready)).

### Goals

- Prevent `WaitForPodsReady` eviction while all currently unblocked `dependsOn` stages are ready
  or succeeded.
- Give each newly unblocked `dependsOn` stage a full `waitForPodsReady.timeout` startup budget.
- Keep `PodsReady=False` until all stages are ready or succeeded, preserving `recoveryTimeout`
  for failures after full startup.
- Hold scheduler `blockAdmission: true` only while stages have unready Pods (`WaitForStart` and
  `WaitForStageStart`), not while healthy prerequisite stages run (`WaitForDependency`).

### Non-Goals

- Adding new timeout configuration fields in Alpha (reuses cluster and per-Workload `timeout` /
  `recoveryTimeout` from [KEP-4803](../4803-workload-level-wait-for-pods-ready/README.md)).
- Changing behavior for `JobSet`s without `dependsOn` or other job types.
- Supporting deprecated `JobSet` `spec.startupPolicy: InOrder` (users should migrate to
  `dependsOn`).
- MultiKueue support for staged `PodsReady` reasons in Alpha (revisit at Beta).

## Proposal

Introduce two `PodsReady=False` condition reasons on `Workload`, guarded by the alpha
`WaitForPodsReadyStagedStartup` feature gate:

- `WaitForDependency`: all currently unblocked stages are ready or succeeded, while downstream
  stages are still waiting on `dependsOn`. The startup timeout is paused and the Workload does
  not block other admissions under `blockAdmission: true`.
- `WaitForStageStart`: a `dependsOn`-gated stage has unblocked (or an active stage lost readiness
  before full startup) and has unready Pods. A fresh `waitForPodsReady.timeout` budget starts
  from `PodsReady.lastTransitionTime`, and `blockAdmission: true` applies again.

No CRD schema changes are required.

### User Stories (Optional)

#### Story 1

As an ML user on a queue configured with `timeout: 5m`, `recoveryTimeout: 1m`, and
`blockAdmission: true`, I submit a three-stage pipeline where `preprocess` runs for 45m, `train`
needs 3m to pull images and runs for 2h, and `eval` needs 2m to start:

```yaml
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: pipeline
  labels:
    kueue.x-k8s.io/queue-name: ml-queue
spec:
  replicatedJobs:
    - name: preprocess
      replicas: 1
      template: ...
    - name: train
      replicas: 4
      dependsOn:
        - name: preprocess
          status: Complete
      template: ...
    - name: eval
      replicas: 1
      dependsOn:
        - name: train
          status: Complete
      template: ...
```

Expected Workload `PodsReady` timeline:

| Time | JobSet state | `PodsReady` (`Status` / `Reason`) | Startup timer | Blocks other admissions (`blockAdmission: true`) |
|------|--------------|-----------------------------------|---------------|--------------------------------------------------|
| `0m` | Admitted; `preprocess` starting | `False` / `WaitForStart` | 5m from admission (`0m`) | Yes |
| `2m` | `preprocess` ready (`train`, `eval` blocked) | `False` / `WaitForDependency` | Paused | **No** |
| `47m` | `preprocess` complete; `train` unblocked | `False` / `WaitForStageStart` | Fresh 5m from `47m` | Yes |
| `50m` | `train` ready (`eval` blocked) | `False` / `WaitForDependency` | Paused | **No** |
| `2h50m` | `train` complete; `eval` unblocked | `False` / `WaitForStageStart` | Fresh 5m from `2h50m` | Yes |
| `2h52m` | `eval` ready (all stages ready/succeeded) | `True` / `Started` | None (`1m` `recoveryTimeout` armed) | No |

Each stage gets a 5m startup budget, multi-hour stages do not trigger eviction or stall cluster
scheduling, and `recoveryTimeout: 1m` applies only after full startup.

#### Story 2

As a distributed training user, I run a `JobSet` where `workers` depends on `leader` reaching
`Ready`. Both stages need 3m to start under `timeout: 5m`, `recoveryTimeout: 1m`, and
`blockAdmission: true`. When `leader` becomes `Ready`, `workers` unblocks immediately and
`PodsReady` transitions directly from `WaitForStart` to `WaitForStageStart` with a fresh 5m
budget while keeping `blockAdmission` active until both stages are ready.

### Risks and Mitigations

- **Chained `DependsOn: Ready` stages (`Stage 1 -> Stage 2 -> Stage 3`) sharing a budget:** If
  Stage 2 becomes `Ready` and unblocks Stage 3 while Stage 1 is still running (or an intermediate
  `DependsOn: Complete` stage finishes faster than one reconcile cycle), `Reason` stays
  `WaitForStageStart` without passing through `WaitForDependency`, so Stage 3 shares Stage 2's
  remaining timer.
  *Mitigation:* Sub-second intermediate stages consume negligible budget. If users hit slow 3+
  stage `DependsOn: Ready` chains, a stage counter on `WorkloadStatus` can be evaluated at Beta.
- **Pod loss or `JobSet` restarts before first `PodsReady=True`:** If an active stage loses a Pod
  during `WaitForDependency` or `JobSet` restarts before all stages start, Kueue enters
  `WaitForStageStart` (`timeout`) rather than `WaitForRecovery` (`recoveryTimeout`) because the
  Workload has not yet reached `Started`.
  *Mitigation:* Bounded by Job `backoffLimit`, `JobSet` `failurePolicy.maxRestarts`, and Kueue
  `maximumExecutionTimeSeconds` ([KEP-3125](../3125-maximum-execution-time/README.md)); once
  `PodsReady=True` is reached, any pod loss enters `WaitForRecovery`.
- **Node fragmentation while downstream Pods are not yet created:** Releasing `blockAdmission`
  during `WaitForDependency` allows other Workloads (within remaining quota) to schedule Pods
  while earlier stages run.
  *Mitigation:* Kueue reserves quota for all `JobSet` PodSets up front, `blockAdmission`
  re-engages when the next stage unblocks, and Topology-Aware Scheduling (TAS) pins topology
  domains at admission.

## Design Details

### Overview

```mermaid
stateDiagram-v2
    [*] --> WaitForStart: Workload admitted
    WaitForStart --> WaitForDependency: Unblocked stages ready\n(blocked stages remain)
    WaitForStart --> WaitForStageStart: Dependent stage unblocks\n(e.g., DependsOn Ready)
    WaitForDependency --> WaitForStageStart: Dependent stage unblocks\nor active stage pod unready
    WaitForStageStart --> WaitForDependency: Unblocked stages ready\n(more stages remain)
    WaitForStart --> Started: All stages ready/succeeded
    WaitForStageStart --> Started: All stages ready/succeeded
    Started --> WaitForRecovery: Any pod becomes unready
    WaitForRecovery --> Recovered: All stages ready/succeeded
```

`WaitForPodsReadyStagedStartup` is incompatible with `DisableWaitForPodsReady` and rejected
together by configuration validation.

### Workload API and condition lifecycle

Add two condition reason constants in `apis/kueue/v1beta2`:

```go
const (
    WorkloadWaitForStageStart = "WaitForStageStart"
    WorkloadWaitForDependency = "WaitForDependency"
)
```

For an admitted `JobSet` using `dependsOn` (when `WaitForPodsReadyStagedStartup` is enabled),
before `PodsReady` first reaches `True` (or `WaitForRecovery`):

| Condition (`Status` / `Reason`) | Message | When it applies | Refresh `lastTransitionTime`? |
|---------------------------------|---------|-----------------|-------------------------------|
| `False` / `WaitForStart` | `Not all pods are ready or succeeded` | Initial root stage(s) still starting and no dependent stage has unblocked yet. | No |
| `False` / `WaitForDependency` | `Active stage pods are ready; waiting for job dependencies` | Every currently unblocked stage is ready/succeeded, and at least one stage is still blocked. | Yes, on transition into `WaitForDependency` or when existing timestamp predates current admission |
| `False` / `WaitForStageStart` | `Not all pods are ready or succeeded` | At least one dependent stage is unblocked with unready Pods, or an active stage lost readiness after entering a staged state in this admission. | Yes, on transition into `WaitForStageStart` or when existing timestamp predates current admission |
| `True` / `Started` | `All pods reached readiness and the workload is running` | All `ReplicatedJobs` (across all stages) have `ready + succeeded == replicas`. | Standard `False -> True` transition |

Because standard Kubernetes condition helpers keep `lastTransitionTime` unchanged when `Status`
stays `False`, Kueue explicitly refreshes `lastTransitionTime` whenever entering
`WaitForDependency` or `WaitForStageStart` (or replacing a stale timestamp from a prior
admission).

An optional `jobframework` interface allows `JobSet` (and future staged job types) to report
whether staged evaluation applies and whether currently unblocked stages are ready, without
changing `GenericJob.PodsReady` for other integrations.

### JobSet stage dependency evaluation

`JobSet`s with no `dependsOn` rules are completely unaffected. For a `JobSet` with `dependsOn`,
Kueue walks `spec.replicatedJobs` in declaration order (which `JobSet` validation enforces as
dependency order):

```text
for rj in spec.replicatedJobs:
    unblocked[rj] =
        len(rj.dependsOn) == 0
        or (status[rj].active + status[rj].ready + status[rj].succeeded + status[rj].failed > 0)
        or all(
            unblocked[dep] and dependencySatisfied(dep, status[dep])
            for dep in rj.dependsOn
        )

dependencySatisfied(dep, st):
    Complete => st.succeeded >= dep.replicas
    Ready    => st.ready + st.succeeded + st.failed >= dep.replicas

activeStagesReady = sum(unblocked replicas) > 0
                    and sum(unblocked ready + succeeded) == sum(unblocked replicas)
```

Two details of this evaluation:

- **Suspended stages stay blocked:** `status.suspended` is excluded from the activity latch so a
  suspended `JobSet` never looks unblocked prematurely, while `active + ready + succeeded +
  failed > 0` keeps an already-started `DependsOn: Ready` stage latched even if an upstream pod
  restarts.
- **Zero-replica stages (`replicas: 0`):** Missing status entries are treated as zero counts so
  an unblocked `replicas: 0` stage satisfies downstream dependencies immediately and downstream
  timers start even before child Jobs are created; requiring `unblocked[dep]` ensures a blocked
  `replicas: 0` intermediate stage cannot unblock downstream stages while its own predecessor is
  still running.

### Timeout and `blockAdmission` interaction

Let `A` be `Admitted=True.lastTransitionTime` and `R` be `PodsReady.lastTransitionTime`.

| `PodsReady` | Freshness | Startup deadline | Underlying cause | Blocks admission (`blockAdmission: true`) |
|-------------|-----------|------------------|------------------|-------------------------------------------|
| `True` | Any | None | — | No |
| Absent, `WaitForStart`, or `PodsReady` | Any | `A + timeout` | `WaitForStart` | Yes |
| `WaitForScheduling` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)) | Current observation | `min(A + timeout, A + unscheduledTimeout)` | `WaitForScheduling` | Yes |
| `WaitForDependency` (gate enabled) | `Admitted=True` and `R >= A` | None (paused) | — | **No** |
| `WaitForDependency` (gate enabled) | Not `Admitted=True` or `R < A` | `A + timeout` | `WaitForStart` | Yes |
| `WaitForStageStart` (gate enabled) | `R >= A` | `R + timeout` | `WaitForStart` | Yes |
| `WaitForStageStart` (gate enabled) | `R < A` (stale) | `A + timeout` | `WaitForStart` | Yes |
| `WaitForRecovery` (`recoveryTimeout > 0`) | Any | `R + recoveryTimeout` | `WaitForRecovery` | Yes |
| `WaitForRecovery` (`recoveryTimeout` unset/`0s`) | Any | None | — | Yes |

- **Metrics:** `WaitForStageStart` evictions reuse `EvictionUnderlyingCause = WaitForStart` to
  avoid growing metric label cardinality. `admitted_until_ready_wait_time_seconds` continues to
  measure total `Admitted -> PodsReady=True` duration.
- **Interaction with `unscheduledTimeout` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)):**
  `JobSet`s using `dependsOn` skip `WaitForScheduling` across all stages (including Stage 1),
  because uncreated downstream PodSets would otherwise look unscheduled and trigger false
  evictions during Stage 1 startup. Non-`dependsOn` `JobSet`s keep `WaitForScheduling`; per-stage
  `unscheduledTimeout` is deferred to Beta.

### Compatibility and edge cases

- **Eviction and re-admission:** Unadmitted Workloads reset `PodsReady` to `False` /
  `WaitForStart`. If a Workload is re-admitted before a prior admission's `WaitForDependency` or
  `WaitForStageStart` is cleared, the `R >= A` freshness guard treats it as stale (falls back to
  `A + timeout` and keeps `blockAdmission` active) until the job controller stamps a fresh
  timestamp for the new admission.
- **Concurrent Admission:** Only the Parent Workload evaluates `PodsReady`; the admitted Variant
  mirrors the Parent's `PodsReady` condition including `lastTransitionTime`, so `WaitForDependency`
  unblocks scheduler admissions on the Variant as well.
- **Elastic Jobs via WorkloadSlices:** Readiness updates target the latest admitted slice,
  consistent with existing `WaitForPodsReady` handling.
- **Version skew and gate toggle:** Because no CRD fields are added, rolling upgrades and
  disabling `WaitForPodsReadyStagedStartup` are safe: when disabled, any existing
  `WaitForDependency` or `WaitForStageStart` condition falls back to standard `WaitForStart`
  semantics (`A + timeout` and `blockAdmission` active).

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- **JobSet stage evaluation:** `DependencyComplete`, `DependencyReady`, multi-dependency fan-in,
  `replicas: 0` intermediate stages (blocked vs. unblocked), suspended stages, failed stages, and
  non-`dependsOn` `JobSet`s.
- **Staged lifecycle transitions:** Full fake-clock timelines for `DependsOn: Complete` (including
  active-stage pod loss and recovery before full startup), `DependsOn: Ready`, re-admission
  refreshing stale prior-admission timestamps even with unchanged reason, `WaitForScheduling`
  suppression for `dependsOn` `JobSet`s only, and gate-disabled fallback.
- **Timestamp reset persistence:** Verify `PodsReady.lastTransitionTime` refreshes while `Status`
  remains `False` under both Server-Side Apply and merge-patch status updates.
- **Timeout & `blockAdmission` enforcement:** Verify `WaitForDependency` pauses timeout and
  releases `blockAdmission` (including via Concurrent Admission Variant mirroring),
  `WaitForStageStart` counts `R + timeout` and re-engages `blockAdmission`, and stale/unadmitted
  or gate-disabled states fall back safely.
- **Configuration validation:** Reject enabling `WaitForPodsReadyStagedStartup` with
  `DisableWaitForPodsReady`.

#### Integration tests

In `test/integration/singlecluster/controller/jobs/jobset` and `scheduler`:

- Two-stage `DependsOn: Complete` `JobSet` with `recoveryTimeout < timeout`: Stage 1 runs past
  `timeout` under `WaitForDependency`; Stage 2 gets full `timeout` under `WaitForStageStart` and
  evicts with `PodsReadyTimeout` if unready past its stage deadline.
- `blockAdmission: true` admits a queued Workload once Workload 1 enters `WaitForDependency`, and
  blocks admissions while Workload 1 is in `WaitForStart` or `WaitForStageStart`.
- Eviction and re-admission do not reuse stale stage timestamps.

#### e2e tests

In `test/e2e/sequential/baseline/waitforpodsready_test.go`:

- Two-stage `JobSet` (`DependsOn` + `initialDelaySeconds` startup probe on Stage 2) with
  `recoveryTimeout < Stage 2 startup < timeout`: verify `WaitForStart -> WaitForDependency ->
  WaitForStageStart -> Started` without premature `PodsReady=True` or `recoveryTimeout` eviction.

### Graduation Criteria

#### Alpha

- Feature gate `WaitForPodsReadyStagedStartup` added (default `false`).
- Staged `PodsReady` support implemented for `JobSet` `dependsOn` (`Ready` and `Complete`).
- Unit, integration, and e2e tests passing.

#### Beta

- `WaitForPodsReadyStagedStartup` enabled by default.
- Evaluate per-stage `unscheduledTimeout` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)),
  MultiKueue support, and whether 3+ stage `DependsOn: Ready` chains need a `WorkloadStatus` stage
  counter.

#### Stable

- `WaitForPodsReadyStagedStartup` locked to `true` and deprecated after two releases without
  eviction or queue-blocking regressions.

## Implementation History

- 2025-12-17: Pre-KEP PR [#7889](https://github.com/kubernetes-sigs/kueue/pull/7889) merged and
  reverted in [#8294](https://github.com/kubernetes-sigs/kueue/pull/8294)
  ([context](https://github.com/kubernetes-sigs/kueue/pull/7889#issuecomment-3663785196)).
- 2025-12-19: Initial KEP draft [#8354](https://github.com/kubernetes-sigs/kueue/pull/8354) opened
  (closed due to inactivity).
- 2026-11-24: KEP-6796 drafted with staged `PodsReady=False` reasons and `WaitForDependency`
  scheduler unblocking.

## Drawbacks

- Adds two `PodsReady=False` reasons (`WaitForDependency`, `WaitForStageStart`) visible to
  external consumers inspecting `Workload` conditions.
- `admitted_until_ready_wait_time_seconds` includes prerequisite stage execution time for
  `DependsOn: Complete` `JobSet`s.

## Alternatives

### Return `PodsReady=True` when the currently active stage is ready

Implemented in [#7889](https://github.com/kubernetes-sigs/kueue/pull/7889) and reverted in
[#8294](https://github.com/kubernetes-sigs/kueue/pull/8294). Discarded because:

1. Starting Stage 2 flips `PodsReady` from `True` to `False` (`WaitForRecovery`), enforcing the
   shorter `recoveryTimeout` on initial pod scheduling and image pull.
2. Stage 1 readiness releases `blockAdmission` without cleanly re-engaging it for Stage 2 startup.
3. A fast Stage 1 completion may never be observed as `PodsReady=True`.

### Update `PodsReady=False` message without new condition reasons

Discarded because `lastTransitionTime` does not update while `Status` stays `False`, and
`WaitForStart` intentionally anchors its deadline to `Admitted` so delayed initial reconciles
cannot extend startup time. Distinct reasons are needed to pause the timer / release
`blockAdmission` (`WaitForDependency`) and to anchor downstream startup to `R`
(`WaitForStageStart`).

### Keep `blockAdmission` active during `WaitForDependency`

Discarded because `blockAdmission: true` gates scheduling globally across all `ClusterQueue`s.
Holding that gate while a healthy prerequisite stage runs for hours with no pending Pods would
stall unrelated admissions cluster-wide.

### Encode a stage frontier in `Condition.Message` or `WorkloadStatus`

Deferred because encoding state in `Condition.Message` couples controller logic to human-readable
prose, and adding a CRD status field is unnecessary for Alpha: reason transitions already refresh
`lastTransitionTime` for all 2-stage pipelines and any multi-stage `DependsOn: Complete` pipeline
whose stages run longer than one reconcile pass. A structured counter on `WorkloadStatus` can be
evaluated at Beta if 3+ stage `DependsOn: Ready` chains need independent budgets.
