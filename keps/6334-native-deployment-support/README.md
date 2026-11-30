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
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Options](#design-options)
  - [Option A: Workload per ReplicaSet](#option-a-workload-per-replicaset)
    - [Workload and PodSet model](#workload-and-podset-model)
    - [Opt-in and webhooks](#opt-in-and-webhooks)
    - [Releasing Pods and admission-time Pod changes](#releasing-pods-and-admission-time-pod-changes)
    - [Changes required in Kueue core](#changes-required-in-kueue-core)
  - [Option B: Workload per Deployment](#option-b-workload-per-deployment)
    - [Workload and PodSet model](#workload-and-podset-model-1)
    - [Rollouts that change the shape](#rollouts-that-change-the-shape)
    - [Opt-in and webhooks](#opt-in-and-webhooks-1)
    - [Releasing Pods and admission-time Pod changes](#releasing-pods-and-admission-time-pod-changes-1)
    - [Changes required in Kueue core](#changes-required-in-kueue-core-1)
  - [Scenarios](#scenarios)
    - [Scenario 1: Image-only rollout with a competing pending workload](#scenario-1-image-only-rollout-with-a-competing-pending-workload)
    - [Scenario 2: Rollout that increases requests](#scenario-2-rollout-that-increases-requests)
    - [Scenario 3: Preemption by a higher-priority workload](#scenario-3-preemption-by-a-higher-priority-workload)
  - [Evaluation](#evaluation)
    - [Comparison](#comparison)
  - [Recommendation](#recommendation)
- [Design Details](#design-details)
  - [Changes common to both options](#changes-common-to-both-options)
  - [Opt-in](#opt-in)
  - [Preemption](#preemption)
  - [Partial Preemption](#partial-preemption)
  - [Future Work](#future-work)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Today Kueue admits each Pod of a Deployment as its own Workload. This KEP proposes managing a
Deployment as a whole.

It does so by representing a Deployment as an elastic Workload, either one per Deployment or one
per ReplicaSet; this KEP evaluates both (see [Design Options](#design-options)).
Both options build on Workload Slices ([KEP-77](/keps/77-dynamically-sized-jobs)) and partial
preemption ([KEP-975](/keps/975-partial-preemption)). Native mode is opt-in and starts as an Alpha
feature.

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

This KEP proposes changes to the Deployment integration in Kueue, so that Deployments managed by Kueue
keep the behaviour users expect from Kubernetes: rollouts that don't lose capacity, and
disruptions that respect PodDisruptionBudgets.

See [#6334](https://github.com/kubernetes-sigs/kueue/issues/6334) and
[#6475](https://github.com/kubernetes-sigs/kueue/pull/6475) for earlier discussion.

### Goals

- Rollouts don't give up quota the Deployment already holds.
- Kueue preemption shrinks a Deployment towards a replica floor instead of removing all of its
  replicas, where shrinking frees enough quota.
- Kueue preemption respects PodDisruptionBudgets.
- A scale-up of many replicas is admitted as one decision, not one Workload per replica.

### Non-Goals

- Replacing the existing Pod-based Deployment integration. Both coexist, and native mode is
  opt-in per Deployment. Replacing the Pod-based integration requires migrating existing
  workloads, and is left to a separate KEP.
- Guaranteeing every replica. Kueue preemption doesn't disrupt more replicas than the Deployment's
  PodDisruptionBudget allows; replicas above that can be preempted.
- MultiKueue support in Alpha.

## Proposal

This KEP proposes extending the existing Deployment integration with a native mode, in which Kueue
manages a Deployment as a whole rather than one Workload per Pod. Deployments opt in one by one,
behind a new feature gate (see [Opt-in](#opt-in)), and Kueue creates elastic Workloads, either one
per Deployment or one per ReplicaSet (see [Design Options](#design-options)).

Success means that, in a fully used ClusterQueue, Kueue never disrupts more of a Deployment's
replicas than its PodDisruptionBudget allows, and an image-only rollout completes without giving
up quota the Deployment already holds.

### User Stories

#### Story 1: Rollouts keep the quota the Deployment already holds

As a service owner, I want a rolling update to finish without my Deployment giving up quota it
already holds to other pending workloads, or preempting them to get it back.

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
([KEP-975](/keps/975-partial-preemption)) shrinks a Workload to a minimum count
(`minRetainedCount`) instead of evicting it, but only within a Workload of more than one Pod. A
Deployment represented as such a Workload, per Deployment or per ReplicaSet, can use that floor.
KEP-975 can still evict a Workload whole when shrinking isn't enough
([Shrink and evict passes](/keps/975-partial-preemption#shrink-and-evict-passes)), so the
guarantee comes from the PodDisruptionBudget (Story 3 and
[Notes/Constraints/Caveats](#notesconstraintscaveats)).

#### Story 3: Preemption respects PodDisruptionBudgets

As a service owner, I want Kueue preemption to honour my PDB, the same way node drains and the
descheduler do.

The Pod integration stops a preempted Pod by deleting it, which doesn't go through the Eviction
API, so PDBs don't apply. KEP-975 uses the Eviction API, with the preemptor waiting while a PDB
refuses an eviction. Deployments in native mode get the same behaviour.

#### Story 4: Large scale-ups admitted as one decision

As a service owner, I want a scale-up of many replicas to be admitted as one decision, without one
Workload object per replica.

The scheduler considers one pending Workload per ClusterQueue per cycle, so scaling out by 500
replicas means 500 Workloads admitted over at least 500 cycles. Partial admission ("8 is better
than 5") would be fine here: the existing partial scale-up for elastic workloads
([KEP-12100](/keps/12100-partial-scaleup-for-elasticjob)) already covers it, as long as the
scale-up is one slice.

### Notes/Constraints/Caveats

- **The replica floor is not a guarantee on its own.** KEP-975 chooses victims in two passes: it
  first shrinks candidates to their floor (`minRetainedCount`), and if the preemptor still doesn't
  fit, it evicts Workloads whole. For a Deployment, the guarantee comes from its
  PodDisruptionBudget: Kueue removes Pods through the Eviction API in both passes, so a PDB
  limits disruption however the victims were chosen.
- **`waitForPodsReady`** is enabled by default since v0.19 and evicts a Workload whole if its Pods
  aren't ready within the timeout. For a Deployment, that would turn a stuck or crash-looping
  rollout into an outage, and the per-Workload annotation
  ([KEP-4803](/keps/4803-workload-level-wait-for-pods-ready)) can only change the timeouts, not
  turn the eviction off. Native mode needs an exemption for Deployment Workloads; whether that
  should be a general option for long-running Workloads is an open question.

### Risks and Mitigations

- **A strict PodDisruptionBudget can keep a preemptor pending indefinitely.** For example, a PDB
  with `minAvailable` equal to the Deployment's replicas refuses every eviction, so a
  higher-priority workload that needs those replicas' quota never gets admitted. This is the
  intended trade-off: a PDB expresses that the service must not be disrupted further. Mitigation:
  document it, and align with KEP-975, which leaves a timeout that evicts the victim whole for
  Beta.

## Design Options

Both options build on Workload Slices (KEP-77) and share the parts described in
[Design Details](#design-details): opt-in, the [changes common to both
options](#changes-common-to-both-options), preemption through the Eviction API and partial
preemption.
They differ in what a Workload represents. Once an option is chosen, the other moves to
[Alternatives](#alternatives).

### Option A: Workload per ReplicaSet

Each ReplicaSet of an opted-in Deployment is managed as its own elastic Workload. A prototype of
this option is [#6475](https://github.com/kubernetes-sigs/kueue/pull/6475); the version described
here follows it, with changes for the concerns raised in its review.

#### Workload and PodSet model

- One Workload slice chain per ReplicaSet, owned by the ReplicaSet.
- One PodSet with the ReplicaSet's Pod template and `count` equal to the ReplicaSet's
  `spec.replicas`.
- Scale-up of a ReplicaSet is a replacement slice for the extra replicas; scale-down lowers the
  count in place once the extra Pods are gone.
- A rollout creates a new ReplicaSet and therefore a new Workload slice chain. The old ReplicaSet's
  Workload shrinks as the Deployment controller scales it down, and finishes at zero.
- A ReplicaSet's template doesn't change after creation, so the Workload's PodSet stays valid for
  the ReplicaSet's whole life (see
  [Changes common to both options](#changes-common-to-both-options)).

#### Opt-in and webhooks

- ReplicaSet is an internal detail of the Deployment integration, not a user-facing framework:
  only ReplicaSets owned by an opted-in Deployment are managed, there is no separate `replicaset`
  entry in `integrations.frameworks`, and, unlike #6475, no ReplicaSet webhooks are added.

#### Releasing Pods and admission-time Pod changes

- Pods map to their Workload through their owning ReplicaSet. When a slice is admitted, the
  elastic-job ungater releases up to the admitted count of gated Pods, applying admission-time Pod
  changes as described in [Changes common to both options](#changes-common-to-both-options).

#### Changes required in Kueue core

This option needs no change to the scheduler or to the Workload Slice model: a ReplicaSet has the
same shape as an elastic `batch/v1` Job (a fixed template and a replica count), so its slices work
as KEP-77 defines them. Beyond the [common changes](#changes-common-to-both-options), it may need
coordination between the Workloads of one Deployment, for the issues raised in #6475: the old and
new ReplicaSets' Workloads preempting each other during a rollout, and a new ReplicaSet that starts
on a fallback flavor staying there for later scale-ups.

### Option B: Workload per Deployment

Each opted-in Deployment is managed as one elastic Workload, as sketched in
[#6334](https://github.com/kubernetes-sigs/kueue/issues/6334#issuecomment-4212493123). The version
described here groups Pods into PodSets by scheduling shape rather than by ReplicaSet.

#### Workload and PodSet model

- One Workload slice chain per Deployment, owned by the Deployment.
- One PodSet per distinct scheduling shape among the Deployment's ReplicaSets with replicas. A
  shape is the set of Pod fields that affect admission: resource requests and limits,
  nodeSelector, affinity, tolerations, runtimeClassName and priorityClassName. Kueue already
  defines a Pod template shape for StatefulSet and Pod group validation (`pkg/util/pod/pod.go`),
  which this option reuses.
- The PodSet name is a hash of the shape. Its `count` is the sum of `spec.replicas` across the
  ReplicaSets with that shape, and its template is the newest such ReplicaSet's template.
- An admitted Workload's PodSet counts can only be lowered in place; any increase is a new
  replacement slice. Lowering a count releases quota to the queue, so while a rollout is in
  progress the integration doesn't lower counts in place. The Deployment controller shrinks the
  old ReplicaSet and grows the new one in separate steps, and lowering in between would hand the
  freed quota to other pending workloads. Counts are lowered in place only when the Deployment's
  total replicas go down, or once the rollout is complete.
- A rollout that only changes the image, environment or annotations keeps the same shape, so the
  Workload doesn't change apart from any surge replicas. Rollouts that change the shape are
  described in [Rollouts that change the shape](#rollouts-that-change-the-shape).
- A Workload allows at most 8 PodSets (`apis/kueue/v1beta2/workload_types.go`). PodSets are keyed
  by shape, so this is the number of distinct live shapes, normally one or two; a rollout started
  before the previous one finished can leave three or more. If a ninth shape appears, its Pods stay
  gated until an older shape has no replicas.

How Deployment changes map onto the Workload:

| Deployment change | Effect on the Workload |
|---|---|
| Replicas up | Replacement slice for the extra replicas |
| Replicas down | Count lowered in place once the extra Pods are gone, unless a rollout is in progress |
| Rollout, same shape | No change, apart from a slice for any surge Pods |
| Rollout, new shape | Replacement slice with a PodSet for the new shape; the old shape's PodSet shrinks |
| Rollback | The old shape's PodSet name returns |
| Priority label | New class applies to slices created after the change; no Pod rollout |
| Queue label | New slice chain in the new queue |
| Labels, annotations, rollout strategy | No effect |

#### Rollouts that change the shape

During a rollout that changes the shape, each new replacement slice has two PodSets: the old shape,
whose count goes down to zero, and the new shape, whose count goes up. Each step that grows the
new shape is a replacement slice, because an admitted count can't be raised. For example, 4
replicas changing their requests with `maxSurge: 0` and `maxUnavailable: 1`:

| Step | Slice | PodSets | Quota asked for |
|---|---|---|---|
| Before the rollout | Slice 1 | `old`: 4 | |
| 1st old Pod replaced | Slice 2 replaces slice 1 | `old`: 3, `new`: 1 | net +100m |
| 2nd old Pod replaced | Slice 3 replaces slice 2 | `old`: 2, `new`: 2 | net +100m |
| ... | ... | ... | ... |
| Last old Pod replaced | Slice 5 replaces slice 4 | `old`: 0, `new`: 4 | net +100m |

- The old shape is shrunk in the same replacement slice that grows the new one, not in place, so
  the quota it frees is credited to the new shape. A slice keeps the old shape at count 0 when it
  reaches zero, for the same reason; the next replacement slice leaves it out. If that shape comes
  back before then (for example, a rollback), the next slice grows it again.
- The new shape's PodSet is assigned a flavor as described in
  [Changes required in Kueue core](#changes-required-in-kueue-core-1).
- KEP-975 Alpha shrinks at most one PodSet per Workload, and evicts a Workload whole if more than
  one PodSet is above its `minRetainedCount`. While both shapes have Pods, the integration keeps
  only the larger PodSet shrinkable (the old one on a tie): it sets the other's `minRetainedCount`
  to its count, and the larger one's to `max(0, N - otherCount)`, where N is the Deployment's
  [floor](#partial-preemption). This keeps the total at or above the floor. This workaround isn't
  needed if KEP-975 adds support for multiple shrinkable PodSets, a Beta criterion that Deployment
  rollouts give another use case for.

#### Opt-in and webhooks

- The Deployment integration gains a real reconciler in place of today's no-op one
  (`pkg/controller/jobs/deployment/deployment_controller.go`). It watches the Deployment and its
  ReplicaSets.
- No new integrations or webhooks beyond the
  [common changes](#changes-common-to-both-options).

#### Releasing Pods and admission-time Pod changes

- Pods map to PodSets through the PodSet label, computed from the owning ReplicaSet's template.
  The elastic-job ungater already groups a slice's Pods by that label
  (`pkg/controller/elasticjobs/elastic_job_ungater.go`). It releases up to the admitted count per
  PodSet, preferring Pods of the newest ReplicaSet so that a rollout moves forward.

#### Changes required in Kueue core

Beyond the [common changes](#changes-common-to-both-options), this option needs:

- **Replacement slices that add or remove PodSets.** Today the slice manager creates a replacement
  slice only when the job's PodSets have the same names as the active slice (`HasSamePodSetKeys`,
  `pkg/workloadslicing/manager.go`). Any other change is treated as incompatible, and the job falls
  back to the path that stops it and recreates its Workload. This option allows a replacement
  slice to add a PodSet, and to drop a PodSet whose count is already zero. The flavor assigner
  already handles the rest (`pkg/scheduler/flavorassigner/flavorassigner.go`):
  - a PodSet with no counterpart in the replaced slice isn't pinned to a flavor, so the scheduler
    tries the ClusterQueue's flavors in order, as for any new Workload;
  - PodSets carried over keep their flavor;
  - quota freed by shrinking PodSets is credited to growing ones in the same slice
    (`groupShrinkingQuotaDeltas`), so a rollout that stays on one flavor only asks for the net
    increase.

  The change is expected to be contained, but a prototype needs to confirm it, including its
  effect on preemption and fair sharing.
- **Ungating order.** The elastic-job ungater prefers Pods of the newest ReplicaSet when more Pods
  are gated than admitted, so that a rollout moves forward. Today it orders candidates by rank or
  name (`sortCandidates`); this is a small change.

This change to Workload Slices is the difference between the options in Kueue core.

### Scenarios

Each scenario below starts with how the existing Pod-based integration behaves today. Scenarios 1
and 3 were observed on a test cluster; Scenario 2 follows from the same behaviour. Walkthroughs for
Option A and Option B follow the same steps.

Unless a scenario says otherwise, it uses one ClusterQueue with 2 CPU of nominal quota,
`withinClusterQueue: LowerPriority`, and a Deployment `web` with 4 replicas requesting 500m CPU
each, so `web` fills the ClusterQueue. `web` has a PodDisruptionBudget with `minAvailable: 2`. The
per-option outcomes are summarised in the [Evaluation](#evaluation).

#### Scenario 1: Image-only rollout with a competing pending workload

A second Deployment of the same priority, with 2 replicas of 500m, is created while the
ClusterQueue is full, so its Pods stay gated. `web` then rolls out a new image with
`maxSurge: 0` and `maxUnavailable: 1`.

**Today:** the terminating `web` replica releases 500m. The other Deployment's Workload was
queued earlier, so it is admitted into the freed quota. The replacement `web` Pod stays gated,
and `web` stays at 3 of 4 replicas until other quota frees up.

**Option A:** the old ReplicaSet's Workload releases 500m to the queue, and the earlier pending
Deployment takes it. `web` stays at 3 of 4 replicas, as today.

**Option B:** the replacement Pod takes the slot freed by the old Pod inside the same Workload, with
no admission, and the rollout completes.

#### Scenario 2: Rollout that increases requests

Here the ClusterQueue has 1.6 CPU, and `web` has 3 replicas of 500m (1.5 CPU), so 0.1 CPU is free.
Another workload of the same priority, requesting 400m, was queued earlier and is pending. `web`
rolls out a template that requests 600m, with `maxSurge: 0` and `maxUnavailable: 1`.

**Today:** an old Pod terminates and releases 500m, so 0.6 CPU is free. The pending workload was
queued first, so it is admitted and takes 400m. The new 600m Pod doesn't fit in the remaining 0.2
CPU, so `web` is left with 2 of 3 replicas until other quota frees up.

**Option A:** the same. The old ReplicaSet's Workload releases 500m to the queue, and the new
ReplicaSet's Workload asks for the full 600m behind the pending workload.

**Option B:** the first step is one replacement slice with `old: 2, new: 1`, which asks only for the
net 100m, and fits. `web` keeps 3 of 3 replicas, and the pending workload doesn't take its quota.
The next step needs another 100m, so the rollout waits there for quota, still with 3 replicas
running.

#### Scenario 3: Preemption by a higher-priority workload

With all 4 `web` replicas running, a higher-priority Job that requests 2 CPU is created.

**Today:** Kueue preempts all 4 `web` Workloads in one cycle. Their Pods are deleted rather than
evicted, so the PodDisruptionBudget (`minAvailable: 2`) has no effect. The ReplicaSet recreates
the Pods, which stay gated, and `web` stays at 0 of 4 replicas until the Job finishes.

**Option A:** each ReplicaSet Workload is shrunk towards its floor, with Pods evicted through the
Eviction API. The Job needs all 2 CPU, so KEP-975's whole-eviction pass would evict `web`, but the
PodDisruptionBudget refuses evictions beyond 2 replicas. The Job stays pending and 2 `web` replicas
keep running.

**Option B:** the same outcome, at the level of the Deployment's Workload.

### Evaluation

#### Comparison

Both options need the same peak quota for a rollout; they differ in whether quota stays with the
Deployment between steps. The table below compares the two options against the user stories and
against the points raised in [#6334](https://github.com/kubernetes-sigs/kueue/issues/6334) and
[#6475](https://github.com/kubernetes-sigs/kueue/pull/6475).

| Criterion | Option A: Workload per ReplicaSet | Option B: Workload per Deployment |
|---|---|---|
| **User stories** | | |
| Story 1: image-only rollout, `maxSurge: 0` | Each step releases the old ReplicaSet's quota to the queue, and the new ReplicaSet's Workload asks for it through the queue, behind earlier pending workloads | No admission; new Pods take the slots freed by old Pods of the same shape |
| Story 1: image-only rollout with surge | As above, plus the surge Pods | Only the surge Pods go through admission |
| Story 1: rollout that changes requests, same flavor | The old ReplicaSet releases its full request per step; the new one asks for its full request | One replacement slice per step, asking for the net increase |
| Story 1: rollout that moves to a different flavor | Full quota on the new flavor; quota on the old flavor is released | Same as Option A |
| Scaling up or down | A scale-up slice for extra replicas; count lowered in place on scale-down | Same as Option A |
| Story 2: floor scope (KEP-975 `minRetainedCount`) | Per ReplicaSet; mid-rollout the Deployment-wide floor is the sum of per-ReplicaSet floors | Per Deployment |
| Story 2: partial preemption mid-rollout (KEP-975 Alpha: one shrinkable PodSet) | Works: each Workload has one PodSet | Works if the integration makes only one PodSet shrinkable while two shapes have Pods; not needed if KEP-975 adds multiple shrinkable PodSets (a Beta criterion) |
| Story 3: PodDisruptionBudgets via the Eviction API | Supported | Same as Option A |
| Story 4: scale-up as one decision | One slice per ReplicaSet scale-up | One slice per Deployment scale-up |
| **Scheduling behaviour** | | |
| Admission decisions per rollout | One per step of the new ReplicaSet's growth; admission checks run for each | None for image-only `maxSurge: 0`; one per surge or net increase otherwise |
| Workloads of one Deployment competing | Old and new ReplicaSet Workloads can preempt each other | One Workload, no internal competition |
| Victim ordering during rollouts | New ReplicaSet's Workload is the most recently admitted, so preferred among equal priorities; preemption pushes the rollout back | When a PodSet holding old and new Pods is shrunk, unready Pods go first, then, among ready Pods, those of older ReplicaSets, so the new version's ready Pods keep running |
| Rollout deadlock after a lost replica | Possible: lost quota uses up `maxUnavailable`, and a larger new Pod may not fit | Less likely: quota isn't lost between steps; a net increase can still wait |
| **Placement** | | |
| One flavor per Deployment | No: each ReplicaSet gets its own flavor, so a Deployment can be split across flavors during and after a rollout | Per shape: an image-only rollout keeps all Pods on one flavor; a new shape gets its own |
| Rollout when the first flavor is full | The new ReplicaSet starts on the fallback flavor and stays there as it scales up, so the Deployment can end up on the fallback with the first flavor free | Image-only: new Pods reuse the old Pods' slots on the same flavor. New shape: usually stays, because the old shape's shrink is credited; falls back only if the increase doesn't fit |
| MultiKueue (out of scope for Alpha) | Old and new ReplicaSet Workloads can be sent to different worker clusters unless coordinated | The Deployment's slices stay on one worker, whose Deployment controller runs the rollout |
| **Model and API** | | |
| Fit with Workload immutability | Natural: a ReplicaSet is "a stable snapshot of desired state" | Every Deployment change is a new slice; no admitted Workload is edited |
| Deployment changes allowed | All | All, with no restrictions on template, label or strategy changes |
| What a PodSet represents | One ReplicaSet | One scheduling shape |
| PodSet limit (8 per Workload) | Not applicable | Bounded by live shapes, normally 1 or 2; zero-count PodSets are dropped by the next slice |
| Workload objects | One slice chain per ReplicaSet | One slice chain per Deployment |
| User-facing API surface | No `replicaset` framework entry and no ReplicaSet webhooks in this KEP | Same as Option A |
| Alignment with Workload-Aware Scheduling | ReplicaSet is closer to a PodGroup | Workload maps to the user-facing object |
| **Implementation** | | |
| Kueue core changes | None to the scheduler or the slice model; possibly coordination between ReplicaSet Workloads | Replacement slices that add or remove PodSets, with quota netted per flavor |
| Interaction with the Deployment controller | Never edits the ReplicaSet template or `spec.replicas` | Same as Option A |
| Reuse for StatefulSet | Not applicable: StatefulSet has no ReplicaSet layer | The slice change also allows StatefulSet rollouts that change resources |
| Prototype | #6475 | None yet |

**Summary of trade-offs**

- Option A needs no change to the scheduler or the Workload Slice model, and a ReplicaSet's
  template doesn't change, so its Workload stays valid for the ReplicaSet's whole life.
- Option A fits KEP-975 Alpha directly: each Workload has one PodSet, so partial preemption works
  mid-rollout without workarounds. A prototype exists (#6475).
- Option B keeps quota with the Deployment across rollouts, so an image-only rollout needs no
  admission and a same-flavor shape change asks only for the net increase (Story 1).
- Option B gives one Workload per Deployment for the floor, priority and victim ordering, and
  avoids competition between a Deployment's own Workloads.
- Option B's cost is one core change, replacement slices that add or remove PodSets, which hasn't
  been prototyped. For scaling and for rollouts that move to a different flavor, the two options
  behave the same.


### Recommendation

Based on the evaluation above, this KEP recommends Option B, a Workload per Deployment: it is the
only option that keeps a Deployment's quota through rollouts (Story 1), and it gives one Workload
for the Deployment's priority, floor and preemption, at the cost of one change to Workload Slices.

## Design Details

This section covers the parts that apply to either option. Option-specific details stay in
[Design Options](#design-options) until a decision is made.

### Changes common to both options

- **Deployment webhook.** Today the Deployment webhook
  (`pkg/controller/jobs/deployment/deployment_webhook.go`) copies the queue-name and priority-class
  labels into the Deployment's Pod template, because the Pod integration reads them from each Pod.
  In native mode it copies only the queue name; the Workload reads the priority from the
  Deployment's own label. This edits the Deployment, not its ReplicaSets.
- **Priority changes.** A Workload's priority class can't change while it has quota reserved
  ([KEP-973](/keps/973-workload-priority)). So a new priority class applies to slices created
  after the change, at the next scale-up, rollout or re-admission. Because the label isn't in the
  Pod template, changing it doesn't trigger a Pod rollout, as it does today. Open question: whether
  long-running Workloads need priority changes to take effect immediately.
- **ReplicaSets are never edited.** Other integrations apply admission results by writing them into
  the job's Pod template (`RunWithPodSetsInfo`). That doesn't work for ReplicaSets: the Deployment
  controller finds its current ReplicaSet by comparing templates (`FindNewReplicaSet`,
  `pkg/controller/deployment/` in kubernetes/kubernetes), so an edited template makes it create
  another ReplicaSet. Admission results are therefore applied to each Pod instead (below).
- **Pod webhook.** When a Pod of an opted-in Deployment is created, the existing Kueue Pod webhook
  (`pkg/controller/jobs/pod/pod_webhook.go`) adds the elastic-job scheduling gate and stamps the Pod
  with its Workload slice name (`kueue.x-k8s.io/workload-slice-name`) and PodSet label
  (`kueue.x-k8s.io/podset`), derived from the owning ReplicaSet. The elastic-job ungater finds a
  slice's Pods through that annotation (`ListPodsForWorkloadSlice`, `pkg/workloadslicing/pods.go`).
  Neither the Deployment nor the ReplicaSet template carries them: the slice name and PodSet
  depend on the admitted Workload and the ReplicaSet, and ReplicaSets are never edited.
- **Admission-time Pod changes.** When Kueue admits a Workload, each PodSet is assigned a flavor,
  and the flavor's node labels and tolerations must reach the Pods so that they run on that
  flavor's nodes. Since the ReplicaSet template can't carry them, the elastic-job ungater applies
  them to each Pod as it releases it, as it already does for admission check updates
  (`admissionUpdateForPodSet`, `pkg/controller/elasticjobs/elastic_job_ungater.go`). The Pod
  integration already applies flavor settings to individual Pods in the same way.
- **Job framework hooks** from #6475: loading the object together with its Pods (and, for
  Option B, its ReplicaSets) through `JobWithCustomLoad`, and not suspending a job whose Workload
  is a scale-up slice, since neither a ReplicaSet nor a Deployment can be suspended.
- **Pod integration.** It skips Pods of opted-in Deployments, which the `deployment` integration
  otherwise manages one Workload per Pod.
- **Annotation validation.** The `kueue.x-k8s.io/elastic-job` annotation is allowed on Deployments
  when the feature gate is enabled (`supportedElasticJobGVKs`,
  `pkg/controller/jobframework/validation.go`).

### Opt-in

Native mode needs two things:

- The Kueue admin enables the `ElasticDeployments` feature gate (Alpha, off by default), which also
  requires `ElasticJobsViaWorkloadSlices` (Beta, on by default since v0.18).
- Each Deployment opts in with the `kueue.x-k8s.io/elastic-job: "true"` annotation. Deployments
  without it keep using the Pod-based integration.

Recent Kueue versions reject this annotation on Deployments, and older versions ignore it. A
Deployment created under an older version with the annotation already set switches to native mode
once the gate is enabled. Adding or removing the annotation on an existing Deployment is rejected
(open question: whether to allow it and migrate the Deployment between modes instead).

### Preemption

Kueue removes a Deployment's Pods through the Eviction API whenever it preempts the Deployment,
whether it shrinks the Workload (partial preemption) or evicts it whole. A PodDisruptionBudget
that refuses an eviction keeps the preemptor pending, as in KEP-975's request/release model.
Quota is released only after the evicted Pods are gone.

When partial preemption shrinks a PodSet, the integration picks the Pods to evict the way the
ReplicaSet controller does when it scales down: unscheduled, pending and unready Pods first,
honouring `controller.kubernetes.io/pod-deletion-cost`. In Option B a PodSet can hold Pods of more
than one ReplicaSet; among ready Pods, those of older ReplicaSets are picked first, so the new
version's ready Pods keep running.

### Partial Preemption

A Deployment opts in with the KEP-975 annotations, set on the Deployment's metadata rather than its
Pod template, so that changing them doesn't trigger a rollout:

- `kueue.x-k8s.io/partial-preemption: "true"`;
- `kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "N"`, the Deployment's floor: the
  number of replicas partial preemption keeps for the whole Deployment.

The integration derives each PodSet's `minRetainedCount` from N for every slice. With one shape, it
is N. During a rollout with two shapes, see
[Rollouts that change the shape](#rollouts-that-change-the-shape); Option A applies the same rule
to the old and new ReplicaSets' Workloads. Like the rest of a PodSet, the floor is fixed once a
slice has quota reserved, so a change applies from the next slice.

### Future Work

- **Kueue status on the Deployment.** Today a Deployment whose Pods wait for quota shows only
  Pending Pods with scheduling gates, and a stalled rollout can end in `ProgressDeadlineExceeded`
  with no sign that quota is the cause. With one Workload per Deployment, Kueue can emit events on
  the Deployment, for example how many replicas are waiting for quota and in which ClusterQueue.

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

#### Unit tests

- `<package>`: `<date>` - `<test coverage>`

#### Integration tests

#### e2e tests

### Graduation Criteria

#### Alpha

#### Beta

## Implementation History

## Drawbacks

## Alternatives
