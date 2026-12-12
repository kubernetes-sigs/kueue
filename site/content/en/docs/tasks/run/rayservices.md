---
title: "Run A RayService"
linkTitle: "RayServices"
date: 2025-06-30
weight: 10
description: >
  Run a RayService with Kueue.
---

This page shows how to leverage Kueue's scheduling and resource management capabilities when running [RayService](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/rayservice-quick-start.html).

Kueue manages the RayService as a top-level job, similar to how Kueue manages the RayJob.

This guide is for [serving users](/docs/tasks#serving-user) that have a basic understanding of Kueue. For more information, see [Kueue's overview](/docs/overview).

## Before you begin

1. Make sure you are using Kueue v0.17.0 or newer. For nested suspend, this guide
   retains the previously documented KubeRay v1.3.0 minimum. Top-level suspend requires
   v1.7.0; see [suspend control](#c-suspend-control). See
   [KubeRay compatibility](/docs/tasks/run/rayclusters/#kuberay-compatibility)
   when choosing a KubeRay version, especially if you use MultiKueue.

2. Check [Administer cluster quotas](/docs/tasks/manage/administer_cluster_quotas) for details on the initial Kueue setup.

3. See [KubeRay Installation](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/kuberay-operator-installation.html) for installation and configuration details of KubeRay.

## RayService definition

When running [RayService](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/rayservice-quick-start.html) on Kueue, take into consideration the following aspects:

### a. Queue selection

The target [local queue](/docs/concepts/local_queue) should be specified in the `metadata.labels` section of the RayService configuration, and this label will be propagated to its RayCluster.

```yaml
metadata:
  labels:
    kueue.x-k8s.io/queue-name: user-queue
```

### b. Configure the resource needs

The resource needs of the workload can be configured in the `spec.rayClusterConfig`.

```yaml
spec:
  rayClusterConfig:
    headGroupSpec:
    template:
      spec:
        containers:
          - resources:
              requests:
                cpu: "1"
    workerGroupSpecs:
    - template:
        spec:
          containers:
            - resources:
                requests:
                  cpu: "1"
```

### c. Suspend control

Starting in Kueue v0.21.0, `KubeRayServiceUsingTopLevelSuspend` is enabled by
default and Kueue controls the RayService's top-level `spec.suspend` field.
This requires KubeRay v1.7.0 or newer.

When using KubeRay v1.3.0 through v1.6.x with a Kueue version that provides this
gate, disable it in the [Kueue configuration](/docs/getting-started/installation/#change-the-feature-gates-configuration):

```yaml
featureGates:
  KubeRayServiceUsingTopLevelSuspend: false
```

With the gate disabled, or on Kueue versions before it was introduced, Kueue
controls `spec.rayClusterConfig.suspend` instead. When a RayService is admitted,
Kueue sets the applicable suspend field to `false`, regardless of its previous
value. These API requirements do not imply that every older KubeRay version has
been tested with the current Kueue release.

### d. Limitations

- Limited Worker Groups: Because a Kueue workload can have a maximum of 18 PodSets, the maximum number of `spec.rayClusterConfig.workerGroupSpecs` is 17.

## Autoscaling (a.k.a InTreeAutoscaling)

[Ray Autoscaling](https://docs.ray.io/en/latest/cluster/kubernetes/user-guides/configuring-autoscaling.html) can automatically add or remove Ray worker pods based on resource demand.

This feature is supported for RayService starting in Kueue v0.19.0.

Autoscaling is only supported for [elastic](/docs/concepts/elastic_workload) RayService objects.

### How to enable autoscaling in RayService

1. Enable the feature gate for [Elastic Workloads (Workload Slices)](/docs/concepts/elastic_workload):

   ```yaml
   ElasticJobsViaWorkloadSlices: true
   ```

2. Add the workload slicing annotation to the RayService object:

   ```yaml
   metadata:
     annotations:
       kueue.x-k8s.io/elastic-job: "true"
   ```

3. Enable the Ray autoscaler in the RayService object:

   ```yaml
   spec:
     rayClusterConfig:
       enableInTreeAutoscaling: true
   ```

See [Recommended autoscaler settings](/docs/tasks/run/rayclusters/#e-recommended-autoscaler-settings) to avoid partly admitted scale-ups and gated workers that wait for quota after the demand is gone.

### Rolling upgrades limitation

Kueue's Workload Slices feature currently manages quota for a single active cluster. Upgrade strategies that provision a secondary surge cluster (`spec.upgradeStrategy.type: NewCluster` or `NewClusterWithIncrementalUpgrade`) are not currently supported when workload slicing is enabled because pending cluster pods will remain gated. To use workload slicing with autoscaling, use `spec.upgradeStrategy.type: None` or apply updates in-place.

## Example RayService

The RayService looks like the following:

{{< include "examples/jobs/ray-service-sample.yaml" "yaml" >}}

{{% alert title="Note" color="primary" %}}
The example above comes from [the KubeRay RayService sample](https://raw.githubusercontent.com/ray-project/kuberay/v1.4.2/ray-operator/config/samples/ray-service.sample.yaml)
and only has the `queue-name` label added and requests updated.
{{% /alert %}}
