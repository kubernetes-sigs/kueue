---
title: "Run DisaggregatedSet in Multi-Cluster"
linkTitle: "DisaggregatedSet"
weight: 11
date: 2026-12-25
description: >
  Run a MultiKueue scheduled DisaggregatedSet.
---

{{< feature-state state="alpha" for_version="v0.22" >}}

## Before you begin

1. Check the [MultiKueue installation guide](/docs/tasks/manage/setup_multikueue) on how to properly setup MultiKueue clusters.

2. On the manager cluster and on every worker cluster, install LeaderWorkerSet and
   enable the DisaggregatedSet integration, as described in
   [Run DisaggregatedSet](/docs/tasks/run/disaggregatedset/#before-you-begin).
   Every cluster needs Kueue v0.22 or later.

3. Allow the kubeconfig of each worker cluster to `create`, `delete`, `get`, `list`,
   `patch` and `watch` the `disaggregatedsets` resource of the
   `disaggregatedset.x-k8s.io` API group. The script in the installation guide
   includes these permissions. Run it again for worker clusters that you set up with
   an earlier version.

## How it works

Kueue creates one Workload per slice of a DisaggregatedSet. All slices run on the same
worker cluster:

1. Kueue waits until the Workloads of all slices exist on the manager cluster.
2. The Workload that reserves quota first on the manager cluster selects the worker cluster.
3. The Workloads of the other slices follow to the same worker cluster. So does a
   slice that you add later.
4. The DisaggregatedSet is created on the worker cluster. The Pods of a slice stay
   gated until its Workload is admitted there.

Each slice is still admitted and preempted on its own. When one slice is evicted or
removed, the other slices keep running, and the DisaggregatedSet stays on the worker
cluster until its last slice is removed.

Update the DisaggregatedSet only on the manager cluster:

- A change of `spec.slices` scales the DisaggregatedSet on the worker cluster.
- Other changes that Kueue accepts, such as a new image, are copied to the worker
  cluster and roll out there. This requires the `MultiKueueRemoteSpecSync`
  [feature gate](/docs/getting-started/installation/#feature-gates-for-alpha-and-beta-features),
  which is enabled by default.
- Role `replicas` can change only through zero. When you scale every role to zero, the
  DisaggregatedSet is deleted from the worker cluster. When you scale the roles up
  again, it is dispatched as a new one, possibly to another worker cluster. This does
  not depend on the feature gate.

The worker cluster can reject a change that the manager cluster accepted, for example
when it runs another Kueue version. Kueue then copies only `spec.slices`, and the
DisaggregatedSet on the worker cluster keeps the rest of its previous spec. If the
worker cluster rejects `spec.slices` too, nothing changes there. Kueue reports these
rejections only in the logs of the controller manager on the manager cluster, as
`Worker rejected the spec change of the remote DisaggregatedSet`.

## Limitations

DisaggregatedSet does not currently support the `managedBy` field. Its status on the
manager cluster describes the gated Pods there. To get the actual status, access the
worker cluster.

The Pods on the manager cluster stay gated and never become ready. Do not enable
[`waitForPodsReady`](/docs/tasks/manage/setup_wait_for_pods_ready) on the manager cluster,
because Kueue would evict every slice after the timeout. You can enable it on the worker
clusters.

## Example

Here is a sample DisaggregatedSet:

{{< include "examples/serving-workloads/sample-disaggregatedset.yaml" "yaml" >}}

You can create the DisaggregatedSet using the following command:

```sh
kubectl create -f sample-disaggregatedset.yaml
```
