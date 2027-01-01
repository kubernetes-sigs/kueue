---
title: "Run a SparkApplication"
date: 2025-11-17
weight: 7
description: >
  Run a Kueue scheduled SparkApplication
---

{{< feature-state state="alpha" for_version="v0.17" >}}

This page shows how to leverage Kueue's scheduling and resource management capabilities when running [Spark Operator](https://github.com/kubeflow/spark-operator) SparkApplication.

This guide is for [batch users](/docs/tasks#batch-user) that have a basic understanding of Kueue. For more information, see [Kueue's overview](/docs/overview).

{{% alert title="Note" color="primary" %}}
`SparkApplicationIntegration` is currently an alpha feature and is disabled by default.

To enable it, the `SparkApplicationIntegration` feature gate needs to be activated, and `sparkoperator.k8s.io/sparkapplication` must be added as an allowed workload.

{{% /alert %}}

## Before you begin

Enable SparkApplication integration in Kueue. You can [modify Kueue configurations from installed releases](/docs/installation#install-a-custom-configured-released-version) to include `sparkoperator.k8s.io/sparkapplication` as an allowed workload.

Enable the `SparkApplicationIntegration` feature gate. Check the [installation](/docs/installation/#change-the-feature-gates-configuration) guide for details on feature gate configuration.

Check [administer cluster quotas](/docs/tasks/manage/administer_cluster_quotas) for details on the initial cluster setup.

Check [the Spark Operator installation guide](https://www.kubeflow.org/docs/components/spark-operator/getting-started/#installation).

{{% alert title="Note" color="primary" %}}
In order to use SparkApplication integration, you must install [Spark Operator](https://github.com/kubeflow/spark-operator) [v2.4.0](https://github.com/kubeflow/spark-operator/releases/tag/v2.4.0) or above.

Please also remember the following:
- You will have to activate namespaces that you will deploy SparkApplication as described in [the official installation docs](https://www.kubeflow.org/docs/components/spark-operator/getting-started/#about-spark-job-namespaces).
- You will have to create spark serviceaccount and attach a proper role beforehand. Please refer to [Spark Operator's Getting Started Guide](https://www.kubeflow.org/docs/components/spark-operator/getting-started/#about-the-service-account-for-driver-pods) for details.
{{% /alert %}}

{{% alert title="Note" color="primary" %}}
In order to use SparkApplication, prior to v0.8.1, you need to restart Kueue after the installation.
You can do it by running: `kubectl delete pods -l control-plane=controller-manager -n kueue-system`.
{{% /alert %}}

## Spark Operator definition


### a. Queue selection

The target [local queue](/docs/concepts/local_queue) should be specified in the `metadata.labels` section of the SparkApplication configuration.

```yaml
metadata:
  labels:
    kueue.x-k8s.io/queue-name: user-queue
```

{{% alert title="Note" color="primary" %}}
Kueue supports dynamic allocation only for SparkApplications with the `kueue.x-k8s.io/elastic-job: "true"` annotation,
see [Dynamic allocation](#d-dynamic-allocation).
If you set `spec.dynamicAllocation.enabled=true` in any other SparkApplication, Kueue will reject it in the webhook.
{{% /alert %}}

### b. Optionally set Suspend field in SparkOperation

```yaml
spec:
  suspend: true
```

By default, Kueue will set `suspend` to true via webhook and unsuspend it when the SparkApplication is admitted.

### c. Resource requests

Spark, not the Spark Operator, computes the CPU and memory requests of the driver and executor Pods
from the SparkApplication configuration. Kueue reproduces this computation to reserve the quota the
Pods will actually use:

- CPU: `coreRequest` if set, otherwise `cores`, otherwise `1`.
- Memory: `memory` (default `1g`) plus `memoryOverhead`. If `memoryOverhead` is not set, the overhead is
  `max(memoryOverheadFactor * memory, 384m)`, where `memoryOverheadFactor` defaults to `0.1` for
  Java and Scala applications and to `0.4` for Python and R applications. Executors of Python
  applications also get `spark.executor.pyspark.memory`, and executors get `spark.memory.offHeap.size`
  when `spark.memory.offHeap.enabled` is `true`.

Memory values use the Java format (for example `512m` or `2g`). The corresponding properties in
`spec.sparkConf` (for example `spark.driver.cores` or `spark.kubernetes.memoryOverheadFactor`) are
honored with the same precedence as `spark-submit` applies: typed driver and executor fields take
precedence over `spec.sparkConf`, which takes precedence over `spec.memoryOverheadFactor`.

{{% alert title="Note" color="primary" %}}
Kueue uses `spec.type` to decide whether an application is a Python or R application, while Spark
decides based on the extension of `spec.mainApplicationFile`. Make sure they agree, otherwise the
default memory overhead factor reserved by Kueue will differ from the one Spark applies.

For Spark 3.0.0 and later, Kueue includes resource requests from init containers in inline Pod templates
(`spec.driver.template.spec.initContainers` and `spec.executor.template.spec.initContainers`) when
reserving quota. Template init containers are considered before role-level init containers; duplicates
with the same name and image are counted only once.

Resources set through Spark Pod template files (`spark.kubernetes.driver.podTemplateFile` and
`spark.kubernetes.executor.podTemplateFile`) are not taken into account. Other inline template fields,
such as sidecar containers, resource claims, and referenced volumes, are not yet fully accounted for
(see [#19863](https://github.com/kubernetes-sigs/kueue/issues/19863)).

After an upgrade, new or readmitted SparkApplications may need more quota and remain pending until
sufficient quota is available. Existing running applications with legacy reservations keep those
reservations while their PodSets otherwise match.

If an inline template and a role-level init container were identical at admission, changing only
the template's resource request can leave the running application with its existing reservation.
A fresh admission uses the updated template request.
{{% /alert %}}

### d. Dynamic allocation

Kueue supports [Spark dynamic allocation](https://spark.apache.org/docs/latest/job-scheduling.html#dynamic-resource-allocation)
by running the SparkApplication as an [elastic workload](/docs/concepts/elastic_workload). To enable it:

1. Activate the `ElasticJobsViaWorkloadSlices` and `ElasticJobsViaWorkloadSlicesForSparkApplication` feature gates.
2. Annotate the SparkApplication with:

   ```yaml
   metadata:
     annotations:
       kueue.x-k8s.io/elastic-job: "true"
   ```
3. Enable dynamic allocation in the SparkApplication:

   ```yaml
   spec:
     executor:
       instances: 1
     dynamicAllocation:
       enabled: true
       minExecutors: 0
       maxExecutors: 4
   ```

   You can also set these in `spec.sparkConf`, as `spark.executor.instances` and the
   `spark.dynamicAllocation.*` properties. As for the Pod resources, a typed field takes precedence over
   `spec.sparkConf`, and the `spec.dynamicAllocation` fields apply only when `spec.dynamicAllocation.enabled`
   is `true`.
4. Optionally, to admit a scale-up partially when the quota does not fit all new executors,
   activate the `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` feature gate and add the annotation:

   ```yaml
   metadata:
     annotations:
       kueue.x-k8s.io/elastic-job-scale-up-strategy: "partial"
   ```

Kueue then admits the executors that the Spark driver adds or removes while the driver keeps running:

- Kueue adds the `kueue.x-k8s.io/elastic-job` scheduling gate to the executor Pod template, so the executors
  that the driver creates stay gated until a Workload slice that includes them is admitted.
  The webhook rejects a SparkApplication that removes this gate.
- Until the driver has created its initial executors, the Workload requests the driver and the largest of
  the executor instances, `minExecutors` and `initialExecutors` executors.
  After that, the executor count follows the `Pending` and `Running` executor Pods of the current
  submission, kept between `minExecutors` and `maxExecutors`.
- When the driver adds executors, Kueue creates a new Workload slice for the larger count and removes the
  scheduling gate from the new executors once that slice is admitted.
  When the driver removes executors, Kueue lowers the count of the admitted Workload and releases their quota
  once those executors stop, so terminating executors keep their quota until then.
- By default, each Workload slice is admitted atomically: its new executors stay gated until all of them fit
  in the quota. The driver creates executors one by one, so a larger scale-up may be admitted in several slices.
  With the `partial` scale-up strategy, Kueue admits as many new executors as fit and removes the scheduling gate
  from those only. The rest stay gated until more quota is available. The first admission is all-or-nothing,
  as for other elastic jobs: the SparkApplication stays suspended, without holding quota, until all its
  initial executors fit.

Dynamic allocation with Kueue has the following limitations:

- The driver may delete and recreate executors that stay gated for longer than `spark.kubernetes.allocation.executor.timeout`.
  The new executors are gated too.
- MultiKueue does not support dynamic allocation, see [Run SparkApplications in Multi-Cluster](/docs/tasks/run/multikueue/sparkapplication/#limitations).

### e. Partial preemption

{{< feature-state state="alpha" for_version="v0.21" >}}

With [partial preemption](/docs/concepts/preemption/partial_preemption), Kueue can reclaim quota from a running
SparkApplication by evicting executors, instead of suspending the SparkApplication. The driver keeps running.

To use partial preemption, run the SparkApplication as an elastic job, as described in steps 1 and 2 of
[dynamic allocation](#d-dynamic-allocation), and also do the following:

1. Activate the `PartialPreemption` feature gate.
2. Annotate the SparkApplication with `kueue.x-k8s.io/partial-preemption: "true"`.
3. In the executor annotations, set the lowest number of executors to keep. With dynamic allocation, the value
   must be lower than `maxExecutors`, if it is set. Without dynamic allocation, the value must be lower than
   the number of executor instances:

   ```yaml
   spec:
     executor:
       annotations:
         kueue.x-k8s.io/podset-partial-preemption-min-retained-count: "1"
   ```

Kueue evicts the newest executors first. The driver requests new executors, which stay `SchedulingGated` until
quota is available again.

An evicted executor loses the tasks that are still running when it stops. To reduce the lost work, consider
enabling Spark decommissioning in `spec.sparkConf`:

- With `spark.decommission.enabled: "true"`, an evicted executor stops taking new tasks. It stops when its
  running tasks finish, or when its termination grace period ends.
- With `spark.storage.decommission.enabled: "true"`, the executor also migrates its shuffle and cached blocks
  to other executors before it stops. Before Spark 3.4, also set
  `spark.storage.decommission.shuffleBlocks.enabled` and `spark.storage.decommission.rddBlocks.enabled` to
  `"true"`.

Decommissioning requires Spark 3.1 or later and an executor image that contains the decommissioning script,
by default `/opt/decom.sh`, as the Apache Spark images do.

## Sample SparkApplication

{{< include "examples/jobs/sample-sparkapplication.yaml" "yaml" >}}
