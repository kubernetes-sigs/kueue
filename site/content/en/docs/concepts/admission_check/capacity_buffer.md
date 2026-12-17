---
title: "CapacityBuffer"
date: 2026-11-30
weight: 2
description: >
  A built-in admission check that admits a Workload once an autoscaler has the capacity for it, using CapacityBuffers.
---

{{< feature-state state="alpha" for_version="v0.21" >}}

Quota reservation confirms that a Workload fits the quota of its ClusterQueue, but not that the nodes for its Pods exist.
The CapacityBuffer admission check makes Kueue wait for that capacity with autoscalers that support [CapacityBuffers](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler/apis/capacitybuffer), such as Karpenter.
Kueue asks the autoscaler to keep room for the Workload's Pods, and admits the Workload once the autoscaler reports that the capacity fits.

With the check, a Workload goes through these steps:

1. **Quota reservation:** Kueue reserves quota for the Workload in its ClusterQueue.
2. **Capacity:** Kueue creates a CapacityBuffer for each PodSet that requests a managed resource, with the PodSet's admitted count and Pod template.
   The autoscaler provisions nodes for the buffer and reports `Provisioning=True` with reason `FitsExistingCapacity` once the buffer fits on existing nodes.
   The admission check then becomes `Ready`.
3. **Admission:** once all its admission checks are `Ready`, Kueue admits the Workload and the Job starts.
   Kueue holds the Job's Pods with a scheduling gate until all Pods of a PodSet exist,
   then scales that PodSet's CapacityBuffer to zero replicas and removes the gate, so the Pods use the capacity that the buffer kept.

For example, an AI training Job requests 16 GPUs in a ClusterQueue with 32 GPUs of quota:

- Kueue reserves 16 GPUs of quota and creates a CapacityBuffer for the Job's PodSet.
- The autoscaler launches four nodes with 4 GPUs each and reports `FitsExistingCapacity`.
- Kueue admits the Job. Its Pods are created with the scheduling gate, and once all of them exist, Kueue scales the buffer to zero and the Pods are scheduled on the new nodes.

## CapacityBuffer admission check controller

The CapacityBuffer admission check controller is part of Kueue and is behind the `CapacityBufferACC` feature gate, which is disabled by default.

The check needs an autoscaler that serves the CapacityBuffer API (`capacitybuffers.autoscaling.x-k8s.io`) and reports `FitsExistingCapacity`.
In alpha, the check works with [Karpenter](https://karpenter.sh/) with its CapacityBuffer support enabled.

If the gate is enabled but the CapacityBuffer API is not served, the controller is not started,
and Kueue removes the `kueue.x-k8s.io/capacity-buffer` scheduling gate from Pods that still have it.
A new AdmissionCheck for the controller does not become active, so its ClusterQueues are inactive.

## Enable the CapacityBuffer admission check

`CapacityBufferConfig` is an alpha API. Kueue does not install its CRD by default.

If you installed Kueue with kubectl, run:

```shell
kubectl apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/alpha-crds.yaml
```

If you installed Kueue with Helm, set `enableAlphaAPIs` to `true`:

```shell
helm upgrade kueue https://github.com/kubernetes-sigs/kueue/releases/download/{{< param "version" >}}/kueue-{{< param "chart_version" >}}.tgz \
  --namespace kueue-system \
  --reset-then-reuse-values \
  --set enableAlphaAPIs=true
```

Then follow the
[feature gates configuration instructions](/docs/installation/#change-the-feature-gates-configuration)
to enable the `CapacityBufferACC` feature gate in the Kueue controller manager.
If you installed Kueue with Helm, add the gate to `controllerManager.featureGates` in your values instead, so that the next `helm upgrade` keeps it.

## Usage

To use the CapacityBuffer admission check, create an [AdmissionCheck](/docs/concepts/admission_check)
with `kueue.x-k8s.io/capacity-buffer` as `.spec.controllerName`, and a `CapacityBufferConfig` that the AdmissionCheck references in `.spec.parameters`.

Then reference the AdmissionCheck from the ClusterQueue, as detailed in [Admission Check usage](/docs/concepts/admission_check#usage).

See [below](#setup) for a full setup.

## CapacityBufferConfig

A `CapacityBufferConfig` is a cluster-scoped object that looks like the following:

```yaml
apiVersion: kueue.x-k8s.io/v1alpha1
kind: CapacityBufferConfig
metadata:
  name: capacity-buffer-config
spec:
  managedResources:
  - nvidia.com/gpu
  timeoutSeconds: 600
  retryStrategy:
    backoffBaseSeconds: 60
    backoffMaxSeconds: 1800
```

Where:

- **managedResources** - the resources that need a CapacityBuffer.
  Kueue creates a CapacityBuffer only for the PodSets that request at least one of them.
  If no PodSet requests one, the check is `Ready` without a CapacityBuffer.
  If `managedResources` is empty or not set, every PodSet gets a CapacityBuffer.
- **timeoutSeconds** - how long Kueue waits for the CapacityBuffers to reach `FitsExistingCapacity`.
  The time is measured from the quota reservation, so it also covers CapacityBuffers that cannot be created.
  When it passes, the check is `Retry`: Kueue evicts the Workload, releases its quota, deletes its CapacityBuffers, and requeues it.
  If unset, Kueue waits until the capacity fits.
- **retryStrategy.backoffBaseSeconds** - the base of the exponential backoff before a Workload evicted after `timeoutSeconds` is requeued.
  The delays are about `backoffBaseSeconds * 2^(n-1)`, where `n` is the number of retries. Defaults to 60.
- **retryStrategy.backoffMaxSeconds** - the maximum backoff. Defaults to 1800. Kueue keeps retrying at this delay.

`backoffBaseSeconds` and `backoffMaxSeconds` must be at least 1, and `backoffBaseSeconds` must not be greater than `backoffMaxSeconds`.

Check the [API definition](https://github.com/kubernetes-sigs/kueue/blob/main/apis/kueue/v1alpha1/capacitybufferconfig_types.go) for more details.

## CapacityBuffers created by Kueue

For each PodSet that requests a managed resource, Kueue creates a PodTemplate and a CapacityBuffer, both named `<workload>-<admission check>-<podset>`.
The PodTemplate is the PodSet's template with the node selector and tolerations of the ResourceFlavor the PodSet was assigned to,
so the autoscaler provisions nodes that match the flavor.
The CapacityBuffer uses the provisioning strategy `buffer.x-k8s.io/active-capacity` and the PodSet's admitted count as its replicas.

Both objects are owned by the Workload and labeled `kueue.x-k8s.io/managed=true`.
Kueue deletes them when the Workload is evicted, finished, or deleted.
Until then, a CapacityBuffer scaled to zero stays, so you can still inspect its spec and PodTemplate after the Workload starts.
Its conditions show the autoscaler's current view: Karpenter sets `Provisioning=False` with reason `BufferEmpty` once the buffer has zero replicas.

If a CapacityBuffer with the same name already exists and is not owned by the Workload, Kueue does not use it.
The check stays `Pending` until that object is removed, and `timeoutSeconds` still applies.

## Holding the Pods

While a CapacityBuffer has its replicas, the autoscaler keeps its capacity: it does not remove those nodes, and if other Pods use them, it adds nodes to refill the buffer.
Kueue keeps the replicas of each PodSet's CapacityBuffer while the Job creates its Pods, so that the capacity stays protected, and holds the Pods until the buffer is scaled to zero, so that they do not cause a refill:

- When the check becomes `Ready`, it marks each PodSet that has a CapacityBuffer.
  When Kueue starts the Job, it adds the `kueue.x-k8s.io/capacity-buffer` scheduling gate to the Pod templates of those PodSets.
- Once all Pods of a PodSet exist, Kueue sets the `replicas` of the PodSet's CapacityBuffer to `0` and removes the gate from its Pods.
  This needs the `patch` verb on `capacitybuffers`, which the default Kueue ClusterRole grants.
  If the patch is forbidden, for example under a custom ClusterRole, or the API rejects zero replicas,
  Kueue deletes the CapacityBuffer and its PodTemplate instead, and removes the gate once it observes the deletion.
  Each PodSet is released separately, so a JobSet that starts its jobs in order releases each buffer when the Pods of that job exist.
- Pods that already exist at admission, such as plain Pods, or the Pods of a StatefulSet, LeaderWorkerSet, or Deployment,
  cannot be gated. They count toward the PodSet, so the buffer is scaled to zero once all of them exist.
  If such Pods are created one at a time after admission, for example by a StatefulSet with ordered startup,
  the running Pods use the buffered capacity while the buffer still has its replicas, and the autoscaler can add nodes to refill it.

## Admission check states

| Situation | Check state and message |
|---|---|
| The CapacityBuffers are created, but do not fit existing capacity yet | `Pending`: "waiting for CapacityBuffers to fit existing capacity" |
| Every CapacityBuffer fits existing capacity | `Ready`: "CapacityBuffers fit existing capacity" |
| No PodSet requests a managed resource | `Ready`: "the workload has no podsets requesting managed resources" |
| `timeoutSeconds` passes before the CapacityBuffers fit | `Retry`: "CapacityBuffers did not fit existing capacity within `<n>`s" |
| A CapacityBuffer with Kueue's name is not owned by the Workload | `Pending`: "CapacityBuffer `<name>` already exists and is not owned by the workload", and a `FailedCreate` event |
| The CapacityBufferConfig is missing | `Pending`: "the check is not active", and the ClusterQueue is inactive |
| The check is added to the ClusterQueue of an admitted Workload | `Ready`: "the workload was admitted before the check was added" |

Once the check is `Ready`, Kueue does not check the CapacityBuffers' condition again.
If the CapacityBufferConfig is deleted, admitted Workloads keep running and their checks stay `Ready`.

## Topology-Aware Scheduling

With [Topology-Aware Scheduling](/docs/concepts/topology_aware_scheduling/), Kueue assigns the topology after the check is `Ready`,
using the nodes that the autoscaler provisioned, as it does for [ProvisioningRequest](/docs/concepts/admission_check/provisioning_request/).
The CapacityBuffer does not carry the topology request, so a required topology is satisfied only if the autoscaler provisions the capacity in one topology domain.

`timeoutSeconds` also limits the wait for the topology assignment, measured from the time the check became `Ready`.
Set `timeoutSeconds` on configs that Topology-Aware Scheduling flavors use. Without it, a Workload whose topology never fits keeps its quota and its CapacityBuffers.

## Limitations

The CapacityBuffer admission check is alpha. In this version:

- Cluster Autoscaler also implements CapacityBuffers, but it reports a different condition, so the check does not become `Ready` with it yet.
- MultiKueue, ConcurrentAdmission, and elastic Jobs are not supported.
- DynamicResourceAllocation and PersistentVolumeClaims are not supported: the autoscaler does not consider the ResourceClaims or volumes of the Pod template.
- The autoscaler can report `FitsExistingCapacity` for nodes that are launched but not ready yet, so the Pods can still wait for their nodes to start.
- After Kueue scales a CapacityBuffer to zero, the autoscaler can remove its nodes until the Pods are bound to them.
  With Karpenter, set the NodePool's `consolidateAfter` to a value that covers the time until the Workload's Pods are bound.
- If the Workload's Pods are never all created, for example because a namespace ResourceQuota allows only some of them,
  the created Pods stay gated and the CapacityBuffer keeps its nodes.
  [`waitForPodsReady`](/docs/tasks/manage/setup_wait_for_pods_ready/), which is enabled by default with a 30 minute timeout, evicts such a Workload and deletes its CapacityBuffers.

Before you disable the `CapacityBufferACC` feature gate, remove the CapacityBuffer admission checks from your ClusterQueues.
With the gate disabled, Kueue does not run the CapacityBuffer controller, so it neither updates these checks nor removes the
`kueue.x-k8s.io/capacity-buffer` scheduling gate from Pods. Remove the gate from such Pods by hand.

## Example

### Setup

{{< include "examples/capacity-buffer/capacity-buffer-setup.yaml" "yaml" >}}

### Job using a CapacityBuffer

{{< include "examples/capacity-buffer/sample-job.yaml" "yaml" >}}
