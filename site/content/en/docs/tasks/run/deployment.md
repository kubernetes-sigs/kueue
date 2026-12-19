---
title: "Run Deployment"
linkTitle: "Deployment"
date: 2024-07-25
weight: 6
description: >
  Run a Deployment as a Kueue-managed workload.
---

This page shows how to leverage Kueue's scheduling and resource management
capabilities when running Deployments.
Although Kueue does not yet support managing a Deployment as a single Workload, 
it's still possible to leverage Kueue's scheduling and resource management capabilities for the individual Pods of the Deployment.

We demonstrate how to support scheduling Deployments in Kueue based on the Plain Pod integration,
where every Pod from a Deployment is represented as a single independent Plain Pod.
This approach allows independent resource management for the Pods, and thus scale-out and scale-in of the Deployment.

This guide is for [serving users](/docs/tasks#serving-user) that have a basic understanding of Kueue.
For more information, see [Kueue's overview](/docs/overview).

## Before you begin

1. The `deployment` integration is enabled by default.

2. For Kueue v0.15 and earlier, learn how to [install Kueue with a custom manager configuration](/docs/installation/#install-a-custom-configured-released-version),
   and ensure that you have the `deployment` integration enabled, for example:
   ```yaml
   apiVersion: config.kueue.x-k8s.io/v1beta2
   kind: Configuration
   integrations:
     frameworks:
      - "deployment"
   ```
   {{% alert title="Pod integration requirements" color="primary" %}}
   Since Kueue v0.15, you don't need to explicitly enable `"pod"` integration to use the `"deployment"` integration.

   For Kueue v0.14 and earlier, `"pod"` integration must be explicitly enabled.

   See [Run Plain Pods](/docs/tasks/run/plain_pods/#before-you-begin) for configuration details.
   {{% /alert %}}

3. Check [Administer cluster quotas](/docs/tasks/manage/administer_cluster_quotas) for details on the initial Kueue setup.

## Running a Deployment admitted by Kueue

When running Deployment on Kueue, take into consideration the following aspects:

### a. Queue selection

The target [local queue](/docs/concepts/local_queue) should be specified in the `metadata.labels` section of the Deployment configuration.

```yaml
metadata:
  labels:
    kueue.x-k8s.io/queue-name: user-queue
```

You can also set a [WorkloadPriorityClass](/docs/concepts/workload_priority_class) with the `kueue.x-k8s.io/priority-class` label.
The label can be added to a Deployment that is already running, and it can be changed later.
It cannot be removed, except when a [default WorkloadPriorityClass](/docs/tasks/manage/enforce_job_management/setup_default_workload_priority_class) exists:
with the `WorkloadPriorityClassDefaulting` feature (Beta, enabled by default), removing the label sets it to the `default` class instead, and the update is allowed.
Adding or changing it starts a rolling update, and only the new Pods are admitted with that priority.
The Pods that are already running keep their priority.
Apart from that case, Kueue does not apply the default WorkloadPriorityClass when you update a running Deployment that does not have the label.

{{% alert title="Note" color="primary" %}}
Changing or adding the `kueue.x-k8s.io/queue-name` or `kueue.x-k8s.io/priority-class` label on a running Deployment starts an update:

- **RollingUpdate** (default): with the default `maxUnavailable: 25%`, up to a quarter of the old Pods can be
  removed before replacement Pods are admitted. The ClusterQueue that admits the replacement Pods needs enough capacity
  to admit **all of them** to complete the rollout — not just the surge Pods. If quota runs short
  mid-rollout, the remaining replacements stay pending and the rollout stalls. To keep all existing Pods running
  until replacements are admitted, set `spec.strategy.rollingUpdate.maxUnavailable: 0` with a positive
  `spec.strategy.rollingUpdate.maxSurge` (Kubernetes rejects `maxUnavailable: 0` and `maxSurge: 0` together).
  `maxUnavailable` limits only the Deployment controller. Kueue deletes a preempted Pod itself, so in a full ClusterQueue
  where [`withinClusterQueue`](/docs/concepts/cluster_queue/#preemption) is not `Never`, replacement Pods with a higher
  priority class can still preempt old Pods of the same Deployment.
- **Recreate**: all existing Pods are terminated before any replacement is created. Any admission delay
  causes a full outage. Ensure the ClusterQueue that admits the replacement Pods has enough quota before
  changing the label on a Recreate Deployment.
{{% /alert %}}

### b. Configure the resource needs

The resource needs of the workload can be configured in the `spec.template.spec.containers`.

```yaml
    - resources:
        requests:
          cpu: 3
```

### c. Scaling

You may perform scale up or scale down operations on Deployments.
On scale-in, the excess Pods are deleted, and the quota is freed.
On scale-out, new Pods are created, and remain suspended until their corresponding workloads get admitted.
If there is not enough quota in your cluster, the Deployment might run only a subset of Pods. 
So, if your workloads are business-critical, 
you can consider reserving the quota only for the serving workloads by the ClusterQueue `lendingLimit`. 
The `lendingLimit` allows you to rapidly scale out the critical serving workload.
For more `lendingLimit` details, please see the [ClusterQueue page](docs/concepts/cluster_queue#lendinglimit).

### d. Pause while Pods wait for quota

{{< feature-state state="alpha" for_version="v0.21" >}}

Kueue holds the Pods of a Deployment back with the `kueue.x-k8s.io/admission`
scheduling gate until quota is available. While any Pod is gated, the Deployment
controller counts down `spec.progressDeadlineSeconds` (default 10 minutes) and
marks the Deployment `Progressing=False/ProgressDeadlineExceeded`, which rollout
tooling reads as a failed rollout.

The `DeploymentParentSuspension` [feature gate](/docs/getting-started/installation/#feature-gates-for-alpha-and-beta-features)
(default off) makes Kueue pause such a Deployment (`spec.paused=true`) while any
of its Pods is scheduling-gated, so the quota wait reports as
`DeploymentPaused` instead of a failed rollout. The pause is marked with the
`kueue.x-k8s.io/paused-by-kueue` annotation on the Deployment and reported by
`PausedByKueue` / `UnpausedByKueue` events. When the last gated Pod is admitted,
Kueue removes the pause automatically.

The pause interacts with the rest of the system as follows:

- **Real failures still surface.** If any Pod of the Deployment is failing —
  its phase is `Failed`, or a container is in `CrashLoopBackOff`,
  `ImagePullBackOff`, `CreateContainerError`, `CreateContainerConfigError`, or
  `RunContainerError` — Kueue lifts the pause so `ProgressDeadlineSeconds` can
  report the failure as before. Once the failing Pod recovers while sibling
  Pods are still gated, Kueue re-establishes the pause.
  Transient signals (an `Unschedulable` pod under node pressure, a first
  `ErrImagePull` attempt) do not lift the pause: they either resolve or
  escalate to one of the failing states above.
- **User pauses win.** Kueue never pauses a Deployment you paused yourself,
  and never unpauses it either. The reverse does not hold: while gated Pods
  are waiting for quota, setting `spec.paused=false` is undone on the next
  reconcile, because the quota-wait protection re-establishes itself. To
  leave the Kueue-managed state, either edit the pod template (see below) or
  scale the Deployment to zero, which removes all Pods and lifts the pause.
- **Template edits are not held back.** Editing `spec.template` while the
  Deployment is Kueue-paused unpause it (`UnpausedByTemplateDrift` event), so
  the rollout proceeds; the new Pods are gated again and the Deployment is
  re-paused if they wait for quota.
- **Disabling the feature gate cleans up.** After turning
  `DeploymentParentSuspension` off, Kueue lifts every pause it owns on the next
  reconcile of the Deployment's Pods, and the pre-feature behavior —
  `ProgressDeadlineExceeded` after `progressDeadlineSeconds` of quota wait —
  returns. No pause is left behind without an owner.

### e. Limitations

- The scope for Deployments is implied by the pod integration's namespace selector. There's no independent control for deployments.

## Example

Here is a sample Deployment:

{{< include "examples/serving-workloads/sample-deployment.yaml" "yaml" >}}

You can create the Deployment using the following command:
```sh
kubectl create -f https://kueue.sigs.k8s.io/examples/serving-workloads/sample-deployment.yaml
```
