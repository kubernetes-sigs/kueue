# KEP-6334: Native Deployment Support via Elastic Workloads

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Rollouts keep the quota the Deployment already holds](#story-1-rollouts-keep-the-quota-the-deployment-already-holds)
    - [Story 2: A replica floor under preemption](#story-2-a-replica-floor-under-preemption)
    - [Story 3: Preemption respects PodDisruptionBudgets](#story-3-preemption-respects-poddisruptionbudgets)
    - [Story 4: Large scale-ups admitted as one decision](#story-4-large-scale-ups-admitted-as-one-decision)
  - [Scenarios](#scenarios)
    - [Scenario 1: Image-only rollout with a competing pending workload](#scenario-1-image-only-rollout-with-a-competing-pending-workload)
    - [Scenario 2: Rollout that increases requests](#scenario-2-rollout-that-increases-requests)
    - [Scenario 3: Preemption by a higher-priority workload](#scenario-3-preemption-by-a-higher-priority-workload)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [A PodDisruptionBudget can keep a preemptor pending indefinitely](#a-poddisruptionbudget-can-keep-a-preemptor-pending-indefinitely)
    - [A PodDisruptionBudget can delay evictions that aren't preemption](#a-poddisruptionbudget-can-delay-evictions-that-arent-preemption)
    - [A user can block other users' workloads with a PodDisruptionBudget](#a-user-can-block-other-users-workloads-with-a-poddisruptionbudget)
    - [A shrunk Deployment can block node drains for longer](#a-shrunk-deployment-can-block-node-drains-for-longer)
    - [Pods selected by more than one PodDisruptionBudget can't be evicted](#pods-selected-by-more-than-one-poddisruptionbudget-cant-be-evicted)
    - [A Deployment can reach the PodSet limit](#a-deployment-can-reach-the-podset-limit)
    - [A Deployment owner can make kueue-controller-manager do more work](#a-deployment-owner-can-make-kueue-controller-manager-do-more-work)
    - [Preemption right after a scale-up or rollout step evicts the Deployment whole](#preemption-right-after-a-scale-up-or-rollout-step-evicts-the-deployment-whole)
- [Design Details](#design-details)
  - [Workload and PodSet model](#workload-and-podset-model)
  - [Rollouts that change the shape](#rollouts-that-change-the-shape)
  - [Releasing Pods and admission-time Pod changes](#releasing-pods-and-admission-time-pod-changes)
  - [Readiness](#readiness)
  - [Changes required in Kueue core](#changes-required-in-kueue-core)
  - [Deployment and Pod changes](#deployment-and-pod-changes)
  - [Opt-in](#opt-in)
    - [API](#api)
    - [Validation](#validation)
    - [Handling](#handling)
  - [Preemption](#preemption)
    - [Evicting Pods](#evicting-pods)
    - [Choosing victims](#choosing-victims)
    - [Choosing which Pods to evict](#choosing-which-pods-to-evict)
  - [Partial Preemption](#partial-preemption)
  - [MultiKueue](#multikueue)
  - [Workload-Aware Scheduling](#workload-aware-scheduling)
  - [Interactions with other features](#interactions-with-other-features)
  - [Future Work](#future-work)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
- [Open Questions](#open-questions)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [A Workload per ReplicaSet](#a-workload-per-replicaset)
<!-- /toc -->

## Summary

Today Kueue admits each Pod of a Deployment as its own Workload. This KEP proposes managing a
Deployment as a whole, as one elastic Workload per Deployment, with one PodSet per scheduling
shape. It builds on Workload Slices ([KEP-77](/keps/77-dynamically-sized-jobs)) and partial
preemption ([KEP-975](/keps/975-partial-preemption)). Native mode is opt-in and starts as an Alpha
feature. A Workload per ReplicaSet was also considered; see [Alternatives](#alternatives).

## Motivation

The existing Deployment integration in Kueue manages Deployment objects by creating one Workload
per pod. This allows services to start running as soon as capacity is available and gradually
scale up. But this also means that the group of pods belonging to a Deployment are now managed as
separate Workloads by Kueue. This has some downsides for long running services, such as:

- During a rolling update, the quota freed by replaced pods goes back to the queue, and another
  pending workload can take it before the new pods are admitted.
- During Kueue preemption, it is possible that all pods belonging to a particular Deployment get
  preempted.
- Kueue preemption deletes pods rather than evicting them through the Eviction API, so a
  PodDisruptionBudget set for the Deployment doesn't apply.

This KEP changes the Deployment integration so that Deployments managed by Kueue keep the
behaviour users expect from Kubernetes: rollouts that don't lose capacity, and disruptions that
respect PodDisruptionBudgets.

See [#6334](https://github.com/kubernetes-sigs/kueue/issues/6334) and
[#6475](https://github.com/kubernetes-sigs/kueue/pull/6475) for earlier discussion.
[KEP-77](/keps/77-dynamically-sized-jobs) lists "Kueue-native Deployment support leveraging
WorkloadSlices" as an Alpha criterion, but its prototype (#6475) was closed without merging; this
KEP supersedes that item.

### Goals

- Rollouts don't give up quota the Deployment already holds.
- Kueue preemption shrinks a Deployment instead of removing all of its replicas.
- Kueue preemption respects a Deployment's PodDisruptionBudgets.
- A scale-up of many replicas is admitted as one decision, not one Workload per replica.
- Any change to a running Deployment's spec that the API server accepts is supported, without
  Kueue rejecting it or disrupting running replicas. The changes Kueue rejects, and those that
  take effect later, are listed in [Validation](#validation) and in
  [Workload and PodSet model](#workload-and-podset-model).

### Non-Goals

- Replacing the existing Pod-based Deployment integration. Both coexist, and native mode is
  opt-in per Deployment. Replacing the Pod-based integration requires migrating existing
  workloads, and is left to a separate KEP.
- ReplicaSets that no Deployment owns. Native mode uses a ReplicaSet only to group a
  Deployment's Pods by shape. Standalone ReplicaSets keep using the Pod-based integration, as
  today; a native integration for them can be proposed separately.

## Proposal

This KEP proposes extending the existing Deployment integration with a native mode, in which Kueue
manages a Deployment as a whole rather than one Workload per Pod. A Deployment opts in with the
`kueue.x-k8s.io/elastic-job: "true"` annotation, and Kueue creates one elastic Workload for it.
Kueue preempts it with partial preemption ([KEP-975](/keps/975-partial-preemption)): it shrinks the
Deployment by only as many Pods as the preemptor needs, never below a replica floor the owner can
set, and respects the Deployment's PodDisruptionBudget. See [Opt-in](#opt-in) and
[Design Details](#design-details).

### User Stories

#### Story 1: Rollouts keep the quota the Deployment already holds

As a service owner, I want a rolling update to finish without my Deployment giving up quota it
already holds to other pending workloads. This covers rollouts that keep the scheduling shape,
such as an image change, and rollouts that change it, such as new requests or a new nodeSelector.

With one Workload per Pod, each new Pod in a rollout is admitted on its own. When an old replica
terminates, its quota returns to the queue, and another pending workload may be admitted into it
first, so a rollout can end with fewer replicas than it started with. The
[Deployment docs](https://kueue.sigs.k8s.io/docs/tasks/run/deployment/) mention related cases,
such as rollouts waiting for spare quota. See
[Rollouts that change the shape](#rollouts-that-change-the-shape) and Scenarios 1 and 2.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"   # native mode
spec:
  replicas: 4
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
  template:
    spec:
      containers:
      - name: app
        image: web:v2                     # an image change keeps the shape
        resources:
          requests:
            cpu: 500m                     # a request change changes the shape
```

#### Story 2: A replica floor under preemption

As a service owner, I want my Deployment to keep at least N replicas when Kueue preempts it, so
that preemption reduces capacity without causing an outage. I set a replica floor of N, and a
PodDisruptionBudget that keeps N available.

Today each replica is its own Workload, and Kueue chooses preemption victims among Pods without
regard to the Deployment they belong to, so a single preemption can remove every replica. See
[Partial Preemption](#partial-preemption) and [Choosing victims](#choosing-victims).

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
    kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "2"   # keep at least 2 replicas
spec:
  replicas: 4
  selector:
    matchLabels:
      app: web
  # ...
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: web
spec:
  minAvailable: 2          # keep at least 2 available
  selector:
    matchLabels:
      app: web
```

#### Story 3: Preemption respects PodDisruptionBudgets

As a service owner, I want Kueue preemption to honour my PDB, the same way node drains and the
descheduler do.

Today the Pod integration stops a preempted Pod by deleting it, which doesn't go through the
Eviction API, so PDBs don't apply. See [Evicting Pods](#evicting-pods) and
[Choosing victims](#choosing-victims).

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
spec:
  replicas: 4
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    # ...
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: web
spec:
  minAvailable: 2          # keep at least 2 available
  selector:
    matchLabels:
      app: web
```

#### Story 4: Large scale-ups admitted as one decision

As a service owner, I want a scale-up of many replicas to be admitted as one decision, without one
Workload object per replica.

Today the scheduler considers one pending Workload per ClusterQueue per cycle, so scaling out by
500 replicas means 500 Workloads admitted over at least 500 cycles. See
[Workload and PodSet model](#workload-and-podset-model) and [Future Work](#future-work).

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
spec:
  replicas: 520            # scaled from 20
  # ...
```

### Scenarios

Each scenario below starts with how the existing Pod-based integration behaves today, then shows
native mode would behave.

Unless a scenario says otherwise, it uses one ClusterQueue with 2 CPU of nominal quota,
`withinClusterQueue: LowerPriority`, and a Deployment `web` with 4 replicas requesting 500m CPU
each, so `web` fills the ClusterQueue. `web` has a PodDisruptionBudget with `minAvailable: 2`.

The native-mode walkthroughs assume the `ElasticDeployments` feature gate, which this KEP adds, and
the `PartialPreemption` feature gate (KEP-975, Alpha), which it requires, and the
`kueue.x-k8s.io/elastic-job: "true"` annotation on `web` (see [Opt-in](#opt-in)). Scenario 3 also
assumes a floor of 2 on `web`, with
`kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "2"` (see
[Partial Preemption](#partial-preemption)).

#### Scenario 1: Image-only rollout with a competing pending workload

A second Deployment of the same priority, with 2 replicas of 500m, is created while the
ClusterQueue is full, so its Pods stay gated. `web` then rolls out a new image with
`maxSurge: 0` and `maxUnavailable: 1`.

**Today:** the terminating `web` replica releases 500m. The other Deployment's Workload was
queued earlier, so it is admitted into the freed quota. The replacement `web` Pod stays gated,
and `web` stays at 3 of 4 replicas until other quota frees up.

**Native mode:** the replacement Pod takes the slot freed by the old Pod inside the same Workload,
with no admission, and the rollout completes.

#### Scenario 2: Rollout that increases requests

Here the ClusterQueue has 1.6 CPU, and `web` has 3 replicas of 500m (1.5 CPU), so 0.1 CPU is free.
Another workload of the same priority, requesting 400m, was queued earlier and is pending. `web`
rolls out a template that requests 600m, with `maxSurge: 0` and `maxUnavailable: 1`.

**Today:** an old Pod terminates and releases 500m, so 0.6 CPU is free. The pending workload was
queued first, so it is admitted and takes 400m. The new 600m Pod doesn't fit in the remaining 0.2
CPU, so `web` is left with 2 of 3 replicas until other quota frees up.

**Native mode:** the first step is one replacement slice with `old: 2, new: 1`, which asks only for
the net 100m, and fits. The new Pod is admitted, `web` is back to 3 of 3 replicas, and the pending
workload doesn't take its quota. For the next step, the Deployment controller scales the old
ReplicaSet down to 1 before it creates the second new Pod, which needs `old: 1, new: 2` (1.7 CPU,
more than the 1.6 CPU of quota), so it stays gated. The rollout waits there with 2 of 3 replicas
running, as today, but the Workload keeps the removed replica's quota: the pending workload can't
take it, and the rollout needs only the net 100m once quota frees up elsewhere.

#### Scenario 3: Preemption by a higher-priority workload

With all 4 `web` replicas running, a higher-priority Job that requests 2 CPU is created.

**Today:** Kueue preempts all 4 `web` Workloads in one cycle. Their Pods are deleted rather than
evicted, so the PodDisruptionBudget (`minAvailable: 2`) has no effect. The ReplicaSet recreates
the Pods, which stay gated, and `web` stays at 0 of 4 replicas until the Job finishes.

**Native mode:** shrinking `web` to its floor of 2, which its PDB also allows, frees 1 CPU. The
Job needs 2 CPU. `web` isn't a candidate for whole eviction, because its PDB keeps 2 Pods
available (see [Choosing victims](#choosing-victims)). So Kueue doesn't preempt `web`, the Job
stays pending, and all 4 `web` replicas keep running.

### Notes/Constraints/Caveats

- **`waitForPodsReady`** is enabled by default since v0.19 and evicts a Workload whole if its Pods
  aren't ready within the timeout. It can only be turned off with the deprecated
  `DisableWaitForPodsReady` feature gate, planned for removal in v0.23, so native mode has to work
  with it on. See [Readiness](#readiness) for how native mode decides that a Deployment
  is ready.
- **Admission checks run when a slice asks for quota.** A rollout that keeps the shape, with
  `Recreate` or `maxSurge: 0`, creates no slice, so admission checks don't run again, as with the
  StatefulSet integration today. With the Pod-based integration, every replacement Pod is checked.

### Risks and Mitigations

#### A PodDisruptionBudget can keep a preemptor pending indefinitely

Kueue removes a native-mode Deployment's preempted Pods through the Eviction API, so its PDB will
keep a preemptor pending when the preemptor needs more replicas' quota than the PDB allows Kueue to
evict, unless it is reclaiming borrowed quota. This is the intended trade-off: a PDB expresses how
much disruption the service accepts.

_Mitigation_: Kueue won't start a preemption that the PDB's budget can't satisfy (see
[Choosing victims](#choosing-victims)), so the Deployment doesn't lose replicas while the
preemptor waits.

#### A PodDisruptionBudget can delay evictions that aren't preemption

The Deployment integration uses the Eviction API for most evictions (see
[Evicting Pods](#evicting-pods)), including those that aren't preemption: the eviction after an
admission check becomes `Rejected` or `Retry`, for example a ProvisioningRequest whose capacity is
revoked, and the eviction after a `waitForPodsReady` timeout. A PDB can refuse these too, so the
Pods stay running and the Workload stays `Evicted` and keeps its quota until the PDB lets them go.
For preemption, Kueue chooses victims the PDB allows; for these evictions, it can only wait. No
other integration honours PDBs when it evicts a Workload whole today. This is the same trade-off
as `kubectl drain`, which also waits for PDBs.

_Mitigation_: Kueue records an event naming the PDB that refused the eviction.

#### A user can block other users' workloads with a PodDisruptionBudget

A user can create a PDB that allows no disruption, such as `maxUnavailable: 0`. Kueue then can't
shrink the Deployment or evict it whole, so no higher-priority workload in its ClusterQueue,
including other tenants', can preempt it.

_Mitigation_: reclaim of borrowed quota, `HoldAndDrain` and deactivation by a user ignore the PDB
and delete the Pods (see [Evicting Pods](#evicting-pods)), so a PDB can't keep borrowed quota or
block an admin, and only protects a Deployment within its ClusterQueue's own quota. Within it, this
is the owner's explicit choice, and is accepted in Alpha. For Beta, a timeout after which Kueue
deletes Pods whose eviction a PDB keeps refusing bounds how long a Deployment can block others
(see [Graduation Criteria](#beta)).

#### A shrunk Deployment can block node drains for longer

A drain waits while a PDB has no disruptions left. After Kueue shrinks a Deployment, its
replacement Pods stay gated until quota frees up, so the budget doesn't recover and a drain can
wait that long. This is how any Deployment behaves when its replacements can't be scheduled, as
in a full cluster.

_Mitigation_: none.

#### Pods selected by more than one PodDisruptionBudget can't be evicted

The Eviction API refuses them, as it does for `kubectl drain`. Victim selection skips them, but an
eviction that isn't preemption, after an admission check or a `waitForPodsReady` timeout, would
wait on them indefinitely.

_Mitigation_: Kueue records an event naming the PDBs.

#### A Deployment can reach the PodSet limit

A Workload allows at most 18 PodSets, so this needs 18 revisions that all still have ready Pods.
That is unlikely, because the Deployment controller scales down older revisions' unready Pods
when a rollout starts, but automation that keeps changing the template's requests while quota is
short can get there. The nineteenth shape's Pods then stay gated, and with `maxUnavailable: 0` no
older PodSet can reach zero, so the rollout waits.

_Mitigation_: Kueue records an event naming the gated ReplicaSet (see
[Workload and PodSet model](#workload-and-podset-model)). The user can roll back to a live shape
or allow `maxUnavailable` above 0.

#### A Deployment owner can make kueue-controller-manager do more work

Each scale-up or rollout step that needs quota creates a replacement slice, and
kueue-controller-manager reconciles on every Deployment, ReplicaSet and Pod event. An owner who
keeps scaling or changing requests can create many Workloads. A replaced slice is finished, not
deleted, and garbage collection of finished slices is a KEP-77 GA item, so each step also leaves
a finished Workload in etcd and in Kueue's informer cache. The slice lookups list every slice of
a job, finished ones included, on every Deployment reconcile and, through the elastic-job
ungater, on every Pod event, so the cost of those events grows with the Deployment's history.

The integration also watches the Deployment's PDBs and writes `status.podDisruptionBudgets` on its
Workload when a budget changes, for example on every Pod that becomes ready or not ready. The
write is skipped when the reported values don't change.

Evictions also cost one API call per Pod: Kubernetes has no batch eviction, and deleting Pods in
bulk skips PodDisruptionBudgets. Evicting a 500-replica Deployment whole takes 500 calls, and
each eviction a PDB refuses is retried until the Pod can go. The Pod-based integration already
deletes one Pod per Workload, so the number of calls is the same as today; the retries are new.

The work is bounded:

- A Deployment has at most one pending slice. A later change updates that slice in place instead
  of adding another, so new Workloads grow with admitted steps, not with edits.
- A slice has at most 18 PodSets.
- Same-shape rollouts with `Recreate` or `maxSurge: 0` create no slice.
- For preemption, victim selection counts only Pods the PDB allows evicting now (see
  [Choosing victims](#choosing-victims)), so few evictions are refused. Refused evictions, more
  likely for evictions that aren't preemption, are retried with backoff. All calls go through
  kueue-controller-manager's client rate limit (`clientConnection.qps` and `burst`, 1000 by
  default).

_Mitigation_: Kueue adds indexes of unfinished slices, by slice-chain name and by owner, and the
frequent lookups use them; only the lookups that need finished slices keep the existing indexes,
such as the ProvisioningRequest controller's lookup of the slice just replaced, and the
finalization of a job's Workloads. Admins can also set
`objectRetentionPolicies.workloads.afterFinished`, which deletes finished Workloads after a
delay; it applies to all finished Workloads, not only slices. Garbage collection of finished
slices is a Beta criterion (see [Graduation Criteria](#beta)).

#### Preemption right after a scale-up or rollout step evicts the Deployment whole

Each replacement slice is a new Workload, which starts without `PodsReady=True` even when the
slice it replaces was ready. Today, KEP-975 evicts a Workload whole instead of shrinking it until
it reaches `PodsReady`. All elastic jobs have this window; a Deployment hits it after every
rollout step.

_Mitigation_: partial preemption will treat a replacement of a slice that reached `PodsReady` as
having reached it too (see [Readiness](#readiness)).

## Design Details

### Workload and PodSet model

- One Workload slice chain per Deployment, owned by the Deployment.
- One PodSet per distinct scheduling shape among the Deployment's ReplicaSets with replicas.
  ReplicaSets that differ only in fields Kueue doesn't schedule on, such as the image, share a
  PodSet. Two ReplicaSets have the same shape when their Pod templates match on:
  - the resource requests and ports of each container and init container, using limits where a
    request is missing;
  - each init container's `restartPolicy`, since a sidecar's requests add to the Pod's total;
  - the Pod-level resource requests, when set;
  - nodeSelector, affinity, tolerations and runtimeClassName;
  - `priorityClassName`;
  - topologySpreadConstraints and overhead;
  - resourceClaims.

  An empty affinity or empty Pod-level requests count as unset. This extends the shape Kueue
  already uses to check that the Pods of a StatefulSet or a Pod group are alike. The shape is
  computed from the ReplicaSet's template, not from its Pods, so changes that admission plugins or
  Kueue make to a Pod after it is created don't change its shape.
- **Matching the admitted Workload.** A PodSet's template is fixed once its slice is admitted, but
  later ReplicaSets of the same shape can differ in other fields, such as the image. Kueue treats
  the Deployment as matching its Workload while the shape of the Deployment's current template is
  one of the Workload's PodSets, or the Deployment has no replicas. Other template fields, such as
  the image, and the older shapes' counts don't affect the check, so a same-shape rollout keeps
  the admitted slice, and scaling to zero doesn't make the Deployment look like a new job.
- **Name.** PodSets are named in the order their shapes first appear: `main` for the first, then
  `shape-2`, `shape-3`, and so on. A shape in the quota-reserved slice keeps its name. Each slice
  records the highest number assigned so far in the chain, in the
  `kueue.x-k8s.io/podset-last-ordinal` annotation, and every replacement slice copies it forward,
  so a new shape gets the next number even after the PodSet with the highest number was dropped,
  and after a restart of kueue-controller-manager. A name is never reused for another shape.
- **Count.** A PodSet's `count` is normally the total `spec.replicas` of the ReplicaSets with its
  shape. It doesn't drop below the number of released Pods that still hold quota, because a Pod
  that is terminating keeps its quota until it is gone. For example, when an old ReplicaSet scales
  from 3 to 2 and one of its Pods takes a minute to terminate, the count stays at 3 until that Pod
  is gone, so its quota isn't given to another workload while the Pod still runs.
- **Template.** A PodSet's template is the newest ReplicaSet's template with that shape. Pods of
  one shape can come from several ReplicaSets, for example with different images, so when Kueue
  releases or evicts some of a PodSet's Pods, it prefers the newest ReplicaSet's Pods to run (see
  [Releasing Pods](#releasing-pods-and-admission-time-pod-changes) and
  [Choosing which Pods to evict](#choosing-which-pods-to-evict)).
- **Lowering counts.**
  - _Today ([KEP-77](/keps/77-dynamically-sized-jobs))_: an admitted slice's counts can only be
    lowered in place; raising one needs a replacement slice. An elastic job lowers its counts, and
    releases the quota, as soon as it scales down.
  - _Proposed_: during a rollout, native mode keeps the quota the Deployment will need again,
    because the Deployment controller shrinks the old ReplicaSet and grows the new one in separate
    steps. So when Pods go away, the slice doesn't lower its counts right away. It keeps quota for
    up to this many replicas, and releases only what is above it:

    | Strategy | During a rollout | Otherwise |
    |---|---|---|
    | `RollingUpdate` | `spec.replicas` + `maxSurge` | `spec.replicas` |
    | `Recreate` | `spec.replicas` | `spec.replicas` |

    For example, a Deployment with 4 replicas and `maxSurge: 1` can keep quota for 5 replicas
    during a `RollingUpdate`. If the user scales it to 3 in the middle of the rollout, the limit
    drops to 4 (3 + 1), and Kueue lowers the slice's count to 4 once the extra Pod is gone. When
    the rollout ends, the limit drops to 3.

  - _When a rollout is considered in progress_: when the Deployment isn't paused and any of these
    holds:
    - `status.observedGeneration` is below `metadata.generation`;
    - `status.updatedReplicas` is below `spec.replicas`;
    - `status.replicas` is above `status.updatedReplicas`.

    Under MultiKueue, the management copy reads these from the worker (see
    [MultiKueue](#multikueue)).
- A rollout that only changes the image, environment or annotations keeps the same shape, so the
  Workload doesn't change apart from any surge replicas. With `Recreate`, the new Pods take the
  slots the old Pods held, so the rollout needs no admission. Rollouts that change the shape are
  described in [Rollouts that change the shape](#rollouts-that-change-the-shape).
- A Workload allows at most 18 PodSets. This is the number of live shapes, normally one or two; a
  rollout started before the previous one finished can leave three or more. A PodSet is dropped by
  the next slice once it has no replicas and no Pods that hold quota, except the last one: a
  Workload needs at least one PodSet, so at `spec.replicas: 0` the slice keeps one PodSet, for the
  shape of the Deployment's current template, with count 0. If a nineteenth PodSet would be
  needed, its Pods stay gated until an older PodSet is dropped, and Kueue records a `Warning`
  event with reason `PodSetLimitReached` on the Deployment and on its Workload. The message names
  the ReplicaSet whose Pods are gated, for example: "2 Pods of ReplicaSet web-7d9f8 are gated:
  Workload web already has 18 PodSets, the maximum. They will start when an older ReplicaSet has
  no running Pods."

How Deployment changes map onto the Workload:

| Deployment change | Effect on the Workload |
|---|---|
| Replicas up | Replacement slice for the extra replicas |
| Replicas down (`spec.replicas`) | Count lowered in place once the extra Pods are gone, also during a rollout |
| Rollout, same shape | No change, apart from a slice for any surge Pods |
| Rollout, new shape | Replacement slice with a PodSet for the new shape; the old shape's PodSet shrinks |
| Rollback | If the old shape's PodSet is still in the slice, it grows again under its name; if a later slice already dropped it, the old shape comes back as a new PodSet with a new name |
| Priority | WorkloadPriorityClass label: applies to the live slices with no Pod rollout. Kubernetes PriorityClass: rolls out the Pods and applies from the next slice (see [Deployment and Pod changes](#deployment-and-pod-changes)) |
| Queue label | Before quota is reserved, the Workload moves to the new queue; after, the change is rejected (see [Deployment and Pod changes](#deployment-and-pod-changes)) |
| Labels, annotations, rollout strategy | No effect |

### Rollouts that change the shape

During a rollout that changes the shape, each new replacement slice has two PodSets: the old shape,
whose count goes down to zero, and the new shape, whose count goes up. Each step that grows the
new shape is a replacement slice, because an admitted count can't be raised. For example, 4
replicas changing their CPU request from 500m to 600m, with `maxSurge: 0` and
`maxUnavailable: 1`:

| Step | Slice | PodSets | Quota asked for |
|---|---|---|---|
| Before the rollout | Slice 1 | `old`: 4 | |
| 1st old Pod replaced | Slice 2 replaces slice 1 | `old`: 3, `new`: 1 | net +100m |
| 2nd old Pod replaced | Slice 3 replaces slice 2 | `old`: 2, `new`: 2 | net +100m |
| ... | ... | ... | ... |
| Last old Pod replaced | Slice 5 replaces slice 4 | `old`: 0, `new`: 4 | net +100m |

With `maxSurge: 1` and `maxUnavailable: 0`, the Deployment controller first adds a new Pod, then
removes an old one once the new Pod is available. The slice keeps up to `spec.replicas` plus
`maxSurge` of its admitted quota during the rollout, so the quota an old Pod frees stays with the
Deployment until the next new Pod needs it:

| Step | Slice | PodSets | Quota asked for |
|---|---|---|---|
| Before the rollout | Slice 1 | `old`: 4 | |
| Surge Pod created | Slice 2 replaces slice 1 | `old`: 4, `new`: 1 | +600m |
| 1st old Pod removed | Slice 2, unchanged | `old`: 4, `new`: 1 | none: the old Pod's quota is kept |
| 2nd new Pod created | Slice 3 replaces slice 2 | `old`: 3, `new`: 2 | net +100m |
| ... | ... | ... | ... |
| 4th new Pod created | Slice 5 replaces slice 4 | `old`: 1, `new`: 4 | net +100m |
| Last old Pod removed | Slice 5, lowered in place | `old`: 0, `new`: 4 | releases 500m, the surge |

Over the rollout, the Deployment asks for 900m and gives back 500m, a net 400m: the extra 100m
for each of the 4 replicas.

With `Recreate`, the Deployment controller scales the old ReplicaSet to 0 and creates the new one
only once the old Pods are gone. The slice keeps the old shape's quota throughout, so the new shape
asks only for the net increase:

| Step | Slice | PodSets | Quota asked for |
|---|---|---|---|
| Before the rollout | Slice 1 | `old`: 4 | |
| Old Pods terminating, then gone | Slice 1, unchanged | `old`: 4 | none |
| New ReplicaSet created | Slice 2 replaces slice 1 | `old`: 0, `new`: 4 | net +400m |

Releasing the quota in between would send every `Recreate` rollout back through admission.
Keeping it leaves quota idle only until the new Pods are created, or, if the new shape doesn't
fit, until it does. With the same shape there is no new slice: the new Pods take `old`'s 4 slots.

- The old shape is shrunk in the same replacement slice that grows the new one, not in place, so
  the quota it frees is credited to the new shape. The old shape's count follows its ReplicaSets
  but never goes below the quota its terminating Pods still hold. Once it reaches zero, the slice
  keeps it at count 0, for the same reason, and the next replacement slice leaves it out. If that
  shape comes back before then (for example, a rollback), the next slice grows it again under the
  same name.
- The new shape's PodSet is assigned a flavor as described in
  [Changes required in Kueue core](#changes-required-in-kueue-core).
- **One shrinkable PodSet.** KEP-975 Alpha shrinks at most one PodSet per Workload, and evicts a
  Workload whole if more than one PodSet is above its `minRetainedCount`. So when more than one
  PodSet has Pods:
  - only the PodSet with the most Pods (the older one on a tie) is shrinkable;
  - every other PodSet's `minRetainedCount` is its count;
  - the shrinkable PodSet's `minRetainedCount` is N minus the others' counts, at least 0, where N
    is the Deployment's [floor](#partial-preemption);
  - no `minRetainedCount` is above its PodSet's count, since a minimum at the count already means
    the PodSet isn't shrunk.

  The integration recomputes these for each new slice and whenever it lowers counts in place, so
  they always add up to at least N. For example, with N = 4 and `old: 3, new: 2`, `old` keeps 2;
  if `new` is lowered to 1, `old`'s `minRetainedCount` rises to 3 in the same update. The
  shrinkable PodSet changes only with a new slice, and counts aren't lowered in place during a
  partial preemption. Picking the PodSet with the most Pods frees the most, but late in a rollout
  that is the new shape, so a preemption then removes new-version Pods and sets the rollout back
  until quota frees up. This workaround goes once KEP-975 supports several shrinkable PodSets, a
  Beta criterion.
- **After a completed shrink.** Once partial preemption has lowered a PodSet's admitted count to
  its `retainedCount`, that `retainedCount` stays in the admission status, and KEP-975 rejects a
  `minRetainedCount` above it. The cap above keeps every `minRetainedCount` at or below the count,
  which then equals the `retainedCount`. For example, with N = 4, `old` shrunk to 2 and `new` at 2,
  lowering `new` to 1 sets `old`'s `minRetainedCount` to 2, its count, rather than 3. The
  Deployment then has 3 replicas, below N, because the user scaled it down.

### Releasing Pods and admission-time Pod changes

- PodSet names depend on the slice, so a Pod gets its PodSet label when it is released, not when
  it is created. The elastic-job ungater matches the Pod's ReplicaSet against the slice's PodSets,
  by its template's shape (see [Workload and PodSet model](#workload-and-podset-model)), and
  stamps the label together with the admission-time changes. A Pod whose ReplicaSet is gone,
  or whose shape isn't in the slice, stays gated. The ungater releases up to the admitted count
  per PodSet, preferring Pods of the newest ReplicaSet so that a rollout moves forward.

### Readiness

- **When a Deployment is considered ready:** The Deployment integration sets the Workload's `PodsReady`
  condition to `True` once the Deployment has the availability its rollout strategy promises,
  not once every Pod is ready. Counting every Pod would turn a stuck or crash-looping rollout
  into an eviction under `waitForPodsReady` (see
  [Notes/Constraints/Caveats](#notesconstraintscaveats)).
  - Let R be the smallest of `spec.replicas`, the admitted count and, while a partial preemption
    is pending, its `retainedCount`. This is the cap KEP-975 uses.
  - `PodsReady` is `True` when R is 0, for example when the Deployment is scaled to zero.
    Otherwise it is `True` with at least `max(1, R - maxUnavailable)` ready Pods for a
    `RollingUpdate`, and all R for `Recreate`.
  - A percentage `maxUnavailable` is resolved against R and rounded down, the same rounding the
    Deployment controller uses.

  This is the not-ready budget of
  [KEP-15423](/keps/15423-wait-for-pods-ready-max-not-ready), with the budget taken from
  `maxUnavailable`. Honouring KEP-15423's annotation to override it is a Beta criterion.

  For example, with 4 replicas, `maxUnavailable: 1` and a shrink target of 2, one ready Pod is
  enough. So a rollout whose new Pods crash-loop within `maxUnavailable` keeps `PodsReady=True`,
  a shrink alone doesn't start the recovery timeout, and a Deployment with no ready Pods still
  times out.
- **Readiness carried over for partial preemption:** a new Workload condition, `ReachedPodsReady`,
  is set when a slice first reaches `PodsReady`, and copied to a replacement slice when it is
  admitted. Partial preemption treats a slice with it as ready, which closes the window in
  [Risks and Mitigations](#risks-and-mitigations). Kueue clears it when the Workload loses its
  quota reservation, so a re-admitted Deployment isn't shrunk before its Pods are ready again.
  `PodsReady` itself isn't copied, since `waitForPodsReady` reads it; each slice sets its own from
  its Pods.
- **`Recreate` rollouts and `recoveryTimeout`:** A Deployment has no ready Pods during a `Recreate`
  rollout, so it is subject to `waitForPodsReady.recoveryTimeout`, which defaults to `timeout` (30
  minutes by default). The replacement slice of a rollout step carries over `ReachedPodsReady`, 
  so it is held to `recoveryTimeout` counted from when the Deployment lost readiness, not
  to a fresh `timeout`. A rollout that takes longer, for example while the new shape waits for
  quota, evicts the Deployment. See [open question 5](#open-questions).


### Changes required in Kueue core

Native mode needs these changes in Kueue core:

- **Replacement slices that add or remove PodSets:** Today a replacement slice is created only when
  the job's PodSets have the same names as the active slice's. Any other change is treated as
  incompatible, and the job falls back to the path that stops it and recreates its Workload. This
  KEP allows a replacement slice to add a PodSet, and to drop a PodSet whose count is already
  zero. A slice that has no quota reserved yet takes the new PodSets in place,
  and a pending replacement slice is withdrawn when the quota-reserved slice can already cover
  the Deployment's counts. In flavor assignment:
  - A new PodSet, such as a new shape, can be placed on any flavor. Today it tries the
    ClusterQueue's flavors in order, as a new Workload does. Native mode will try the flavors
    the Deployment already uses first, so a rollout that changes the shape stays on the
    Deployment's flavor unless the new shape doesn't fit or match there.
  - A PodSet that is also in the replaced slice stays on its flavor.
  - Quota freed by a PodSet that shrinks counts toward a PodSet that grows in the same slice,
    on the same flavor. So a rollout that stays on one flavor asks only for the net increase.

  Elastic RayServices need the same change for zero-downtime upgrades
  ([#17587](https://github.com/kubernetes-sigs/kueue/issues/17587)), so the change is designed once
  for both.
- **Fixes to existing Workload Slice, quota and MultiKueue code:** Native mode depends on bug
  fixes that are independent of it and can merge first
  ([main...mimowo:kueue:deployment-cleanups](https://github.com/kubernetes-sigs/kueue/compare/main...mimowo:kueue:deployment-cleanups)).
- **Floors updated with lowered counts:** Workload validation already lets an elastic Workload
  lower `minCount` in place on scale-down. This KEP also lets `minRetainedCount` change on a
  quota-reserved slice, but only in an update that lowers a count, and never above the PodSet's
  count or a completed shrink's `retainedCount`. This amends KEP-975, which rejects any change to
  `minRetainedCount`.
- **Slice names:** Today a slice's name comes from the job's name and `metadata.generation`. A
  Deployment's generation doesn't change between the steps of one rollout, and replaced slices
  aren't deleted, so a second slice in the same rollout would hit a name conflict. To avoid this,
  native mode also adds the UID of the slice being replaced to the name.
- **Ungating order:** When more Pods are gated than the slice admits, the elastic-job ungater
  will release the newest ReplicaSet's Pods first, so that a rollout moves forward. Today it orders
  them by topology rank or by name.
- **PDB-aware victim selection:** Today the scheduler doesn't consider PodDisruptionBudgets. In
  native mode, it reads the Workload's new `status.podDisruptionBudgets` field, which the
  Deployment integration keeps up to date, to limit the shrink pass, the whole-eviction pass, and
  KEP-975's fallback to the whole-eviction planner (see [Choosing victims](#choosing-victims) and
  [API](#api)). The scheduler itself never reads PDBs or Pods.
  [KEP-5273](https://github.com/kubernetes-sigs/kueue/pull/18930), PDB-aware victim selection for
  Pod-based Deployments, needs the same input, so the field is designed to serve both.

### Deployment and Pod changes

- **Deployment webhook.** Today the Deployment webhook copies the queue-name and priority-class
  labels into the Deployment's Pod template, because the Pod integration reads them from each Pod.
  In native mode it copies neither: the Workload reads the queue name and the priority from the
  Deployment's own labels, so changing them doesn't roll out the Pods. Instead, the webhook stamps
  the `kueue.x-k8s.io/elastic-deployment-pod` annotation on the Pod template, so that the Pod
  webhook can recognise the Deployment's Pods (see [Handling](#handling)). 
  - Users don't own this annotation. On every update, the webhook copies it from the old
    Deployment's template into the new one, so a template replacement such as `kubectl apply` or
    `kubectl replace` can't drop it, and it never adds it to a Deployment created without it.
  - The webhook doesn't set the `kueue.x-k8s.io/managed` label or the
    `kueue.x-k8s.io/pod-suspending-parent` annotation that it sets today: they send a Pod down the
    Pod integration's per-Pod path, and the marker annotation replaces them. The Workload reads
    `kueue.x-k8s.io/wait-for-pods-ready` from the Deployment's metadata, so the webhook doesn't copy
    it into the template either.
- **Queue changes.** Other elastic jobs can change queue only while suspended, when they hold no
  quota. A Deployment is never suspended, and today's Deployment webhook lets its queue change at
  any time. In native mode, the Workload moves to the new queue as long as no slice has quota
  reserved. After that, the Deployment webhook rejects a queue change: the scheduler looks for
  the slice a replacement replaces only in the ClusterQueue it is scheduling, so a replacement in
  the new queue would ask for the Deployment's full quota while the old slice keeps its quota in
  the old one. See [open question 1](#open-questions).
- **Priority changes.** A WorkloadPriorityClass name stays mutable after quota is reserved, and
  elastic jobs already apply a label change to their live slices, so a change takes effect
  immediately, with no Pod rollout. Adding a class to a Workload that has none waits for the next
  slice ([KEP-973](/keps/973-workload-priority)). A Kubernetes PriorityClass is set in the Pod
  template, so changing it rolls out the Pods and applies from the next slice.
- **ReplicaSets are never edited.** Other integrations apply admission results by writing them into
  the job's Pod template. That doesn't work for ReplicaSets: the Deployment controller finds its
  current ReplicaSet by comparing the ReplicaSets' templates with the Deployment's, so an edited
  template makes it create another ReplicaSet. Admission results are therefore applied to each Pod
  instead (below).
- **Pod webhook.** When a Pod of a native-mode Deployment is created, the existing Kueue Pod webhook
  adds the elastic-job scheduling gate and stamps the Pod with its Workload slice name
  (`kueue.x-k8s.io/workload-slice-name`). The slice name is derived from the Deployment's name and
  UID, so it is known before any slice exists, and the elastic-job ungater finds a slice's Pods
  through it. The Pod gets its PodSet label (`kueue.x-k8s.io/podset`) when the ungater releases it
  (see [Releasing Pods](#releasing-pods-and-admission-time-pod-changes)). Neither the Deployment
  nor the ReplicaSet template carries them, since ReplicaSets are never edited.
- **Admission-time Pod changes.** When Kueue admits a Workload, each PodSet is assigned a flavor,
  and the flavor's node labels and tolerations must reach the Pods so that they run on that
  flavor's nodes. Since the ReplicaSet template can't carry them, the elastic-job ungater will
  apply them to each Pod before it removes the gate. Today it applies only the node selectors and
  annotations from admission checks, not the assigned flavor's settings; this KEP adds the
  flavor's node labels and tolerations. The Pod integration already applies flavor settings per
  Pod.
- **Reconciler.** The Deployment integration gains a real reconciler in place of today's no-op
  one. It watches the Deployment, its ReplicaSets and its Pods, and loads them together on each
  reconcile. Deployments can't be suspended, so Pods wait behind the scheduling gate instead.
  Under MultiKueue, the webhook creates the management copy paused (see
  [MultiKueue](#multikueue)).
- **Pod integration.** It skips Pods that carry the `kueue.x-k8s.io/elastic-deployment-pod`
  annotation, which only the Pods of native-mode Deployments have. Pods of other Deployments keep
  one Workload each.

### Opt-in

Native mode needs two things:

- The Kueue admin enables the `ElasticDeployments` feature gate (Alpha, off by default). It
  requires `ElasticJobsViaWorkloadSlices` (Beta, on by default since v0.18) and `PartialPreemption`
  (Alpha since v0.21, off by default). Kueue declares these as feature gate dependencies, like
  other gates that build on another, so it doesn't start with `ElasticDeployments` on and either
  of them off.
- Each Deployment opts in with the `kueue.x-k8s.io/elastic-job: "true"` annotation. Deployments
  without it keep using the Pod-based integration.

Every native-mode Deployment uses partial preemption, so it needs no
`kueue.x-k8s.io/partial-preemption` annotation. A replica floor is optional, and is 0 when unset,
so Kueue takes only the Pods a preemptor needs (see [Partial Preemption](#partial-preemption)).

#### API

Native mode adds no new fields on the Deployment. It uses these annotations on the Deployment's
metadata:

| Annotation | Values | Meaning |
|---|---|---|
| `kueue.x-k8s.io/elastic-job` | `"true"` | Opts the Deployment into native mode |
| `kueue.x-k8s.io/podset-partial-preemption-min-retained-count` | non-negative integer | Optional. The Deployment's floor, 0 when unset (see [Partial Preemption](#partial-preemption)) |

Kueue also sets these annotations itself; users don't set them:

| Annotation | Set on | Meaning |
|---|---|---|
| `kueue.x-k8s.io/elastic-deployment-pod` | The Deployment's Pod template, only when the Deployment is created in native mode | Lets the Pod webhook recognise the Pods of a native-mode Deployment, and records that the Deployment was created in native mode (see [Handling](#handling)) |
| `kueue.x-k8s.io/multikueue-worker-status` | The Deployment, on the management cluster | Replica counts of the worker cluster's copy, as JSON (see [MultiKueue](#multikueue)) |
| `kueue.x-k8s.io/podset-last-ordinal` | Each Workload slice | The highest PodSet number assigned in the slice chain (see [Workload and PodSet model](#workload-and-podset-model)) |

Kueue also adds the `ReachedPodsReady` Workload condition, which partial preemption reads (see
[Readiness](#readiness)).

Native mode adds one Workload status field, which the Deployment integration sets and the
scheduler reads to choose victims (see [Choosing victims](#choosing-victims)):

```go
type WorkloadStatus struct {
	// ...

	// podDisruptionBudgets reports the PodDisruptionBudgets that limit how many of the
	// Workload's Pods Kueue can evict now. The job integration sets it, and the scheduler
	// reads it when it chooses preemption victims. It is set for the Workload of a
	// native-mode Deployment while the PartialPreemption gate is on. When unset, a
	// PodDisruptionBudget doesn't limit how many of the Workload's Pods Kueue evicts.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	PodDisruptionBudgets []WorkloadPodDisruptionBudget `json:"podDisruptionBudgets,omitempty"`

	// unevictablePods is the number of the Workload's quota-holding Pods that the
	// Eviction API refuses whatever the budget, for example because more than one
	// PodDisruptionBudget selects them. Kueue doesn't count them as freeable.
	// It is set only together with podDisruptionBudgets.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UnevictablePods *int32 `json:"unevictablePods,omitempty"`
}

type WorkloadPodDisruptionBudget struct {
	// name is the name of a PodDisruptionBudget, in the Workload's namespace, that
	// selects some of the Workload's Pods. The scheduler charges evictions from all
	// Workloads that report the same name against one budget.
	// +required
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// disruptionsAllowed is the PodDisruptionBudget's status.disruptionsAllowed when
	// the job integration last observed it.
	// +required
	// +kubebuilder:validation:Minimum=0
	DisruptionsAllowed int32 `json:"disruptionsAllowed"`

	// pods is the number of the Workload's quota-holding Pods that this
	// PodDisruptionBudget selects and that use up its budget when evicted. Pods in phase
	// Pending or terminating, and unready Pods the budget's unhealthyPodEvictionPolicy lets
	// go, aren't counted.
	// +required
	// +kubebuilder:validation:Minimum=0
	Pods int32 `json:"pods"`
}
```

Quota-holding Pods that no reported PDB counts are freeable without a limit. The field is in
status, so only kueue-controller-manager, which can write Workload status, sets it.

#### Validation

Kueue's Deployment webhook will:

- reject a new Deployment with `kueue.x-k8s.io/elastic-job` while the `ElasticDeployments` gate is
  off (see [Handling](#handling));
- reject adding or removing `kueue.x-k8s.io/elastic-job` on an existing Deployment;
- reject `kueue.x-k8s.io/partial-preemption: "false"` on a native-mode Deployment, since native mode
  always uses partial preemption; `"true"` is accepted and has no effect;
- reject changing the queue name once the Deployment's Workload has quota reserved (see
  [Deployment and Pod changes](#deployment-and-pod-changes));
- reject a floor that isn't a non-negative integer, as KEP-975 does. The floor can change, and the
  change applies from the next slice. A floor above `spec.replicas` is allowed, so that scaling
  down isn't blocked, and means partial preemption keeps every replica;
- reject `kueue.x-k8s.io/elastic-job-scale-up-strategy: "partial"`, since partial scale-up isn't
  supported in native mode in Alpha;
- reject the KEP-975 annotations on the Pod template (see
  [Partial Preemption](#partial-preemption));
- for Deployments in a MultiKueue queue, the rules in [MultiKueue](#multikueue).

#### Handling

- **Existing Deployments.** Native mode applies only to Deployments created with the
  `elastic-job` annotation while the gate is enabled. A Deployment that already has the
  annotation when the gate is turned on, for example one created under an older Kueue version
  that ignored it, stays on the Pod-based integration, because its Pods already have per-Pod
  Workloads. Migrating between modes is left to the separate KEP named in [Non-Goals](#non-goals).
- **Turning the gate off.** As [KEP-77](/keps/77-dynamically-sized-jobs) does for
  SparkApplications, the `ElasticDeployments` gate is checked only when a Deployment is created.
  With the gate off, Kueue rejects new Deployments with the `elastic-job` annotation, and existing
  native-mode Deployments keep working in native mode until they're deleted.
- **Turning `PartialPreemption` off.** Kueue doesn't start with `PartialPreemption` off while
  `ElasticDeployments` is on, so an admin turns both off, and the rule above applies. Existing
  native-mode Deployments then keep running, but Kueue no longer shrinks them, as KEP-975 does
  with its gate off: the integration clears `status.podDisruptionBudgets`, the scheduler ignores
  any value left, and preemption evicts the Deployment whole and deletes its Pods. Other evictions
  delete the Pods too.

### Preemption

#### Evicting Pods

Today, Kueue uses the Eviction API only when partial preemption (KEP-975) shrinks a Workload. When
it evicts a Workload whole, the job is stopped and its Pods are deleted, so PodDisruptionBudgets
don't apply. Kueue core decides that a Workload is evicted, and the integration decides how its
Pods are removed, so this KEP doesn't change those eviction paths in Kueue core.

In native mode, how the Deployment integration removes Pods depends on why Kueue evicts the
Workload:

| Why Kueue removes the Pods | How | PDB checked |
|---|---|---|
| Preemption, whether Kueue shrinks the Workload or evicts it whole | Eviction API | Yes |
| An admission check becomes `Rejected` (which also deactivates the Workload) or `Retry` (which requeues it) | Eviction API | Yes |
| A `waitForPodsReady` timeout | Eviction API | Yes |
| Kueue reclaims quota the Deployment's ClusterQueue borrowed in the cohort | Delete | No |
| The ClusterQueue or LocalQueue has `stopPolicy: HoldAndDrain` | Delete | No |
| A user deactivates the Workload (`spec.active: false`) | Delete | No |
| Any eviction, on the worker, of a Deployment dispatched by MultiKueue | Delete | No |

The reclaim, `HoldAndDrain` and deactivation rows delete the Pods so that a PDB can't keep borrowed
quota or block an admin; the last row is explained in [MultiKueue](#multikueue). While a PDB refuses
an eviction, the Pod keeps running and the Workload keeps its quota; for preemption, this keeps the
preemptor pending, as in KEP-975's request/release model.

Kueue's own deactivations, after a rejected admission check or when `waitForPodsReady` requeues
reach their limit, still go through the Eviction API. The `Evicted` condition's reason tells them
apart: `Deactivated` for a user's deactivation, and `Deactivated` followed by the cause for Kueue's
own, for example `DeactivatedDueToAdmissionCheck`.

The integration chooses how to remove the Pods from the current state each time it retries, not
from the reason recorded when the Workload was evicted. So a `HoldAndDrain` or a user's
deactivation that comes after an eviction a PDB is refusing switches the remaining Pods to
deletion, even though Kueue doesn't rewrite the `Evicted` reason.

While a PDB refuses an eviction, the Workload shows what Kueue shows today for any eviction whose
job is still active: `Evicted` is `True`, and the Workload keeps its quota until the job is no
longer active. A native-mode Deployment is active while any of its Pods is running. Kueue retries
the refused evictions and records an event on the Workload and on the Deployment that names the
PDB and the number of Pods it refused.

#### Choosing victims

A victim whose PDB refuses its evictions never frees its quota, so Kueue takes a native-mode
Deployment's PDBs into account when it chooses victims. It doesn't when it reclaims the
Deployment's borrowed quota (see [Evicting Pods](#evicting-pods)).

The scheduler doesn't read PDBs or Pods. The Deployment integration reports each PDB's
`status.disruptionsAllowed`, the number of Pods that can be evicted right now, in the Workload's
`status.podDisruptionBudgets` (see [API](#api)), and the scheduler reads that field. Any
integration that sets the field gets the same victim selection.

| Deployment | Shrink pass | Whole-eviction pass |
|---|---|---|
| No floor, no PDB | Down to 0 if the preemptor needs it | Not needed: the shrink pass can already free everything |
| Floor, no PDB | Down to its floor | Candidate |
| With a PDB | Down to whichever keeps more: the floor or the PDB | Candidate only if its PDBs let all its Pods go |

A Deployment shrunk to 0 holds no quota. Its Workload stays admitted with a count of 0, and the
replicas come back through a scale-up slice when quota frees up. A Deployment evicted whole goes
back through admission instead. Only a PDB that keeps a Pod available stops preemption from taking
every replica.

For a Deployment with a PDB:

- **Shrink pass.** The floor is the fewest replicas the owner accepts, fixed on the Workload, and
  0 when unset. `disruptionsAllowed` is how many Pods can go right now. Kueue frees at most the
  smaller of `count - minRetainedCount` and what the PDBs allow. For example, with 4 replicas, a
  floor of 2 and `minAvailable: 3`, Kueue shrinks by 1; with a floor of 3 and `minAvailable: 1`,
  also by 1; with no floor and `minAvailable: 2`, by up to 2.
- **Whole-eviction pass.** Only a PDB that keeps no Pod available, such as `minAvailable: 0`, lets
  all Pods go. So a Deployment whose PDB keeps a Pod available is never evicted whole, also when
  it is at its floor, and also in KEP-975's fallback to the whole-eviction planner.

When the candidates free enough quota, fill-back ([KEP-975](/keps/975-partial-preemption)) raises
each shrink target to the largest count that still lets the preemptor fit, so Kueue takes only the
Pods it needs, as the Pod-based integration does today. If they can't free enough together, Kueue
doesn't preempt, and the preemptor stays pending.

Details:

- `disruptionsAllowed` can drop after Kueue decides, for example during a concurrent node drain or
  right after a user edits the PDB, and the reported value can lag the PDB by one reconcile. A refused eviction is then handled as
  described in [Evicting Pods](#evicting-pods). If this happens during a whole eviction, for
  example because a user edits the PDB or a second PDB starts selecting the Pods, some Pods can be
  evicted while the rest are refused. The Workload keeps its quota, and its gated replacements
  can't restore the budget. The Beta timeout covers this case (see [Graduation Criteria](#beta)).
- One PDB can select the Pods of several Deployments. Each Workload reports the PDB by name, so
  within one preemption the scheduler charges the evictions from all of them against that PDB's
  budget once.
- The Eviction API rejects a Pod that more than one PDB selects with an error, not a retryable
  refusal, so the integration reports such Pods as unevictable and Kueue doesn't count them as
  freeable.
- Some Pods can be evicted without using up the budget, and the integration doesn't count them
  against it: Pods in phase `Pending` or already terminating, and unready Pods when the PDB's
  `unhealthyPodEvictionPolicy` is `AlwaysAllow` or, with the default `IfHealthyBudget`, while the
  PDB has its desired number of healthy Pods and that number is above 0. For a policy it doesn't
  recognise, the integration counts unready Pods against the budget. `unhealthyPodEvictionPolicy`
  is GA in every Kubernetes version Kueue supports.
- Kueue can already create evictions; it will also need permission to list and watch
  PodDisruptionBudgets.
- [KEP-5273](https://github.com/kubernetes-sigs/kueue/pull/18930) proposes best-effort PDB-aware
  victim selection for Pod-based Deployments. Native mode's PDB handling is stricter: it doesn't
  start a preemption the budget can't satisfy. If both merge, victim selection uses one PDB
  accounting for both modes, and each mode keeps its own rule for Pods it can't evict.

#### Choosing which Pods to evict

When partial preemption shrinks a PodSet, the integration picks the Pods to evict from the same set
victim selection counted as freeable: Pods that hold quota and that their PDBs allow evicting now
(see [Choosing victims](#choosing-victims)). Within that set, it picks them the way the
ReplicaSet controller does when it scales down: unscheduled, pending and unready Pods first,
honouring `controller.kubernetes.io/pod-deletion-cost`. A PodSet can hold Pods of more than one
ReplicaSet; among ready Pods, those of older ReplicaSets are picked first, so the new version's
ready Pods keep running. So if a PDB covers only the older ReplicaSet and has no budget left, the
newer ReplicaSet's Pods are evicted rather than the protected ones.

### Partial Preemption

Every native-mode Deployment uses partial preemption, without the
`kueue.x-k8s.io/partial-preemption` annotation that KEP-975 needs for other jobs. A Deployment can
set a floor with `kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "N"`, the number of
replicas partial preemption keeps for the whole Deployment. The annotation is set on the
Deployment's metadata rather than its Pod template, so that changing it doesn't trigger a rollout.

This amends [KEP-975](/keps/975-partial-preemption) for native-mode Deployments in three ways:

- the opt-in comes with native mode, not from the `partial-preemption` annotation;
- a missing floor means 0, so Kueue may shrink the Deployment as far as the preemptor needs. In
  KEP-975, a missing minimum means the PodSet isn't shrunk;
- the floor is Deployment-wide and set on the Deployment's metadata. In KEP-975, it is set on the
  Pod template and applies to one PodSet. Kueue's Deployment webhook rejects the KEP-975
  annotations on the Pod template of a native-mode Deployment.

The integration splits the floor N into each PodSet's `minRetainedCount`, which is what partial
preemption enforces: with one PodSet it is N, and with more, see
[Rollouts that change the shape](#rollouts-that-change-the-shape). A change of N applies from the
next slice.

### MultiKueue

A native-mode Deployment in a ClusterQueue with a MultiKueue admission check runs on one worker
cluster, whose Deployment controller runs its rollouts.

- **The management copy is paused.** The Deployment webhook creates the Deployment with
  `spec.paused: true`. A Deployment created paused has no ReplicaSets or Pods, so the management
  cluster runs none of its Pods, and its Workload is built from the Deployment's spec. While the
  Deployment uses a MultiKueue queue, the webhook rejects unpausing it. It also rejects moving a
  running Deployment into a MultiKueue queue, since it has to be recreated paused, and moving a
  paused one out unless the same update unpauses it. So users can't pause a rollout with
  `kubectl rollout pause`.
- **The worker copy follows the admitted slices.** The MultiKueue adapter creates an unpaused copy
  on the worker. It carries the management Deployment's UID, so the worker's Pods get the same
  slice-chain name. The worker copy's replicas are capped at the admitted count until a slice
  covers the Deployment's full spec. A change that keeps the shape, such as an image change, is
  synced right away; a change of shape is synced only once a slice with that shape is admitted.
  The adapter never points the worker copy back at an older slice of the chain.
- **The chain stays on one worker.** Scale-ups and rollouts are new slices of the same chain and
  are dispatched to the worker that runs it. A scale-up that doesn't fit there waits, even if
  another worker has room.
- **Readiness and rollout progress come from the worker.** The management cluster's Deployment
  controller owns the Deployment's status and overwrites it even while paused, so the adapter
  copies the worker's replica counts, `metadata.generation` and `status.observedGeneration` into
  the `kueue.x-k8s.io/multikueue-worker-status` annotation. It writes it through the status
  subresource, which doesn't change `metadata.generation`. The management cluster reads readiness
  and whether a rollout is in progress from it, and the adapter removes it once no worker runs the
  Deployment.
- **Worker status is tied to what the worker runs.** The worker's own generations only say that the
  worker observed its own spec, which can still be an older template while the management cluster
  waits to admit a new shape. So the annotation also records the worker Deployment's UID, the name
  of the slice whose template and replica count the adapter last applied there, and the worker's
  `spec.replicas`. The management cluster treats a rollout as complete only when that slice is the
  current one and the worker reports it done; a record from another UID is ignored.
- **Slices share one remote object.** The slices of a chain share the worker's Deployment, so
  MultiKueue doesn't delete it while another slice of the chain still runs there, and it removes
  the worker's copies of replaced slices that were never admitted.
- **Preemption.** In Alpha, a Deployment that MultiKueue dispatches is preempted whole, and
  neither its floor nor its PDBs apply. On the manager, an eviction deletes the worker's copy. On
  the worker, KEP-975 Alpha evicts a dispatched Workload whole. A PDB on the manager selects no
  Pods, and MultiKueue doesn't copy PDBs to workers. So Stories 2 and 3 don't hold under
  MultiKueue in Alpha; Stories 1 and 4 do. The integration doesn't set
  `status.podDisruptionBudgets` for a dispatched Workload, and on the worker it deletes a
  dispatched Deployment's Pods instead of evicting them, so a PDB there can't refuse an eviction
  that the worker's scheduler didn't account for.

See open questions [2 to 4 and 6](#open-questions).

### Workload-Aware Scheduling

[KEP-6276](https://github.com/kubernetes/enhancements/tree/master/keps/sig-apps/6276-integrate-workload-with-deployment)
adds a `spec.scheduling` field to Deployments for gang scheduling, topology constraints and shared
resource claims. Kubernetes then creates one `Workload` per Deployment and one `PodGroup` per
ReplicaSet. In its Alpha, a gang requires the `Recreate` strategy, so a gang Deployment has at most
one ReplicaSet with Pods, and that ReplicaSet's PodGroup is the gang.

Native mode in Alpha treats gang Deployments like any other Deployment. Its Workload corresponds
to the WAS Workload and its one live PodSet to the live PodGroup. Whether that mapping holds in
general is still open (#14201), but nothing in Alpha depends on it. Two caveats:

- Kueue doesn't check the partial-preemption floor against the gang's `minCount`. Users should set
  the floor to at least `minCount`, or a shrink can leave fewer Pods than the gang needs.
- Claims in `spec.scheduling.resourceClaims` aren't in the Pod template, so Kueue doesn't charge
  quota for them.

Deferred to Beta, together with KEP-6276's Beta; both need native mode to read `spec.scheduling`:

- Gangs with `RollingUpdate`, where two revisions overlap and each needs its own PodSet so that
  each gang is admitted as a whole.
- Charging quota for `spec.scheduling.resourceClaims`, one set per PodGroup.

### Interactions with other features

| Feature (gate) | Maturity | Effect on native mode |
|---|---|---|
| Workload Slices (`ElasticJobsViaWorkloadSlices`) | Beta, on by default | Required: native mode builds on slices |
| Partial preemption (`PartialPreemption`) | Alpha, off by default | Required: every native-mode Deployment uses partial preemption. With the gate turned off, existing native-mode Deployments are evicted whole and their Pods deleted (see [Handling](#handling)). Alpha shrinks at most one PodSet per Workload, and never one with a topology assignment ([#20004](https://github.com/kubernetes-sigs/kueue/issues/20004)) |
| Partial scale-up (`ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp`) | Alpha, off by default | Not supported in native mode yet (see [Future Work](#future-work)) |
| `waitForPodsReady` | On by default since v0.19 | Evicts a Workload whole if it isn't ready in time; a native-mode Deployment is ready once it has the availability its rollout strategy promises (see [Readiness](#readiness)) |
| Not-ready budget for Pod groups (`WaitForPodsReadyMaxNotReady`, [KEP-15423](/keps/15423-wait-for-pods-ready-max-not-ready)) | Alpha, off by default | Not used in Alpha: native mode takes its not-ready budget from `maxUnavailable`. Honouring KEP-15423's annotation is a Beta criterion |
| Topology Aware Scheduling with slices (`ElasticJobsViaWorkloadSlicesWithTAS`) | Alpha, off by default | Elastic Workloads support only unconstrained topology |
| ProvisioningRequest admission checks with slices (`ElasticJobsViaWorkloadSlicesForProvisioningRequests`) | Alpha, off by default | Lets slices use ProvisioningRequest admission checks |
| MultiKueue | | One worker per Deployment, with a paused management copy. Preempted whole in Alpha, without its floor or PDBs (see [MultiKueue](#multikueue)) |
| Workload-Aware Scheduling for Deployments (`WorkloadWithDeployment`, Kubernetes) | Alpha, off by default | Gangs require `Recreate`, so a gang Deployment has one live PodSet; gangs with `RollingUpdate` are deferred to Beta (see [Workload-Aware Scheduling](#workload-aware-scheduling)) |

### Future Work

- **Partial scale-up.** [KEP-12100](/keps/12100-partial-scaleup-for-elasticjob) lets Kueue admit
  part of a scale-up when the whole increase doesn't fit, and queues a probe Workload for the rest.
  To decide which PodSets get less than they asked for, it starts from the last PodSet, assuming
  that PodSets are listed in priority order. Native mode lists PodSets in the order their shapes
  appeared, so during a rollout the last PodSet is the new shape: a rollout step that only partly
  fits would give less to the new shape, the PodSet the step is meant to grow. Supporting partial
  scale-up needs a different order, and a design for probes alongside rollout slices.

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

Unit tests cover each rule in Design Details, with its examples as test cases:

- **Workload model:** shapes, PodSet grouping, names and counts, matching the Deployment to its
  Workload, zero replicas, and the 18-PodSet limit.
- **Rollouts and slices:** detecting a rollout, the quota a slice keeps, replacement slices that add
  and drop PodSets, slice names, and flavor assignment.
- **Floors:** per-PodSet `minRetainedCount` with one and several PodSets, in-place updates, and
  after a completed shrink.
- **Ungater:** matching Pods to PodSets, release order, and flavor node labels and tolerations.
- **Readiness:** the `PodsReady` rule, including R = 0, and `ReachedPodsReady`.
- **Preemption:** the eviction path for each case in [Evicting Pods](#evicting-pods); reporting
  `status.podDisruptionBudgets`; victim selection from that field alone, including KEP-975's
  fallback planner; and choosing Pods to evict.
- **Webhooks:** every rule in [Validation](#validation), and the Deployment and Pod webhook changes.
- **Lookups:** the indexes of unfinished slices.

#### Integration tests

The implementation has to pass these scenarios. Some are Beta, but each needs a clear path in
Alpha:

1. Quota on several flavors, including a rollout whose new shape falls back to another flavor.
2. No preemption between the parts of one Deployment.
3. Changes to the Deployment after admission (replicas, template, priority), though not all of
   them in Alpha.
4. Stable quota through image-only rollouts, and through other rollouts that don't change how
   Pods are scheduled.
5. MultiKueue, with the Deployment as the unit dispatched to a worker.
6. Elasticity: scaling up and down, and partial preemption to the replica floor.
7. Rollover: a rollout started before the previous one finished, for example while the previous
   revision is stuck.

The integration suite runs the upstream Deployment and ReplicaSet controllers in-process, so
these scenarios run real rollouts. In addition:

- **Scaling.** Scaling up and down, including scaling down during a rollout.
- **`RollingUpdate`.** Scenario 1 (an image-only rollout keeps quota while another workload is
  pending) and Scenario 2 (a rollout that changes requests asks only for the net increase). The
  two tables in [Rollouts that change the shape](#rollouts-that-change-the-shape): with
  `maxSurge: 0` and with `maxSurge: 1`.
- **`Recreate`.** A rollout keeps the Deployment's quota while no Pods run. With the same shape it
  needs no admission, and with a new shape it asks only for the net increase. A rollout whose new
  shape waits for quota longer than `recoveryTimeout` evicts the Deployment.
- **Rollback.** Rolling back while the old shape's PodSet is still in the slice, and after it was
  dropped.
- **Priority and queue changes.** A WorkloadPriorityClass change applies to the live slices
  without a rollout, and a PriorityClass change applies from the next slice. A queue change moves
  the Workload before quota is reserved, and is rejected after.
- **Readiness.** New Pods that crash-loop within `maxUnavailable` don't evict the Deployment. A
  preemption right after a rollout step shrinks the Deployment to its floor instead of evicting it
  whole.
- **Preemption and PDBs.** Preemption that respects the replica floor and PDB budgets (Scenario 3).
  Each row of the table in [Choosing victims](#choosing-victims): with a PDB, the Deployment keeps
  at least what its floor and PDB keep; without one, a preemptor that needs all its quota evicts
  it whole. Without a floor, Kueue takes only the Pods the preemptor needs.
  An eviction a PDB refuses: the Workload keeps its quota, and events are recorded. Reclaim of
  borrowed quota, `HoldAndDrain` and deactivation by a user remove a Deployment's Pods despite its
  PDB; Kueue's own deactivation goes through the Eviction API.
- **Floors during a rollout.** Scaling down mid-rollout, then preempting, keeps at least N Pods.
- **Opt-in.** A Deployment that already had the annotation when the gate was turned on stays on
  the Pod-based integration. With `ElasticDeployments` turned off, new native-mode Deployments are
  rejected, and existing ones keep working; with `PartialPreemption` off too, they are evicted
  whole, with their Pods deleted. Kueue doesn't start with `ElasticDeployments` on and
  `PartialPreemption` off.
- **MultiKueue.** The management copy is created paused. The worker copy is capped at the admitted
  count, and a shape change is synced only once its slice is admitted. A scale-up stays on the
  chain's worker. Readiness and rollout progress come from the worker-status annotation, and a
  worker still running an older slice's template doesn't count as a completed rollout.
- **The PodSet limit event.**

Native mode has no gang-specific behavior in Alpha (see
[Workload-Aware Scheduling](#workload-aware-scheduling)), so there are no gang tests. The test
environment's Kubernetes API doesn't have `spec.scheduling` yet either.

#### e2e tests

- A rolling update and a preemption of a Deployment with a PodDisruptionBudget, on a kind
  cluster. The integration suite runs the Deployment and ReplicaSet controllers but not the
  disruption controller, which computes a PDB's `disruptionsAllowed`.
- Released Pods run on the nodes of their assigned flavor, which needs kube-scheduler and real
  nodes.
- A rollout of a Deployment dispatched by MultiKueue, on a management and a worker cluster.

### Graduation Criteria

#### Alpha

- The `ElasticDeployments` feature gate, off by default, which requires `PartialPreemption`.
- One Workload per Deployment, with replacement slices that add or remove PodSets.
- Partial preemption for every native-mode Deployment, with a floor of 0 when unset.
- The Eviction API for evictions of native-mode Deployments, except in the cases listed in
  Evicting Pods, and PDB-aware victim selection through the Workload's
  `status.podDisruptionBudgets` field.
- Readiness based on the Deployment's availability, and readiness carried over to replacement
  slices for partial preemption (see [Readiness](#readiness)).
- Indexes of unfinished slices for the frequent slice lookups (see
  [Risks and Mitigations](#risks-and-mitigations)).
- Events for refused evictions and for the PodSet limit.
- Unit and integration tests.
- Documentation and examples.

#### Beta

- Events on the Deployment that show how many replicas are waiting for quota, and in which
  ClusterQueue.
- The one-shrinkable-PodSet workaround replaced once KEP-975 supports multiple shrinkable PodSets.
- A timeout after which Kueue deletes the Pods of a Deployment whose eviction a PDB keeps refusing,
  aligned with the timeout [KEP-975](/keps/975-partial-preemption) lists as future work. It covers
  a whole eviction that a PDB refuses partway, a shrink refused after a race, evictions that
  aren't preemption, and PDBs that allow no disruption.
- Honouring KEP-15423's `kueue.x-k8s.io/pod-group-max-not-ready-count` annotation, with the
  `WaitForPodsReadyMaxNotReady` gate, to override the `maxUnavailable`-based not-ready budget (see
  [Readiness](#readiness)). This includes deciding whether the annotation goes on the Pod template,
  as for StatefulSets, or on the Deployment's metadata, so that changing it doesn't roll out the
  Pods.
- Partial preemption and PDBs for Deployments that MultiKueue dispatches, together with KEP-975's
  MultiKueue Beta criterion, including where the PDB lives and which cluster chooses victims (see
  [MultiKueue](#multikueue)).
- Gang Deployments with `RollingUpdate`, and charging for `spec.scheduling.resourceClaims`, once
  KEP-6276 supports them (see [Workload-Aware Scheduling](#workload-aware-scheduling)).
- Garbage collection of finished slices for native-mode Deployments, aligned with KEP-77's GA
  item, revisited with Alpha feedback on etcd and cache growth.
- Feedback from Alpha users.

## Open Questions

| # | Question | Raised in | Status |
|---|---|---|---|
| 1 | How does a running Deployment move to another queue, for example by releasing the old slice's quota before the new chain is admitted? | [Deployment and Pod changes](#deployment-and-pod-changes) | Open |
| 2 | Under MultiKueue, the worker-status annotation doesn't count the Pods still terminating on the worker. How does the management copy keep the quota those Pods hold during a rollout on the worker? | [MultiKueue](#multikueue) | Open |
| 3 | The worker-status annotation relies on the Deployment status subresource keeping annotation changes without changing the generation, which isn't part of the API contract. Is that acceptable? | [MultiKueue](#multikueue) | Open |
| 4 | How do users pause a rollout of a Deployment that MultiKueue dispatches? | [MultiKueue](#multikueue) | Open |
| 5 | Should a `Recreate` rollout pause the recovery timeout while the new Pods wait for quota, so that a rollout waiting for quota doesn't evict the Deployment? | [Readiness](#readiness) | Open |
| 6 | Under MultiKueue, how does the management cluster request quota for a same-shape `RollingUpdate`'s surge Pods, which only the worker's Deployment controller creates? The management copy is paused, so it never surges. | [MultiKueue](#multikueue) | Open |

## Implementation History

- 2026-12-02: KEP created, comparing a Workload per ReplicaSet with a Workload per Deployment.
- 2026-12-08: Prototype of a Workload per Deployment, including MultiKueue, shared on the KEP's
  pull request review comment.
- 2026-12-10: Reviewers agree on a Workload per Deployment.
- 2026-12-11: A Workload per ReplicaSet moved to Alternatives; MultiKueue and Workload-Aware
  Scheduling sections added.
- 2026-12-13: Kueue respects PDBs when it preempts native-mode Deployments; every native-mode Deployment
 uses partial preemption, with a floor of 0 when unset.

## Drawbacks

- Changes the Workload Slice model: a replacement slice can add and drop PodSets, so a Workload's
  PodSets are no longer fixed for its life. Code that assumes the same PodSets across slices needs
  updating, including flavor assignment, quota accounting, and the MultiKueue and
  ProvisioningRequest handling of slices. It is a general capability that elastic RayServices
  also need ([#17587](https://github.com/kubernetes-sigs/kueue/issues/17587)), not one specific
  to Deployments.
- A PodSet stands for a scheduling shape, not for one object. Pods of several ReplicaSets can share
  a PodSet whose template is only the newest ReplicaSet's, so Kueue has to order releases and
  evictions by ReplicaSet.
- Two Deployment integrations coexist, Pod-based and native, with different admission, preemption
  and PDB behaviour, and users choose per Deployment.
- Native mode depends on partial preemption, which is Alpha: it can't be used without the
  `PartialPreemption` gate, and it amends KEP-975's opt-in and missing-minimum rules for
  native-mode Deployments.
- Adds PodDisruptionBudgets to Kueue's preemption. The scheduler gets a new input, a Workload
  status field the Deployment integration keeps up to date from PDBs, and the shrink and
  whole-eviction passes get new limits. The integration has to watch PDBs and write that status as
  their budgets change.

## Alternatives

### A Workload per ReplicaSet

Earlier revisions of this KEP evaluated this as Option A, prototyped in
[#6475](https://github.com/kubernetes-sigs/kueue/pull/6475). Each ReplicaSet of a native-mode
Deployment would be its own elastic Workload, with one PodSet whose count is the ReplicaSet's
`spec.replicas`; a rollout creates a new ReplicaSet and so a new Workload. A ReplicaSet's template
never changes, so its slices work as KEP-77 defines them, with no change to Workload Slices, and
each Workload has one PodSet, which fits KEP-975 Alpha directly.

It was not chosen because:

- **It doesn't keep quota through rollouts (Story 1).** Each rollout step releases the old
  ReplicaSet's quota to the queue, and the new ReplicaSet's Workload must win it back through
  admission, behind other pending workloads. In Scenarios 1 and 2 it behaves as today.
- **A Deployment's Workloads would need coordinating.** Otherwise they can preempt each other, land
  on different flavors, and, under MultiKueue, be sent to different worker clusters.
- **MultiKueue.** A paused Deployment keeps Pods off the management cluster (see
  [MultiKueue](#multikueue)) only with the Deployment as the unit: it has no ReplicaSets to build
  Workloads from.
- **Workload-Aware Scheduling.** KEP-6276 has one Workload per Deployment and one PodGroup per
  ReplicaSet. A Workload per ReplicaSet maps Kueue's Workload to WAS's PodGroup, with nothing at the
  level of WAS's Workload; a Workload per Deployment maps both (see
  [Workload-Aware Scheduling](#workload-aware-scheduling)).

Where the two differ:

| | Workload per ReplicaSet | Workload per Deployment (proposed) |
|---|---|---|
| Image-only rollout | Every step goes through admission | Only surge Pods go through admission |
| Rollout that changes requests | Old quota released, full new request asked for | Net increase asked for |
| Floor and priority | Per ReplicaSet | Per Deployment |
| Partial preemption mid-rollout (KEP-975 Alpha) | Works: one PodSet per Workload | Only the largest PodSet is shrinkable |
| Flavor after a rollout | New ReplicaSet can stay on a fallback flavor | New shape tries the Deployment's flavor first |
| What a PodSet represents | One ReplicaSet | One shape |
| Kueue core changes | None to Workload Slices; coordination between Workloads; PDB-aware victim selection | Replacement slices that add or remove PodSets; PDB-aware victim selection; existing fixes |
