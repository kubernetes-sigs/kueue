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
- Kueue preemption shrinks a Deployment towards a replica floor instead of removing all of its
  replicas, where shrinking frees enough quota.
- Kueue preemption respects PodDisruptionBudgets, except when it reclaims borrowed quota.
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
manages a Deployment as a whole rather than one Workload per Pod. Deployments opt in one by one,
behind a new feature gate (see [Opt-in](#opt-in)), and Kueue creates one elastic Workload per
Deployment (see [Design Details](#design-details)).

### User Stories

#### Story 1: Rollouts keep the quota the Deployment already holds

As a service owner, I want a rolling update to finish without my Deployment giving up quota it
already holds to other pending workloads, or preempting them to get it back.
This covers both rollouts that keep the scheduling shape, such as an image change, and rollouts
that change it, such as new requests or a new nodeSelector. For the latter, the Deployment asks
only for the net increase, and the new Pods may land on another flavor if they don't fit or match
the current one.

With one Workload per Pod, each new Pod in a rollout is admitted on its own. When an old replica
terminates, its quota returns to the queue, and another pending workload may be admitted into it
first, so a rollout can end with fewer replicas than it started with. The
[Deployment docs](https://kueue.sigs.k8s.io/docs/tasks/run/deployment/) mention related cases,
such as rollouts waiting for spare quota.

#### Story 2: A replica floor under preemption

As a service owner, I want my Deployment to keep at least N replicas when Kueue preempts it, so
that preemption reduces capacity without causing an outage.

Each replica is its own Workload, so Kueue chooses preemption victims among Pods without regard to
the Deployment they belong to, and a single preemption can remove every replica. Partial preemption
([KEP-975](/keps/975-partial-preemption)) shrinks a Workload to a minimum count instead of evicting it,
but only within a Workload of more than one Pod. A Deployment represented as one such Workload can use that floor.

#### Story 3: Preemption respects PodDisruptionBudgets

As a service owner, I want Kueue preemption to honour my PDB, the same way node drains and the
descheduler do.

The Pod integration stops a preempted Pod by deleting it, which doesn't go through the Eviction
API, so PDBs don't apply. This KEP proposes that native mode will use the Eviction API, with the
exceptions listed in [Evicting Pods](#evicting-pods).

#### Story 4: Large scale-ups admitted as one decision

As a service owner, I want a scale-up of many replicas to be admitted as one decision, without one
Workload object per replica.

The scheduler considers one pending Workload per ClusterQueue per cycle, so scaling out by 500
replicas means 500 Workloads admitted over at least 500 cycles. In native mode, a scale-up is one
replacement slice, admitted as one decision: in full, or not until it fits. Partial admission ("8
is better than 5", [KEP-12100](/keps/12100-partial-scaleup-for-elasticjob)) is left out of Alpha,
and can be added later (see [Future Work](#future-work)).

### Scenarios

Each scenario below starts with how the existing Pod-based integration behaves today, then shows
native mode. Scenarios 1 and 3 were observed on a test cluster; Scenario 2 follows from the same
behaviour.

Unless a scenario says otherwise, it uses one ClusterQueue with 2 CPU of nominal quota,
`withinClusterQueue: LowerPriority`, and a Deployment `web` with 4 replicas requesting 500m CPU
each, so `web` fills the ClusterQueue. `web` has a PodDisruptionBudget with `minAvailable: 2`.

The native-mode walkthroughs assume the `ElasticDeployments` feature gate and the
`kueue.x-k8s.io/elastic-job: "true"` annotation on `web` (see [Opt-in](#opt-in)). Scenario 3 also
assumes the `PartialPreemption` feature gate (KEP-975, Alpha), with
`kueue.x-k8s.io/partial-preemption: "true"` and
`kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "2"` on `web` (see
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

**Native mode:** `web`'s PodDisruptionBudget lets Kueue evict 2 of its 4 replicas, which frees
1 CPU. The Job needs 2 CPU, so `web` can't free enough even through KEP-975's whole-eviction pass,
which in native mode also goes through the Eviction API. Kueue doesn't preempt `web` (see
[Choosing victims](#choosing-victims)). The Job stays pending and all 4 `web` replicas keep
running.

### Notes/Constraints/Caveats

- **The replica floor is not a guarantee on its own.** KEP-975 first shrinks candidates to their
  floor and, if the preemptor still doesn't fit, evicts Workloads whole. The guarantee comes from
  the Deployment's PodDisruptionBudget (see Story 2): native mode uses the Eviction API in both
  passes, except in the cases listed in [Evicting Pods](#evicting-pods).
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

In native mode, Kueue will remove a preempted Deployment's Pods through the Eviction API, so any
PDB will keep a preemptor pending when the preemptor needs more replicas' quota than the PDB
allows Kueue to evict, unless it is reclaiming borrowed quota. This is the intended trade-off: a
PDB expresses how much disruption the service accepts.

_Mitigation_: Kueue won't start a preemption that the PDB's budget can't satisfy (see
[Choosing victims](#choosing-victims)), so the Deployment doesn't lose replicas while the
preemptor waits.

#### A PodDisruptionBudget can delay evictions that aren't preemption

In native mode, the Deployment integration will use the Eviction API for most evictions (see
[Evicting Pods](#evicting-pods)), so a PDB can also delay a rejected admission check or a
`waitForPodsReady` timeout. The Workload stays `Evicted` and keeps its quota until the Pods are
gone. No other integration honours PDBs when it evicts a Workload whole today. This is the same
trade-off as `kubectl drain`, which also waits for PDBs.

_Mitigation_: Kueue records an event naming the PDB that refused the eviction.

#### A user can block other users' workloads with a PodDisruptionBudget

With a PDB such as `maxUnavailable: 0`, a user could make their Deployment unpreemptible, keep
borrowed quota from the ClusterQueue that lent it, and stop `HoldAndDrain` and deactivation from
finishing.

_Mitigation_: reclaim of borrowed quota, `HoldAndDrain` and deactivation by a user ignore the PDB
and delete the Pods (see [Evicting Pods](#evicting-pods)), so a PDB only protects a Deployment
within its own quota.

#### A shrunk Deployment can block node drains for longer

A drain waits while a PDB has no disruptions left. After Kueue shrinks a Deployment, its
replacement Pods stay gated until quota frees up, so the budget doesn't recover and a drain can
wait that long. This is how any Deployment behaves when its replacements can't be scheduled, as
in a full cluster.

_Mitigation_: none.

#### Pods selected by more than one PodDisruptionBudget can't be evicted

The Eviction API refuses them, as it does for `kubectl drain`. Victim selection skips them, but a
rejected admission check or a `waitForPodsReady` timeout would wait on them indefinitely.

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

The work is bounded:

- A Deployment has at most one pending slice. A later change updates that slice in place instead
  of adding another, so new Workloads grow with admitted steps, not with edits.
- A slice has at most 18 PodSets.
- Same-shape rollouts with `Recreate` or `maxSurge: 0` create no slice.

_Mitigation_: Kueue adds indexes of unfinished slices, by slice-chain name and by owner, and the
frequent lookups use them; only the lookups that need finished slices keep the existing indexes,
such as the ProvisioningRequest controller's lookup of the slice just replaced, and the
finalization of a job's Workloads. Admins can also set
`objectRetentionPolicies.workloads.afterFinished`, which deletes finished Workloads after a
delay; it applies to all finished Workloads, not only slices. See
[open question 3](#open-questions).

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
  one of the Workload's PodSets. Other template fields, such as the image, and the older shapes'
  counts don't affect the check, so a same-shape rollout keeps the admitted slice.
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
    steps. A slice keeps at most, in replicas:

    | Strategy | During a rollout | Otherwise |
    |---|---|---|
    | `RollingUpdate` | `spec.replicas` + `maxSurge` | `spec.replicas` |
    | `Recreate` | `spec.replicas` | `spec.replicas` |

    For example, scaling from 4 to 3 replicas during a `RollingUpdate` with `maxSurge: 1` lowers
    this from 5 to 4.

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
- A Workload allows at most 18 PodSets. This is the number of live shapes, normally one or two; a rollout started before the previous one finished can
  leave three or more. A PodSet is dropped by the next slice once it has no replicas and no Pods
  that hold quota. If a nineteenth PodSet would be needed, its Pods stay gated until an older
  PodSet is dropped, and Kueue records a `Warning` event with reason `PodSetLimitReached` on the
  Deployment and on its Workload. The message names the ReplicaSet whose Pods are gated, for
  example: "2 Pods of ReplicaSet web-7d9f8 are gated: Workload web already has 18 PodSets, the maximum.
  They will start when an older ReplicaSet has no running Pods."

How Deployment changes map onto the Workload:

| Deployment change | Effect on the Workload |
|---|---|
| Replicas up | Replacement slice for the extra replicas |
| Replicas down (`spec.replicas`) | Count lowered in place once the extra Pods are gone, also during a rollout |
| Rollout, same shape | No change, apart from a slice for any surge Pods |
| Rollout, new shape | Replacement slice with a PodSet for the new shape; the old shape's PodSet shrinks |
| Rollback | If the old shape's PodSet is still in the slice, it grows again under its name; if a later slice already dropped it, the old shape comes back as a new PodSet with a new name |
| Priority | WorkloadPriorityClass label: a new class applies to the live slices immediately, with no Pod rollout; a class added to a Workload without one applies from the next slice. Kubernetes PriorityClass (`priorityClassName` in the Pod template): a change rolls out the Pods and applies from the next slice |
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
- KEP-975 Alpha shrinks at most one PodSet per Workload, and evicts a Workload whole if more than
  one PodSet is above its `minRetainedCount`. So when more than one PodSet has Pods, only the one
  with the most Pods (the older one on a tie) is shrinkable: every other PodSet's
  `minRetainedCount` is its count, and the shrinkable one's is N minus the others' counts, at
  least 0, where N is the Deployment's [floor](#partial-preemption). The integration recomputes
  these for each new slice and whenever it lowers counts in place, so they always add up to at
  least N. For example, with N = 4 and `old: 3, new: 2`, `old` keeps 2; if `new` is lowered to 1,
  `old`'s `minRetainedCount` rises to 3 in the same update. A `minRetainedCount` is never set above
  its PodSet's count, since a minimum at the count already means the PodSet isn't shrunk. The
  shrinkable PodSet changes only with a new slice, and counts aren't lowered in place during a
  partial preemption. This isn't needed once KEP-975 supports several shrinkable PodSets, a Beta
  criterion.
- **After a completed shrink.** Once partial preemption has lowered a PodSet's admitted count to its
  `retainedCount`, that `retainedCount` stays in the admission status, and KEP-975 rejects a
  `minRetainedCount` above it. The cap above keeps every `minRetainedCount` at or below the
  count, which then equals the `retainedCount`. For example, with N = 4, `old` shrunk to 2 and
  `new` at 2, lowering `new` to 1 sets `old`'s `minRetainedCount` to 2, its count, rather than 3.
  The Deployment then has 3 replicas, below N, because the user scaled it down.

### Releasing Pods and admission-time Pod changes

- PodSet names depend on the slice, so a Pod gets its PodSet label when it is released, not when
  it is created. The elastic-job ungater matches the Pod's ReplicaSet against the slice's PodSets,
  by its template's shape (see [Workload and PodSet model](#workload-and-podset-model)), and
  stamps the label together with the admission-time changes. A Pod whose ReplicaSet is gone,
  or whose shape isn't in the slice, stays gated. The ungater releases up to the admitted count
  per PodSet, preferring Pods of the newest ReplicaSet so that a rollout moves forward.

### Readiness

- **When a Deployment is ready.** The Deployment integration sets the Workload's `PodsReady`
  condition to `True` once the Deployment has the availability its rollout strategy promises,
  not once every Pod is ready. Counting every Pod would turn a stuck or crash-looping rollout
  into an eviction under `waitForPodsReady` (see
  [Notes/Constraints/Caveats](#notesconstraintscaveats)).
  - Let R be the smallest of `spec.replicas`, the admitted count and, while a partial preemption
    is pending, its `retainedCount`. This is the cap KEP-975 uses.
  - `PodsReady` is `True` with at least `max(1, R - maxUnavailable)` ready Pods for a
    `RollingUpdate`, and all R for `Recreate`.
  - A percentage `maxUnavailable` is resolved against R and rounded down, the same rounding the
    Deployment controller uses.

  For example, with 4 replicas, `maxUnavailable: 1` and a shrink target of 2, one ready Pod is
  enough. So a rollout whose new Pods crash-loop within `maxUnavailable` keeps `PodsReady=True`,
  a shrink alone doesn't start the recovery timeout, and a Deployment with no ready Pods still
  times out.
- **`Recreate` rollouts and `recoveryTimeout`.** A Deployment has no ready Pods during a `Recreate`
  rollout, so it is subject to `waitForPodsReady.recoveryTimeout`, which defaults to `timeout` (30
  minutes by default). The replacement slice of a rollout step carries over `ReachedPodsReady`
  (below), so it is held to `recoveryTimeout` counted from when the Deployment lost readiness, not
  to a fresh `timeout`. A rollout that takes longer, for example while the new shape waits for
  quota, evicts the Deployment. See [open question 7](#open-questions).
- **Readiness carried over for partial preemption.** Kueue adds a Workload condition,
  `ReachedPodsReady`, set when a slice first reaches `PodsReady` and set by the scheduler on a
  replacement slice when it admits it, if the replaced slice has it. Partial preemption treats a
  slice with this condition as having reached `PodsReady`, which closes the window described in
  [Risks and Mitigations](#risks-and-mitigations). Kueue clears `ReachedPodsReady` when the
  Workload loses its quota reservation, for example when it is evicted whole, so a re-admitted
  Deployment can't be shrunk before its Pods are ready again. `PodsReady` itself is unchanged.

### Changes required in Kueue core

Native mode needs these changes in Kueue core:

- **Replacement slices that add or remove PodSets.** Today a replacement slice is created only when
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
  for both. Changing the resources of an existing PodSet
  ([#17586](https://github.com/kubernetes-sigs/kueue/issues/17586)) isn't needed here: a new shape
  gets its own PodSet.
- **Fixes to existing Workload Slice, quota and MultiKueue code.** Native mode depends on these
  bug fixes, which are independent of it and can merge first
  ([main...mimowo:kueue:deployment-cleanups](https://github.com/kubernetes-sigs/kueue/compare/main...mimowo:kueue:deployment-cleanups)):
  - **Quota.** Cohort usage isn't updated when a slice shrinks on one flavor and grows on
    another; reserved usage can go negative when the slice borrows without a borrowing limit;
    scaling a zero-count PodSet leaves its requests at 0.
  - **Scheduling.** A Workload whose spec changes while it is being scheduled is moved to the
    inadmissible set instead of being requeued.
  - **Slice lookup.** A replacement created in the same second as the slice it replaces can be
    mistaken for the older one.
  - **Ungater.** Terminating gated Pods count toward the Pods released.
  - **MultiKueue.** Removing a pending or replaced slice deletes the worker's job while another
    slice still runs there, and a replaced slice that was never admitted leaves copies on workers.
- **Floors updated with lowered counts.** Workload validation already lets an elastic Workload
  lower `minCount` in place on scale-down. This KEP also lets `minRetainedCount` change on a
  quota-reserved slice, but only in an update that lowers a count, and never above the PodSet's
  count or a completed shrink's `retainedCount`. This amends KEP-975, which rejects any change to
  `minRetainedCount`.
- **Slice names.** Today, a slice's name is derived from the job's name and its
  `metadata.generation`. A Deployment's generation changes only when its spec is edited, not at
  each step of a rollout, so every replacement slice in one rollout would get the same name.
  Creating the second would fail with a name conflict: Kueue marks a replaced slice as finished
  but doesn't delete it. Native mode adds the UID of the slice being replaced to the name. For
  example, in generation 2, the slice that replaces slice A is named from "2" and A's UID, and the
  next one, which replaces slice B, from "2" and B's UID.
- **Ungating order.** When more Pods are gated than the slice admits, the elastic-job ungater
  will release the newest ReplicaSet's Pods first, so that a rollout moves forward. Today it orders
  them by topology rank or by name.

### Deployment and Pod changes

- **Deployment webhook.** Today the Deployment webhook copies the queue-name and priority-class
  labels into the Deployment's Pod template, because the Pod integration reads them from each Pod.
  In native mode it copies neither: the Workload reads the queue name and the priority from the
  Deployment's own labels, so changing them doesn't roll out the Pods. Instead, the webhook stamps
  the `kueue.x-k8s.io/elastic-deployment-pod` annotation on the Pod template, so that the Pod
  webhook can recognise the Deployment's Pods (see [Handling](#handling)). This edits the
  Deployment, not its ReplicaSets.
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
  the old one. See [open question 2](#open-questions).
- **Priority changes.** The Workload reads its priority from the Deployment's
  WorkloadPriorityClass label. The label isn't in the Pod template, so changing it doesn't roll out
  the Pods, as it does today. A WorkloadPriorityClass name stays mutable after quota is reserved,
  and elastic jobs already apply a label change to their live slices, including the
  quota-reserved one, so it takes effect immediately. Adding a class to a Workload that has none
  waits for the next slice ([KEP-973](/keps/973-workload-priority)). A Kubernetes PriorityClass is
  set in the Pod template, so changing it rolls out the Pods and applies from the next slice.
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
  Under MultiKueue, the webhook, not the reconciler, creates the management copy paused (see
  [MultiKueue](#multikueue)).
- **Pod integration.** It skips the Pods of native-mode Deployments. Pods of other Deployments keep
  one Workload each.

### Opt-in

Native mode needs two things:

- The Kueue admin enables the `ElasticDeployments` feature gate (Alpha, off by default), which also
  requires `ElasticJobsViaWorkloadSlices` (Beta, on by default since v0.18).
- Each Deployment opts in with the `kueue.x-k8s.io/elastic-job: "true"` annotation. Deployments
  without it keep using the Pod-based integration.

A replica floor ([Partial Preemption](#partial-preemption)) also needs the `PartialPreemption`
feature gate (Alpha since v0.21, off by default). Without it, native mode has no floor, and
preemption evicts the whole Workload, still through the Eviction API.

#### API

Native mode adds no new fields. It uses these annotations on the Deployment's metadata:

| Annotation | Values | Meaning |
|---|---|---|
| `kueue.x-k8s.io/elastic-job` | `"true"` | Opts the Deployment into native mode |
| `kueue.x-k8s.io/partial-preemption` | `"true"` | Opts into partial preemption (KEP-975) |
| `kueue.x-k8s.io/podset-partial-preemption-min-retained-count` | non-negative integer | The Deployment's floor (see [Partial Preemption](#partial-preemption)) |

Kueue also sets these annotations itself; users don't set them:

| Annotation | Set on | Meaning |
|---|---|---|
| `kueue.x-k8s.io/elastic-deployment-pod` | The Deployment's Pod template, only when the Deployment is created in native mode | Lets the Pod webhook recognise the Pods of a native-mode Deployment, and records that the Deployment was created in native mode (see [Handling](#handling)) |
| `kueue.x-k8s.io/multikueue-worker-status` | The Deployment, on the management cluster | Replica counts of the worker cluster's copy, as JSON (see [MultiKueue](#multikueue)) |
| `kueue.x-k8s.io/podset-last-ordinal` | Each Workload slice | The highest PodSet number assigned in the slice chain (see [Workload and PodSet model](#workload-and-podset-model)) |

Kueue also adds the `ReachedPodsReady` Workload condition, which partial preemption reads (see
[Readiness](#readiness)).

#### Validation

Kueue's Deployment webhook will:

- reject a new Deployment with `kueue.x-k8s.io/elastic-job` while the `ElasticDeployments` gate is
  off (see [Handling](#handling));
- reject adding or removing `kueue.x-k8s.io/elastic-job` on an existing Deployment;
- reject changing `kueue.x-k8s.io/partial-preemption` after creation, as KEP-975 does for jobs;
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

### Preemption

#### Evicting Pods

Today, Kueue uses the Eviction API only when partial preemption (KEP-975) shrinks a Workload. When
it evicts a Workload whole, the job is stopped and its Pods are deleted, so PodDisruptionBudgets
don't apply. In native mode, Kueue will remove a Deployment's Pods through the Eviction API
whenever it preempts the Deployment, whether it shrinks the Workload or evicts it whole, except in
the cases listed below. A PodDisruptionBudget that refuses an eviction keeps the preemptor pending,
as in KEP-975's request/release model, and quota is released only after the evicted Pods are
gone.

The same applies when Kueue evicts a Workload whole for a reason other than preemption, such as the
`waitForPodsReady` timeout or a rejected admission check. Kueue core decides that a Workload is
evicted, and the integration decides how its Pods are removed. In native mode, the Deployment
integration will remove the Pods through the Eviction API for these reasons too, so this KEP
doesn't change those eviction paths in Kueue core.

So that a PDB can't keep borrowed quota or block an administrator, the Deployment integration will
delete the Pods without checking PDBs, as it does today, when:

- Kueue reclaims quota the Deployment's ClusterQueue borrowed in the cohort;
- the ClusterQueue or LocalQueue has `stopPolicy: HoldAndDrain`;
- a user deactivates the Workload (`spec.active: false`).

Kueue also deactivates Workloads itself, after a rejected admission check or when
`waitForPodsReady` requeues reach their limit. Those evictions go through the Eviction API, like
the other evictions above. Kueue's own deactivations are recognised by the `DeactivationTarget`
condition it sets before deactivating; a deactivation without it is a user's.

The integration chooses how to remove the Pods from the current state each time it retries, not
from the reason recorded when the Workload was evicted. So a `HoldAndDrain` on the ClusterQueue or
LocalQueue, or a user's deactivation, that comes after an eviction a PDB is refusing switches the
remaining Pods to deletion, even though Kueue doesn't rewrite the `Evicted` reason.

While a PodDisruptionBudget refuses an eviction, the Workload will show what Kueue shows today for
any eviction whose job is still active: the `Evicted` condition is `True`, and the Workload keeps
its quota reservation until the job is no longer active. In native mode, the Deployment is active
while any of its Pods is running, so a Pod whose eviction the PDB refuses keeps the quota
reserved. Kueue will retry the refused evictions and record an event on the Workload and on the
Deployment that names the PDB and the number of Pods it refused.

#### Choosing victims

A victim whose PodDisruptionBudget refuses its evictions never frees its quota. So, in native mode,
Kueue will take a Deployment's PDB into account when it chooses victims, using the PDB's
`status.disruptionsAllowed`, the number of Pods that can be evicted right now.
A Deployment without a PDB is not limited, nor is one whose borrowed quota is being reclaimed (see
[Evicting Pods](#evicting-pods)).

- In the shrink pass, a Deployment can free at most `disruptionsAllowed` Pods, and no more than
  partial preemption allows above its [floor](#partial-preemption).
- In the whole-eviction pass, a Deployment is a candidate only if its PDB allows all of its Pods
  to be evicted now. In practice, a Deployment whose PDB keeps at least one Pod available is never
  evicted whole.
- Kueue goes through candidates in its usual order and adds up what each can free within these
  limits. A Deployment whose PDB allows only some of its Pods to be evicted can still be a victim
  for those Pods, alongside other victims.
- If the candidates together can't free enough quota, Kueue doesn't preempt, and the preemptor
  stays pending, as it does when it doesn't fit for any other reason.

Details:

- `disruptionsAllowed` can drop after Kueue decides, for example during a concurrent node drain; a
  refused eviction is then handled as described in [Evicting Pods](#evicting-pods).
- One PDB can select the Pods of several Deployments. Within one preemption, Kueue charges the
  evictions from all of them against that PDB's budget.
- The Eviction API refuses to evict a Pod that more than one PDB selects, so Kueue doesn't count
  such Pods as freeable.
- Some Pods can be evicted without using up the budget, and Kueue counts them outside it: Pods
  that aren't running yet, which the Eviction API doesn't check against PDBs, and running Pods
  that aren't ready, when the PDB's `unhealthyPodEvictionPolicy` is `AlwaysAllow` or, with the
  default `IfHealthyBudget`, while the PDB's healthy Pods are at or above its desired number.
  `unhealthyPodEvictionPolicy` is GA, so every conformant cluster supports it.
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

A Deployment opts in with the KEP-975 annotations, set on the Deployment's metadata rather than its
Pod template, so that changing them doesn't trigger a rollout:

- `kueue.x-k8s.io/partial-preemption: "true"`;
- `kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "N"`, the Deployment's floor: the
  number of replicas partial preemption keeps for the whole Deployment.

This amends [KEP-975](/keps/975-partial-preemption), where the annotation is set on the Pod
template and applies to one PodSet. Kueue's Deployment webhook will reject these annotations on the
Pod template of a native-mode Deployment.

The floor, N, is Deployment-wide. The integration splits it into each PodSet's
`minRetainedCount`, which is what partial preemption enforces: with one PodSet it is N, and with
more, see [Rollouts that change the shape](#rollouts-that-change-the-shape). A change of N applies
from the next slice.

### MultiKueue

A native-mode Deployment in a ClusterQueue with a MultiKueue admission check runs on one worker
cluster, whose Deployment controller runs its rollouts.

- **The management copy is paused.** The Deployment webhook creates the Deployment with
  `spec.paused: true`, and rejects unpausing it while it uses a MultiKueue queue. A paused
  Deployment that was created paused has no ReplicaSets or Pods, so the management cluster runs
  none of its Pods, and its Workload is built from the Deployment's spec. The webhook also rejects
  moving a running, unpaused Deployment into a MultiKueue queue, since it has to be recreated paused,
  and rejects moving a paused Deployment out of one unless the same update unpauses it. Since the
  management copy is always paused and the adapter keeps the worker copy unpaused, users can't
  pause a rollout with `kubectl rollout pause`.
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

See open questions [4 to 6 and 8](#open-questions).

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
| Partial preemption (`PartialPreemption`) | Alpha, off by default | Needed for a replica floor; without it, preemption evicts the whole Workload. Alpha shrinks at most one PodSet per Workload, and never one with a topology assignment ([#20004](https://github.com/kubernetes-sigs/kueue/issues/20004)) |
| Partial scale-up (`ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp`) | Alpha, off by default | Not supported in native mode yet (see [Future Work](#future-work)) |
| `waitForPodsReady` | On by default since v0.19 | Evicts a Workload whole if it isn't ready in time; a native-mode Deployment is ready once it has the availability its rollout strategy promises (see [Readiness](#readiness)) |
| Topology Aware Scheduling with slices (`ElasticJobsViaWorkloadSlicesWithTAS`) | Alpha, off by default | Elastic Workloads support only unconstrained topology |
| ProvisioningRequest admission checks with slices (`ElasticJobsViaWorkloadSlicesForProvisioningRequests`) | Alpha, off by default | Lets slices use ProvisioningRequest admission checks |
| MultiKueue | | One worker per Deployment, with a paused management copy (see [MultiKueue](#multikueue)) |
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

- **Workload model.** Computing shapes, including `priorityClassName`, sidecar `restartPolicy`, and
  empty affinity or empty Pod-level requests counting as unset. Grouping ReplicaSets into PodSets by
  shape. Matching the Deployment to its Workload while its current template's shape is one of the
  Workload's PodSets, so a same-shape rollout keeps the slice. Naming PodSets, so that a dropped
  shape's name is never reused, including when
  the highest-numbered PodSet was dropped and a new shape arrives. Dropping a PodSet at count
  0 with no Pods that hold quota, and the 18-PodSet limit.
- **Counts during rollouts.** Detecting a rollout in progress from the Deployment's status, for
  `RollingUpdate`, `Recreate` and paused Deployments. Keeping up to `spec.replicas` plus
  `maxSurge` for `RollingUpdate`, and up to `spec.replicas` for `Recreate`. Never going below the
  quota that terminating Pods still hold. Lowering counts in place when `spec.replicas` goes down.
- **Replacement slices.** Adding and dropping PodSets, with quota netted per flavor. Names that
  include the replaced slice's UID, so that several replacements in one generation don't
  conflict. Withdrawing a pending replacement once the quota-reserved slice covers the counts.
- **Flavor assignment.** A new shape tries the Deployment's flavors first, and a PodSet that is
  also in the replaced slice stays on its flavor.
- **Floors.** Deriving each PodSet's `minRetainedCount` from the Deployment's floor: with one
  PodSet, with several, where only the largest is shrinkable, and when counts are lowered in
  place, including after a completed shrink. Workload validation allowing `minRetainedCount` to
  change only together with a lower count, and never above the count.
- **Ungater.** Matching a Pod to a PodSet by its ReplicaSet's template. Keeping Pods gated when
  their ReplicaSet is gone or their shape isn't in the slice. Releasing up to the admitted count,
  newest ReplicaSet first. Applying the flavor's node labels and tolerations together with the
  PodSet label.
- **Readiness.** `PodsReady` with `max(1, R - maxUnavailable)` ready Pods for `RollingUpdate` and
  R for `Recreate`, with R capped at the admitted count and a pending `retainedCount`, and a
  percentage `maxUnavailable` rounded down. Setting `ReachedPodsReady` when a
  slice first reaches `PodsReady` and on a replacement of a slice that has it, clearing it when
  the Workload loses its reservation, and partial preemption treating a slice with it as
  shrinkable.
- **Eviction path.** Deleting Pods without checking PDBs for reclaim of borrowed quota,
  `HoldAndDrain` and deactivation by a user. Using the Eviction API for every other eviction,
  including Kueue's own deactivation, as decided from the Workload's conditions. Switching to
  deletion when a drain or a user's deactivation comes after a refused eviction.
- **Victim selection with PDB budgets.** Limiting the shrink pass to `disruptionsAllowed` and the
  floor. Making a Deployment a whole-eviction candidate only if its budget covers all its Pods. A
  PDB shared by several Deployments, Pods selected by more than one PDB, Pods that aren't running,
  and `unhealthyPodEvictionPolicy`.
- **Choosing Pods to evict.** Only Pods counted as freeable, then the ReplicaSet controller's
  order, `pod-deletion-cost`, and older ReplicaSets first among ready Pods.
- **Webhooks.** Every rule in [Validation](#validation). Stamping
  `kueue.x-k8s.io/elastic-deployment-pod` only on Deployments created in native mode, keeping it
  across template replacements, and not copying the queue-name and priority labels into the Pod
  template. In the Pod webhook, adding the gate and the slice-name annotation to native-mode Pods.
- **Lookups.** The indexes of unfinished slices.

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
  An eviction a PDB refuses: the Workload keeps its quota, and events are recorded. Reclaim of
  borrowed quota, `HoldAndDrain` and deactivation by a user remove a Deployment's Pods despite its
  PDB; Kueue's own deactivation goes through the Eviction API.
- **Floors during a rollout.** Scaling down mid-rollout, then preempting, keeps at least N Pods.
- **Opt-in.** A Deployment that already had the annotation when the gate was turned on stays on
  the Pod-based integration. With the gate turned off, new native-mode Deployments are rejected,
  and existing ones keep working.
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

- The `ElasticDeployments` feature gate, off by default.
- One Workload per Deployment, with replacement slices that add or remove PodSets.
- The Eviction API for evictions of native-mode Deployments, except in the cases listed in
  Evicting Pods, and PDB-aware victim selection.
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
- Gang Deployments with `RollingUpdate`, and charging for `spec.scheduling.resourceClaims`, once
  KEP-6276 supports them (see [Workload-Aware Scheduling](#workload-aware-scheduling)).
- Feedback from Alpha users.

## Open Questions

| # | Question | Raised in | Status |
|---|---|---|---|
| 1 | What happens when a drain or a user's deactivation comes after an eviction that a PDB is already refusing? Kueue doesn't rewrite the eviction reason of a Workload that is already evicted. | [Evicting Pods](#evicting-pods) | Resolved: the integration decides from the current state on each retry |
| 2 | How does a running Deployment move to another queue, for example by releasing the old slice's quota before the new chain is admitted? | [Deployment and Pod changes](#deployment-and-pod-changes) | Open |
| 3 | Does native mode need replaced slices deleted before KEP-77 reaches GA? | [Risks and Mitigations](#risks-and-mitigations) | Open |
| 4 | Under MultiKueue, the worker-status annotation doesn't count the Pods still terminating on the worker. How does the management copy keep the quota those Pods hold during a rollout on the worker? | [MultiKueue](#multikueue) | Open |
| 5 | The worker-status annotation relies on the Deployment status subresource keeping annotation changes without changing the generation, which isn't part of the API contract. Is that acceptable? | [MultiKueue](#multikueue) | Open |
| 6 | How do users pause a rollout of a Deployment that MultiKueue dispatches? | [MultiKueue](#multikueue) | Open |
| 7 | Should a `Recreate` rollout pause the recovery timeout while the new Pods wait for quota, so that a rollout waiting for quota doesn't evict the Deployment? | [Readiness](#readiness) | Open |
| 8 | Under MultiKueue, how does the management cluster request quota for a same-shape `RollingUpdate`'s surge Pods, which only the worker's Deployment controller creates? The management copy is paused, so it never surges. | [MultiKueue](#multikueue) | Open |

## Implementation History

## Drawbacks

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
| Kueue core changes | None to Workload Slices; coordination between Workloads | Replacement slices that add or remove PodSets, plus existing fixes |
