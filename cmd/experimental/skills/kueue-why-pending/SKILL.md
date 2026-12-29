---
name: kueue-why-pending
description: Explain why a Kueue Workload is not admitted. Use when a user asks why their job or workload is pending, stuck, queued, not starting, or not admitted. Reads the Workload conditions, queue status, admission checks, and queue position to find the cause.
license: Apache-2.0
metadata:
  copyright: The Kubernetes Authors
---

Use this when a user asks why their Job or Workload is pending, queued, or not starting.

## Context

The `QuotaReserved` condition says why quota is not reserved. `Admitted` and `Evicted` say
whether the Workload is admitted or was evicted.

Since v0.20 the `UnadmittedWorkloadsObservability` feature gate (Beta, on by default) sets
detailed `QuotaReserved` reasons (KEP-10852). With the gate off, or on older versions, the
reason is `Inadmissible` (missing, stopped, or inactive queue, or a DRA error) or `Pending`
(everything else), and `Admitted` is missing until admission. The **message** is the same
in both cases, so use it when the reason is `Pending` or `Inadmissible`.

Batch users usually cannot read ClusterQueues or ResourceFlavors. Check first:

```bash
kubectl auth can-i get clusterqueues.kueue.x-k8s.io
kubectl auth can-i get resourceflavors.kueue.x-k8s.io
```

Do not name a shell variable `UID`: it is read-only in Bash.

## Steps

### 1. Find the Workload

- Workload name without a namespace:
  `kubectl get workloads.kueue.x-k8s.io -A --field-selector metadata.name=<name>`. If `-A` is
  forbidden, ask for a namespace the user can read and look there.
- Pod with the `kueue.x-k8s.io/pod-group-name` annotation or label (annotation first): the
  Workload name is its value.
- Resource with the `kueue.x-k8s.io/prebuilt-workload-name` annotation or label: the Workload
  has that name (annotation first; label first if `WorkloadIdentifierAnnotations` is off).
  Kueue refuses it, and the resource stays suspended, if another object controls it or it
  already finished (newer versions add a Warning event `PrebuiltWorkloadHasAnotherController`
  or `PrebuiltWorkloadFinished`). It finishes it with reason `OutOfSync` if it does not match
  the resource. If it does not exist, say so and check the resource's events.
- Otherwise look up the resource the user gave by its UID:

  ```bash
  RESOURCE_UID=$(kubectl get <kind> <name> -n <ns> -o jsonpath='{.metadata.uid}')
  kubectl get workloads.kueue.x-k8s.io -n <ns> -l kueue.x-k8s.io/job-uid=$RESOURCE_UID
  ```

  If none is found, repeat with the owner from
  `kubectl get <kind> <name> -n <ns> -o jsonpath='{.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}'`
  (for example Pod → Job, or Pod → ReplicaSet → Deployment). With no owner left, Kueue does
  not manage the resource.
- Several Workloads can share one UID: a LeaderWorkerSet has one per group (start from its
  Pod's pod-group name), elastic Jobs keep old slices (skip `Finished` ones with reason
  `WorkloadSliceReplaced`), and a Deployment has one per Pod. For a Deployment Pod, pick the
  one whose owner is the Pod:

  ```bash
  kubectl get workloads.kueue.x-k8s.io -n <ns> -l kueue.x-k8s.io/job-uid=$RESOURCE_UID -o json | \
    jq -r '.items[] | select(.metadata.ownerReferences[]?.name == "<pod-name>") | .metadata.name'
  ```

### 2. Read the Workload state

```bash
kubectl get workloads.kueue.x-k8s.io <name> -n <ns> -o json | jq '{
  queueName: .spec.queueName,
  active: .spec.active,
  admissionGatedBy: .metadata.annotations["kueue.x-k8s.io/admission-gated-by"],
  admissionChecks: .status.admissionChecks,
  requeueState: .status.requeueState,
  conditions: [.status.conditions[]? | {type, status, reason, message}]
}'
```

The first match is the answer:

1. `Finished` is `True`: it already finished.
2. `spec.active` is `false`: it is deactivated until `spec.active` is `true` again. An
   `Evicted` reason `DeactivatedDueTo<Cause>` names the cause. Ignore old messages in other
   conditions. When `spec.active` is `true`, a `Deactivated` reason is only history.
3. `Evicted` is `True` and `QuotaReserved` is `True`: it is being evicted; report the
   `Evicted` reason and message.
4. `Admitted` is `True`: it is admitted. If Pods are not running, check the Pods' events;
   the problem is outside Kueue admission.
5. `QuotaReserved` is `True`: see [Admission checks](#admission-checks). If all checks are
   `Ready` and `Admitted` has reason `PendingDelayedTopologyRequests`, a delayed
   Topology-Aware Scheduling assignment is not done yet.
6. Otherwise go to Step 3.

If `Evicted` is `True`, report its reason and message, for example `PodsReadyTimeout`,
`AdmissionCheck`, `NodeFailures`, or `ClusterQueueStopped`. For `Preempted`, use
[kueue-who-preempted](../kueue-who-preempted/SKILL.md) to find by what. Then continue.

### 3. Find the cause

Match the `QuotaReserved` reason. For `Misconfigured`, `NoMatchingFlavor`, `Pending`, and
`Inadmissible`, match the message in the second table.

| Reason | Cause and next step |
|---|---|
| `Suspended` | Queue stopped (`stopPolicy`) or inactive: [Queue checks](#queue-checks) |
| `WaitingForQuota` | Fits, but quota is in use now: [Quota checks](#quota-checks) |
| `ExceedsMaxQuota` | More than the ClusterQueue can ever give, even with borrowing: [Quota checks](#quota-checks) |
| `WaitingForPreemptedWorkloads` | Waiting for preempted Workloads to release quota; Kueue retries |
| `TopologyPlacementFailed` | Topology-Aware Scheduling cannot place the Pods; report the message |
| `WaitingForPodsReady`, `Waiting` | `waitForPodsReady` waits for earlier Workloads' Pods; report the message |
| `AdmissionGated` | The `kueue.x-k8s.io/admission-gated-by` annotation blocks it; whoever set it must remove it |
| `PreemptionGated` | A closed preemption gate blocks the preemption it needs; see the `BlockedOnPreemptionGates` condition and `status.preemptionGates` |
| `OnHold` | The owner holds it, for example a StatefulSet scaled to zero |
| `PendingEvaluation`, or no condition | Not evaluated yet or waiting behind others. If `requeueState.requeueAt` is set, it waits for requeue backoff; else see [Queue position](#queue-position) |
| `DRAResourcesUnresolved`, `AssignmentError`, `SchedulingSimulationFailed`, `UnrecordableResourceUsage` | Assignment error; report the message, an admin can check Kueue logs |

| Message contains | Cause and next step |
|---|---|
| `LocalQueue <lq> doesn't exist` | The `kueue.x-k8s.io/queue-name` label names a missing LocalQueue: [Queue checks](#queue-checks) |
| `ClusterQueue <cq> doesn't exist`, `not found`, `is terminating or missing` | The queue is missing or being deleted: [Queue checks](#queue-checks) |
| `is inactive`, `is stopped` | The queue is stopped or inactive: [Queue checks](#queue-checks) |
| `workload namespace doesn't match ClusterQueue selector` | The ClusterQueue `namespaceSelector` excludes the namespace; an admin must change it, or use another LocalQueue |
| `resources didn't satisfy LimitRange constraints` | Requests break a LimitRange; fix them or see `kubectl get limitrange -n <ns> -o yaml` |
| `resources validation failed` | Invalid requests, for example a request above its limit |
| `insufficient unused quota ... more needed` | Same as `WaitingForQuota` |
| `insufficient quota ... > maximum capacity` | Same as `ExceedsMaxQuota` |
| `resource <r> unavailable in ClusterQueue` | No flavor has quota for `<r>` (also `memory` if requested); an admin must add it to `resourceGroups` |
| `flavor <f> doesn't match node affinity`, `untolerated taint <t> in flavor <f>` | The Pods' node selector, affinity, or tolerations do not fit the flavor: [Flavor checks](#flavor-checks) |
| `Workload requires preemption, but it's gated` | Same as `PreemptionGated` |
| `Bypassed scheduling evaluation because an equivalent workload recently failed` | The reason is copied from an identical Workload that failed: use its row; for `NoMatchingFlavor`, see [Flavor checks](#flavor-checks) and [Quota checks](#quota-checks) |
| anything else | Report the message; for `Pending` or `PendingEvaluation`, also see that row |

#### Queue checks

```bash
kubectl get localqueue <queueName> -n <ns> -o json | \
  jq '{clusterQueue: .spec.clusterQueue, stopPolicy: .spec.stopPolicy, conditions: .status.conditions}'
kubectl get clusterqueue <clusterQueue> -o json | \
  jq '{stopPolicy: .spec.stopPolicy, conditions: .status.conditions}'
```

The `Active` condition explains an inactive queue, for example `Stopped`, `FlavorNotFound`,
or `AdmissionCheckInactive`.

#### Quota checks

```bash
kubectl get workloads.kueue.x-k8s.io <name> -n <ns> -o json | \
  jq '.status.resourceRequests // [.spec.podSets[] | {name, count, requests: [.template.spec.containers[].resources.requests]}]'
CQ=$(kubectl get localqueue <queueName> -n <ns> -o jsonpath='{.spec.clusterQueue}')
kubectl get clusterqueue $CQ -o json | jq '{
  cohort: .spec.cohortName,
  quotas: [.spec.resourceGroups[].flavors[] | {flavor: .name, resources: [.resources[] | {name, nominalQuota, borrowingLimit}]}],
  reserved: .status.flavorsReservation
}'
```

Without ClusterQueue access, show `kubectl get localqueue <queueName> -n <ns> -o json | jq '.status.flavorsReservation'`
and say that a `batch-admin` must check the quota.

For `ExceedsMaxQuota`, the user must shrink the request or an admin must raise the quota.
For `WaitingForQuota`, freed quota goes to Workloads in queue order, so admission also
depends on the Workloads ahead; with preemption, a higher priority can be admitted earlier.

#### Flavor checks

Without ResourceFlavor access, report the flavor name and say that a `batch-admin` must check it.

```bash
kubectl get resourceflavor <flavor> -o json | \
  jq '{nodeLabels: .spec.nodeLabels, nodeTaints: .spec.nodeTaints, tolerations: .spec.tolerations}'
kubectl get workloads.kueue.x-k8s.io <name> -n <ns> -o json | \
  jq '.spec.podSets[] | {name, nodeSelector: .template.spec.nodeSelector, affinity: .template.spec.affinity.nodeAffinity, tolerations: .template.spec.tolerations}'
```

Change the Pods' constraints to fit the flavor's `nodeLabels` and `nodeTaints`, or use
another queue.

#### Admission checks

```bash
kubectl get workloads.kueue.x-k8s.io <name> -n <ns> -o json | \
  jq '.status.admissionChecks[]? | {name, state, message}'
```

Report each check that is not `Ready`. For ProvisioningRequest, see
`site/content/en/docs/tasks/troubleshooting/troubleshooting_provreq.md`.

#### Queue position

Needs `VisibilityOnDemand` (Beta, on by default):

```bash
kubectl get --raw "/apis/visibility.kueue.x-k8s.io/v1beta2/namespaces/<ns>/localqueues/<queueName>/pendingworkloads" | \
  jq '{count: (.items | length), match: [.items[] | select(.metadata.name == "<name>") | {positionInLocalQueue, positionInClusterQueue, priority}]}'
```

`limit` defaults to 1000. If `match` is empty and `count` is 1000, repeat with
`?limit=100000` (the maximum) instead of paging, because positions shift between requests.
Positions start from 0.
`ExceedsMaxQuota` Workloads are listed too, so a position does not promise admission.

### 4. Report to the user

Quote the condition message as it is; do not guess values you could not read.

```
Workload <ns>/<name> is not admitted
Cause:    <one line>
Reason:   <condition type>=<reason>: <message>
Evidence: <the numbers or states that prove it>
Next:     <what the user or an admin can do>
Not seen: <anything RBAC hid>
```
