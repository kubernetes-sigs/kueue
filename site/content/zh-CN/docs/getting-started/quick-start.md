---
title: "快速入门"
linkTitle: "快速入门"
weight: 2
description: >
  用几分钟时间运行第一个由 Kueue 管理的 Job。
---

本页介绍如何运行由 Kueue 管理的 Kubernetes 批处理 Job。
您将创建队列所需的资源，提交 Job，并使用 `kubectl` 查看运行进度。

## 开始之前 {#before-you-begin}

请确保满足以下条件：

- 您有一个正在运行的 Kubernetes 集群。为了快速上手，建议使用 [KIND](https://kind.sigs.k8s.io/docs/user/quick-start/)。
- `kubectl` 命令行工具可以与集群通信。
- 您已[安装 Kueue](/zh-cn/docs/getting-started/installation/)。

## 1. 创建队列所需的资源 {#1-create-the-queue-infrastructure}

Kueue 使用三种资源管理作业排队：

- **ResourceFlavor** 描述作业可用的硬件特性。
- **ClusterQueue** 定义资源池的配额，例如 CPU 和内存配额。
- **LocalQueue** 是命名空间级别的队列，映射到一个 ClusterQueue。用户将作业提交到 LocalQueue。

应用以下清单，一次创建这三种资源：

{{< include "examples/getting-started/quick-start-setup.yaml" "yaml" >}}

```shell
kubectl apply -f https://kueue.sigs.k8s.io/examples/getting-started/quick-start-setup.yaml
```

检查 ClusterQueue 是否处于活跃状态：

```shell
kubectl get clusterqueue cluster-queue -o wide
```

输出类似于：

```
NAME            COHORT   STRATEGY         PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   REASON
cluster-queue            BestEffortFIFO   0                   0                    True     Ready
```

检查 `default` 命名空间中的 LocalQueue 是否已就绪：

```shell
kubectl get localqueue user-queue -n default -o wide
```

输出类似于：

```
NAME         CLUSTERQUEUE    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   REASON
user-queue   cluster-queue   0                   0                    True     Ready
```

使用 `-o wide` 时，输出中的 `ACTIVE` 和 `REASON` 两列反映各队列的 `Active` 状况。
队列处于活跃状态时，这两列分别显示 `True` 和 `Ready`。
如果 `ACTIVE` 为 `False`，可查看 `REASON` 了解原因。

## 2. 提交 Job {#2-submit-a-job}

以下 Job 并行运行 3 个 Pod，每个 Pod 休眠 30 秒。
`kueue.x-k8s.io/queue-name` 标签指定 Kueue 应使用哪个 LocalQueue。

{{< include "examples/getting-started/quick-start-job.yaml" "yaml" >}}

应用 Job 清单：

```shell
kubectl apply -f https://kueue.sigs.k8s.io/examples/getting-started/quick-start-job.yaml
```

## 3. 查看 Job 的运行情况 {#3-observe-the-job}

Kueue 会为其管理的每个 Job 创建一个 [Workload](/zh-cn/docs/concepts/workload/) 对象。
查看 Workload 的状态，确认 Job 是否已获准入：

```shell
kubectl get workloads -n default
```

输出类似于：

```
NAME                  QUEUE        RESERVED IN     ADMITTED   FINISHED   AGE
job-sample-job-<id>   user-queue   cluster-queue   True                  10s
```

Job 获准入后，其 Pod 开始运行。查看这些 Pod 的状态：

```shell
kubectl get pods -n default
```

输出类似于：

```
NAME                    READY   STATUS    RESTARTS   AGE
sample-job-<id>         1/1     Running   0          5s
sample-job-<id>         1/1     Running   0          5s
sample-job-<id>         1/1     Running   0          5s
```

查看 Job 的状态：

```shell
kubectl get jobs -n default
```

输出类似于：

```
NAME          COMPLETIONS   DURATION   AGE
sample-job    0/3           15s        20s
```

所有 Pod 运行结束后，Job 随之完成：

```shell
kubectl get jobs -n default
```

```
NAME          COMPLETIONS   DURATION   AGE
sample-job    3/3           35s        50s
```

对应的 Workload 也会标记为已完成：

```shell
kubectl get workloads -n default
```

```
NAME                  QUEUE        RESERVED IN     ADMITTED   FINISHED   AGE
job-sample-job-<id>   user-queue   cluster-queue   True       True       46s
```

## 4. 清理资源 {#4-clean-up}

删除 Job、队列和 ResourceFlavor：

```shell
kubectl delete job sample-job -n default
kubectl delete localqueue user-queue -n default
kubectl delete clusterqueue cluster-queue
kubectl delete resourceflavor default-flavor
```

## 接下来是什么 {#whats-next}

- 了解 ClusterQueue、Workload 和抢占等 [Kueue 核心概念](/zh-cn/docs/concepts/)。
- 为多个团队配置[资源配额和公平共享](/zh-cn/docs/tasks/manage/administer_cluster_quotas/)。
- 运行其他类型的工作负载，例如 [Kubeflow 作业](/zh-cn/docs/tasks/run/kubeflow/)、[RayJob](/zh-cn/docs/tasks/run/rayjobs/) 和[普通 Pod](/zh-cn/docs/tasks/run/plain_pods/)。
