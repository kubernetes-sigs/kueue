---
title: "Workload"
date: 2022-02-14
weight: 5
description: >
  An application that will run to completion. It is the unit of admission in Kueue. Sometimes referred to as job.
---

A _workload_ is an application that will run to completion. It can be composed
by one or multiple Pods that, loosely or tightly coupled, as a whole,
complete a task. A workload is the unit of [admission](/docs/concepts#admission) in Kueue.

The prototypical workload can be represented with a
[Kubernetes `batch/v1.Job`](https://kubernetes.io/docs/concepts/workloads/controllers/job/).
For this reason, we sometimes use the word _job_ to refer to any workload, and
Job when we refer specifically to the Kubernetes API.

However, Kueue does not directly manipulate Job objects. Instead, Kueue manages
Workload objects that represent the resource requirements of an arbitrary
workload. Kueue automatically creates a Workload for each Job object and syncs
the decisions and statuses.

When [Concurrent Admission](/docs/concepts/concurrent_admission) is
enabled for the Workload's ClusterQueue, Kueue can represent one Job with a
Parent Workload and multiple Variant Workloads. The Parent Workload aggregates
the admission status for the Job integration, and each Variant is an internal
admission attempt constrained to a ResourceFlavor.

The manifest for a Workload looks like the following:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Workload
metadata:
  name: sample-job
  namespace: team-a
spec:
  active: true
  queueName: team-a-queue
  podSets:
  - count: 3
    name: main
    template:
      spec:
        containers:
        - name: container
          image: registry.k8s.io/e2e-test-images/agnhost:latest
          args: ["pause"]
          imagePullPolicy: Always
          resources:
            requests:
              cpu: "1"
              memory: 200Mi
        restartPolicy: Never
```
## Active

You can stop or resume a running workload by setting the [Active](/docs/reference/kueue.v1beta2#kueue-x-k8s-io-v1beta2-WorkloadSpec) field. The active field determines if a workload can be admitted into a queue or continue running, if already admitted.
Changing `.spec.Active` from true to false will cause a running workload to be evicted and not be requeued.

## Queue name

To indicate in which [LocalQueue](/docs/concepts/local_queue) you want your Workload to be
enqueued, set the name of the LocalQueue in the `.spec.queueName` field.

## Pod sets

A Workload might be composed of multiple Pods with different pod specs.

Each item of the `.spec.podSets` list represents a set of homogeneous Pods and has
the following fields:

- `spec` describes the pods using a [`v1/core.PodSpec`](https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/pod-v1/#PodSpec).
- `count` is the number of pods that use the same `spec`.
- `name` is a human-readable identifier for the pod set. You can use the role of
  the Pods in the Workload, like `driver`, `worker`, `parameter-server`, etc.

### Resource requests

Kueue uses the `podSets` resources requests to calculate the quota used by a Workload and decide if and when to admit a Workload.

Kueue calculates the total resources usage for a Workload as the sum of the resource requests for each `podSet`. The resource usage of a `podSet` is equal to the resource requests of the pod spec multiplied by the `count`.

#### Pod-level resources

When the [`PodLevelResources`](https://kubernetes.io/docs/tasks/configure-pod-container/assign-pod-level-resources/) feature is enabled in the cluster (Kubernetes 1.32+), a pod may declare CPU and memory requests and limits at the pod level via `pod.spec.resources` instead of, or in addition to, the per-container requests. Kueue accounts for these pod-level requests when computing a Workload's quota usage, and the requests-value adjustment and validation described below apply to `pod.spec.resources` as well as to container resources.

#### Requests values adjustment

Depending on the cluster setup, Kueue will adjust the resource usage of a Workload based on:

- The cluster defines default values in [Limit Ranges](https://kubernetes.io/docs/concepts/policy/limit-range/), the default values will be used if not provided in the `spec`.
- The created pods are subject of a [Runtime Class Overhead](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-overhead/).
- The spec defines only resource limits, case in which the limit values will be treated as requests. This also applies to limits set at the pod level via `pod.spec.resources`.

#### Requests values validation

In cases when the cluster defines Limit Ranges, the values resulting from the adjustment above will be validated against the ranges.
Kueue will mark the workload as `Inadmissible` if the range validation fails.

#### Reserved resource names

In addition to the usual resource naming restrictions, you cannot use the `pods` resource name in a Pod spec, as it is reserved for internal Kueue use. You can use the `pods` resource name in a [ClusterQueue](/docs/concepts/cluster_queue#resources) to set quotas on the maximum number of pods.

## Priority

Workloads have a priority that influences the [order in which they are admitted by a ClusterQueue](/docs/concepts/cluster_queue#queueing-strategy).
There are two ways to set the Workload priority:

- **Pod Priority**: You can see the priority of the Workload in the field `.spec.priority`.
For a `batch/v1.Job`, Kueue sets the priority of the Workload based on the
[pod priority](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/) of the Job's pod template.

- **WorkloadPriority**: Sometimes developers would like to control workload's priority without affecting pod's priority.
By using [`WorkloadPriority`](/docs/concepts/workload_priority_class),
you can independently manage the priority of workloads for queuing and preemption, separate from pod's priority.

## Custom Workloads

As described previously, Kueue has built-in support for workloads created with
the Job API. But any custom workload API can integrate with Kueue by
creating a corresponding Workload object for it.

## Dynamic Reclaim

It's a mechanism allowing a currently Admitted workload to release a part of it's Quota Reservation that is no longer needed.

Job integrations communicate this information by setting the `reclaimablePods` status field, enumerating the number of pods per podset for which the Quota Reservation is no longer needed.

```yaml

status:
  reclaimablePods:
  - name: podset1
    count: 2
  - name: podset2
    count: 2

```
The `count` can only increase while the workload holds a Quota Reservation.

## All-or-nothing semantics for Job Resource Assignment

This mechanism allows a Job to be evicted and re-queued if the job doesn't become ready.
Please refer to the [All-or-nothing with ready Pods](/docs/tasks/manage/setup_wait_for_pods_ready/) for more details.

### Exponential Backoff Requeueing

Once evictions with `PodsReadyTimeout` reasons occur, a Workload will be re-queued with backoff.
The Workload status allows you to know the following:

- `.status.requeueState.count` indicates the numbers of times a Workload has already been backoff re-queued by Eviction with PodsReadyTimeout reason
- `.status.requeueState.requeueAt` indicates the time when a Workload will be re-queued the next time

```yaml
status:
  requeueState:
    count: 5
    requeueAt: 2024-02-11T04:51:03Z
```

When a Workload deactivated by All-or-nothing with ready Pods is re-activated,
the requeueState (`.status.requeueState`) will be reset to null.

## Scheduling stats

While the Workload API is not a primary user-facing API, cluster administrators
operating Kueue may need to inspect a Workload's eviction history. To support this,
Kueue records per-Workload scheduling statistics in the `.status.schedulingStats`
field. Currently it tracks how many times a Workload has been evicted, broken down
by the cause of the eviction. The field exists primarily to back Kueue's eviction
metrics; inspecting it directly is a secondary, admin-oriented use case.

The `.status.schedulingStats.evictions` list contains one entry per unique
combination of `reason` and `underlyingCause`:

- `reason` indicates why the Workload was evicted (for example, `Preempted`,
  `PodsReadyTimeout`, or `Deactivated`). A `Deactivated` reason means `.spec.active`
  was set to `false`, either by a user or automatically by Kueue (for example, after
  exceeding the [requeuing limit](#exponential-backoff-requeueing)).
- `underlyingCause` provides a finer-grained explanation that complements `reason`
  (for example, `WaitForStart`, `WaitForScheduling` or `WaitForRecovery` under
  `PodsReadyTimeout`, or `RequeuingLimitExceeded` under `Deactivated`). It is an empty
  string when `reason` is itself the root cause.
- `count` is the number of times the Workload has been evicted for that `reason` and
  `underlyingCause`.

The authoritative list of all `reason` and `underlyingCause` values is documented in
the [metrics reference](/docs/reference/metrics/#clusterqueue-status) under
`kueue_evicted_workloads_once_total`.

```yaml
status:
  schedulingStats:
    evictions:
    - reason: Preempted
      underlyingCause: ""
      count: 2
    - reason: PodsReadyTimeout
      underlyingCause: WaitForStart
      count: 1
    - reason: Deactivated
      underlyingCause: RequeuingLimitExceeded
      count: 1
```

These statistics are persisted in the Workload status, so they survive restarts of the
Kueue controller. The persistence lets Kueue report the
[`kueue_evicted_workloads_once_total`](/docs/reference/metrics/#clusterqueue-status)
metric exactly once per unique `reason` and `underlyingCause` combination, even across
restarts: the metric is incremented only the first time a combination is recorded,
whereas `count` increases on every eviction.

## Replicate labels from Jobs into Workloads
You can configure Kueue to copy labels, at Workload creation, into the new Workload from the underlying Job or Pod objects. This can be useful for Workload identification and debugging.
You can specify which labels should be copied by setting the `labelKeysToCopy` field in the configuration API (under `integrations`). By default, Kueue does not copy any Job or Pod label into the Workload.
Kueue never copies its internal labels `kueue.x-k8s.io/multikueue-origin`, `kueue.x-k8s.io/concurrent-admission-parent` and `kueue.x-k8s.io/job-uid` from the Job or Pod. If `labelKeysToCopy` names one of them, Kueue lists it in its log at startup.

### Replicate annotations

You can copy annotations the same way by setting the `annotationKeysToCopy` field in the configuration API (under `integrations`). The field is empty by default, so by default Kueue copies no annotation because of it. The field is guarded by the `AnnotationKeysToCopy` feature gate, which is Beta and enabled by default. When the gate is disabled, Kueue still validates the keys but does not copy them.

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
integrations:
  annotationKeysToCopy:
  - billing.example.com/cost-center
```

The rules follow `labelKeysToCopy`:

- An annotation that is missing on the Job is skipped.
- Annotations are copied whenever Kueue creates a Workload, including a new Workload slice of an elastic Job. An existing Workload is never updated.
- For a Pod group, every Pod that carries a listed key must have the same value. Pods without the key are ignored. If the values differ, Kueue does not create the Workload and the Pods stay gated until the values match.

Kueue validates each key when it loads the configuration and rejects keys in the `kueue.x-k8s.io` domain and its subdomains, such as `provreq.kueue.x-k8s.io`. These keys are reserved for annotations that Kueue reads or writes on the Workload. A key with uppercase letters in its prefix is rejected too.

`annotationKeysToCopy` does not depend on the `CustomMetricLabels` feature gate. When `CustomMetricLabels` is enabled, Kueue also copies the annotations named by a `sourceAnnotationKey` of a Workload-sourced entry in `metrics.customLabels`. While the `AnnotationKeysToCopy` feature gate is enabled, a reserved key among them is not added to the annotations to copy, and Kueue lists it in its log at startup.

Kueue's own copy rules for its keys still apply. For example, it copies annotations with the `provreq.kueue.x-k8s.io/` prefix from the Job.

The object that Kueue reads the annotations from depends on the integration:

- Job and the other integrations with one Workload per job object: the metadata of the job object.
- Plain Pod: the metadata of the Pod.
- Pod group: the metadata of the Pods in the group.
- Deployment: the Pod template (`spec.template.metadata.annotations`). Kueue creates one Workload per Pod of the Deployment, so an annotation on the Deployment's own metadata is not copied.
- StatefulSet, LeaderWorkerSet and DisaggregatedSet: the metadata of the StatefulSet, LeaderWorkerSet or DisaggregatedSet object. Annotations in the Pod template are not copied.

{{% alert title="Note" color="primary" %}}
Annotation values can be much larger than label values. A copied value is stored on the Workload, held in Kueue's cache and replicated to worker clusters by MultiKueue. Avoid listing bulky annotations such as `kubectl.kubernetes.io/last-applied-configuration`.
{{% /alert %}}

## Maximum execution time

You can configure a Workload's maximum execution time by specifying the expected maximum number of seconds for it to run in:

```yaml
spec:
  maximumExecutionTimeSeconds: n
```

If the workload spends more then `n` seconds in `Admitted` state, including the time spent as `Admitted` in previous "Admit/Evict" cycles, it gets automatically deactivated.
Once deactivated, the accumulated time spent as active in previous "Admit/Evict" cycles is set to 0.

If `maximumExecutionTimeSeconds` is not specified, the workload has no execution time limit.

You can configure the `maximumExecutionTimeSeconds` of the Workload associated with any supported Kueue Job by specifying the desired value as `kueue.x-k8s.io/max-exec-time-seconds` label of the job.

## Unsupported planner requests

A ClusterQueue uses the `KubeSchedulerDeepIntegration` assignment planner when
it has the `kueue.x-k8s.io/scheduling-assignment-planner: KubeSchedulerDeepIntegration`
annotation and the alpha `SchedulerLibraryDeepIntegration` feature gate is
enabled. This planner does not support some requests, such as preferred topology
or DRA devices.

When the assignment planner rejects a Workload because it requests a feature the
planner cannot handle, and `UnadmittedWorkloadsObservability` is enabled, the
Workload has `QuotaReserved=False` with reason `UnsupportedByPlanner`. A
Workload that also does not fit in the available quota shows the quota reason
instead, because Kueue checks quota first. Check the condition message for the
unsupported feature. If the administrator switches the ClusterQueue to a
compatible planner, Kueue retries the Workload and updates the condition on the
next scheduling attempt.

## Workload updates by Kueue

{{< feature-state state="alpha" for_version="v0.14" >}}

{{% alert title="Note" color="primary" %}}
`WorkloadRequestUseMergePatch` is currently an alpha feature and is disabled by default.

You can enable it by editing the `WorkloadRequestUseMergePatch` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}


By default Workload status updates are performed by Kueue using the [Server-Side Apply (SSA)](https://kubernetes.io/docs/reference/using-api/server-side-apply/).

However due to the limitations of SSA ([missing support for duplicated key/value pairs](https://github.com/kubernetes/kubernetes/issues/113482)) we also offer to enable updating the Workload status
with Merge Patches, by enabling the `WorkloadRequestUseMergePatch` feature gate.

In particular, this allows users of Kueue to handle the following two issues:
- [Add option to disable strict pod spec validation](https://github.com/kubernetes-sigs/kueue/issues/3540)
Switching from ServerSideApply to Merge Patch allows partial updates without requiring the entire resource specification.
This can bypass the strict validation rules causing issues with duplicated environment variables, aligning Kueue's behavior more closely with plain Kubernetes
- [MultiKueue: remove the limitation that the external dispatches need to use kueue-admission field manager ](https://github.com/kubernetes-sigs/kueue/issues/6185)
Using ServerSideApply blocked the ability for Workload Status to be modified from external controllers.
Once the field e.g. `.status.nominatedClusterNames` was modified and owned by the controller (regardless if Kueue or external one) it can not be modified or cleared by the other.
This effectively prevent External Dispatching mechanism to work properly in multi cluster environment.

## What's next

- Learn about [workload priority class](/docs/concepts/workload_priority_class).
- Learn how to [run jobs](/docs/tasks/run/jobs)
- Read the [API reference](/docs/reference/kueue.v1beta2/#kueue-x-k8s-io-v1beta2-Workload) for `Workload`
