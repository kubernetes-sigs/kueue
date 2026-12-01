# KEP-6796: Staged WaitForPodsReady for sequential stage dependencies

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories (Optional)](#user-stories-optional)
    - [Story 1: A multi-stage pipeline is evicted while the first stage runs](#story-1-a-multi-stage-pipeline-is-evicted-while-the-first-stage-runs)
    - [Story 2: Workers start after the leader is Ready](#story-2-workers-start-after-the-leader-is-ready)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Overview](#overview)
  - [Workload API and condition lifecycle](#workload-api-and-condition-lifecycle)
  - [JobFramework contract](#jobframework-contract)
  - [Covered integrations](#covered-integrations)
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
  - [Release <code>blockAdmission</code> during <code>WaitForDependency</code> in Alpha](#release-blockadmission-during-waitfordependency-in-alpha)
  - [Add an optional <code>JobWithStagedPodsReady</code> interface](#add-an-optional-jobwithstagedpodsready-interface)
  - [Update <code>PodsReady=False</code> message without new condition reasons](#update-podsreadyfalse-message-without-new-condition-reasons)
  - [Add a stage counter to <code>WorkloadStatus</code> in Alpha](#add-a-stage-counter-to-workloadstatus-in-alpha)
<!-- /toc -->

## Summary

Extend `WaitForPodsReady` ([KEP-349](../349-all-or-nothing/README.md)) so workloads with sequential
stage dependencies (starting with `JobSet` and `TrainJob` using `dependsOn`) can run without being
evicted while later stages wait on earlier ones. Guarded by the alpha
`WaitForPodsReadyStagedStartup` feature gate (disabled by default).

## Motivation

Workloads backed by `JobSet` `dependsOn` (`Ready` or `Complete`)—including standalone `JobSet`s
and Kubeflow `TrainJob`s whose `TrainingRuntime` runs `initializer -> node` stages—do not start
all `ReplicatedJobs` upon admission
([kubernetes-sigs/kueue#6796](https://github.com/kubernetes-sigs/kueue/issues/6796)).

Today, Kueue's `JobSet` and `TrainJob` integrations compute `PodsReady` across all
`ReplicatedJobs` from admission. While Stage 1 runs and Stage 2 waits on `dependsOn`, `PodsReady`
stays `False` / `WaitForStart`. Once `waitForPodsReady.timeout` (for example, 5m) elapses, Kueue
evicts and requeues healthy Workloads in a loop unless operators inflate `timeout` beyond the
entire runtime of prerequisite stages.

An earlier fix ([#7889](https://github.com/kubernetes-sigs/kueue/pull/7889), reverted in
[#8294](https://github.com/kubernetes-sigs/kueue/pull/8294)) reported `PodsReady=True` as soon as
the active stage was ready, which caused downstream stage startups to be treated as pod failures
under `recoveryTimeout` and prematurely released `blockAdmission` (see
[Alternatives](#return-podsreadytrue-when-the-currently-active-stage-is-ready)).

### Goals

- Prevent `WaitForPodsReady` eviction while all currently unblocked stages are ready or succeeded.
- Give a fresh `waitForPodsReady.timeout` startup budget on each transition into a newly unblocked
  stage (covering 2-stage `Ready` or `Complete` workloads such as `TrainJob`
  `initializer -> node`, and multi-stage `Complete` pipelines whose stages run longer than one
  reconcile cycle).
- Keep `PodsReady=False` until all stages are ready or succeeded, preserving `recoveryTimeout` for
  post-startup failures and strict `blockAdmission: true` serialization.
- Support both `JobSet` and `TrainJob` in Alpha.

### Non-Goals

- Adding new timeout or `blockAdmission` configuration fields in Alpha (reuses cluster and
  per-Workload `timeout` / `recoveryTimeout` from
  [KEP-4803](../4803-workload-level-wait-for-pods-ready/README.md)).
- Independent per-stage startup budgets for 3+ stage `DependsOn: Ready` chains where Stage 2
  reaching `Ready` immediately unblocks Stage 3 without passing through `WaitForDependency`
  (Stage 2 and Stage 3 share one `timeout` budget in Alpha; revisit via a `WorkloadStatus` stage
  counter at Beta).
- Releasing `blockAdmission: true` during `WaitForDependency` in Alpha (preserves strict
  [KEP-349](../349-all-or-nothing/README.md) serialization; opt-in unblocking can be evaluated at
  Beta).
- Changing behavior for `JobSet` / `TrainJob` workloads without `dependsOn`, deprecated `JobSet`
  `spec.startupPolicy: InOrder`, or non-staged job types.
- MultiKueue support for staged `PodsReady` reasons in Alpha (revisit at Beta).

## Proposal

Introduce two `PodsReady=False` condition reasons on `Workload`, guarded by the alpha
`WaitForPodsReadyStagedStartup` feature gate:

- `WaitForDependency`: all currently unblocked stages are ready or succeeded, while downstream
  stages still wait on `dependsOn`. The startup timeout is paused.
- `WaitForStageStart`: a `dependsOn`-gated stage has unblocked (or an active stage lost readiness
  before full startup) and has unready Pods. A fresh `waitForPodsReady.timeout` budget starts from
  `PodsReady.lastTransitionTime`.

`PodsReady` remains `False` until every stage is ready or succeeded, so `blockAdmission: true`
(non-default) stays active until full startup and `recoveryTimeout` applies only afterward. No CRD
schema changes are required.

### User Stories (Optional)

#### Story 1: A multi-stage pipeline is evicted while the first stage runs

As an ML user on a queue configured with `timeout: 5m` and `recoveryTimeout: 1m` (default
`blockAdmission: false`), I submit a `JobSet` (or `TrainJob` with `initializer -> node`) where
`preprocess` runs for 45m, `train` needs 3m to pull images and runs for 2h, and `eval` needs 2m to
start:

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

| Time | Job state | `PodsReady` (`Status` / `Reason`) | Startup timer |
|------|-----------|-----------------------------------|---------------|
| `0m` | Admitted; `preprocess` starting | `False` / `WaitForStart` | 5m from admission (`0m`) |
| `2m` | `preprocess` ready (`train`, `eval` blocked) | `False` / `WaitForDependency` | Paused |
| `47m` | `preprocess` complete; `train` unblocked | `False` / `WaitForStageStart` | Fresh 5m from `47m` |
| `50m` | `train` ready (`eval` blocked) | `False` / `WaitForDependency` | Paused |
| `2h50m` | `train` complete; `eval` unblocked | `False` / `WaitForStageStart` | Fresh 5m from `2h50m` |
| `2h52m` | `eval` ready (all stages ready/succeeded) | `True` / `Started` | None (`1m` `recoveryTimeout` armed) |

#### Story 2: Workers start after the leader is Ready

As a distributed training user, I run a `JobSet` where `workers` depends on `leader` reaching
`Ready`. Both stages need 3m to initialize under `timeout: 5m` and `recoveryTimeout: 1m`. Once
`leader` is `Ready`, `workers` unblocks immediately and `PodsReady` transitions directly from
`WaitForStart` to `WaitForStageStart` with a fresh 5m budget, reaching `True` / `Started` once
both stages are ready.

### Risks and Mitigations

- **Global admission blocking when `blockAdmission: true` is used with long prerequisite stages:**
  Because `PodsReady` stays `False` during `WaitForDependency`, clusters that enable
  `blockAdmission: true` will block admissions across all ClusterQueues until all stages start.
  *Mitigation:* `blockAdmission` defaults to `false`; keeping it strict when enabled preserves
  [KEP-349](../349-all-or-nothing/README.md)'s anti-deadlock guarantee when physical capacity lags
  behind quota, prerequisite stages can be bounded with `activeDeadlineSeconds` or
  `maximumExecutionTimeSeconds`, and opt-in unblocking during `WaitForDependency` can be evaluated
  at Beta.
- **Pod loss or restarts before first `PodsReady=True`:** If an active stage loses a Pod during
  `WaitForDependency` or a `JobSet` restarts before all stages start, Kueue enters
  `WaitForStageStart` (`timeout`) rather than `WaitForRecovery` (`recoveryTimeout`) because the
  Workload has not yet reached `Started`.
  *Mitigation:* Bounded by Job `backoffLimit`, `JobSet` `failurePolicy.maxRestarts`, and Kueue
  `maximumExecutionTimeSeconds` ([KEP-3125](../3125-maximum-execution-time/README.md)); once
  `PodsReady=True` is reached, any pod loss enters `WaitForRecovery`.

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

For an admitted staged Workload (when `WaitForPodsReadyStagedStartup` is enabled), before
`PodsReady` first reaches `True` (or `WaitForRecovery`):

| Condition (`Status` / `Reason`) | Message | When it applies | Refresh `lastTransitionTime`? |
|---------------------------------|---------|-----------------|-------------------------------|
| `False` / `WaitForStart` | `Not all pods are ready or succeeded` | Initial root stage(s) still starting and no dependent stage has unblocked yet. | No |
| `False` / `WaitForDependency` | `Active stage pods are ready; waiting for job dependencies` | Every currently unblocked stage is ready/succeeded, and at least one stage is still blocked. | Yes, on transition into `WaitForDependency` or when existing timestamp predates current admission |
| `False` / `WaitForStageStart` | `Not all pods are ready or succeeded` | At least one dependent stage is unblocked with unready Pods, or an active stage lost readiness after entering a staged state in this admission. | Yes, on transition into `WaitForStageStart` or when existing timestamp predates current admission |
| `True` / `Started` | `All pods reached readiness and the workload is running` | All stages have `ready + succeeded == replicas`. | Standard `False -> True` transition |

Because standard condition updates preserve `lastTransitionTime` when `Status` stays `False`,
Kueue explicitly refreshes `lastTransitionTime` when entering `WaitForDependency` or
`WaitForStageStart` (or replacing a stale timestamp from a prior admission).

### JobFramework contract

Extend `GenericJob.PodsReady` to return a typed `PodsReadyStatus` instead of `bool`, avoiding a
new optional `jobframework` interface and allowing integrations like `TrainJob` to resolve their
child `JobSet` once per reconcile:

```go
type PodsReadyStatus string

const (
    PodsReadyNotReady            PodsReadyStatus = "NotReady"
    PodsReadyReady               PodsReadyStatus = "Ready"
    PodsReadyWaitForInitialStage PodsReadyStatus = "WaitForInitialStage"
    PodsReadyWaitForDependency   PodsReadyStatus = "WaitForDependency"
    PodsReadyWaitForStageStart   PodsReadyStatus = "WaitForStageStart"
)

type GenericJob interface {
    // ...
    PodsReady(ctx context.Context, c client.Client, options ...PodsReadyOption) PodsReadyStatus
}
```

Non-staged integrations simply return `PodsReadyReady` or `PodsReadyNotReady` (via a small
`PodsReadyFromBool` helper). When `WaitForPodsReadyStagedStartup` is disabled, `JobReconciler`
treats all non-`PodsReadyReady` values identically to `PodsReadyNotReady`.

### Covered integrations

Alpha covers **`JobSet`** and **`TrainJob`**, sharing the same `dependsOn` evaluator:

- **`JobSet`:** Workloads without `dependsOn` return `PodsReadyReady` / `PodsReadyNotReady`
  unchanged. When `dependsOn` is present and not all `ReplicatedJobs` are ready, Kueue walks
  `spec.replicatedJobs` in declaration order (enforced by `JobSet` validation as dependency order):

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

result = WaitForDependency   if activeStagesReady
         WaitForStageStart   if any unblocked rj has len(rj.dependsOn) > 0
         WaitForInitialStage otherwise
```

  Two edge-case rules in this evaluator:
  - **Suspended stages stay blocked:** `status.suspended` is excluded from the activity latch so a
    suspended job never looks unblocked prematurely, while `active + ready + succeeded +
    failed > 0` keeps an already-started `DependsOn: Ready` stage latched across upstream pod
    restarts.
  - **Zero-replica stages (`replicas: 0`):** Absent status entries count as zero so unblocked
    `replicas: 0` stages pass through immediately and downstream timers start even before child
    Jobs are created; requiring `unblocked[dep]` prevents a blocked `replicas: 0` intermediate
    stage from unblocking downstream stages while its predecessor still runs.

- **`TrainJob`:** Resolves its child `JobSet` spec from `TrainingRuntime` /
  `ClusterTrainingRuntime` once inside `PodsReady`, maps `status.jobsStatus` (`ready`,
  `succeeded`, `failed`, `active`, `suspended`) onto `ReplicatedJobStatus` entries, and delegates
  to the same `JobSet` evaluator.

Other job integrations are unchanged unless they adopt sequential stage dependencies in the future.

### Timeout and `blockAdmission` interaction

Let `A` be `Admitted=True.lastTransitionTime` and `R` be `PodsReady.lastTransitionTime`.

| `PodsReady` | Freshness | Startup deadline | Underlying cause | Blocks admission (`blockAdmission: true`) |
|-------------|-----------|------------------|------------------|-------------------------------------------|
| `True` | Any | None | — | No |
| Absent, `WaitForStart`, or `PodsReady` | Any | `A + timeout` | `WaitForStart` | Yes |
| `WaitForScheduling` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)) | Current observation | `min(A + timeout, A + unscheduledTimeout)` | `WaitForScheduling` | Yes |
| `WaitForDependency` (gate enabled) | `R >= A` | None (paused) | — | Yes |
| `WaitForDependency` (gate enabled) | `R < A` (stale) | `A + timeout` | `WaitForStart` | Yes |
| `WaitForStageStart` (gate enabled) | `R >= A` | `R + timeout` | `WaitForStart` | Yes |
| `WaitForStageStart` (gate enabled) | `R < A` (stale) | `A + timeout` | `WaitForStart` | Yes |
| `WaitForRecovery` (`recoveryTimeout > 0`) | Any | `R + recoveryTimeout` | `WaitForRecovery` | Yes |
| `WaitForRecovery` (`recoveryTimeout` unset/`0s`) | Any | None | — | Yes |

- **Metrics:** `WaitForStageStart` evictions reuse `EvictionUnderlyingCause = WaitForStart` to
  avoid growing metric label cardinality. `admitted_until_ready_wait_time_seconds` continues to
  measure total `Admitted -> PodsReady=True` duration.
- **Interaction with `unscheduledTimeout` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)):**
  Staged `JobSet` and `TrainJob` workloads (`PodsReadyWaitForInitialStage`) skip
  `WaitForScheduling` across all stages because uncreated downstream PodSets would otherwise look
  unscheduled and trigger false evictions during Stage 1 startup. Workloads without `dependsOn`
  (`PodsReadyNotReady`) keep `WaitForScheduling`; per-stage `unscheduledTimeout` is deferred to
  Beta.

### Compatibility and edge cases

- **Eviction and re-admission:** Unadmitted Workloads reset `PodsReady` to `False` /
  `WaitForStart`. If a Workload is re-admitted before a prior admission's `WaitForDependency` or
  `WaitForStageStart` is cleared, the `R >= A` freshness guard falls back to `A + timeout` until
  the job controller stamps a fresh timestamp for the new admission.
- **Concurrent Admission:** Only the Parent Workload evaluates `PodsReady` and timeouts. Because
  `blockAdmission: true` continues checking only `PodsReady=True` in Alpha, Variant sync requires
  no change (if opt-in `blockAdmission` unblocking is added at Beta, Variant sync will also need
  to propagate `lastTransitionTime` when `Status` stays `False`).
- **Elastic Jobs via WorkloadSlices:** Readiness updates target the latest admitted slice,
  consistent with existing `WaitForPodsReady` handling.
- **Version skew and gate toggle:** No CRD fields are added. When `WaitForPodsReadyStagedStartup`
  is disabled, any existing `WaitForDependency` or `WaitForStageStart` condition falls back to
  standard `WaitForStart` semantics (`A + timeout`).

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- **Stage evaluation (`JobSet` and `TrainJob`):** `DependencyComplete`, `DependencyReady`,
  multi-dependency fan-in, `replicas: 0` intermediate stages (blocked vs. unblocked), suspended
  stages, failed stages, and non-`dependsOn` workloads.
- **Staged lifecycle transitions:** Fake-clock timelines for `DependsOn: Complete` (including
  active-stage pod loss and recovery before full startup), `DependsOn: Ready`, re-admission
  refreshing stale prior-admission timestamps even with unchanged reason, `WaitForScheduling`
  suppression for `dependsOn` workloads only, and gate-disabled fallback.
- **Timestamp refresh persistence:** Verify `PodsReady.lastTransitionTime` refreshes while `Status`
  remains `False` under both Server-Side Apply and merge-patch status updates.
- **Timeout enforcement:** Verify `WaitForDependency` pauses timeout, `WaitForStageStart` counts
  `R + timeout`, and stale (`R < A`) or gate-disabled states fall back to `A + timeout`.
- **Configuration validation:** Reject enabling `WaitForPodsReadyStagedStartup` with
  `DisableWaitForPodsReady`.

#### Integration tests

In `test/integration/singlecluster/controller/jobs/jobset` and `trainjob`:

- Two-stage `DependsOn: Complete` `JobSet` and `TrainJob` (`initializer -> node`) with
  `recoveryTimeout < timeout`: Stage 1 runs past `timeout` under `WaitForDependency`; Stage 2 gets
  full `timeout` under `WaitForStageStart` and evicts with `PodsReadyTimeout` if unready past its
  stage deadline.
- `blockAdmission: true` keeps subsequent admissions blocked until all stages reach
  `PodsReady=True`.
- Eviction and re-admission do not reuse stale stage timestamps.

#### e2e tests

In `test/e2e/sequential/baseline/waitforpodsready_test.go`:

- Two-stage `JobSet` (`DependsOn` + `initialDelaySeconds` startup probe on Stage 2) with
  `recoveryTimeout < Stage 2 startup < timeout`: verify `WaitForStart -> WaitForDependency ->
  WaitForStageStart -> Started` without premature `PodsReady=True` or `recoveryTimeout` eviction.

### Graduation Criteria

#### Alpha

- Feature gate `WaitForPodsReadyStagedStartup` added (default `false`).
- Staged `PodsReady` support implemented for `JobSet` and `TrainJob` `dependsOn` (`Ready` and
  `Complete`).
- Unit, integration, and e2e tests passing.

#### Beta

- `WaitForPodsReadyStagedStartup` enabled by default.
- Evaluate opt-in `blockAdmission` unblocking during `WaitForDependency`, per-stage
  `unscheduledTimeout` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)), MultiKueue
  support, and a `WorkloadStatus` stage counter for 3+ stage `DependsOn: Ready` chains.

#### Stable

- Feature gate locked to `true`.
- All reported bugs fixed.

## Implementation History

- 2025-12-17: Pre-KEP PR [#7889](https://github.com/kubernetes-sigs/kueue/pull/7889) merged and
  reverted in [#8294](https://github.com/kubernetes-sigs/kueue/pull/8294)
  ([context](https://github.com/kubernetes-sigs/kueue/pull/7889#issuecomment-3663785196)).
- 2025-12-19: Initial KEP draft [#8354](https://github.com/kubernetes-sigs/kueue/pull/8354) opened
  (closed due to inactivity).
- 2026-11-24: KEP-6796 drafted with staged `PodsReady=False` reasons for `JobSet` and `TrainJob`.

## Drawbacks

- Adds two `PodsReady=False` reasons (`WaitForDependency`, `WaitForStageStart`) visible to
  external consumers inspecting `Workload` conditions.
- `admitted_until_ready_wait_time_seconds` includes prerequisite stage execution time for
  `DependsOn: Complete` workloads.
- Under `blockAdmission: true` (non-default), other admissions remain blocked while prerequisite
  stages run until opt-in unblocking is evaluated at Beta.

## Alternatives

### Return `PodsReady=True` when the currently active stage is ready

Implemented in [#7889](https://github.com/kubernetes-sigs/kueue/pull/7889) and reverted in
[#8294](https://github.com/kubernetes-sigs/kueue/pull/8294). Discarded because:

1. Starting Stage 2 flips `PodsReady` from `True` to `False` (`WaitForRecovery`), enforcing the
   shorter `recoveryTimeout` on initial pod scheduling and image pull.
2. Stage 1 readiness releases `blockAdmission` before Stage 2 Pods are created.
3. A fast Stage 1 completion may never be observed as `PodsReady=True`.

### Release `blockAdmission` during `WaitForDependency` in Alpha

Deferred to Beta (as an opt-in option) because `blockAdmission: true` exists to prevent concurrent
pod scheduling when physical capacity lags behind quota. Releasing it while Stage 1 runs lets a
second Workload compete for nodes when Stage 2 starts, risking partial scheduling and
`PodsReadyTimeout` on both Workloads. Keeping `blockAdmission: true` strict in Alpha avoids
weakening its contract by default.

### Add an optional `JobWithStagedPodsReady` interface

Discarded in favor of extending `GenericJob.PodsReady` directly (following
[#16754](https://github.com/kubernetes-sigs/kueue/pull/16754)), avoiding another optional
`jobframework` interface and avoiding resolving `TrainJob`'s child `JobSet` twice per reconcile.

### Update `PodsReady=False` message without new condition reasons

Discarded because `lastTransitionTime` does not update while `Status` stays `False`, and
`WaitForStart` intentionally anchors its deadline to `Admitted` so delayed initial reconciles
cannot extend startup time. Distinct reasons are needed to pause the timer (`WaitForDependency`)
and to anchor downstream startup to `R` (`WaitForStageStart`).

### Add a stage counter to `WorkloadStatus` in Alpha

Deferred to Beta to avoid CRD schema changes in Alpha: reason transitions already give fresh
budgets to all 2-stage pipelines (`JobSet` and `TrainJob`) and multi-stage `DependsOn: Complete`
pipelines. A `WorkloadStatus` counter can be added at Beta if 3+ stage `DependsOn: Ready` chains
need independent per-stage budgets.
