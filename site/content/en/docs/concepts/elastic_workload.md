---
title: "Elastic Workloads"
date: 2025-04-16
weight: 4
description: >
  Workload types that support dynamic scaling.
---

{{< feature-state state="beta" for_version="v0.18" >}}

## Elastic Workloads (Workload Slices)

Elastic Workloads extend the core `Workload` abstraction in Kueue to support **dynamic scaling** of admitted jobs, without requiring suspension or requeueing.
This is achieved through the use of **Workload Slices**, which track partial allocations of a parent job's scale-up and scale-down operations.

This feature enables more responsive and efficient scheduling for jobs that can adapt to changing cluster capacity, particularly in environments with fluctuating workloads or constrained resources.

## Dynamic Scaling

Traditionally, a `Workload` in Kueue represents a single atomic unit of admission.
Once admitted, it reflects a fixed set of pod replicas and consumes a defined amount of quota. If a job needs to scale up or down, the `Workload` must be suspended, removed, or replaced entirely.

While scaling **down** a workload is relatively straightforward and does not require additional capacity or a new workload slice, scaling **up** is more involved. It requires *additional capacity* that must be explicitly requested and *admitted* by Kueue through a new `Workload Slice`.

**Note:** While scaling **down** is conceptually similar to [Dynamic Reclaim](https://kueue.sigs.k8s.io/docs/concepts/workload/#dynamic-reclaim), it is an orthogonal concept, it neither intersects with nor depends on Dynamic Reclaim functionality.

## Use Cases

* Dynamically adjusting throughput for [embarrassingly parallel](https://en.wikipedia.org/wiki/Embarrassingly_parallel) jobs.
* Using AI/ML frameworks which support elasticity (Distributed Torch Elastic).

## Lifecycle

1. **Initial Admission**: A job is submitted and its first `Workload` is created and admitted.
2. **Scaling Up**: If the job requests more parallelism, a new slice is created with the **increased** replicas count. Once admitted, the new slice replaces the original workload by marking the old one as `Finished`.
3. **Scaling Down**: If the job reduces its parallelism, the updated pod count is recorded directly into the existing workload.
4. **Preemption**: Follows the existing workload preemption mechanism.
5. **Completion**: Follows the existing workload completion behavior.

When enforcing the admitted PodSet count, the elastic Pod ungater does not count
Pods that are being deleted or have reached the `Succeeded` or `Failed` phase.
This allows replacement Pods to be ungated even when an old Pod is stuck deleting.

## Example

## Kubernetes Job

{{< include "examples/jobs/sample-scalable-job.yaml" "yaml" >}}

The example above will result in an admitted workload and 3 running pods.
The parallelism can be adjusted (increased or decreased) as long as the job remains in an "Active" state (i.e., not yet completed).

## RayJob

See [Run A RayJob](/docs/tasks/run/rayjobs)

## RayCluster

See [Run A RayCluster](/docs/tasks/run/rayclusters)

## RayService

See [Run A RayService](/docs/tasks/run/rayservices)

## SparkApplication

See [Run A SparkApplication](/docs/tasks/run/kubeflow/sparkapplications#d-dynamic-allocation)

## Feature Gate

Elastic Workloads via Workload Slices are gated by the following feature flag:

```yaml
ElasticJobsViaWorkloadSlices: true
```

SparkApplication additionally requires the `ElasticJobsViaWorkloadSlicesForSparkApplication` feature gate.

Additionally, Elastic Job behavior must be explicitly enabled on a per-job basis via annotation:

```yaml
metadata:
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
```

An optional `kueue.x-k8s.io/elastic-job-scale-up-strategy` annotation selects how scale-up is admitted: `"atomic"` (default when unset) or `"partial"`.
The admission webhook validates this annotation only when the `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` feature gate is enabled. When that gate is off, the annotation is allowed and ignored. When the gate is on, the webhook rejects the annotation unless `kueue.x-k8s.io/elastic-job` is `"true"`, the `ElasticJobsViaWorkloadSlices` feature gate is enabled, and the value is exactly `"atomic"` or `"partial"`.

## Limitations

* Currently available only for the following workloads: 
   * `batch/v1.Job`
   * `ray.io/v1.RayJob`
   * `ray.io/v1.RayCluster`
   * `ray.io/v1.RayService`
   * `sparkoperator.k8s.io/v1beta2.SparkApplication`
* Elastic workloads are not supported for jobs with partial admission enabled.

    * Attempting to scale jobs with partial admission enabled will result in an admission validation error similar to the following:

      ```text
      Error from server (Forbidden): error when applying patch:
      error when patching "job.yaml": admission webhook "vjob.kb.io" denied the request: spec.parallelism: Forbidden: cannot change when partial admission is enabled and the job is not suspended
      ```
* When scaling up a previously admitted job, the new workload must reuse the originally assigned flavor even if other eligible flavors have available capacity, unless the `ElasticJobsViaWorkloadSlicesFlavorChangeFromZero` feature gate (alpha, disabled by default) is enabled and the replaced `PodSet` has 0 Pods.
* MultiKueue support for elastic workloads is currently available only for `batch/v1.Job` and `ray.io/v1.RayCluster` (not supported for `ray.io/v1.RayJob` or `ray.io/v1.RayService`).
* Topology-Aware Scheduling (TAS) support requires enabling the `ElasticJobsViaWorkloadSlicesWithTAS` feature gate (alpha, disabled by default), in addition to `ElasticJobsViaWorkloadSlices` and `TopologyAwareScheduling`.
