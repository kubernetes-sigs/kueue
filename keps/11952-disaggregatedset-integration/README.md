# KEP-11952: DisaggregatedSet Integration

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Terminology](#terminology)
  - [User Stories](#user-stories)
    - [Story 1: Atomic admission of a disaggregated model server](#story-1-atomic-admission-of-a-disaggregated-model-server)
    - [Story 2: Preempting whole slices of an inference workload](#story-2-preempting-whole-slices-of-an-inference-workload)
    - [Story 3: Scaling out by slices](#story-3-scaling-out-by-slices)
    - [Story 4: Rolling out a new model server image](#story-4-rolling-out-a-new-model-server-image)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
    - [Required LWS version](#required-lws-version)
    - [Supported and unsupported features](#supported-and-unsupported-features)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [The DisaggregatedSet API changes quickly](#the-disaggregatedset-api-changes-quickly)
    - [Users who share a namespace can take the admitted slots of a slice](#users-who-share-a-namespace-can-take-the-admitted-slots-of-a-slice)
    - [Large DisaggregatedSets create many Pods and Workloads](#large-disaggregatedsets-create-many-pods-and-workloads)
    - [Rollouts can stall or evict every slice](#rollouts-can-stall-or-evict-every-slice)
    - [Changes to the stamped annotations start a rollout](#changes-to-the-stamped-annotations-start-a-rollout)
    - [Scale-down releases quota before Pods terminate](#scale-down-releases-quota-before-pods-terminate)
    - [A quick scale through zero leaves a slice Workload with stale counts](#a-quick-scale-through-zero-leaves-a-slice-workload-with-stale-counts)
- [Design Details](#design-details)
  - [Feature gate and registration](#feature-gate-and-registration)
  - [Disabling the integration](#disabling-the-integration)
  - [Handling of child objects](#handling-of-child-objects)
  - [Webhook](#webhook)
    - [Defaulting](#defaulting)
    - [Validation on create](#validation-on-create)
    - [Validation on update](#validation-on-update)
  - [Workload construction](#workload-construction)
    - [Identity and ownership](#identity-and-ownership)
    - [PodSets](#podsets)
    - [Creation, deletion and recovery](#creation-deletion-and-recovery)
    - [Queue and priority updates](#queue-and-priority-updates)
  - [Workload PodSet limit](#workload-podset-limit)
  - [Placement policy and Topology Aware Scheduling](#placement-policy-and-topology-aware-scheduling)
  - [TAS rank ordering](#tas-rank-ordering)
  - [Pod reconciliation](#pod-reconciliation)
  - [Rollouts](#rollouts)
    - [Overlapping Pods](#overlapping-pods)
    - [Extra group from the DisaggregatedSet planner](#extra-group-from-the-disaggregatedset-planner)
    - [Unschedulable fallback of the DisaggregatedSet planner](#unschedulable-fallback-of-the-disaggregatedset-planner)
    - [Rollouts with <code>waitForPodsReady</code>](#rollouts-with-waitforpodsready)
  - [Interactions with Kueue features](#interactions-with-kueue-features)
  - [MultiKueue](#multikueue)
  - [Observability](#observability)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
      - [Webhook tests](#webhook-tests)
      - [Controller tests](#controller-tests)
      - [MultiKueue tests](#multikueue-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha (v0.21)](#alpha-v021)
    - [Beta](#beta)
    - [GA](#ga)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [One Workload per DisaggregatedSet](#one-workload-per-disaggregatedset)
  - [One Workload per role, or keeping per-replica LWS Workloads](#one-workload-per-role-or-keeping-per-replica-lws-workloads)
  - [External framework integration](#external-framework-integration)
  - [Adding <code>suspend</code> to DisaggregatedSet](#adding-suspend-to-disaggregatedset)
  - [Evicting by scaling roles to zero](#evicting-by-scaling-roles-to-zero)
  - [Replacing a slice Workload whose PodSet counts changed](#replacing-a-slice-workload-whose-podset-counts-changed)
- [Appendix: DisaggregatedSet behavior](#appendix-disaggregatedset-behavior)
<!-- /toc -->

## Summary

This KEP adds atomic admission and preemption for replicated serving groups that
contain several resource roles. The first supported integration is
[DisaggregatedSet](https://github.com/kubernetes-sigs/lws/tree/main/keps/766-DisaggregatedSet)
(`disaggregatedset.x-k8s.io/v1`), the LeaderWorkerSet (LWS) API that runs several
LeaderWorkerSets, called roles, as one logical unit for disaggregated LLM inference.
A typical example is a `prefill` role and a `decode` role with different resource shapes.

## Motivation

Disaggregated serving stacks such as [llm-d](https://github.com/llm-d/llm-d) deploy
prefill and decode as separate LeaderWorkerSets. Each role needs different hardware,
for example 8 prefill replicas at 1 GPU each and 2 decode replicas at 4 GPUs each.
The service only works when every role is running.

Today Kueue can only manage the child LeaderWorkerSets individually. A queue-name
label on a role's metadata, a namespace default LocalQueue, or
`manageJobsWithoutQueueName` makes each child LWS a managed LWS. Kueue then creates
one Workload per LWS replica, independently for each role. Under quota pressure this
causes two problems:

1. **Partial admission.** Kueue can admit the prefill groups but not the decode
   groups, or the reverse. The admitted role holds accelerators without serving any
   traffic until the other role is admitted too.
2. **Fragmented preemption.** When reclaiming accelerators for higher-priority work,
   Kueue selects victims per LWS replica. It may evict only one role and leave a
   broken deployment that still holds quota.

DisaggregatedSet already groups the roles into one object. An integration that
understands it can give atomic admission and preemption using existing Kueue
primitives.

### Goals

- Admit and preempt a replicated serving group with several resource roles as one
  unit, with DisaggregatedSet as the first integration.
- Create one Workload per DisaggregatedSet slice. The Workload covers every role in
  the slice, so the slice is admitted and preempted atomically.
- Keep the user's DisaggregatedSet spec untouched by Kueue after creation. Kueue
  must not trigger a DisaggregatedSet rollout by itself, except when a
  DisaggregatedSet becomes managed or the set of stamped annotations changes, as
  listed in [Changes to the stamped annotations start a rollout](#changes-to-the-stamped-annotations-start-a-rollout).
- Support the following operations on a managed DisaggregatedSet:
  - template updates that keep the Pod shape, such as a new image;
  - changing `spec.slices`;
  - scaling every role to zero and back.
- Support Topology Aware Scheduling (TAS) on the role pod templates.
- Document which DisaggregatedSet features are supported, which are rejected, and
  the plan for each rejected feature.
- Define the criteria to graduate the integration from alpha to beta.

### Non-Goals

- Changing the DisaggregatedSet API. The design works with the API as released in
  LWS v1.0.0.
- Supporting roles autoscaled through `DisaggregatedSetRoleScaler`
  (`scaling.mode: External`) in alpha.
- Supporting `subRoles`, `groupIdentity: Hash`, LWS native gang scheduling,
  `maxGroupRestarts`, `restartBackoff`, or rollouts with `maxSurge > 0` in alpha.
- Managing the child LWS objects of a managed DisaggregatedSet on their own. See
  [Handling of child objects](#handling-of-child-objects).
- Partial admission inside a slice, or resizing one role of an admitted slice.
- Translating the DisaggregatedSet `placementPolicy` into TAS constraints in alpha.

## Proposal

Kueue creates one Workload for each slice of a DisaggregatedSet. A slice is one
complete copy of all roles. The Workload contains PodSets for every role in the
slice, so a slice is admitted as a whole and preempted as a whole.

The integration adds the Kueue DisaggregatedSet webhook and the Kueue
DisaggregatedSet reconciler. It reuses the
pod-group machinery that the LeaderWorkerSet and StatefulSet integrations already
rely on.

The example below has a role `prefill` with a leader template, `replicas: 2` and
`size: 3`, and a role `decode` without a leader template, `replicas: 1` and `size: 1`.
`<rev>` is the revision of the role.

```
DisaggregatedSet "llm" (slices: 2)
├── slice 0                                              Workload llm-0
│   ├── child LWS llm-0-<rev>-prefill
│   │   └── leader StatefulSet llm-0-<rev>-prefill
│   │       ├── leader Pod llm-0-<rev>-prefill-0         PodSet prefill-leader
│   │       │   └── worker StatefulSet llm-0-<rev>-prefill-0
│   │       │       ├── worker Pod llm-0-<rev>-prefill-0-1   PodSet prefill-worker
│   │       │       └── worker Pod llm-0-<rev>-prefill-0-2   PodSet prefill-worker
│   │       └── leader Pod llm-0-<rev>-prefill-1         PodSet prefill-leader
│   │           └── worker StatefulSet llm-0-<rev>-prefill-1
│   │               ├── worker Pod llm-0-<rev>-prefill-1-1   PodSet prefill-worker
│   │               └── worker Pod llm-0-<rev>-prefill-1-2   PodSet prefill-worker
│   └── child LWS llm-0-<rev>-decode
│       └── leader StatefulSet llm-0-<rev>-decode
│           └── leader Pod llm-0-<rev>-decode-0          PodSet decode
│               (size 1: no worker StatefulSet)
└── slice 1: the same tree, named llm-1-<rev>-...        Workload llm-1
```

Each slice has one child LWS per role. Each LWS group is a leader Pod and, when
`size > 1`, a worker StatefulSet that the leader Pod owns. A rollout adds one more
child LWS per role, with the new revision, under the same slice Workload.

1. The user sets `kueue.x-k8s.io/queue-name` on the DisaggregatedSet metadata.
2. When Kueue manages the DisaggregatedSet, the Kueue DisaggregatedSet webhook
   stamps two constant annotations on every role's leader and worker pod templates.
   The annotations are
   `kueue.x-k8s.io/pod-suspending-parent: disaggregatedset.x-k8s.io/disaggregatedset`
   and `kueue.x-k8s.io/pod-group-serving: "true"`.
3. The DisaggregatedSet controller copies the templates into child LWS objects. The
   LWS controller copies them into StatefulSets, which create Pods. The existing pod
   webhook sees the parent annotation and adds the Kueue scheduling gate to each Pod.
4. The Kueue DisaggregatedSet reconciler creates one Workload per slice. It labels
   each Pod with the pod-group name, the prebuilt Workload name, the group size and
   the PodSet it belongs to.
5. When the Workload is admitted, the pod-group reconciler ungates every Pod of the
   slice. When the Workload is evicted, it deletes them. The StatefulSets recreate the
   Pods, which are gated again until the slice is re-admitted.

The granularity of one Workload per slice follows the same rule as the LWS
integration. LWS creates one Workload per LWS replica because a replica is the
smallest unit that can serve traffic by itself. In a DisaggregatedSet, a single LWS
replica of one role cannot serve without the other roles, so the smallest useful
unit is a slice.

### Terminology

| Term | Meaning |
| :--- | :--- |
| Role | One entry of `spec.roles`, such as `prefill`. Each role is a LeaderWorkerSet template. |
| Group | One LWS replica of a role: a leader Pod and, when `size > 1`, its worker Pods. |
| Slice | One complete copy of all roles. `spec.slices` sets the number of slices. |
| Slice Workload | The Workload that Kueue creates for one slice. It has PodSets for every role. |
| WorkloadSlice (KEP-77) | The object that [KEP-77](/keps/77-dynamically-sized-jobs/README.md) uses to resize an admitted Workload. Not related to a slice Workload. |
| TAS slice | A part of a PodSet, of the size set by `kueue.x-k8s.io/podset-slice-size`, that TAS keeps in one topology domain. Not related to a DisaggregatedSet slice. |
| Member | A Pod that the pod-group reconciler counts in a slice Workload: an adopted Pod that has not failed, including a terminating Pod that runs on a node. |
| Slot | One Pod position in a PodSet count of a slice Workload. An adopted Pod fills a slot. |
| Managed DisaggregatedSet | A DisaggregatedSet that Kueue manages, because it has a queue name or `manageJobsWithoutQueueName` applies. |
| DisaggregatedSet controller | The LWS controller that manages DisaggregatedSets. |
| DisaggregatedSet planner | The part of the DisaggregatedSet controller that decides how many groups of each revision exist during a rollout. |

### User Stories

All stories assume that an admin enabled the `DisaggregatedSetIntegration` feature
gate and added `disaggregatedset.x-k8s.io/disaggregatedset` to
`integrations.frameworks`. Both are off by default.

#### Story 1: Atomic admission of a disaggregated model server

As a platform engineer, I run llm-d inference services next to training jobs on a
shared GPU pool. I want each inference deployment to start only when quota is
available for both its prefill and decode roles. I do not want GPUs held by a prefill
role that cannot serve traffic.

I add `kueue.x-k8s.io/queue-name: inference` to the DisaggregatedSet. Kueue admits the
whole slice once quota for every role is available.
Until then, the slice Workload stays pending with `QuotaReserved=False`, and every Pod
of the slice stays `SchedulingGated`.

```yaml
apiVersion: disaggregatedset.x-k8s.io/v1
kind: DisaggregatedSet
metadata:
  name: llm
  labels:
    kueue.x-k8s.io/queue-name: inference
spec:
  slices: 1
  roles:
  - name: prefill
    spec:
      replicas: 8
      leaderWorkerTemplate:
        size: 1
        workerTemplate:
          spec:
            containers:
            - name: vllm
              image: <model-server-image>
              resources:
                limits:
                  nvidia.com/gpu: 1
  - name: decode
    spec:
      replicas: 2
      leaderWorkerTemplate:
        size: 1
        workerTemplate:
          spec:
            containers:
            - name: vllm
              image: <model-server-image>
              resources:
                limits:
                  nvidia.com/gpu: 4
```

#### Story 2: Preempting whole slices of an inference workload

As a cluster administrator, I give training a higher WorkloadPriorityClass than
low-priority inference, and I enable preemption within the ClusterQueue, which is
off by default. When a training job needs the GPUs, I want Kueue to evict a
complete inference slice. A half-evicted inference workload would keep holding quota while
serving nothing.

The preemption unit is one slice. Kueue evicts only as many slices as the training
job needs, and the other slices of the DisaggregatedSet keep serving.
An evicted slice Workload gets `Evicted=True` with reason `Preempted` and is
requeued. Its Pods are recreated gated until quota is free again.
If no lower-priority slice can free enough quota, the training job stays pending.

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
spec:
  preemption:
    withinClusterQueue: LowerPriority
---
apiVersion: disaggregatedset.x-k8s.io/v1
kind: DisaggregatedSet
metadata:
  labels:
    kueue.x-k8s.io/queue-name: inference
    kueue.x-k8s.io/priority-class: low-priority
```

#### Story 3: Scaling out by slices

As a service owner, I serve more traffic by increasing `spec.slices` from 2 to 3. The
new slice waits in the queue until quota is available. The existing slices keep
serving without interruption.
While it waits, the new slice Workload stays pending and its Pods stay
`SchedulingGated`.

```yaml
spec:
  slices: 3
```

#### Story 4: Rolling out a new model server image

As a service owner, I update the vLLM image of the decode role. The
DisaggregatedSet controller starts a new revision of the whole set, so every role
rolls out, not only decode. It rolls out every slice at the same time and, with the
defaults, replaces one group per role in each slice at a time. Kueue admits the
replacement Pods against the quota already reserved for each slice, so the rollout
needs no extra quota.
If a replacement group never becomes Ready, the rollout stalls in the
DisaggregatedSet controller, as it would without Kueue. With `waitForPodsReady`,
slices can also be evicted, as described in [Rollouts](#rollouts).

```yaml
spec:
  roles:
  - name: decode
    spec:
      leaderWorkerTemplate:
        workerTemplate:
          spec:
            containers:
            - name: vllm
              image: <new-model-server-image>
```

### Notes/Constraints/Caveats

#### Required LWS version

The integration requires LWS v1.0.0 or later, both for the vendored API types and
for the LWS controller in the cluster:

- The vendored types must include every field that the Kueue DisaggregatedSet
  webhook rejects. Kueue decodes the object into those types, so a field they lack,
  such as `subRoles` or `scalingPolicy` before v1.0.0, is silently dropped and
  cannot be rejected.
- The integration reads `status.roleStatuses[]`. An older LWS controller does not
  populate it.

The LWS controller from `kubernetes-sigs/lws` is the only implementation of the
DisaggregatedSet API, served as `disaggregatedset.x-k8s.io/v1`.
Alpha is tested with LWS v1.0.0, the version Kueue vendors. A later LWS release is
supported once Kueue vendors it and passes the checks in
[The DisaggregatedSet API changes quickly](#the-disaggregatedset-api-changes-quickly).

The DisaggregatedSet behavior that this design relies on is summarized in
[Appendix: DisaggregatedSet behavior](#appendix-disaggregatedset-behavior).

#### Supported and unsupported features

Beta candidates are described in [Beta](#beta).

| DisaggregatedSet feature | Alpha | Notes |
| :--- | :--- | :--- |
| Static roles, 1 to 10 | Supported | — |
| Leader and worker templates, `size` | Supported | `size` and leader-template presence are immutable while managed. |
| `spec.slices` | Supported | One Workload per slice. Scaling slices creates or deletes Workloads. |
| Scaling all roles to zero and back | Supported | Workloads are deleted at zero and recreated on scale-up. See [A quick scale through zero leaves a slice Workload with stale counts](#a-quick-scale-through-zero-leaves-a-slice-workload-with-stale-counts). |
| Changing one role's `replicas` while running | Rejected | Requires resizing an admitted Workload. Beta candidate. |
| Template updates that keep the Pod shape | Supported | Requires `maxSurge: 0`. See [Rollouts](#rollouts). |
| Template updates that change the Pod shape | Rejected | See [Validation on update](#validation-on-update). |
| Rollouts with `maxSurge > 0` | Rejected | Requires quota for surge groups. The LWS default is `maxSurge: 0`, so only roles that opt into surge are rejected. Beta candidate. |
| `spec.scalingPolicy.scaleDownDuringRollout` | Accepted, no effect | At scale-to-zero, Kueue deletes the slice Workloads, and the pod-group reconciler deletes the Pods of a slice that has no Workload. `Deferred` therefore cannot keep old groups running. |
| `startupPolicy: LeaderCreated` and `LeaderReady` | Supported | Same handling as LWS. |
| `scaling.mode: External` with `DisaggregatedSetRoleScaler` | Rejected | Beta candidate. |
| `subRoles` | Rejected | Sub-roles relabel live Pods and change counts outside the spec. Re-evaluated for beta. |
| LWS native gang scheduling, role `spec.scheduling` | Rejected | LWS v1.0.0 already adds its `leaderworkerset.sigs.k8s.io/group-replacement` scheduling gate to every leader, so alpha runs with both gates and the e2e tests cover them together. Re-evaluated for beta. |
| `leaderWorkerTemplate.maxGroupRestarts` and `restartBackoff` | Rejected | LWS counts any deleted worker Pod as a group failure, including Pods that Kueue deletes on eviction. A slice preempted `maxGroupRestarts` times would be re-admitted with a group that LWS keeps terminal. Beta candidate. |
| `podTerminationPolicy` | Supported | No Kueue-specific handling. |
| `groupIdentity: Hash` | Rejected | Re-evaluated together with Hash support in the LWS integration. |
| `placementPolicy` without TAS | Supported | Affinity is enforced by kube-scheduler only. |
| `placementPolicy` with TAS | Rejected | TAS does not see the injected affinity. See [Placement policy and Topology Aware Scheduling](#placement-policy-and-topology-aware-scheduling). Beta candidate. |
| LWS exclusive placement annotations with TAS | Rejected | `leaderworkerset.sigs.k8s.io/exclusive-topology` and `leaderworkerset.sigs.k8s.io/subgroup-exclusive-topology` inject affinity that TAS does not see. Supported on a role without TAS annotations. See [Placement policy and Topology Aware Scheduling](#placement-policy-and-topology-aware-scheduling). |
| Co-locating different roles of a slice with TAS | Not in alpha | TAS places each role on its own. Use `placementPolicy` to co-locate roles, for example prefill and decode for KV-cache transfer. Beta candidate together with `placementPolicy` with TAS. |

### Risks and Mitigations

#### The DisaggregatedSet API changes quickly

The DisaggregatedSet API (`disaggregatedset.x-k8s.io/v1`) still gains fields between
LWS releases. LWS v1.0.0 added `subRoles`, `scalingPolicy`, `maxSurge`,
`maxUnavailable` and `status.roleStatuses[].desiredReplicas`, and new LWS template
fields. A future LWS release can add a field that the vendored types do not know.
Kueue cannot reject such a field until it vendors that release.

Mitigations:
- The integration is alpha and disabled by default.
- Supported LWS versions are documented.
- Kueue vendors the LWS version that it validates against, starting with v1.0.0.
- Every `sigs.k8s.io/lws` bump re-runs the DisaggregatedSet e2e suite and re-checks
  the [feature table](#supported-and-unsupported-features).

#### Users who share a namespace can take the admitted slots of a slice

Kueue adopts a Pod into a slice only after the ownership check in
[Pod reconciliation](#pod-reconciliation). The check is not proof of origin.
A user who can create LWS objects in the namespace can create a child LWS owned by
a real DisaggregatedSet, and its Pods pass every check. That user can take or
disrupt the admitted slots of another user's DisaggregatedSet.
A user can also create a Pod that carries the DisaggregatedSet labels and parent
annotation, with an owner reference to an object that does not exist. Kueue treats
it like a Pod whose owner is gone and ungates it, so it runs without quota. With
`manageJobsWithoutQueueName`, this bypasses the policy that every Pod goes through
Kueue.
A Pod in an admitted slot can also request more than the slice reserved, for
example a forged Pod, or a Pod that a mutating webhook, such as a sidecar injector,
made larger than the template.
The LWS and StatefulSet integrations have the same behavior.

Mitigations:
- The integration assumes that users who share a namespace are inside the same
  administrative boundary, as the LWS and StatefulSet integrations do.
- In a multi-tenant namespace, an admin can close the gap with a
  ValidatingAdmissionPolicy that allows only the ServiceAccount of the LWS
  controller to create an LWS owned by a DisaggregatedSet. A documented policy, or
  a joint mechanism with LWS, is a beta criterion.
- The pod-group reconciler checks the requests of each Pod against the effective
  reservation of its PodSet before it ungates the Pod, under the
  `PodIntegrationVerifyRoleRequests` feature gate, which is beta and enabled by
  default in v0.21. A Pod that requests more stays gated with a
  `PodExceedsRoleRequests` warning event, and blocks only its own slot. Users who
  inject sidecars add the sidecar requests to the role templates. When an admin
  disables the gate, these Pods run beyond the quota recorded on the Workload, and
  `ResourceQuota` and `LimitRange` bound the usage.

#### Large DisaggregatedSets create many Pods and Workloads

The design allows at most 100 slices of 1,000 Pods, so 100,000 Pods for one
DisaggregatedSet. There is no lower total limit, because it would be a policy
without scale data to support it. Admins limit the Pod count of a namespace with a
`ResourceQuota`. A lower total limit is revisited if scale tests show a controller
problem.

#### Rollouts can stall or evict every slice

[Rollouts](#rollouts) describes how a rollout runs with Kueue. It has these
consequences for users:
- When an old group stays unready, the DisaggregatedSet planner's extra group
  cannot be adopted, and the rollout stalls until the user raises the role's
  `maxUnavailable`.
- With `waitForPodsReady`, a slice can stay not ready for its whole rollout. Every
  slice rolls out at the same time, so a rollout longer than `recoveryTimeout`
  evicts every slice of the DisaggregatedSet at once, and the service loses all
  capacity.
- A race in Pod adoption can over-count a role and finish the slice Workload as
  `OutOfSync`. The slice stops serving until Kueue recreates its Workload and
  admits it again.

Mitigations:
- The documentation describes the stall, its `BootstrapSurge` and
  `RevisionDrainBlocked` events, and the `maxUnavailable` workaround.
- The documentation asks users to set `recoveryTimeout` above the rollout time of
  the whole DisaggregatedSet, or to use `WaitForPodsReadyMaxNotReady`, as described
  in [Rollouts](#rollouts).
- Integration tests overlap a terminating Pod with its replacement. e2e tests cover
  a full image rollout, a stalled rollout and a rollout with `waitForPodsReady`.
- Beta criteria: quota for surge groups, which also covers the planner's extra
  group, and not counting rollout replacements as a failure of the slice.

#### Changes to the stamped annotations start a rollout

The Kueue DisaggregatedSet webhook re-applies the constant annotations on every
update. If the set of stamped
annotations changes, the next update of a DisaggregatedSet starts a rollout, even
if the update changes nothing else. This happens in these cases:
- a Kueue upgrade changes the stamped annotations;
- an admin enables the integration while a DisaggregatedSet already has the queue
  name label. Kueue manages it from then on, and its next update stamps the
  templates and rolls out every role, also while it has Ready replicas. The new
  Pods stay gated until their slice Workload is admitted;
- a user adds the queue name to an unmanaged DisaggregatedSet, which makes it
  managed, as described in [Webhook](#webhook);
- a namespace gains a default LocalQueue. The next update of an unmanaged
  DisaggregatedSet with no Ready replicas makes it managed and stamps its
  templates. An unmanaged DisaggregatedSet with Ready replicas stays unmanaged and
  can still be updated, as described in [Defaulting](#defaulting).

Mitigations:
- The documentation lists the stamped annotations and these triggers.
- The documentation asks admins to list the DisaggregatedSets that already have a
  queue name before they enable the integration.
- The documentation explains that a running unmanaged DisaggregatedSet becomes
  managed by a namespace default LocalQueue only after its roles are scaled to
  zero.
- A Kueue release that changes the stamped annotations calls it out as
  `ACTION REQUIRED` in its release notes.

#### Scale-down releases quota before Pods terminate

When `spec.slices` decreases, or every role is scaled to zero, the Kueue
DisaggregatedSet reconciler deletes the slice Workloads while the DisaggregatedSet
controller deletes their LWS objects. Deleting a Workload releases its quota at once,
before the slice Pods terminate. During the termination grace period, Pods of the
removed slices and Pods of newly admitted Workloads can run at the same time, beyond
the ClusterQueue quota. The LWS integration behaves the same way on scale-down, as
[KEP-10076](/keps/10076-quota-release-strategy/README.md) documents.

Mitigations:
- The documentation describes the overcommit window.
- An e2e test shows that quota is released on scale-down and that the Pods of the
  removed slices terminate.
- Releasing quota only after the slice Pods terminate, following KEP-10076, is a
  beta criterion.

#### A quick scale through zero leaves a slice Workload with stale counts

Role `replicas` change only through zero. At zero, the Kueue DisaggregatedSet
reconciler deletes the slice Workloads, and it creates new ones on scale-up.
A user can set `replicas` from N to 0 and then to M before the Kueue
DisaggregatedSet reconciler observes the zero state.
The slice Workloads then keep the PodSet counts for N, and Kueue does not replace
them.
With M above N, the Pods above the old counts are not adopted and stay gated, so
the scale-up never completes.

Mitigations:
- The documentation asks users to wait until the slice Workloads are deleted before
  they scale up again.
- A user who hits this scales every role to zero again, waits until the slice
  Workloads are deleted, and then scales up.
- Replacing such a Workload without user action is reviewed again for beta, as
  described in
  [Replacing a slice Workload whose PodSet counts changed](#replacing-a-slice-workload-whose-podset-counts-changed).

## Design Details

### Feature gate and registration

- Feature gate `DisaggregatedSetIntegration`: alpha in v0.21, default `false`.
- Framework name `disaggregatedset.x-k8s.io/disaggregatedset`, set in
  `integrations.frameworks`. It is listed commented-out in the default configuration
  and Helm values, like the integrations whose CRDs are optional.
- The gate guards the Kueue DisaggregatedSet webhook and reconciler. The LWS,
  StatefulSet and Pod integrations defer only to an ancestor whose framework is
  registered, so with the gate disabled they handle child objects as today.
- Enabling the integration also enables the pod integration, as for LWS.
- The integration has its own reconciler instead of the generic suspend-based job
  reconciler, like LWS, because DisaggregatedSet has no `suspend` field.
- If the DisaggregatedSet CRD is not installed, Kueue waits for it before it starts
  the Kueue DisaggregatedSet reconciler, like other integrations.
- Kueue only reads DisaggregatedSets. It never writes the object or its status.

### Disabling the integration

Kueue fails to start when `DisaggregatedSetIntegration` is disabled while the
framework is listed in `integrations.frameworks`, as the SparkApplication
integration does.
An admin who turns off the gate, or downgrades to a Kueue version without the
integration, also removes the framework from the list.

After that, the Kueue DisaggregatedSet reconciler no longer runs.
Existing Workloads stay and keep their quota.
Pods that are already labeled remain members of their pod groups, so the pod-group
reconciler still ungates and evicts them against those Workloads.
Replacement Pods cannot join their groups, because nothing labels them any more.
They still carry the parent annotation from the stamped templates.
If the pod integration is still enabled, they stay gated.
Otherwise, they run outside of Kueue quota.

Admins therefore delete each managed DisaggregatedSet before they disable the
integration, and recreate it afterwards.
Removing the queue name is rejected, and the stamped annotations would stay on the
templates anyway.
Because recovery requires deleting user objects, `kep.yaml` sets `disable-supported`
to `false` for alpha. A safe path to disable the integration is a beta criterion.

### Handling of child objects

No changes are needed in the LWS, StatefulSet or Pod integrations. Each child kind
already defers to a managed ancestor:

- **LeaderWorkerSet.** Kueue walks the owner chain of the child LWS, finds the
  managed DisaggregatedSet, and does not manage the child LWS on its own. The
  mutating webhook of the Kueue LWS integration stamps nothing, and the LWS
  reconciler creates no per-replica Workloads. The webhook shipped by the LWS
  project is not part of Kueue and is not affected.
- **StatefulSet.** The StatefulSet integration skips StatefulSets whose template
  carries a parent annotation of another framework.
- **Pod.** The pod webhook gates every Pod that carries the parent annotation.

The Kueue LWS validating webhook has no ancestor check, so it validates every child
LWS that the DisaggregatedSet controller creates or updates.
If it rejects a child LWS, the DisaggregatedSet controller cannot create or update
it, and the DisaggregatedSet gets no Pods or stops rolling out. The error appears
only in the events and logs of the DisaggregatedSet controller.
To prevent this, on a managed DisaggregatedSet the Kueue DisaggregatedSet webhook
rejects everything that the Kueue LWS validating webhook rejects on a child LWS:

- The Kueue labels and annotations that the LWS webhook checks on the LWS object are
  forbidden in role metadata, which becomes the metadata of the child LWS. For
  example, `kueue.x-k8s.io/admission-gated-by` added to role metadata on update
  would make the LWS webhook reject the update of the child LWS, because the
  annotation cannot be added after creation.
- Role templates, which become the templates of the child LWS, go through the same
  TAS and slice-size checks as in the LWS integration.

[Validation on create](#validation-on-create) lists these checks.

A child LWS defers to its parent only while the DisaggregatedSet is managed.
The DisaggregatedSet controller copies role metadata, `spec.roles[].metadata`, to
the child LWS, and the leader and worker templates to the Pods.
On an unmanaged DisaggregatedSet, a `kueue.x-k8s.io/queue-name` label in those places
keeps today's behavior, described in [Motivation](#motivation): the LWS integration
manages each child LWS on its own, or the pod integration manages the Pods.
Kueue applies the feature table and label checks only to managed DisaggregatedSets.

The namespace default LocalQueue changes when the integration is enabled.
Kueue does not default the queue name of an object whose controller owner has the
kind of an enabled integration, whether or not that owner is managed.
A new child LWS of an unmanaged DisaggregatedSet therefore no longer gets the
default LocalQueue, and runs outside Kueue unless its role metadata sets a queue
name.
The default LocalQueue makes a new DisaggregatedSet managed, so this affects only a
DisaggregatedSet that stays unmanaged in such a namespace: one that has Ready
replicas, as described in [Defaulting](#defaulting).
Its next rollout creates child LWS objects that Kueue does not manage.
The documentation describes this change.

On a managed DisaggregatedSet, the role labels have no effect, because the queue
name and priority class come from the DisaggregatedSet metadata.
Changing them still triggers a rollout, because role metadata and templates are part
of the revision hash.
This is why [Validation on create](#validation-on-create) rejects them on a managed
DisaggregatedSet.

### Webhook

#### Defaulting

The mutating webhook runs on create and update:

1. It applies the namespace default LocalQueue and the default
   WorkloadPriorityClass to the DisaggregatedSet, as for other integrations.
   On update, it applies each default only while every role reports zero Ready
   replicas in the `status.roleStatuses[]` of the old object. This is the Ready-replicas
   rule that [Validation on update](#validation-on-update) enforces for adding the queue name
   and the priority class. Without it, the default would be added to every update
   of a running unmanaged DisaggregatedSet and then rejected, including an update
   that scales every role to zero. A running unmanaged DisaggregatedSet therefore
   stays unmanaged after its namespace gains a default LocalQueue, until its roles
   are scaled to zero. The LWS webhook applies the same guard to both defaults.
2. If Kueue manages the DisaggregatedSet, it stamps every role's leader and
   worker templates with the `pod-suspending-parent` and `pod-group-serving`
   annotations. Unlike the LWS webhook, it does not set
   `kueue.x-k8s.io/pod-index-offset`. TAS uses the offset only together with a
   Pod index label, which alpha leaves unset, so the annotation would have no
   effect. It is added with the per-group index in
   [TAS rank ordering](#tas-rank-ordering).

Pod templates are part of the DisaggregatedSet revision hash, so the webhook stamps
only these two constant values. It does not write the queue name or priority class
to templates, as the LWS integration does. The Kueue DisaggregatedSet reconciler
patches the queue name onto Pods instead, as described in
[Pod reconciliation](#pod-reconciliation), and the Workload reads the priority from
the DisaggregatedSet. Changing the queue name or priority class therefore never
starts a rollout.
Because the webhook re-applies the same values on update, a client that re-applies
the original manifest without the stamped annotations, as GitOps tools do, produces
no template change.

#### Validation on create

On create, the validating webhook checks only managed DisaggregatedSets. It runs
these checks:

- the queue name;
- the `kueue.x-k8s.io/queue-name` and `kueue.x-k8s.io/priority-class` labels are
  forbidden in role metadata and in the leader and worker templates, for the reason
  given in [Handling of child objects](#handling-of-child-objects);
- the `kueue.x-k8s.io/elastic-job`, `kueue.x-k8s.io/elastic-job-scale-up-strategy`,
  `kueue.x-k8s.io/admission-gated-by` and `kueue.x-k8s.io/wait-for-pods-ready`
  annotations are forbidden in role metadata, so the Kueue LWS validating webhook
  accepts every child LWS, as described in
  [Handling of child objects](#handling-of-child-objects). The admission-gate and
  `waitForPodsReady` annotations are set on the DisaggregatedSet metadata instead;
- the maximum membership of a slice and the size of the role templates are within
  the limits in [Workload PodSet limit](#workload-podset-limit);
- TAS annotations on each role template, using the existing TAS validation;
- the TAS group rules on the PodSets that Kueue builds, with the `role-<role>` group
  names, as in the LWS integration. Both PodSets of a group must use the same
  required or preferred topology and agree on topology spreading.
  A DisaggregatedSet with every role at zero has no slice Workloads, so the rules
  that depend on PodSet counts are skipped for it;
- `kueue.x-k8s.io/podset-group-name` is used only as described in
  [Placement policy and Topology Aware Scheduling](#placement-policy-and-topology-aware-scheduling);
- the 18-PodSet limit and the length of the generated PodSet names;
- the generated PodSet names are unique. For example, a role `foo` with a leader
  template and a role `foo-leader` without one would both produce `foo-leader`;
- the elastic-job annotation is forbidden;
- the unsupported features in the [feature table](#supported-and-unsupported-features)
  are rejected.

#### Validation on update

On every update, managed or not, the validating webhook applies the same queue-name
rules as the LWS integration:

- removing the queue name is rejected;
- adding or changing the queue name is allowed only while every role reports zero
  Ready replicas in the `status.roleStatuses[]` of the old object, and no slice
  Workload of the DisaggregatedSet has reserved quota.

Adding a queue name to an unmanaged DisaggregatedSet makes it managed, and the
mutating webhook stamps its templates, which starts a rollout of every role. No Pod
is Ready at that point, so no serving capacity is lost. Pods that are running but
not yet Ready, for example while loading a model, use resources outside quota until
the rollout replaces them.

On update of a managed DisaggregatedSet, it also runs these checks:

- the same unsupported-feature, label, annotation and Pod count checks as on create;
- the same priority-class rules as the LWS integration: adding a priority class is
  rejected while any role has Ready replicas, removing it is always rejected, and
  changing it to another class is allowed;
- the list of roles is immutable, so roles cannot be added, removed, renamed or
  reordered. PodSets are built in role order;
- per role, `leaderWorkerTemplate.size` and the presence of a leader template are
  immutable;
- per role, the leader and worker Pod shapes are immutable. The image,
  environment, command and arguments can change. The rule is the one of the LWS
  integration, with one difference: it compares effective requests, where a
  container without a request for a resource uses its limit. The API server
  applies this default to Pods but not to templates, so a template that sets only
  `limits`, as in [Story 1](#story-1-atomic-admission-of-a-disaggregated-model-server),
  would otherwise accept a larger GPU limit. The replacement Pods would then
  request more than the slice reserved and stay gated, stalling the rollout;
- per role, the TAS annotations on the leader and worker templates are immutable.
  The shape rule covers only the Pod spec, and an existing slice Workload never
  refreshes its `TopologyRequest`, so a changed annotation would leave replacement
  Pods on the old placement;
- role `replicas` may change only when the old spec or the new spec has every static
  role at zero;
- `spec.slices` may change.

### Workload construction

For each slice index `i` in `[0, slices)`, the Kueue DisaggregatedSet reconciler
ensures one Workload with the properties below.

#### Identity and ownership

- **Name.** Built from `<ds-name>-<i>` and the DisaggregatedSet UID, with the same
  naming scheme as other integrations.
- **Ownership.** An owner reference to the DisaggregatedSet that is not a
  controller reference, as in the LWS integration, so Workloads are
  garbage-collected with it. The pod-group reconciler skips a prebuilt Workload that
  another object controls. Like LWS, no finalizer is put on the
  DisaggregatedSet.
- **Labels and annotations.** The job UID label, the job-owner annotations, and
  `kueue.x-k8s.io/component-workload-index: "<i>"`. The queue name and priority come
  from the DisaggregatedSet.
- **Workload-level annotations.** The Kueue DisaggregatedSet reconciler copies the
  annotations listed in
  [Interactions with Kueue features](#interactions-with-kueue-features) to every
  slice Workload on create and update, as the LWS integration does.

#### PodSets

For each role, in spec order, the Workload has these PodSets:

- With a leader template: `<role>-leader` with count `replicas`. If `size > 1`,
  also `<role>-worker` with count `replicas × (size - 1)`. Unlike the LWS
  integration, a worker PodSet with count zero is omitted, because all roles share
  the 18-PodSet limit of one Workload.
- Without a leader template: `<role>` with count `replicas × size`.
- Pod templates are taken from the role spec. Labels and annotations prefixed with
  `leaderworkerset.sigs.k8s.io` and `disaggregatedset.x-k8s.io` are dropped, as the
  LWS integration does.
- With TAS, `TopologyRequest` is built from the role template annotations.

#### Creation, deletion and recovery

The Kueue DisaggregatedSet reconciler creates missing Workloads and deletes
Workloads for slice indexes greater than or equal to `slices`. It deletes all
Workloads when every role is scaled to zero.

The Kueue DisaggregatedSet reconciler does not replace an existing slice Workload
when the spec changes.
Template changes, such as a new image or environment variable, keep the Pod shape
and the TAS annotations, as described in
[Validation on update](#validation-on-update), so a rollout needs no new Workload.
Role `replicas` change only through zero, where the Workloads are deleted and
created again.
The exception is described in
[A quick scale through zero leaves a slice Workload with stale counts](#a-quick-scale-through-zero-leaves-a-slice-workload-with-stale-counts).

The Kueue DisaggregatedSet reconciler recovers a slice Workload that the
pod-group reconciler marked `Finished` with reason `OutOfSync`, as described in
[Rollouts](#rollouts). A finished Workload has released its quota and cannot be
admitted again. In the same reconcile that finishes the Workload, the pod-group
reconciler deletes the ungated Pods of the slice. The recovery has these steps:

1. Once no ungated Pod of the slice remains, the Kueue DisaggregatedSet reconciler
   deletes the Workload and creates a new one from the current spec.
2. It emits a `WorkloadRecreated` event on the DisaggregatedSet.
3. The StatefulSets recreate the Pods gated, and the new Workload waits for
   admission like any other.

Each recovery stops the slice and sends it back through admission, so it cannot loop
faster than the slice is re-admitted.
A slice Workload finished for any other reason is left alone.

A slice Workload that Kueue deactivated is also left alone.
Kueue deactivates a Workload when it exceeds the `backoffLimitCount` of
`waitForPodsReady`, or when an admission check is `Rejected`.
The slice then stays inactive: its Workload has `spec.active: false` and the
`Evicted` condition, and its Pods are recreated gated and stay gated.
The other slices keep running.
A rollout does not bring the slice back, because new-revision Pods join the same
Workload.
To admit the slice again, the user sets `spec.active` to `true` on its slice
Workload, as for any deactivated Workload, and Kueue queues it again.
The LWS integration does not reactivate the Workload of a group either.

#### Queue and priority updates

The Kueue DisaggregatedSet reconciler updates the queue name of existing Workloads.
A Workload that has reserved quota keeps its queue, because it is immutable while
quota is reserved.
Priority follows the shared priority-update rule of the job reconciler:

- a change of the priority-class label to another WorkloadPriorityClass is applied
  to every slice Workload, including those with reserved quota;
- a Workload that reserved quota without a priority class is left alone, because a
  class can no longer be added;
- the numeric value of an unchanged class is not re-resolved on ordinary
  reconciles. It is refreshed only together with a class change of a sibling
  Workload.

After a queue change, slices of one DisaggregatedSet can therefore use different
queues until the older slices are evicted or recreated. The LWS integration
behaves the same way across its per-group Workloads.

### Workload PodSet limit

A Workload can have at most 18 PodSets. A role with a leader template and
`size > 1` uses two PodSets, and any other role uses one. The Kueue DisaggregatedSet
webhook rejects a DisaggregatedSet whose slice would need more than 18 PodSets.
The DisaggregatedSet API allows up to 10 roles. Ten roles fit when at most eight of
them use two PodSets: eight such roles and two others need exactly 18.

The limit comes from the size of the slice Workload. The pod-group reconciler adds
every adopted Pod of the slice as an owner of the Workload.
Adoption keeps the members of a role within its PodSet count, as described in
[Rollouts](#rollouts).
The bound below still keeps room per role for `maxUnavailable` groups that
are leaving the slice and one extra group from the DisaggregatedSet planner.
Lowering the bound to the PodSet counts is a beta candidate.
The maximum membership of a slice is:

```
sum over roles of (replicas + maxUnavailable + 1) × size
```

The Kueue DisaggregatedSet webhook rejects a DisaggregatedSet whose maximum
membership is more than 1,000 Pods, with `maxUnavailable` resolved to a group
count. It runs the check on create and on every update, including a change of
`maxUnavailable`.

The Workload also copies the role templates, which the Pod limit does not bound.
The Kueue DisaggregatedSet webhook therefore limits the role templates, serialized
as Kueue copies them into PodSets, to 512 KiB in total. It also rejects a
DisaggregatedSet whose projected slice Workload would not fit safely below the
1.5 MiB object limit:

```
role templates + maximum membership × (owner reference + TAS assignment per Pod) + fixed metadata
```

With the `TopologyAwareScheduling` feature gate enabled, the TAS term assumes the
worst-case assignment, because the webhook cannot know which ClusterQueue or
Topology the slice is admitted to. This applies also when no role template has a
TAS annotation, because a ClusterQueue with only TAS flavors assigns a topology to
every Pod. A size test calibrates the terms. The resulting limits are:

| Role templates | TAS feature gate disabled | TAS feature gate enabled (default) |
| :--- | :--- | :--- |
| Small | 1,000 Pods | about 750 Pods |
| 512 KiB | 1,000 Pods | about 435 Pods |

Raising the limit needs a Workload that does not list every Pod as an owner, which
is a beta candidate.

### Placement policy and Topology Aware Scheduling

`spec.placementPolicy` injects pod affinity and anti-affinity rules into the child
LWS templates. The rules co-locate the roles of a slice in one topology domain and
spread slices across domains. TAS does not see these rules. If both are used,
Kueue may admit a slice into a domain that the injected affinity cannot satisfy, and
the Pods stay pending while holding quota.

In alpha, the Kueue DisaggregatedSet webhook rejects a managed DisaggregatedSet that combines TAS
annotations on a role template with a `placementPolicy.type` other than `None`.
Users choose one of two options:

- **Kueue TAS.** Set `kueue.x-k8s.io/podset-required-topology` or
  `kueue.x-k8s.io/podset-preferred-topology` on the role templates. TAS places each
  PodSet on its own.
  With `podset-required-topology`, TAS places all leaders of a role in one domain
  and all its workers in one domain. `podset-preferred-topology` prefers one domain
  but can spread a PodSet over several.
  A TAS PodSet group needs one PodSet with count 1. In a DisaggregatedSet, the
  leader PodSet has count `replicas`, so `kueue.x-k8s.io/podset-group-name` works
  only for a role with a leader template, `size > 1` and `replicas: 1`, which is
  the same shape as one LWS Workload. `replicas: 0` is also accepted, so the role
  can be scaled to zero and back. Both templates of the role must carry the same
  group name. The Kueue DisaggregatedSet webhook rejects any other use.
  All roles share one Workload, so the same group name on two roles would join their
  PodSets. After it checks that both templates carry the same group name, Kueue
  therefore replaces it in the Workload with `role-<role>`. Role names are unique
  and at most 63 characters, so these group names cannot collide and stay within the
  256-character limit of the Workload field. Placing each leader with its own workers needs a
  per-group index, which is the beta candidate in
  [TAS rank ordering](#tas-rank-ordering).
- **DisaggregatedSet placement policy.** Kueue only enforces quota, and the
  kube-scheduler enforces the injected affinity.

The LWS exclusive placement annotations,
`leaderworkerset.sigs.k8s.io/exclusive-topology` and
`leaderworkerset.sigs.k8s.io/subgroup-exclusive-topology`, cause the same conflict
inside one role.
LWS injects affinity rules that give each group, or sub-group, a topology domain of
its own, and TAS does not see these rules.
The Kueue DisaggregatedSet webhook therefore also rejects a role that has TAS
annotations on a template and one of these annotations in its role metadata or in
a template.
Without TAS annotations, the annotations are accepted, and the kube-scheduler
enforces the affinity.

Both checks look only at the TAS annotations of the role templates.
A ClusterQueue that has only TAS flavors assigns a topology to every Pod, and the
webhook cannot know the ClusterQueue of a slice.
In such a ClusterQueue, a DisaggregatedSet with a placement policy or an exclusive
placement annotation is accepted, and its Pods can stay pending while the slice
holds quota.
The documentation describes this.

`ExclusiveSlice` has two parts, and TAS can only express the first one today:

- **Co-location inside a slice.** All roles of a slice share one domain. This maps
  to one TAS PodSet group that spans all PodSets of the slice Workload, at
  `placementPolicy.topology`. It requires lifting the TAS limit of exactly two
  PodSets per group.
- **Spread across slices.** Different slices of the same DisaggregatedSet use
  different domains. Each slice is its own Workload, and TAS has no rule that keeps
  one Workload out of the domains used by another. The DisaggregatedSet controller
  would still inject the spread anti-affinity. TAS could then pin a slice to a
  domain that the anti-affinity forbids, and the slice would stay pending while
  holding quota.

The beta plan therefore offers slice co-location through TAS with
`placementPolicy: None`. Combining TAS with `ExclusiveSlice` stays rejected until
TAS can avoid the domains used by sibling slices, which needs a separate TAS
proposal. `ExclusiveTopology` remains affinity-only, because TAS cannot express
exclusivity between Workloads.

### TAS rank ordering

In alpha, TAS is supported on role templates without rank-based ordering.
Inside a slice Workload, a role's worker PodSet contains several LWS groups. The
natural mapping is `subGroupIndexLabel: leaderworkerset.sigs.k8s.io/group-index` and
`podIndexLabel: leaderworkerset.sigs.k8s.io/worker-index`, as JobSet does with job
indexes. During a rollout, old and new revisions are separate LWS objects whose group
indexes overlap, so Kueue leaves the index labels unset.

Without the index labels, Kueue assigns the Pods of a PodSet to the admitted
domains in no fixed order.
This limits `kueue.x-k8s.io/podset-slice-required-topology` in alpha.
TAS keeps each TAS slice in one domain, but the Pods in that domain can come from
different LWS groups.

The beta candidate is a slot index that Kueue assigns when it patches a Pod.
With `maxSurge: 0`, a new group always replaces a drained one, so it takes the freed
slot, and `podIndexLabel` points to the Kueue label.
Pods are then placed by index, which removes this limit.

### Pod reconciliation

The Kueue DisaggregatedSet reconciler watches Pods labeled
`disaggregatedset.x-k8s.io/name` that carry the DisaggregatedSet parent annotation.
Any user who can create Pods in the namespace can set that label, so a Pod must not
join an admitted slice by carrying it alone. The Kueue DisaggregatedSet reconciler
adopts a Pod only when it passes this ownership check:

- the controller owner chain of the Pod reaches the DisaggregatedSet through one of
  its child LWS objects, with every link verified by UID. Leader Pods are owned by
  the leader StatefulSet, which is owned by the LWS. Worker Pods are owned by a
  worker StatefulSet, which is owned by the leader Pod;
- the Pod name is `<statefulset-name>-<ordinal>`, with an ordinal in the range of
  the StatefulSet. A leader StatefulSet numbers its Pods from `0` to `replicas - 1`.
  A worker StatefulSet starts at ordinal `1`, so its Pods are numbered from `1` to
  `replicas`. This catches a Pod whose owner reference points to a real
  StatefulSet that did not create it;
- the slice, role and revision labels match the child LWS.

A Pod that fails the check is not adopted and stays gated. The Kueue
DisaggregatedSet reconciler emits a `PodNotAdopted` event on the Pod that names the
failed check. The check is not proof of origin, as described in
[Users who share a namespace can take the admitted slots of a slice](#users-who-share-a-namespace-can-take-the-admitted-slots-of-a-slice).

The Kueue DisaggregatedSet reconciler adopts a Pod that passes the check only into
a free slot, that is, while the Pod's role in its slice has fewer members than the
PodSet count. Pods are adopted oldest first. A Pod that does not fit stays gated
and is not adopted until a member is gone, as described in [Rollouts](#rollouts).
Adoption is one patch that sets:

- `kueue.x-k8s.io/managed: "true"`;
- the pod-group name and the prebuilt Workload name, both set to the Workload of the
  Pod's slice, taken from the `disaggregatedset.x-k8s.io/slice` label;
- `kueue.x-k8s.io/pod-group-total-count`, set to the total Pod count of the slice;
- the role-hash annotation, set to the PodSet name. The leader is the Pod with
  `leaderworkerset.sigs.k8s.io/worker-index: "0"` when the role has a leader
  template;
- the `kueue.x-k8s.io/queue-name` label, only while the Pod still carries the
  Kueue scheduling gate. The pod webhook makes the label immutable once the Pod is
  ungated, so a patch on a running Pod would be rejected, as the LWS integration
  guards against. The Workload, not the Pod label, decides which queue a slice uses.

Ungating, eviction and finalizer handling are done by the existing pod-group
reconciler. If the DisaggregatedSet, the child LWS or the
StatefulSet is gone, for example after a delete with `--cascade=orphan`, Kueue no
longer manages the Pods. The Kueue DisaggregatedSet reconciler then removes the Kueue
scheduling gates, so the Pods do not stay gated forever, as the LWS integration does.
An owner recreated under the same name, with another UID, did not create the Pod.
The Pod stays gated until the garbage collector removes it.
This differs from a Pod that fails the ownership check while its owners exist,
which stays gated.

### Rollouts

A change to any role template starts a new revision of the whole DisaggregatedSet.
Every role of every slice then rolls out at the same time, as described in
[Appendix: DisaggregatedSet behavior](#appendix-disaggregatedset-behavior).
With `maxSurge: 0`, in each slice and for each role, the DisaggregatedSet controller
drains up to `maxUnavailable` old groups, then creates new-revision groups in their
place, in a new child LWS.
New-revision Pods carry the same slice and role labels and have the same shape, so
they join the existing slice Workload and are ungated against its admitted quota.
A rollout needs no extra quota and never replaces a Workload.

#### Overlapping Pods

A new-revision Pod can appear while the old Pod it replaces is
still terminating. The new Pod has another name, because it belongs to another child
LWS, so both Pods exist at the same time. The LWS integration does not see this
overlap, because a StatefulSet recreates a Pod with the same name only after the old
Pod is gone.
The pod-group reconciler counts the terminating Pod as a member. When a role has
more members than its PodSet count, it marks a prebuilt Workload `Finished` with
reason `OutOfSync`.
To avoid this, the Kueue DisaggregatedSet reconciler adopts a new-revision Pod only
into a free slot, as described in [Pod reconciliation](#pod-reconciliation). The Pod
stays gated until the Pod it replaces is gone. The cost is a later start of the new
Pod, not extra quota or Pod churn.
The adoption check reads a cache, so a race can still over-count a role. The slice
is then recovered as described in
[Creation, deletion and recovery](#creation-deletion-and-recovery).

#### Extra group from the DisaggregatedSet planner

When the unavailability budget
is used, for example by an old group that crash-loops, the DisaggregatedSet planner
creates one extra new-revision group per role, even with `maxSurge: 0`. It then
waits for that group to become Ready before it drains more old groups.
The extra group has no free slot, so its Pods are not adopted and stay gated. The
rollout stays blocked with `BootstrapSurge` and `RevisionDrainBlocked` events.
If the old group cannot become Ready, for example when the rollout fixes a crashing
version, users raise the role's `maxUnavailable` by the number of old groups that
cannot recover. `rolloutStrategy` is not part of the revision hash, so this does
not start another rollout. The role can briefly have fewer Ready groups.

#### Unschedulable fallback of the DisaggregatedSet planner

The DisaggregatedSet planner releases
old capacity when a target Pod has been `PodScheduled=False/Unschedulable` for one
minute. Kueue-gated Pods report the reason `SchedulingGated`, not `Unschedulable`,
so gating does not trigger the fallback.

#### Rollouts with `waitForPodsReady`

A slice Workload has `PodsReady=True` only when every Pod
of every role in the slice is Ready. During a rollout, a replaced group is not Ready
while its model loads. Groups of different roles load at overlapping times, so the
slice can stay not ready for the whole rollout, and `recoveryTimeout` counts from
the first replaced group. A rollout of a slice that takes longer than
`recoveryTimeout` evicts every role and group of the slice. Every slice rolls out at
the same time, so this can evict every slice of the DisaggregatedSet at once.
Users avoid this in one of two ways:

- Set `recoveryTimeout` above the rollout time of the DisaggregatedSet. With the
  alpha `WorkloadLevelWaitForPodsReady` feature gate, users can set it on one
  DisaggregatedSet through the workload-level `waitForPodsReady` annotation.
  Validation requires that value to be above 0 and at most
  `waitForPodsReady.maxTimeoutOnWorkload`, which defaults to 2h. A longer rollout
  also needs the admin to raise that limit.
- With the alpha `WaitForPodsReadyMaxNotReady` feature gate, keep the slice ready
  while a rollout replaces groups. Users set the
  `kueue.x-k8s.io/pod-group-max-not-ready-count` annotation to the same value in
  every leader and worker template. To cover a rollout, the value is the sum over
  roles of `maxUnavailable × size`, and it must be below the Pod count of the slice.
  The pod-group reconciler uses the lowest value across the Pods of the slice, so a
  template without the annotation means 0. The value counts not-ready Pods across
  all roles of the slice, so a value that covers a rollout also keeps the slice
  ready while every Pod of a small role is down.
  Changing the value starts a rollout, because the templates are part of the
  DisaggregatedSet revision.

### Interactions with Kueue features

| Kueue feature | Behavior with DisaggregatedSet |
| :--- | :--- |
| Topology Aware Scheduling | Supported on role templates, without rank-based ordering in alpha. See [Placement policy and Topology Aware Scheduling](#placement-policy-and-topology-aware-scheduling) and [TAS rank ordering](#tas-rank-ordering). |
| `waitForPodsReady` | A slice Workload is ready when every Pod of the slice is Ready, so model loading counts toward `timeout`. Rollouts and group restarts make it not ready again. `recoveryTimeout`, which defaults to `timeout`, then evicts the whole slice. One unready Pod in any role evicts every role and group of the slice, where the LWS integration evicts only one group. Users set `timeout` above the model loading time. For rollouts, see [Rollouts](#rollouts). |
| `WaitForPodsReadyMaxNotReady` | With the feature gate enabled, the `kueue.x-k8s.io/pod-group-max-not-ready-count` annotation in the role templates reaches every Pod of the slice, and the slice Workload stays ready while at most that many Pods of the slice are not Ready. The count spans all roles of the slice, not each role. With the gate disabled, the annotation has no effect. |
| `WorkloadLevelWaitForPodsReady` | With the feature gate enabled and `DisableWaitForPodsReady` disabled, the Kueue DisaggregatedSet webhook validates the workload-level `waitForPodsReady` annotation, and the Kueue DisaggregatedSet reconciler copies it to every slice Workload. Otherwise, Kueue ignores the annotation. |
| `AdmissionGatedBy` | With the feature gate enabled, the Kueue DisaggregatedSet webhook validates the admission-gate annotation, the Kueue DisaggregatedSet reconciler copies it to every slice Workload, and a slice is not admitted while the annotation is set. With the gate disabled, Kueue ignores the annotation. |
| Admission checks, such as ProvisioningRequest | Apply to the slice Workload. Their PodSet updates are applied to each Pod when it is ungated, as for other pod groups. |
| WorkloadPriorityClass and preemption | Supported. The priority class is read from the DisaggregatedSet metadata, with the same update rules as LWS. Preemption evicts the whole slice. |
| Fair sharing | No special handling. Slice Workloads are ordinary Workloads. |
| `manageJobsWithoutQueueName` | A DisaggregatedSet without a queue name in a namespace that `managedJobsNamespaceSelector` selects is managed, as for other integrations. |
| Partial admission | Not supported. A slice is admitted as a whole. |
| Elastic jobs, `kueue.x-k8s.io/elastic-job` | Rejected, as for LWS. |
| MultiKueue | Supported since v0.22. Every slice of a DisaggregatedSet runs on the same worker cluster. See [MultiKueue](#multikueue). |
| Dynamic Resource Allocation | No integration-specific handling, as for the other integrations without DRA-specific code. Not tested in alpha. |
| LeaderWorkerSet, StatefulSet and Pod integrations | No changes. The Kueue LWS validating webhook still checks child LWS objects. See [Handling of child objects](#handling-of-child-objects). |

### MultiKueue

A DisaggregatedSet has one Workload per slice, but a single DisaggregatedSet on the
worker cluster that all its slices share. The adapter follows the LWS adapter, which
has the same shape with one Workload per group.

**Dispatch.** The adapter reports the expected number of slice Workloads and the
index of each, so the MultiKueue controller waits until every slice Workload exists,
lets the one that became dispatchable first select the worker, and sends the others to
that worker. A slice is dispatchable when it has quota and its other admission checks are
`Ready`. The lowest index wins when several slices became dispatchable in the same second.
A slice that still waits for quota or for another check before nominating workers
therefore never blocks a dispatchable slice, for example when the ClusterQueue has
quota for one slice only. After nomination, it remains primary while it holds quota,
even if another check changes. A slice that is added or re-admitted later follows the
slices that already have a worker.
Slices of one DisaggregatedSet never run on different workers.

**Slices on the worker.** The remote DisaggregatedSet has all the slices of the
local one, also while only some of them are admitted. It carries the
`kueue.x-k8s.io/multikueue-origin` label and the UID of the local DisaggregatedSet in
the `kueue.x-k8s.io/multikueue-origin-uid` annotation. The Kueue DisaggregatedSet
reconciler on the worker names the slice Workloads after that UID, so that Pods join
the Workloads that MultiKueue copied. It creates no Workloads itself, so the Pods of a
slice that is not dispatched stay gated.

The annotations in which the DisaggregatedSet controller of the manager records its own
state, `disaggregatedset.x-k8s.io/revision-hash-version` and
`disaggregatedset.x-k8s.io/max-unavailable`, are not copied. LWS installs a
ValidatingAdmissionPolicy that rejects them from any other writer.

**Removal of one slice.** Eviction, preemption or removal of a slice deletes only its
remote Workload, and the pod-group reconciler on the worker stops its Pods. The
remote DisaggregatedSet is deleted with the last slice that is admitted on, or
nominated to, the worker. When the DisaggregatedSet is deleted while the worker is
disconnected, the MultiKueue garbage collector deletes the remote one after the worker
reconnects, unless another slice still has a Workload on the manager. With
`multiKueue.gcInterval: 0` the garbage collector is disabled, and the remote one stays.

**Recreation under the same name.** A remote DisaggregatedSet whose origin UID differs
from the UID of the local one belongs to an earlier DisaggregatedSet. The adapter
deletes it and creates a new one.

**Changes of the spec.** The remote DisaggregatedSet outlives single slices, so the
changes that the Kueue DisaggregatedSet webhook accepts are copied to it:

- `slices` is always copied, for scaling up and down.
- The rest of the spec, such as the role templates and the rollout strategy, is
  copied while the `MultiKueueRemoteSpecSync` feature gate is enabled, which is the
  default. It is copied in one patch together with `slices`. A new template then never
  reaches the worker without the strategy that limits its rollout, and LWS accepts
  an update that finishes a partial `Slices` canary and changes `slices`. The worker
  then rolls out the change within the quota of each slice, as described in
  [Rollouts](#rollouts).
- Role `replicas` are not copied. They change only through zero, which deletes every
  slice Workload and with them the remote DisaggregatedSet.

When the worker answers `Forbidden` to that patch, the manager logs the error and patches
`slices` on its own. If that is `Forbidden` too, the manager logs it, and the slices that
run on the worker are not affected. The admission check of a slice that the remote
DisaggregatedSet then lacks does not become `Ready`, because the slice has no Pods. Any
other error is returned, and the sync is retried.

**Recovery.** When the pod-group reconciler on the worker finishes a remote slice
Workload as `OutOfSync`, the MultiKueue controller sets the admission check of the
slice to `Retry`, and the slice is dispatched again.

**Status.** DisaggregatedSet has no `managedBy` field, so the DisaggregatedSet
controller on the manager also creates Pods, which stay gated, and reports their
status. The status of the remote DisaggregatedSet is therefore not copied, as for LWS
and StatefulSet.

**`waitForPodsReady`.** The Pods on the manager stay gated, so a slice never becomes
ready there. With `waitForPodsReady` on the manager, which is enabled by default, the
slice is evicted after `timeout`, also when its Pods on the worker are ready. LWS and
StatefulSet have the same limitation. Until it is solved, users enable the
`DisableWaitForPodsReady` feature gate on the manager. `waitForPodsReady` can stay enabled
on the workers.

### Observability

There are no new metrics in alpha. Admission, eviction and preemption are visible
through the standard Workload metrics and conditions. The Kueue DisaggregatedSet
reconciler emits events on the DisaggregatedSet when a Workload is created, deleted
or recreated after `OutOfSync`, and when the workload-level annotations are updated. It emits a
`PodNotAdopted` event on a Pod that fails the ownership check in
[Pod reconciliation](#pod-reconciliation).
The existing `PodExceedsRoleRequests` event of the pod-group reconciler marks an
adopted Pod that stays gated because it requests more than its PodSet reserves.
The Kueue DisaggregatedSet webhook rejects invalid DisaggregatedSets, such as one
over the PodSet limit or with an unsupported feature, so those never reach the
Kueue DisaggregatedSet reconciler.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

- Kueue vendors `sigs.k8s.io/lws` v1.0.0.
- The e2e environment installs LWS v1.0.0, which includes the DisaggregatedSet CRD
  and controller, for tests labeled `feature:disaggregatedset`.
- The extended and TAS extended e2e suites, which presubmit runs, select the
  `feature:disaggregatedset` tests and run them with the integration enabled.
- The integration test environment installs the DisaggregatedSet CRD.

#### Unit tests

- PodSet construction, including a leader role with `size: 1` that produces no
  worker PodSet, per-slice Workload naming, webhook defaulting and validation,
  ownership-checked Pod adoption, and Pod labeling.
- The MultiKueue adapter: creating and updating the remote DisaggregatedSet, and the
  names, count and index of its slice Workloads. On a worker, the reconciler creates
  no Workloads and names them after the manager UID.
- The integration cannot be set up while the `DisaggregatedSetIntegration` feature
  gate is disabled, and listing the framework enables the pod integration.

#### Integration tests

Integration tests run without the LWS controllers, so the tests create child LWS
objects, StatefulSets and Pods directly.

##### Webhook tests

In the webhook suite, which runs only the Kueue webhooks:

- defaulting stamps only the constant annotations;
- unsupported features are rejected on a managed DisaggregatedSet and accepted on
  an unmanaged one;
- a role with TAS annotations and an LWS exclusive placement annotation, in role
  metadata or in a template, is rejected, and the same annotation is accepted on a
  role without TAS annotations;
- a queue-name or priority-class label in role metadata or in a leader or worker
  template is rejected on a managed DisaggregatedSet and accepted on an unmanaged
  one;
- the elastic-job, admission-gate and `waitForPodsReady` annotations in role
  metadata are rejected on a managed DisaggregatedSet;
- a slice whose maximum membership is more than 1,000 Pods is rejected, also when
  an update raises `maxUnavailable`;
- role templates larger than 512 KiB in total are rejected;
- a DisaggregatedSet whose projected slice Workload size is over the limit is
  rejected, with and without TAS annotations, using the TAS budget whenever the
  `TopologyAwareScheduling` feature gate is enabled;
- roles whose generated PodSet names collide are rejected;
- `podset-group-name` is rejected unless the role has a leader template,
  `size > 1`, `replicas: 1` and the same group name on both templates;
- two roles that use the same group name get separate TAS groups, named
  `role-<role>`, also when a role name with a dash could otherwise form the same
  name, and a 63-character role name produces a valid group name;
- a TAS group whose two templates use different topology annotations, such as
  required on one and preferred on the other, or different topology spreading,
  is rejected;
- `pod-index-offset` is never stamped;
- adding a priority class is rejected while any role has Ready replicas, removing
  it is always rejected, and changing it is accepted;
- immutability rules for size, shape, TAS annotations, roles and replicas;
- removing the queue name is rejected, and adding or changing it is accepted only
  while every role has zero Ready replicas and no slice Workload has reserved quota,
  on managed and unmanaged DisaggregatedSets;
- re-applying a manifest without the stamped annotations leaves templates unchanged;
- the workload-level `waitForPodsReady` and admission-gate annotations are
  validated on create and update when their feature gates are enabled, and
  ignored when they are disabled.

##### Controller tests

In the controller suite, which runs the Kueue reconcilers, scheduler and webhooks:

- one Workload per slice with the expected PodSets;
- the Kueue LWS webhook, which this suite runs, accepts a child LWS built from the
  role metadata and templates of a managed DisaggregatedSet that uses TAS
  annotations, and stamps nothing on its templates;
- a slice Workload at the projected size limit can still be updated with TAS
  assignments in its status. The test uses 18 PodSets with 512 KiB of templates,
  63-character Pod names, owner Pods including the planner's extra group, and a
  16-level TAS assignment with one domain per Pod. It calibrates the constants of
  the size formula, with and without TAS;
- scaling slices up and down;
- scaling to zero and back;
- a permitted template change, such as a new image, does not delete or recreate a
  slice Workload;
- an adopted Pod whose requests exceed the role template, for example with an
  injected container, stays gated and gets a `PodExceedsRoleRequests` event while
  the other Pods of the slice are ungated. With `PodIntegrationVerifyRoleRequests`
  disabled, the same Pod is ungated;
- the workload-level `waitForPodsReady` and admission-gate annotations reach every
  slice Workload, also after an update, when their feature gates are enabled, and
  do not reach them when the gates are disabled;
- a DisaggregatedSet becomes managed through a namespace default LocalQueue and
  through `manageJobsWithoutQueueName`, and stays unmanaged in a namespace that
  `managedJobsNamespaceSelector` does not select;
- after its namespace gains a default LocalQueue, a running unmanaged
  DisaggregatedSet accepts updates, including scaling every role to zero, and
  becomes managed on the first update after it has no Ready replicas. The same
  holds for a default WorkloadPriorityClass;
- queue name updates reach Workloads without reserved quota, and Workloads
  with reserved quota keep their queue. A priority-class change reaches every
  slice Workload, including those with reserved quota, and a Workload that
  reserved quota without a priority class does not get one;
- the queue-name label is patched onto gated Pods only, and a queue change while
  Pods are running but not Ready does not produce a Pod patch error;
- during a rollout, a new-revision Pod is not adopted while the Pod it replaces
  is terminating on a node, and joins the slice once that Pod is gone, without
  finishing the slice Workload;
- a slice Workload finished with reason `OutOfSync` is recovered: after the
  pod-group reconciler deletes the slice's ungated Pods, a new Workload is created
  and admitted, and a
  `WorkloadRecreated` event is emitted. A slice Workload finished for another
  reason is left alone;
- a slice Workload that Kueue deactivated stays inactive and its Pods stay gated,
  while the other slices keep running. After `spec.active` is set to `true` on
  the slice Workload, the slice is admitted again and its Pods are ungated;
- Pods with a forged `disaggregatedset.x-k8s.io/name` label are not adopted;
- Pods owned by a real StatefulSet but with an unexpected name or labels are not
  adopted, and get a `PodNotAdopted` event;
- with `waitForPodsReady`, a slice becomes ready only when all its Pods are Ready,
  and losing readiness for longer than `recoveryTimeout` evicts the whole slice;
- with `WaitForPodsReadyMaxNotReady` enabled and the max-not-ready annotation in
  every role template, a slice with that many unready Pods across its roles stays
  ready, and a role template without the annotation makes the slice require every
  Pod to be Ready;
- PodSet updates from an admission check reach the matching leader and worker
  Pods;
- gated Pods are ungated when the DisaggregatedSet, the child LWS or the
  StatefulSet is gone, one test for each, while a Pod that fails the adoption
  checks with all owners present stays gated.

##### MultiKueue tests

In the MultiKueue suite:

- every slice is dispatched to the worker of the first one, also when a slice with a
  lower index has no quota yet;
- deleting the DisaggregatedSet while the worker is disconnected deletes the remote
  one after the worker reconnects;
- evicting one slice keeps the remote DisaggregatedSet, and evicting the last one
  deletes it;
- scaling slices down and up, and every role to zero, reaches the worker;
- a changed template reaches the worker.

#### e2e tests

In the extended suite:

- With quota for one slice, two DisaggregatedSets are created. One is fully running
  and the other is fully gated. No role of the second set runs.
- A higher-priority workload preempts a slice. Every Pod of every role is evicted,
  and the slice is re-admitted when quota frees up.
- Scaling `spec.slices` up and down. On scale-down, quota of the removed slices is
  released and their Pods terminate.
- Scaling all roles to zero releases quota, and scaling up re-admits.
- An image rollout completes without exceeding the admitted quota, and the slice
  Workload is not finished.
- An image change on one role of a DisaggregatedSet with two slices rolls out every
  role of both slices. With `waitForPodsReady` enabled and `recoveryTimeout` above
  the rollout time, it completes without evicting a slice. The test records whether
  the slices become ready between groups.
- An image rollout with an unready old group stalls, and continues after the group
  recovers.
- An image rollout with an old group that never becomes Ready completes after the
  role's `maxUnavailable` is raised during the stall.
- `startupPolicy: LeaderCreated` and `LeaderReady`.
- Deleting the DisaggregatedSet removes its Workloads.

In the TAS extended suite:

- A role with `replicas: 2`, `size: 3` and `podset-required-topology` on both
  templates: both leaders are in one domain, and all four workers are in one
  domain.
- A role with `replicas: 1` and `podset-group-name` on both templates: the leader
  and its workers are in the same domain.
- In both cases the LWS controller creates the child LWS, so it passes the webhook
  shipped by the LWS project and the Kueue LWS webhook. This is the only coverage
  of the LWS project's webhook, which integration tests do not run.

In the extended MultiKueue suite:

- A DisaggregatedSet with two slices runs on one worker, while its Pods on the manager
  stay gated. It is scaled down and up and rolls out a changed template there, and
  deleting it removes the remote objects.

### Graduation Criteria

#### Alpha (v0.21)

- The `DisaggregatedSetIntegration` feature gate, disabled by default.
- The scope in the [feature table](#supported-and-unsupported-features), with webhook
  rejection of every unsupported feature.
- Unit, integration and e2e tests as described in the [Test Plan](#test-plan).
- A user documentation page with the feature table.

#### Beta

- The feature gate is enabled by default.
- Feedback from at least one adopter running disaggregated inference, for example
  through llm-d.
- A MultiKueue adapter for an object with several Workloads, one per slice. See
  [MultiKueue](#multikueue).
- A path to disable the integration without deleting DisaggregatedSets, so that
  `disable-supported` becomes `true`.
- A slice Workload keeps only the DisaggregatedSet as its owner instead of every
  Pod, so that the 1,000-Pod limit per slice can be raised.
- Quota of a removed slice is released only after its Pods terminate, following
  [KEP-10076](/keps/10076-quota-release-strategy/README.md).
- A resolution for each alpha-rejected feature. Each one is either implemented, or
  kept rejected with the reason documented. Candidates:
  - **External role scaling.** Read the role target from
    `status.roleStatuses[].desiredReplicas`, which LWS v1.0.0 reports for every role
    and sub-role, including the scaler target for External roles. Resize the slice
    Workload by generalizing WorkloadSlice (KEP-77) to pod-group integrations. The
    same work enables changing one role's `replicas` while running.
  - **Surge rollouts.** Reserve quota for surge groups, for example with a temporary
    WorkloadSlice (KEP-77). This also covers the DisaggregatedSet planner's extra
    group described in [Rollouts](#rollouts).
  - **`placementPolicy` with TAS.** Slice co-location through TAS with
    `placementPolicy: None`, as described in
    [Placement policy and Topology Aware Scheduling](#placement-policy-and-topology-aware-scheduling).
  - **`subRoles` and `groupIdentity: Hash`.**
  - **LWS native gang scheduling.** Evaluate the PodGroups that LWS adds through
    the Kubernetes Workload API and `spec.schedulingGroup`.
  - **`maxGroupRestarts` and `restartBackoff`.** Requires LWS not to count Pods
    that Kueue deletes toward the group restart budget, for example Pods with the
    `TerminationTarget` condition.
- A rollout does not trip `recoveryTimeout`: Pods that are missing or loading
  because of a rollout do not count as a failure of the slice. See
  [Rollouts](#rollouts).
- A documented way to restrict who can create the child LWS objects of a
  DisaggregatedSet, as described in
  [Users who share a namespace can take the admitted slots of a slice](#users-who-share-a-namespace-can-take-the-admitted-slots-of-a-slice).
- A decision on TAS rank ordering, described in [TAS rank ordering](#tas-rank-ordering).
- A decision, based on user feedback, on
  [Replacing a slice Workload whose PodSet counts changed](#replacing-a-slice-workload-whose-podset-counts-changed).
- A way to bring back a slice whose Workload Kueue deactivated without user
  action, for example when a rollout starts a new revision. See
  [Creation, deletion and recovery](#creation-deletion-and-recovery).
- All known e2e flakes are fixed.

#### GA

- At least two releases at beta.
- Every `kind/bug` issue reported against the integration is fixed.
- The DisaggregatedSet fields that the integration supports are stable across LWS
  releases, or the supported LWS versions are pinned and documented.
- The feature gate is locked to enabled and later removed, following the Kueue
  deprecation policy.

## Implementation History

- 2026-10-20: KEP proposed.
- 2026-12-25: MultiKueue support.

## Drawbacks

- Kueue maintains another integration against an API that still gains fields
  between LWS releases. This is
  mitigated by the alpha feature gate, the narrow scope, and an e2e run on every LWS
  version bump.
- Slice-level atomicity can still admit some slices of a multi-slice
  DisaggregatedSet and not others. Each admitted slice is fully functional, so no
  accelerator is held by an incomplete deployment.

## Alternatives

### One Workload per DisaggregatedSet

One Workload would cover every slice, so the whole DisaggregatedSet would be admitted
or rejected at once. This was rejected for these reasons:

- Slices are independent serving replicas. Requiring all of them at once delays
  serving.
- Scaling `spec.slices` would require resizing an admitted Workload.
- Preemption would always evict every slice.

### One Workload per role, or keeping per-replica LWS Workloads

These alternatives keep the roles independent, which is the problem this KEP solves.

### External framework integration

Maintainers agreed on
[#11952](https://github.com/kubernetes-sigs/kueue/issues/11952) to keep it in-tree,
behind an alpha gate, because DisaggregatedSet is part of LWS, which Kueue already
vendors and integrates.

### Adding `suspend` to DisaggregatedSet

A `spec.suspend` field would let the integration use the generic suspend-based job
reconciler. It requires an LWS
API change, and LWS itself has no suspend. The child LWS objects would still need the
pod-group mechanism. This may be revisited if LWS adds suspend semantics.

### Evicting by scaling roles to zero

Kueue could evict by writing zero into every role's `replicas` and restoring the
values on re-admission. This was rejected for these reasons:

- Replica counts apply to every slice, so one slice cannot be evicted alone.
- Kueue would rewrite the user's spec, which conflicts with GitOps tools.
- External roles keep their replica counts in a separate scaler object.

### Replacing a slice Workload whose PodSet counts changed

The Kueue DisaggregatedSet reconciler could compare the PodSet counts of each slice
Workload with the spec, and replace a Workload that differs.
It would mark the old Workload with an annotation and deactivate it, wait until the
slice Pods are deleted, and then create a new Workload from the current spec.
This would recover a slice from
[A quick scale through zero leaves a slice Workload with stale counts](#a-quick-scale-through-zero-leaves-a-slice-workload-with-stale-counts)
without user action.
It is left out of alpha for these reasons:

- The annotation is new API. A user who sets it and deactivates a slice Workload
  evicts the slice.
- The LWS integration has no such mechanism.

## Appendix: DisaggregatedSet behavior

This appendix summarizes the DisaggregatedSet behavior, as of LWS v1.0.0, that the
design relies on. None of it is changed by this KEP.

- Each role is backed by one child LWS per slice and per revision. The LWS name is
  `<ds>-<slice>-<revision>-<role>`. Child LWS objects and their Pods carry the labels
  `disaggregatedset.x-k8s.io/name`, `disaggregatedset.x-k8s.io/role`,
  `disaggregatedset.x-k8s.io/slice` and `disaggregatedset.x-k8s.io/revision`.
- `roles[].spec.replicas` is a per-slice count. The number of Pods of a role in one
  slice is `replicas × leaderWorkerTemplate.size`.
- DisaggregatedSet has no `suspend` field and no `/scale` subresource. The CRD
  requires that every static role has a non-zero replica count, or that every static
  role is zero.
- The DisaggregatedSet controller does not copy the DisaggregatedSet's own metadata
  labels or annotations to child objects. Kueue therefore reads the queue name and
  priority class from the DisaggregatedSet object and writes what Pods need itself.
- The revision belongs to the whole DisaggregatedSet. A change to any role
  template creates new child LWS objects at a new revision for every role of every
  slice, so all roles and slices roll out at the same time.
  The old revision is drained while the new one grows, bounded per role and slice by
  `rolloutStrategy.rollingUpdateConfiguration.maxSurge` and `maxUnavailable`. Since
  LWS v1.0.0, the CRD writes the defaults of 0 and 1 onto every role.
- The revision hash covers the pod templates. For DisaggregatedSets created with LWS
  v1.0.0 or later, it also covers role labels and annotations. Any Kueue mutation of
  them after creation would trigger a rollout.
