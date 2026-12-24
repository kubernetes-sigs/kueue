---
title: "Partial Preemption"
date: 2026-12-01
weight: 9
description: >
  Reclaim quota from an elastic Workload by removing some of its Pods instead of evicting the whole Workload.
---

{{< feature-state state="alpha" for_version="v0.21" >}}

By default, [preemption](/docs/concepts/preemption) evicts a Workload as a whole:
Kueue suspends the job and all of its Pods stop, even when the preempting Workload
needs only a small part of the quota.

With partial preemption, Kueue can reclaim quota from an
[elastic Workload](/docs/concepts/elastic_workload) by removing some of the Pods of
one [PodSet](/docs/concepts/workload/#pod-sets). The Workload stays admitted, and its remaining Pods, such as a Ray head
or a Spark driver, keep running. When quota is available again, the Workload can grow
back.

Partial preemption suits jobs that keep making progress with fewer replicas, such as:

- A Spark application that can run with fewer executors.
- A Ray cluster with a group of workers that can be scaled in.
- An Indexed Job whose Pods work independently.

Do not use it for jobs that need all of their Pods to make progress, such as
distributed training that cannot continue after it loses a worker.

## Enable partial preemption

To use partial preemption, enable the `PartialPreemption`
[feature gate](/docs/installation/#change-the-feature-gates-configuration), which is
disabled by default. Partial preemption builds on elastic Workloads, so keep the
`ElasticJobsViaWorkloadSlices` feature gate enabled. For a SparkApplication, also
enable the `SparkApplicationIntegration` and
`ElasticJobsViaWorkloadSlicesForSparkApplication` feature gates.

The preempting Workload needs no configuration. Kueue applies partial preemption to the
candidates that [Classic Preemption](/docs/concepts/preemption/#classic-preemption) and
[Fair Sharing](/docs/concepts/preemption/#fair-sharing) select, so the preemption
policies of your ClusterQueues still decide which Workloads can be preempted.

## Opt in a job

Kueue shrinks only jobs that opt in. A job opts in with two annotations:

| Annotation | Where to set it | Purpose |
| --- | --- | --- |
| `kueue.x-k8s.io/partial-preemption: "true"` | The job object | Opts the job in. The job must also have the `kueue.x-k8s.io/elastic-job: "true"` annotation. You cannot opt an existing job in or out. |
| `kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "<count>"` | The Pod template of the PodSet that Kueue can shrink. See the following table for the field of each integration. | Sets the minimum retained count: the lowest number of Pods that partial preemption leaves in the PodSet. |

The minimum retained count works as follows:

- Kueue never shrinks the PodSet below this count. Use `"0"` to let Kueue remove all
  Pods of the PodSet.
- Kueue does not shrink a PodSet that has no minimum retained count.
- The count limits shrinking only. It does not protect the Workload from being
  evicted as a whole; see
  [When Kueue evicts the whole Workload](#when-kueue-evicts-the-whole-workload).
- The count is independent of the minimum of the framework's own autoscaler, such as
  `minReplicas` of a Ray worker group.
- Kueue copies the count to `spec.podSets[].partialPreemption.minRetainedCount` of
  the Workload when it creates the Workload. If you change the annotation on an
  existing job, where the API of the job allows it, the current Workload keeps the
  old count. The new count applies from the next
  [Workload slice](/docs/concepts/elastic_workload/#dynamic-scaling) that Kueue
  creates for the job, for example when the job scales up or grows back after a
  shrink.

The following integrations support partial preemption:

| Integration | PodSet that can shrink | Where to set the minimum retained count |
| --- | --- | --- |
| [`batch/v1` Job](/docs/tasks/run/jobs/#partial-preemption) | The Pods of the Job | `spec.template.metadata.annotations` |
| [RayCluster](/docs/tasks/run/rayclusters/#f-partial-preemption), [RayJob](/docs/tasks/run/rayjobs/#e-partial-preemption) and [RayService](/docs/tasks/run/rayservices/#e-partial-preemption) | One worker group | `template.metadata.annotations` of the worker group |
| [SparkApplication](/docs/tasks/run/kubeflow/sparkapplications/#e-partial-preemption) | The executors | `spec.executor.annotations` |

## How partial preemption works

### Choosing what to shrink

When a pending Workload needs to preempt, Kueue considers the candidates that the
preemption algorithm allows. Before it evicts anything, Kueue plans how to take quota
from the candidates, in this order:

1. Kueue checks whether the pending Workload fits when every candidate that can
   shrink keeps only its minimum retained count. If it fits and the preemption
   strategy accepts the result, Kueue does not evict any Workload as a whole.
2. If shrinking is not enough, Kueue adds candidates to evict as a whole, until the
   pending Workload fits.
3. Kueue gives back what the pending Workload does not need. It drops the candidates
   that turn out not to be needed, and it raises the number of Pods that a shrunk
   Workload keeps, as long as the pending Workload still fits. A Workload can
   therefore keep more Pods than its minimum retained count.

Kueue does not spread a shrink evenly over the Workloads that can shrink. It takes
Pods from the first Workload in the order of the candidates, down to its minimum
retained count, before it takes Pods from the next one. For Classic Preemption, see
[Candidates](/docs/concepts/preemption/#candidates) for the order. For example, when
two Workloads in the same ClusterQueue have the same priority and each can release
enough quota, Kueue shrinks the one that was admitted more recently, and the other
one keeps all of its Pods.

### Shrinking a Workload

For each Workload that it shrinks, Kueue does the following:

1. Kueue records the number of Pods to keep in
   `status.admission.podSetAssignments[].partialPreemption.retainedCount` of the
   Workload, and sets the `PartiallyPreempted` condition to `True`. The quota of the
   Workload does not change yet.
2. Kueue evicts the Pods above that number through the Kubernetes
   [Eviction API](https://kubernetes.io/docs/concepts/scheduling-eviction/api-eviction/),
   so PodDisruptionBudgets apply. The Kueue integration of the job chooses which
   Pods to evict.
3. The controller of the job, or the driver of a SparkApplication, recreates the
   evicted Pods, because Kueue does not change the job's spec. Kueue holds the new
   Pods with the `kueue.x-k8s.io/elastic-job` scheduling gate, so they stay
   `SchedulingGated` and use no quota.
4. When evicted Pods finish terminating, Kueue lowers the admitted Pod count of the
   PodSet and releases their quota. When the number of non-terminated Pods without
   the `kueue.x-k8s.io/elastic-job` scheduling gate (including Pods that are still
   terminating) is at or below the recorded number, Kueue sets the
   `PartiallyPreempted` condition to `False` with the `QuotaReleased` reason.

Kueue releases the quota of a Pod only after the Pod terminates (enters the
`Succeeded` or `Failed` phase) or is deleted. The pending Workload stays pending
until enough quota is available; evicted Pods can take up to their termination
grace period to terminate. If a PodDisruptionBudget blocks an eviction, Kueue
retries the eviction. While an eviction is blocked or an evicted Pod stays
terminating, that Pod keeps its quota. That delay alone does not cause Kueue to
evict the whole Workload, though a later scheduling cycle can still evict it as a
whole if any case in
[When Kueue evicts the whole Workload](#when-kueue-evicts-the-whole-workload)
applies, such as when shrinking candidates to their minimum retained counts is not
enough.

### Growing back

Kueue does not change the job's spec, so after a shrink the job still requests more
Pods than the Workload has admitted. When the shrink is complete, Kueue creates a new
[Workload slice](/docs/concepts/elastic_workload/#dynamic-scaling) for the larger
size, as it does when you scale up an elastic job. By default, Kueue admits the
slice when all the missing Pods fit in the quota, and then removes the scheduling
gate from the waiting Pods.

Kueue can instead admit the missing Pods as quota becomes available using the
partial scale-up strategy configured in
[Elastic Workloads](/docs/concepts/elastic_workload/#feature-gate). A
SparkApplication also needs
[dynamic allocation](/docs/tasks/run/kubeflow/sparkapplications/#d-dynamic-allocation)
for this.

The slice competes for quota like any pending Workload. Depending on the preemption
policies of the ClusterQueue, it can preempt lower-priority Workloads.

The controller of the job decides when it recreates the evicted Pods. Kueue can
admit the slice, which then holds the quota, before the replacement Pods exist. The
Pods start after the controller recreates them.

## When Kueue evicts the whole Workload

Kueue evicts a candidate as a whole, as it does without partial preemption, in the
following cases:

- The job did not opt in, or none of its PodSets has a minimum retained count that
  is lower than its current Pod count.
- More than one PodSet of the Workload has a minimum retained count and is above
  it. Kueue shrinks at most one PodSet of a Workload.
- The PodSet that could shrink was admitted with a topology assignment from
  [Topology-Aware Scheduling](/docs/concepts/topology_aware_scheduling), including
  [implicit TAS](/docs/concepts/topology_aware_scheduling/#implicit-tas-and-mixed-flavor-clusterqueues)
  for a PodSet without a TAS annotation.
- The Workload is a copy that [MultiKueue](/docs/concepts/multikueue) created in a
  worker cluster.
- The Workload's `PodsReady` condition has not reached `True` since it was admitted
  (once it reaches `True`, the Workload stays shrinkable even if it later loses
  readiness). This rule applies when
  [`waitForPodsReady`](/docs/tasks/manage/setup_wait_for_pods_ready) is enabled,
  which is the default. Kueue tracks the condition for each Workload slice, so the
  rule can apply again after the job scales up or grows back until the new slice
  reaches `PodsReady=True`.
- A [Configurable Preemptions](/docs/concepts/preemption/configurable_preemption)
  rule selected the Workload.
- Shrinking the candidates does not make enough room for the pending Workload, or
  Fair Sharing does not accept the result.

## Observe partial preemption

While Kueue shrinks a Workload, the Workload has a `PartiallyPreempted` condition
similar to the following. The reason is the
[reason for the preemption](/docs/concepts/preemption/#reasons-for-preemption).

```yaml
status:
  conditions:
  - type: PartiallyPreempted
    status: "True"
    reason: InClusterQueue
    message: Requested scale-down of PodSet "main" to 6 to accommodate workload <namespace>/<workload-name>
```

Kueue also records an event with the `PartiallyPreempted` reason and the same
message on the Workload.

After Kueue releases the quota, the condition and the admission of the Workload are
similar to the following:

```yaml
status:
  admission:
    podSetAssignments:
    - name: main
      count: 6
      partialPreemption:
        retainedCount: 6
  conditions:
  - type: PartiallyPreempted
    status: "False"
    reason: QuotaReleased
    message: Partial-preemption request satisfied; quota released
```

The `retainedCount` field stays set after the shrink is complete. Kueue stops
requesting evictions once the PodSet's admitted Pod count (or its spec count minus
reclaimable Pods, if lower) is at or below it.

The replacement Pods that wait for quota have the `SchedulingGated` status in the
output of `kubectl get pods`.

The `kueue_partially_preempted_workloads_total` metric counts the shrink requests
by preempting ClusterQueue and preemption reason. See the
[metrics reference](/docs/reference/metrics).

## Limitations

- Kueue does not support partial preemption for jobs that
  [MultiKueue](/docs/concepts/multikueue) dispatches. Do not set the
  `kueue.x-k8s.io/partial-preemption` annotation on such jobs.
- Kueue shrinks the Workloads that opted in before it evicts any Workload as a
  whole. A Workload that opted in can therefore lose Pods while a lower-priority
  Workload that did not opt in keeps running.
- An evicted Pod loses the work that it has in progress. Set the minimum retained
  count and the termination grace period of the Pods with that in mind.
- Kueue chooses the Pods to evict without considering the nodes that they run on.
  The quota that a shrink releases can be spread over several nodes, so the Pods of
  the admitted Workload might not find a node with enough free resources.
- A Workload that grows back competes for quota again, so Kueue can shrink a
  Workload and let it grow back repeatedly when the quota is contended. To reduce
  this, enable the `PrioritizePreemptorWorkloads` feature gate. Kueue then considers
  a preempting Workload that waits for the released quota ahead of a Workload slice
  that grows back. The feature gate is described in
  [Admission order](/docs/concepts/preemption/#admission-order).
- If you disable the `PartialPreemption` feature gate while Kueue shrinks a
  Workload, Kueue stops evicting the Pods of that Workload, and lets its waiting
  Pods run again within the quota that the Workload still holds. Later preemptions
  evict Workloads as a whole.

## What's next

- Learn about [elastic Workloads](/docs/concepts/elastic_workload).
- Run a [Job](/docs/tasks/run/jobs/#partial-preemption),
  a [RayCluster](/docs/tasks/run/rayclusters/#f-partial-preemption) or
  a [SparkApplication](/docs/tasks/run/kubeflow/sparkapplications/#e-partial-preemption)
  with partial preemption.
- Read the [design of partial preemption](https://github.com/kubernetes-sigs/kueue/tree/main/keps/975-partial-preemption).
