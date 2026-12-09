---
title: "运行 RayJob"
linkTitle: "RayJobs"
date: 2024-08-07
weight: 6
description: 在启用了 Kueue 的环境里运行 RayJobs
---

本页面展示了如何利用 Kueue 的调度和服务管理能力来运行 [KubeRay](https://github.com/ray-project/kuberay)
的 [RayJob](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/rayjob-quick-start.html)。

本指南适用于[批处理用户](/zh-cn/docs/tasks#batch-user) ，他们基本了解 Kueue。
更多信息，请参见 [Kueue 概览](/zh-cn/docs/overview)。

## 开始之前 {#before-you-begin}

1. 请确保你使用 Kueue v0.6.0 版本或更高版本，以及 KubeRay v1.1.0 或更高版本。

2. 请参见[管理集群配额](/zh-cn/docs/tasks/manage/administer_cluster_quotas)了解初始 Kueue 设置的详细信息。

3. 请参见 [KubeRay 安装文档](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/raycluster-quick-start.html#step-2-deploy-a-kuberay-operator)了解
   KubeRay 的安装和配置详情。

{{% alert title="注意" color="primary" %}}
在 v0.8.1 之前，你需要重启 Kueue 才能使用 RayJob。你可以通过运行 `kubectl delete pods -l control-plane=controller-manager -n kueue-system` 来完成此操作。
{{% /alert %}}

## RayJob 定义 {#rayjob-definition}

当运行 [RayJobs](https://docs.ray.io/en/latest/cluster/kubernetes/getting-started/rayjob-quick-start.html)时，请考虑以下方面：

### a. 队列选择 {#a-queue-selection}

目标[本地队列](/zh-cn/docs/concepts/local_queue)应在 RayJob 配置的 `metadata.labels` 部分指定。

```yaml
metadata:
  labels:
    kueue.x-k8s.io/queue-name: user-queue
```

### b. 配置资源需求 {#b-configure-the-resource-needs}

工作负载的资源需求可以在 `spec.rayClusterSpec` 中配置。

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

### c. Suspend 控制 {#c-suspend-control}

Kueue 控制 RayJob 的 `spec.suspend` 字段。当 RayJob 被 Kueue 接纳时，Kueue 会通过将 `spec.suspend` 设置为 `false` 来取消暂停，无论其之前的值是什么。

### d. 限制 {#d-limitations}

- 一个 Kueue 管理的 RayJob 不能使用现有的 RayCluster。
- RayCluster 应在作业执行结束后删除。`spec.shutdownAfterJobFinishes` 应为 `true`，
  或者 `spec.deletionStrategy.deletionRules` 应在每个终止状态下删除集群：作业状态 `SUCCEEDED`、`FAILED` 和 `STOPPED`，以及作业部署状态 `Failed`
  （策略为 `DeleteCluster` 或 `DeleteSelf`）。`DeleteWorkers` 策略不够，因为 Head Pod 会继续运行。
  KubeRay v1.8.0 及更早版本不支持 Kueue 管理的 RayJob 使用删除规则：它们不接受删除规则中的 `STOPPED` 作业状态，
  也不允许挂起 `spec.shutdownAfterJobFinishes` 为 `false` 的 RayJob。
- 因为一个 Kueue 工作负载最多可以有 8 个 PodSet，`spec.rayClusterSpec.workerGroupSpecs` 的最大数量为 7。

## 示例 {#examples} RayJob

在本例中，代码通过 ConfigMap 提供给 Ray 框架。

{{< include "examples/jobs/ray-job-code-sample.yaml" "yaml" >}}

RayJob 如下所示：

{{< include "examples/jobs/ray-job-sample.yaml" "yaml" >}}

你可以使用以下命令运行此 RayJob：

```sh
# 创建代码 ConfigMap（一次）
kubectl apply -f ray-job-code-sample.yaml
# 创建 RayJob。你可以多次运行此命令，以观察作业的排队和准入。
kubectl create -f ray-job-sample.yaml
```

{{% alert title="注意" color="primary" %}}
上述示例来自[这里](https://raw.githubusercontent.com/ray-project/kuberay/v1.4.2/ray-operator/config/samples/ray-job.sample.yaml)
并且只添加了 `queue-name` 标签和更新了请求。
{{% /alert %}}

## 动态扩容（Autoscaling，a.k.a InTreeAutoscaling）

[RayJob动态扩容](https://docs.ray.io/en/latest/cluster/kubernetes/user-guides/configuring-autoscaling.html) 可以根据资源使用需求自动添加或者移除Ray worker pod 实例。

这个特性在如下及以后版本中支持： [v0.15.2](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.15.2) 和 [v0.14.7](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.14.7).

### 如何在 RayJob 中启用动态扩容

1. 打开特性开关 [弹性工作负载（Elastic Workloads / Workload Slices）](/docs/concepts/elastic_workload)

```yaml
ElasticJobsViaWorkloadSlices: true
```

2. 在 RayJob 中添加 elastic-job 注释

```yaml
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
```

3. 在 RayJob 中打开`enableInTreeAutoscaling`设置

```yaml
spec:
  rayClusterSpec:
    enableInTreeAutoscaling: true
```

### 带有动态扩容的 RayJob 示例

在本例中，代码通过 ConfigMap 提供给 Ray 框架。

{{< include "examples/jobs/ray-job-autoscaling-code-sample.yaml" "yaml" >}}

RayJob 如下所示：

{{< include "examples/jobs/ray-job-autoscaling-sample.yaml" "yaml" >}}

你可以使用以下命令运行此 RayJob：

```sh
# 创建代码 ConfigMap（一次）
kubectl apply -f ray-job-autoscaling-code-sample.yaml
# 创建 RayJob。你可以多次运行此命令，以观察作业的排队和准入。
kubectl create -f ray-job-autoscaling-sample.yaml
```
