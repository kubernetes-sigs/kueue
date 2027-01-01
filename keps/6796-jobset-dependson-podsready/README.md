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
  - [Interactions with other features](#interactions-with-other-features)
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
  - [Pause or release <code>blockAdmission: true</code> during <code>WaitForDependency</code>](#pause-or-release-blockadmission-true-during-waitfordependency)
  - [Add an optional <code>JobWithStagedPodsReady</code> interface](#add-an-optional-jobwithstagedpodsready-interface)
  - [Update <code>PodsReady=False</code> message without new condition reasons](#update-podsreadyfalse-message-without-new-condition-reasons)
  - [Add a stage counter to <code>WorkloadStatus</code>](#add-a-stage-counter-to-workloadstatus)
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

- Prevent `WaitForPodsReady` eviction while all currently unblocked stages are ready or succeeded
  (when `blockAdmission` is `false`, the default).
- Give a fresh `waitForPodsReady.timeout` startup budget on each observed transition into
  `WaitForStageStart` (covering all 2-stage `Ready` or `Complete` workloads such as `TrainJob`
  `initializer -> node`, and multi-stage `Complete` pipelines where Kueue observes
  `WaitForDependency` before the next stage unblocks).
- Keep `PodsReady=False` until all stages are ready or succeeded, preserving `recoveryTimeout` for
  post-startup failures and keeping `blockAdmission: true` strictly bounded by `A + timeout`.
- Support both `JobSet` and `TrainJob` in Alpha.

### Non-Goals

- Adding new timeout or `blockAdmission` configuration fields (reuses cluster and per-Workload
  `timeout` / `recoveryTimeout` from
  [KEP-4803](../4803-workload-level-wait-for-pods-ready/README.md)).
- Independent per-stage startup budgets when a subsequent stage unblocks without an observed
  `WaitForDependency` pause—including 3+ stage `DependsOn: Ready` chains (where Stage 2 reaching
  `Ready` immediately unblocks Stage 3) and 3+ stage `DependsOn: Complete` chains where a middle
  stage finishes before Kueue reconciles `WaitForDependency`. In both cases, `PodsReady` remains
  `WaitForStageStart` and those stages share one `timeout` budget (exact per-stage tracking via a
  `WorkloadStatus` stage counter is left to follow-up work).
- Pausing or extending startup timeouts—or releasing admission blocking—when `blockAdmission: true`
  (admin-bounded `blockAdmission: true` support, such as a cluster-level max dependency timeout or
  opt-in unblocking, is left to follow-up work).
- Per-stage `unscheduledTimeout` and MultiKueue staged `PodsReady` synchronization (left to
  follow-up work; see [Interactions with other features](#interactions-with-other-features)).
- Changing behavior for `JobSet` / `TrainJob` workloads without `dependsOn`, deprecated `JobSet`
  `spec.startupPolicy: InOrder`, or non-staged job types.

## Proposal

Introduce two `PodsReady=False` condition reasons on `Workload`, guarded by the alpha
`WaitForPodsReadyStagedStartup` feature gate and active when `blockAdmission` is `false` (the
default):

- `WaitForDependency`: all currently unblocked stages are ready or succeeded, while downstream
  stages still wait on `dependsOn`. The startup timeout is paused.
- `WaitForStageStart`: a `dependsOn`-gated stage has unblocked (or an active stage lost readiness
  after entering a staged state in this admission) and has unready Pods. A fresh
  `waitForPodsReady.timeout` budget starts from `PodsReady.lastTransitionTime` on each observed
  transition into `WaitForStageStart`.

`PodsReady` remains `False` until every stage is ready or succeeded, so `recoveryTimeout` applies
only after full startup. When `blockAdmission: true`, staged startup is inactive (`JobReconciler`
keeps `WaitForStart` and `workload_controller` enforces `A + timeout`) so a single user cannot
extend global admission blocking past `timeout`. No CRD schema changes are required.

### User Stories (Optional)

Both stories assume the cluster has the `WaitForPodsReadyStagedStartup` feature gate enabled,
`waitForPodsReady` set in Kueue's cluster configuration with `timeout: 5m`, `recoveryTimeout: 1m`,
and default `blockAdmission: false`, the required `integrations.frameworks` enabled
(`jobset.x-k8s.io/jobset` and/or `trainer.kubeflow.org/trainjob`), and the JobSet (and Kubeflow
Trainer, for `TrainJob`) operator installed.

#### Story 1: A multi-stage pipeline is evicted while the first stage runs

As an ML user submitting to this cluster, I run a `JobSet` (or `TrainJob` with
`initializer -> node`) where `preprocess` runs for 45m, `train` needs 3m to pull images and runs
for 2h, and `eval` needs 2m to start:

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
`Ready`:

```yaml
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: leader-workers
  labels:
    kueue.x-k8s.io/queue-name: ml-queue
spec:
  replicatedJobs:
    - name: leader
      replicas: 1
      template: ...
    - name: workers
      replicas: 4
      dependsOn:
        - name: leader
          status: Ready
      template: ...
```

Both stages need 3m to initialize under the cluster's `timeout: 5m` and `recoveryTimeout: 1m`.
Once `leader` is `Ready`, `workers` unblocks immediately and `PodsReady` transitions directly from
`WaitForStart` to `WaitForStageStart` with a fresh 5m budget, reaching `True` / `Started` once
both stages are ready.

### Risks and Mitigations

- **Unbounded global admission blocking under `blockAdmission: true`:** If staged timeout pausing
  or refreshing applied while `blockAdmission: true`, a single unprivileged user could block
  admission across all ClusterQueues indefinitely (for example, Stage 1 running `sleep infinity`
  with Ready Pods while Stage 2 waits on `Complete`, or flapping readiness probes to oscillate
  between `WaitForDependency` and `WaitForStageStart`). Because `activeDeadlineSeconds` and
  `maximumExecutionTimeSeconds` are user-controlled, cluster admins cannot rely on them as a hard
  bound.
  *Mitigation:* Staged startup does not pause or extend startup timeouts when `blockAdmission: true`
  (`JobReconciler` keeps `WaitForStart` and `workload_controller` enforces `A + timeout`). This
  preserves the existing upper bound on admission blocking without rejecting `blockAdmission: true`
  configurations on upgrade. Admin-bounded `blockAdmission: true` support (such as a cluster-level
  max dependency timeout or opt-in unblocking) is deferred to follow-up work.
- **Pod loss or restarts before first `PodsReady=True`:** If an active stage loses a Pod during
  `WaitForDependency` or a `JobSet` restarts before all stages start, Kueue enters
  `WaitForStageStart` (`timeout`) rather than `WaitForRecovery` (`recoveryTimeout`) because the
  Workload has not yet reached `Started`.
  *Mitigation:* Bounded by Job `backoffLimit`, `JobSet` `failurePolicy.maxRestarts`, and Kueue
  `maximumExecutionTimeSeconds` ([KEP-3125](../3125-maximum-execution-time/README.md)); once
  `PodsReady=True` is reached, any pod loss enters `WaitForRecovery`.
- **Disabling the feature gate or enabling `blockAdmission: true` evicts running staged Workloads:**
  When `WaitForPodsReadyStagedStartup` is turned off or `blockAdmission` is switched to `true`,
  Kueue falls back to `A + timeout` for any Workload still in `WaitForDependency` or
  `WaitForStageStart`, immediately evicting every running staged Workload already past `A + timeout`
  after controller restart.
  *Mitigation:* Drain long-running staged pipelines (or wait until they reach `PodsReady=True`)
  before disabling the gate or enabling `blockAdmission: true`, or temporarily raise
  `waitForPodsReady.timeout` during rollback.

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
    WaitForDependency --> Started: All stages ready/succeeded\n(e.g., replicas: 0 or fast stage)
    WaitForStageStart --> Started: All stages ready/succeeded
    Started --> WaitForRecovery: Any pod becomes unready
    WaitForRecovery --> Recovered: All stages ready/succeeded
```

### Workload API and condition lifecycle

Add two condition reason constants in `apis/kueue/v1beta2`:

```go
const (
    WorkloadWaitForStageStart = "WaitForStageStart"
    WorkloadWaitForDependency = "WaitForDependency"
)
```

For an admitted staged Workload (when `WaitForPodsReadyStagedStartup` is enabled and
`blockAdmission` is `false`), before `PodsReady` first reaches `True` (or `WaitForRecovery`):

| Condition (`Status` / `Reason`) | Message | When it applies | Refresh `lastTransitionTime`? |
|---------------------------------|---------|-----------------|-------------------------------|
| `False` / `WaitForStart` | `Not all pods are ready or succeeded` | Initial root stage(s) still starting and no dependent stage has unblocked yet. | No |
| `False` / `WaitForDependency` | `Active stage pods are ready; waiting for job dependencies` | Every currently unblocked stage is ready/succeeded, and at least one stage is still blocked. | Yes, on observed transition into `WaitForDependency` or when existing timestamp predates current admission |
| `False` / `WaitForStageStart` | `Not all pods are ready or succeeded` | At least one dependent stage is unblocked with unready Pods, or an active stage lost readiness after entering a staged state in this admission. | Yes, on observed transition into `WaitForStageStart` or when existing timestamp predates current admission |
| `True` / `Started` | `All pods reached readiness and the workload is running` | All stages have `ready + succeeded == replicas`. | Standard `False -> True` transition |

Because standard condition updates preserve `lastTransitionTime` when `Status` stays `False`,
Kueue explicitly refreshes `lastTransitionTime` on an observed transition into `WaitForDependency`
or `WaitForStageStart` (or when replacing a stale timestamp from a prior admission). If a
subsequent stage unblocks without an observed intermediate `WaitForDependency` pause (for example,
a 3+ stage `DependsOn: Ready` chain or a fast middle `Complete` stage that finishes between
reconciles), `PodsReady` stays `WaitForStageStart` and keeps the existing `lastTransitionTime`.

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
`PodsReadyFromBool` helper). When `WaitForPodsReadyStagedStartup` is disabled or `blockAdmission`
is `true`, `JobReconciler` treats all non-`PodsReadyReady` values identically to
`PodsReadyNotReady`.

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
  to the same `JobSet` evaluator (returning `NotReady` if runtime resolution fails).

Because `job.PodsReady` evaluates only the current job status, `JobReconciler` combines its result
with the existing `PodsReady` condition (`prevCond`) and `A` (`Admitted=True.lastTransitionTime`)
when `WaitForPodsReadyStagedStartup` is enabled and `blockAdmission` is `false` (before `PodsReady`
first reaches `True` or `WaitForRecovery`):

```text
condInCurrentAdmission = prevCond != nil and prevCond.lastTransitionTime >= A
alreadyStaged = condInCurrentAdmission
                and prevCond.reason in {WaitForDependency, WaitForStageStart}

switch job.PodsReady(ctx, c):
    Ready               -> True  / Started
    WaitForDependency   -> False / WaitForDependency
    WaitForStageStart   -> False / WaitForStageStart
    WaitForInitialStage -> False / WaitForStageStart  if alreadyStaged
                           False / WaitForStart       otherwise
    NotReady            -> False / WaitForStageStart  if alreadyStaged
                           existing WaitForScheduling / WaitForStart path otherwise

refreshLastTransitionTime =
    reason in {WaitForDependency, WaitForStageStart}
    and (not condInCurrentAdmission
         or prevCond.status != False
         or prevCond.reason != reason)
```

For example, if a Stage 1 Pod restarts at 30m during `WaitForDependency`, the stateless evaluator
returns `WaitForInitialStage`, `alreadyStaged` promotes it to `WaitForStageStart`, and the reason
change (`WaitForDependency -> WaitForStageStart`) refreshes `lastTransitionTime` for a fresh
`timeout` (while repeated restarts while already in `WaitForStageStart` keep the same deadline).
The same `alreadyStaged` promotion prevents a transient `TrainJob` runtime lookup failure
(`NotReady`) from downgrading `WaitForDependency` back to `WaitForStart` and triggering immediate
eviction.

External dependencies used by the shared evaluator (versions established in Kueue's `go.mod` and
integration docs):

| External dependency | API version & maturity | Version in Kueue | Required capabilities |
|---------------------|------------------------|------------------|-----------------------|
| [JobSet](https://github.com/kubernetes-sigs/jobset) | `jobset.x-k8s.io/v1alpha2` (alpha) | `v0.13.1` | `spec.replicatedJobs[].dependsOn` (`Ready`, `Complete`) in dependency order; `status.replicatedJobsStatus` (`ready`, `succeeded`, `failed`, `active`, `suspended`). |
| [Kubeflow Trainer](https://github.com/kubeflow/trainer) | `trainer.kubeflow.org/v1alpha1` (alpha) | `v2.4.0` (minimum `v2.0.0`) | `TrainingRuntime` / `ClusterTrainingRuntime` resolving to a child `JobSet` spec with `dependsOn`; `status.jobsStatus` (`ready`, `succeeded`, `failed`, `active`, `suspended`). |

Other job integrations are unchanged unless they adopt sequential stage dependencies in the future.

### Timeout and `blockAdmission` interaction

Let `A` be `Admitted=True.lastTransitionTime` and `R` be `PodsReady.lastTransitionTime`.

| `PodsReady` | Freshness | Startup deadline | Underlying cause | Blocks admission (`blockAdmission: true`) |
|-------------|-----------|------------------|------------------|-------------------------------------------|
| `True` | Any | None | — | No |
| Absent, `WaitForStart`, or `PodsReady` | Any | `A + timeout` | `WaitForStart` | Yes |
| `WaitForScheduling` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)) | Current observation | `min(A + timeout, A + unscheduledTimeout)` | `WaitForScheduling` | Yes |
| `WaitForDependency` (gate enabled, `blockAdmission: false`) | `R >= A` | None (paused) | — | — |
| `WaitForStageStart` (gate enabled, `blockAdmission: false`) | `R >= A` | `R + timeout` (refreshed on observed transitions into `WaitForStageStart`) | `WaitForStart` | — |
| `WaitForDependency` or `WaitForStageStart` (gate enabled, `blockAdmission: false`) | `R < A` (stale) | `A + timeout` | `WaitForStart` | — |
| `WaitForDependency` or `WaitForStageStart` (`blockAdmission: true` or gate disabled) | Any | `A + timeout` | `WaitForStart` | Yes |
| `WaitForRecovery` (`recoveryTimeout > 0`, or omitted and defaulted to `timeout`) | Any | `R + recoveryTimeout` | `WaitForRecovery` | Yes |
| `WaitForRecovery` (`recoveryTimeout: 0s`) | Any | None | — | Yes |

- **Metrics:** `WaitForStageStart` evictions reuse `EvictionUnderlyingCause = WaitForStart` to
  avoid growing metric label cardinality. `admitted_until_ready_wait_time_seconds` continues to
  measure total `Admitted -> PodsReady=True` duration.

### Interactions with other features

- **`DisableWaitForPodsReady`:** `WaitForPodsReadyStagedStartup` is incompatible with
  `DisableWaitForPodsReady` and rejected together by configuration validation.
- **`unscheduledTimeout` ([KEP-13502](../13502-unscheduled-pods-timeout/README.md)):** When staged
  startup is active (`blockAdmission: false`), staged `JobSet` and `TrainJob` workloads
  (`PodsReadyWaitForInitialStage`) skip `WaitForScheduling` across all stages because uncreated
  downstream PodSets would otherwise look unscheduled and trigger false evictions during Stage 1
  startup. Workloads without `dependsOn` (`PodsReadyNotReady`) keep `WaitForScheduling`; per-stage
  `unscheduledTimeout` is left to follow-up work.
- **Concurrent Admission ([KEP-8691](../8691-concurrent-admission/README.md)):** Only the Parent
  Workload evaluates `PodsReady` and timeouts. Because `blockAdmission: true` keeps standard
  `PodsReady=True` / `A + timeout` behavior, Variant sync requires no change.
- **Elastic Jobs via WorkloadSlices:** Readiness updates target the latest admitted slice,
  consistent with existing `WaitForPodsReady` handling.
- **MultiKueue (out of scope):** MultiKueue copies `JobSet` / `TrainJob` `.status` from the worker
  cluster to the management cluster and does not synchronize `Workload` `PodsReady` conditions or
  stage timestamps. When `WaitForPodsReadyStagedStartup` is enabled on the worker only, a
  management cluster with `waitForPodsReady` enabled still enforces `A + timeout` and evicts the
  Workload (propagating eviction to the worker). Even when enabled on both clusters, the manager
  evaluates staged readiness independently from synced `.status` snapshots (requiring matching
  `TrainingRuntime` objects for `TrainJob` and risking missed intermediate stages during status
  sync). Full MultiKueue support is left to follow-up work.
- **Eviction, re-admission, and config rollback:** Unadmitted Workloads reset `PodsReady` to
  `False` / `WaitForStart`. If a Workload is re-admitted before a prior admission's
  `WaitForDependency` or `WaitForStageStart` is cleared, the `R >= A` freshness guard falls back to
  `A + timeout` until the job controller stamps a fresh timestamp for the new admission. No CRD
  fields are added; disabling `WaitForPodsReadyStagedStartup` or enabling `blockAdmission: true`
  falls back to `A + timeout` (see [Risks and Mitigations](#risks-and-mitigations) for rollback
  eviction impact).

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

- Export `KUBEFLOW_TRAINER_VERSION` for the `test-e2e-sequential-extended` targets in
  `hack/make/test.mk` and wait for Kubeflow Trainer availability in
  `test/e2e/sequential/extended/suite_test.go` so `TrainJob` staged startup e2e tests can run
  alongside `JobSet` in the sequential extended suite.

#### Unit tests

- **Stage evaluation (`JobSet` and `TrainJob`):** `DependencyComplete`, `DependencyReady`,
  multi-dependency fan-in, `replicas: 0` intermediate stages (blocked vs. unblocked), suspended
  stages, failed stages, and non-`dependsOn` workloads.
- **Staged lifecycle transitions:** Fake-clock timelines for `DependsOn: Complete` (including
  Stage 1 pod loss during `WaitForDependency` promoting `WaitForInitialStage -> WaitForStageStart`
  with a fresh `lastTransitionTime`, `NotReady` during `WaitForDependency` promoting to
  `WaitForStageStart` while non-staged `NotReady` keeps `WaitForStart`, and repeated restarts while
  in `WaitForStageStart` keeping the existing deadline), `DependsOn: Ready`, re-admission refreshing
  stale prior-admission timestamps even with unchanged reason, `WaitForScheduling` suppression for
  `dependsOn` workloads only, and `blockAdmission: true` / gate-disabled fallback to `WaitForStart`.
- **Timeout enforcement:** Verify `WaitForDependency` pauses timeout and `WaitForStageStart` counts
  `R + timeout` when `blockAdmission: false`, while stale (`R < A`), `blockAdmission: true`, or
  gate-disabled states fall back to `A + timeout`.
- **Configuration validation:** Reject enabling `WaitForPodsReadyStagedStartup` with
  `DisableWaitForPodsReady`.

#### Integration tests

In `test/integration/singlecluster/controller/jobs/jobset` and `trainjob`:

- Two-stage `DependsOn: Complete` `JobSet` and `TrainJob` (`initializer -> node`) with
  `recoveryTimeout < timeout`: Stage 1 runs past `timeout` under `WaitForDependency`; Stage 2 gets
  full `timeout` under `WaitForStageStart` and evicts with `PodsReadyTimeout` if unready past its
  stage deadline.
- **Timestamp refresh persistence:** Verify `PodsReady.lastTransitionTime` refreshes while `Status`
  remains `False` under both Server-Side Apply and merge-patch status updates against the API
  server (`envtest`).
- **`blockAdmission: true` protection:** Verify staged Workloads remain bounded by `A + timeout`
  (staying in `WaitForStart` and evicting after `timeout` instead of blocking other admissions
  indefinitely).
- Eviction and re-admission do not reuse stale stage timestamps.

#### e2e tests

In `test/e2e/sequential/extended` (with the alpha `WaitForPodsReadyStagedStartup` feature gate
enabled in that suite's Kueue configuration):

- Two-stage `JobSet` (`DependsOn` + `initialDelaySeconds` startup probe on Stage 2) with
  `recoveryTimeout < Stage 2 startup < timeout`: verify `WaitForStart -> WaitForDependency ->
  WaitForStageStart -> Started` without premature `PodsReady=True` or `recoveryTimeout` eviction.
- Two-stage `TrainJob` (`initializer -> node`) with `recoveryTimeout < node startup < timeout`:
  verify the same staged `PodsReady` progression through `WaitForDependency`, `WaitForStageStart`,
  and `Started`.

### Graduation Criteria

#### Alpha

- Feature gate `WaitForPodsReadyStagedStartup` added (default `false`).
- Staged `PodsReady` support implemented for `JobSet` and `TrainJob` `dependsOn` (`Ready` and
  `Complete`) when `blockAdmission: false`.
- Unit, integration, and e2e tests passing.
- User documentation and examples published for staged `JobSet` and `TrainJob` workloads.

#### Beta

- `WaitForPodsReadyStagedStartup` enabled by default.
- All reported bugs fixed.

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

## Alternatives

### Return `PodsReady=True` when the currently active stage is ready

Implemented in [#7889](https://github.com/kubernetes-sigs/kueue/pull/7889) and reverted in
[#8294](https://github.com/kubernetes-sigs/kueue/pull/8294). Discarded because:

1. Starting Stage 2 flips `PodsReady` from `True` to `False` (`WaitForRecovery`), enforcing the
   shorter `recoveryTimeout` on initial pod scheduling and image pull.
2. Stage 1 readiness releases `blockAdmission` before Stage 2 Pods are created.
3. A fast Stage 1 completion may never be observed as `PodsReady=True`.

### Pause or release `blockAdmission: true` during `WaitForDependency`

Both options were deferred to follow-up work:

- Pausing the timer while `blockAdmission: true` lets a single unprivileged user block admission
  across all ClusterQueues indefinitely without an admin-controlled upper bound.
- Releasing `blockAdmission: true` during `WaitForDependency` weakens its anti-deadlock guarantee
  when physical capacity lags behind quota, letting a second Workload compete for nodes when
  Stage 2 starts and causing both Workloads to time out.

Keeping `blockAdmission: true` bounded by `A + timeout` protects cluster admins without adding new
configuration fields or rejecting `blockAdmission: true` configs on upgrade.

### Add an optional `JobWithStagedPodsReady` interface

Discarded in favor of extending `GenericJob.PodsReady` directly (following
[#16754](https://github.com/kubernetes-sigs/kueue/pull/16754)), avoiding another optional
`jobframework` interface and avoiding resolving `TrainJob`'s child `JobSet` twice per reconcile.

### Update `PodsReady=False` message without new condition reasons

Discarded because `lastTransitionTime` does not update while `Status` stays `False`, and
`WaitForStart` intentionally anchors its deadline to `Admitted` so delayed initial reconciles
cannot extend startup time. Distinct reasons are needed to pause the timer (`WaitForDependency`)
and to anchor downstream startup to `R` (`WaitForStageStart`).

### Add a stage counter to `WorkloadStatus`

Deferred to follow-up work to avoid CRD schema changes in this KEP: reason transitions already give
fresh budgets to all 2-stage pipelines (`JobSet` and `TrainJob`) and multi-stage `DependsOn:
Complete` pipelines where `WaitForDependency` is observed between stages. A `WorkloadStatus`
counter can be added later if 3+ stage `DependsOn: Ready` chains or fast middle `Complete` stages
need independent per-stage budgets.
