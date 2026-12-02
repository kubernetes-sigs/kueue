# KEP-17149: Deployment Parent Suspension

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: LLM serving on GPU clusters](#story-1-llm-serving-on-gpu-clusters)
    - [Story 2: Rollout health reporting](#story-2-rollout-health-reporting)
  - [Design](#design)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Feature Gate](#feature-gate)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Alternatives](#alternatives)
  - [Pause in the Deployment webhook instead of the controller](#pause-in-the-deployment-webhook-instead-of-the-controller)
  - [Increase progressDeadlineSeconds](#increase-progressdeadlineseconds)
<!-- /toc -->

## Summary

When Kueue manages Deployment-owned pods via the pod integration, it uses the
`kueue.x-k8s.io/admission` scheduling gate to hold pods while they wait for quota.
The Kubernetes Deployment controller continues counting down
`spec.progressDeadlineSeconds` (default 10m) and marks the Deployment
`ProgressDeadlineExceeded`. `kubectl rollout status` and continuous-delivery
tooling read this as a failed rollout.

This KEP adds an alpha feature gate (`DeploymentParentSuspension`, default off) that
pauses the parent Deployment (`spec.paused = true`) while its pods are scheduling-gated.
After admission, the Deployment is automatically unpaused. If a Pod fails while the
Deployment is paused, Kueue unpauses it so the failure still surfaces as
`ProgressDeadlineExceeded`.

| State | `spec.paused` | `Progressing` condition | Pod |
|---|---|---|---|
| Waiting for quota (gate on) | `true` | `Unknown` / `DeploymentPaused` | `SchedulingGated` |
| After admission (gate on) | `false` | `True` / `NewReplicaSetAvailable` | `Running` |
| Failing Pod with gated siblings (gate on) | `false` | `Unknown` → `False` / `ProgressDeadlineExceeded` | `Running`, failing |
| Failing Pod recovered, siblings gated (gate on) | `true` (re-paused) | `Unknown` / `DeploymentPaused` | `Running`, sibling `SchedulingGated` |
| Leftover Kueue pause, gate turned off | `false` (lifted) | resumes pre-feature behavior | any |
| Waiting for quota (gate off) | `false` | `True` → `False` / `ProgressDeadlineExceeded` | `SchedulingGated` |

## Motivation

Long-running serving workloads (LLM inference via vLLM/SGLang, etc.) on multi-tenant GPU
clusters routinely wait for quota while other workloads release capacity. The Deployment
looks "failed" to rollout monitoring even though it is functioning as intended. The only
Kubernetes-native mechanism that stops the progress deadline timer is `spec.paused`.

### Goals

- Prevent `ProgressDeadlineExceeded` on Kueue-gated Deployments by pausing during quota wait.
- Automatically unpause after the last gated Pod is admitted or deleted.
- Surface real Pod failures: unpause when any Pod of the Deployment is in a failure
  state, so the Deployment controller reports the failure as before.
- Never override user-initiated pauses.
- Clean up existing pauses when the feature gate is disabled (no orphaned state).
- Detect template drift: if a user edits the pod template while paused, unpause so the
  Deployment controller can roll out the change.

### Non-Goals

- Full Deployment-level Kueue integration (gang admission, coordinated scaling). See
  [#6334](https://github.com/kubernetes-sigs/kueue/issues/6334).
- StatefulSet parent suspension (the interface supports it; implementation deferred).
- Modifying the upstream Kubernetes Deployment controller to understand scheduling gates.

## Proposal

### User Stories

#### Story 1: LLM serving on GPU clusters

As a platform engineer running LLM inference Deployments on Kueue-managed GPU
quota, I want the Deployment to report a paused state instead of
`ProgressDeadlineExceeded` while its Pods wait for quota, so that rollout
monitoring does not flag the service as failed.

Today the Deployment hits `ProgressDeadlineExceeded` after 10 minutes of quota
wait, and `kubectl rollout status` exits with an error. With this feature, the
Deployment shows `DeploymentPaused` — a non-error state.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: llm-inference
  labels:
    kueue.x-k8s.io/queue-name: gpu-queue
spec:
  replicas: 3
  selector:
    matchLabels:
      app: llm-inference
  template:
    metadata:
      labels:
        app: llm-inference
    spec:
      containers:
        - name: server
          image: registry.example.com/llm-server:latest
          resources:
            requests:
              nvidia.com/gpu: "1"
```

#### Story 2: Rollout health reporting

As a user of continuous-delivery tooling, I want Kueue-paused Deployments to
report a suspended (non-error) state instead of a failed rollout, so that quota
waits do not trigger alerts or sync issues.

Without this feature, a quota wait ends with `Progressing: False`
(`ProgressDeadlineExceeded`) — an error. With this feature, the condition reads
`DeploymentPaused` (Unknown) — suspended, not failed.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    kueue.x-k8s.io/queue-name: user-queue
spec:
  replicas: 2
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: nginx
          image: registry.k8s.io/nginx-slim:0.27
```

### Design

**Job framework capability:** The job framework gains an optional parent-suspension
behavior, following the same pattern as other optional job behaviors such as custom
stop and finalize. Only the Pod integration implements it; other integrations are
unaffected.

**When the pause happens:** While a Pod's Workload is suspended and not admitted
(waiting for quota), the Pod integration pauses the parent Deployment and records the
tracking annotation `kueue.x-k8s.io/paused-by-kueue`. The pause is applied only while
no Pod of the Deployment is in a failure state, so gated sibling Pods cannot re-hide
a failure that already surfaced. Only Pods owned by the Deployment's ReplicaSets
count toward this decision: a neighboring Pod that merely matches the Deployment's
selector cannot flip the pause state. This step is gated by the `DeploymentParentSuspension`
feature gate and is idempotent — an already-paused Deployment is left untouched.
Kueue reports the pause and unpause with events on the Deployment.

**Failure states:** A Pod is in a failure state when its phase is `Failed`, or when a
container (including init containers) is waiting with `CrashLoopBackOff`,
`ImagePullBackOff`, `RunContainerError`, `CreateContainerError`, or
`CreateContainerConfigError` — the states the kubelet only reaches after a failure
repeats. A Pod that is running but not yet Ready — for example a serving Pod still
loading a model — is not in a failure state; unpausing for it would reintroduce the
deadline errors this KEP removes. Transient first attempts are also excluded: an
`ErrImagePull` pod (the kubelet retries the pull) and an `Unschedulable` pod (node
pressure) either resolve on their own or escalate into one of the states above;
unpausing for them would flap the pause on every blip. Gated Pods are never in a
failure state; they are not running.

**When the unpause happens:** The unpause is attempted on every reconciliation in which
a Pod's Workload is admitted, and when a Pod is deleted. It traverses Pod → ReplicaSet →
Deployment via owner references (with UID validation at each hop), unpauses only if the
tracking annotation is present (user-initiated pauses are never touched), and only when
no other Pods of the Deployment remain scheduling-gated — or when any Pod of the
Deployment is in a failure state, even while sibling Pods remain gated, so the failure
surfaces in the old way. The unpause paths are **not** gated by the feature gate.

The unpause decision is level-triggered: while the gate is on and gated, non-failing
Pods remain, any reconcile of the Deployment's Pods keeps — or re-establishes — the
pause. This closes the gap after a failure blip: a failing Pod lifts the pause, and
once it recovers with siblings still gated, the recovered Pod's own reconcile
re-pauses the Deployment, so the quota wait is protected again without waiting for
the gated siblings to be admitted.

**Failure reporting:** When Kueue unpauses because a Pod failed, Kubernetes measures
`progressDeadlineSeconds` from the resume: on each observed pause/resume transition the
Deployment controller rewrites the `Progressing` condition (`DeploymentPaused` /
`DeploymentResumed`) with a fresh `LastUpdateTime`, and the deadline is measured from
that timestamp. A Pod that keeps failing is therefore reported
`ProgressDeadlineExceeded` within `progressDeadlineSeconds` of the unpause. (A pause and
unpause that happen between two Deployment-controller syncs are not observed and do
not reset the timer.) Users who want faster failure reports for serving Deployments
can set `progressDeadlineSeconds` below the 10-minute default.

**Disabling the feature gate:** An admin disabling `DeploymentParentSuspension` while
Deployments are paused-by-Kueue does not create orphaned pauses: every reconcile of a
Deployment's Pods — including the gated ones — lifts any pause carrying the tracking
annotation, regardless of how many Pods are still gated. Users observe: already-paused
Deployments are unpaused on the next reconcile of their Pods, and newly gated Pods no
longer pause their Deployment, so the pre-feature behavior —
`ProgressDeadlineExceeded` after `progressDeadlineSeconds` — returns immediately.

**Template drift:** Kueue watches Deployments carrying the tracking annotation. If the
Deployment's pod template differs from the latest ReplicaSet's template (ignoring
`pod-template-hash`), the Deployment is unpaused so the Deployment controller can roll
out the change. New Pods are then gated by Kueue and the Deployment is re-paused if
they remain gated. Drift detection only inspects ReplicaSets owned by the paused
Deployment.

**RBAC:** The Kueue controller ClusterRole gains `patch` on Deployments (new) and `list`/`watch`
on ReplicaSets (the Deployment integration already had `get`): the pause patches Deployments,
and the state and drift checks list ReplicaSets and Pods.

### Risks and Mitigations

**Workload deletion while paused:** Each Pod has its own Workload. When a Workload is
deleted while its Deployment is paused, the Pod integration stops the Pod, which deletes
the gated Pod. The Deployment is unpaused when no Pods matching its selector remain gated
(sibling Pods still waiting for quota keep the pause in place) or when any Pod is
in a failure state. Every Pod's reconciliation attempts the resume when its Workload
is admitted or when the Pod is deleted, so the last Pod to leave the gated state is
the one that removes the pause. A
replacement Pod created after an unpause is gated by Kueue again, gets a new Workload,
and re-pauses the Deployment. The pause is therefore never orphaned; the transient
unpause window lasts seconds, negligible against the default 10-minute progress deadline.
If removing the pause during finalization fails, the Pod's finalizer is not removed and
the resume is retried on subsequent reconciliations.

**Template drift while paused:** The Deployment controller cannot create a new ReplicaSet
while paused. Mitigated by the Deployment reconciler, which detects template drift and
unpauses. New pods are then gated by Kueue, and re-paused if they remain gated.

**Real failures while paused:** A paused Deployment never reports
`ProgressDeadlineExceeded`, so a failing admitted Pod would stay hidden while its
gated siblings wait for quota. The failure-state check unpauses the Deployment when
any Pod fails, so failures surface in the old way. Three residual cases stay hidden
while paused: a Pod that runs but never becomes Ready without a failure signal (a
hung process), a Pod deleted by node pressure before it reports a failure, whose
replacement is gated again, and an admitted Pod that is permanently unschedulable
(a node selector that matches no node, a fragmented topology) — `Unschedulable` is
excluded as transient, so the pause holds while such a Pod sits behind gated
siblings. `WaitForPodsReady` requeueing covers not-Ready and unschedulable admitted
Pods when enabled.

## Design Details

### Feature Gate

The feature is guarded by the `DeploymentParentSuspension` feature gate (default off).
Enable it in the Kueue manager configuration:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  DeploymentParentSuspension: true
```

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Unit tests

- Pod integration: parent lookup and owner-reference traversal (including UID
  validation), pause, unpause, the gated-siblings check, the failure-state
  check, the ownership scoping that ignores foreign Pods, and the Kueue events
  for pause and unpause.
- Deployment integration: template drift detection, template comparison, and
  the unpause-by-drift event.

#### Integration tests

- Pause on gate, unpause on admission, unpause on template drift, unpause on
  pod deletion, no-op when the gate is off, cleanup of a leftover Kueue pause
  when the gate is turned off (also while sibling Pods remain gated), and
  workload deletion recovery: the gated Pod is deleted, the pause is removed
  when no sibling Pods remain gated, and a replacement gated Pod re-pauses the
  Deployment.
- Partial admission: when an admitted Pod enters a failure state while sibling
  Pods remain gated, the Deployment is unpaused and is not re-paused by the
  gated siblings while the failure persists; once the failing Pod recovers
  with siblings still gated, the Deployment is paused again — from the
  recovered Pod's own reconcile, without any synthetic trigger.

#### e2e tests

The core scenario — a gated Deployment reports `DeploymentPaused` instead of
`ProgressDeadlineExceeded` and unpauses after admission — requires the real Deployment
controller and is validated in a follow-up PR before graduation to Beta. Remaining e2e
scenarios are added in Beta.

### Graduation Criteria

#### Alpha

- Feature gate `DeploymentParentSuspension` (default off).
- Pause the Deployment while its Pods are scheduling-gated; unpause after the last
  gated Pod is admitted or deleted; never override user-initiated pauses.
- Unpause when any Pod of the Deployment is in a failure state, even while sibling
  Pods remain gated, so real failures surface as before; once the failing Pod
  recovers with siblings still gated, the pause is re-established from the
  recovered Pod's own reconcile; covered by integration tests.
- Cleanup of Kueue-managed pauses when the feature gate is disabled, including on Pod
  deletion and while sibling Pods remain gated, so no pause is left without an owner.
  A failure to resume during finalization blocks removal of the finalizer, so the
  resume is retried on subsequent reconciliations.
- Automatic recovery when a Workload is deleted while the Deployment is paused: the pause
  is removed only once no sibling Pods remain gated (see Risks and Mitigations), covered
  by integration tests.
- Template drift detection scoped to ReplicaSets owned by the paused Deployment.
- Unit and integration tests.
- e2e coverage of the core pause/unpause scenario, delivered as a follow-up PR before
graduation to Beta.

#### Beta

- Feature gate default on.
- Remaining e2e scenarios and gomock coverage.

#### Stable

- Two releases with gate defaulting on and no regressions.
- StatefulSet implementation evaluated.

## Implementation History

- 2026-10-13: KEP filed as [#17149](https://github.com/kubernetes-sigs/kueue/issues/17149).
- 2026-12: Implementation of the alpha stage; the state and drift checks scope
  ReplicaSet and Pod listings to the Deployment's own ReplicaSets.

## Alternatives

### Pause in the Deployment webhook instead of the controller

The webhook fires on CREATE before the ReplicaSet and pods exist. A Deployment created
with `spec.paused = true` never creates its ReplicaSet, so the pause must happen after
pods exist — in the controller, not the webhook.

### Increase progressDeadlineSeconds

Setting `spec.progressDeadlineSeconds` to a large value works around the problem but
disables the safety net for genuine deployment failures, making it unusable for production
workloads. It also requires user action on every Deployment.

