---
title: "Run A RayJob"
linkTitle: "RayJobs"
date: 2024-08-07
weight: 10
description: >
  Run a RayJob with Kueue.
---

This page shows how to leverage Kueue's scheduling and resource management capabilities when running [KubeRay's](https://github.com/ray-project/kuberay)
[RayJob](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/rayjob-quick-start.html).

This guide is for [batch users](/docs/tasks#batch-user) that have a basic understanding of Kueue. For more information, see [Kueue's overview](/docs/overview).

## Before you begin

1. Make sure you are using Kueue v0.6.0 version or newer and KubeRay v1.1.0 or newer.

2. Check [Administer cluster quotas](/docs/tasks/manage/administer_cluster_quotas) for details on the initial Kueue setup.

3. See [KubeRay Installation](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/raycluster-quick-start.html#step-2-deploy-a-kuberay-operator) for installation and configuration details of KubeRay.

{{% alert title="Note" color="primary" %}}
In order to use RayJob, prior to v0.8.1, you need to restart Kueue after the installation.
You can do it by running: `kubectl delete pods -l control-plane=controller-manager -n kueue-system`.
{{% /alert %}}

## RayJob definition

When running [RayJobs](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/rayjob-quick-start.html) on
Kueue, take into consideration the following aspects:

### a. Queue selection

The target [local queue](/docs/concepts/local_queue) should be specified in the `metadata.labels` section of the RayJob configuration.

```yaml
metadata:
  labels:
    kueue.x-k8s.io/queue-name: user-queue
```

### b. Configure the resource needs

The resource needs of the workload can be configured in the `spec.rayClusterSpec`.

```yaml
spec:
  rayClusterSpec:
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

Kueue controls the `spec.suspend` field of the RayJob. When a RayJob is admitted by Kueue, Kueue will unsuspend it by setting `spec.suspend` to `false`, regardless of its previous value.

### d. Limitations

- A Kueue managed RayJob cannot use an existing RayCluster.
- The RayCluster should be deleted at the end of the job execution. Either `spec.shutdownAfterJobFinishes` should be `true`,
  or `spec.deletionStrategy.deletionRules` should delete the cluster (policy `DeleteCluster` or `DeleteSelf`) for each of the
  terminal states: job statuses `SUCCEEDED`, `FAILED` and `STOPPED`, and job deployment status `Failed`.
  Rules with the `DeleteWorkers` policy are not enough, because the head Pod keeps running.
  KubeRay v1.8.0 and earlier do not support deletion rules for a Kueue managed RayJob: they reject the `STOPPED` job status
  in deletion rules, and they do not allow suspending a RayJob whose `spec.shutdownAfterJobFinishes` is `false`.
- When `spec.ttlSecondsAfterFinished` is set, or `condition.ttlSeconds` in the deletion rule that deletes the RayCluster,
  KubeRay keeps the RayCluster running after the job finishes. With the `RayJobRetainQuotaUntilClusterShutdown` feature gate enabled, the Workload stays admitted,
  and its quota stays reserved, until 30 seconds before KubeRay's shutdown deadline (`status.endTime` plus
  the TTL). The Workload is finished at the next RayJob reconcile after that point, normally
  triggered when KubeRay deletes the RayCluster. In MultiKueue, enable the gate on the manager and on the worker clusters.
  If a `DeleteSelf` rule is the one that deletes the RayCluster in MultiKueue, its TTL is not honored: the Workload is
  finished right away, and the remote RayJob is deleted with its RayCluster. Add a `DeleteCluster` rule with a shorter TTL to
  keep the RayCluster until that TTL expires.
  This is a best-effort workaround until KubeRay reports the state of the RayCluster Pods in the RayJob status,
  see [kueue#16985](https://github.com/kubernetes-sigs/kueue/issues/16985#issuecomment-6732378054).
- Because a Kueue workload can have a maximum of 18 PodSets, the maximum number of `spec.rayClusterSpec.workerGroupSpecs` is 17.

## Example RayJob

In this example, the code is provided to the Ray framework via a ConfigMap.

{{< include "examples/jobs/ray-job-code-sample.yaml" "yaml" >}}

The RayJob looks like the following:

{{< include "examples/jobs/ray-job-sample.yaml" "yaml" >}}

You can run this RayJob with the following commands:

```sh
# Create the code ConfigMap (once)
kubectl apply -f ray-job-code-sample.yaml
# Create a RayJob. You can run this command multiple times
# to observe the queueing and admission of the jobs.
kubectl create -f ray-job-sample.yaml
```

{{% alert title="Note" color="primary" %}}
The example above comes from [here](https://raw.githubusercontent.com/ray-project/kuberay/v1.4.2/ray-operator/config/samples/ray-job.sample.yaml) 
and only has the `queue-name` label added and requests updated.
{{% /alert %}}

## Autoscaling (a.k.a InTreeAutoscaling)

[RayJob Autoscaling](https://docs.ray.io/en/latest/cluster/kubernetes/user-guides/configuring-autoscaling.html) can automatically add or remove Ray worker pods based on resource demand.

This feature is supported since [v0.15.2](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.15.2) and [v0.14.7](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.14.7).

### How to enable autoscaling in RayJob

1. Enable feature gate for [Elastic Workloads (Workload Slices)](/docs/concepts/elastic_workload)

```yaml
ElasticJobsViaWorkloadSlices: true
```

2. Add workload slicing annotation on RayJob

```yaml
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
```

3. Enable `enableInTreeAutoscaling` on RayJob

```yaml
spec:
  rayClusterSpec:
    enableInTreeAutoscaling: true
```

See [Recommended autoscaler settings](/docs/tasks/run/rayclusters/#e-recommended-autoscaler-settings) to avoid partly admitted scale-ups and gated workers that wait for quota after the demand is gone.

### Example RayJob with Autoscaling

In this example, the code is provided to the Ray framework via a ConfigMap.

{{< include "examples/jobs/ray-job-autoscaling-code-sample.yaml" "yaml" >}}

The RayJob looks like the following:

{{< include "examples/jobs/ray-job-autoscaling-sample.yaml" "yaml" >}}

You can run this RayJob with the following commands:

```sh
# Create the code ConfigMap (once)
kubectl apply -f ray-job-autoscaling-code-sample.yaml
# Create a RayJob. You can run this command multiple times
# to observe the queueing and admission of the jobs.
kubectl create -f ray-job-autoscaling-sample.yaml
```
