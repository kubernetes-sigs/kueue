---
title: "Topology-Aware Scheduling"
date: 2024-04-11
weight: 6
description: >
  Allows scheduling of Pods based on the topology of nodes in a data center.
---

{{< feature-state state="beta" for_version="v0.14" >}}
{{% alert title="Note" color="primary" %}}
`TopologyAwareScheduling` is currently a beta feature and is enabled by default.

To disable it, set `TopologyAwareScheduling: false` and set every enabled
feature gate that depends on it to `false`. These are mostly the `TAS*` gates
(see [Feature gates for alpha and beta features](/docs/installation/#feature-gates-for-alpha-and-beta-features));
Kueue does not start while any dependent gate is still enabled, and the startup
error lists each one. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

It is common that AI/ML workloads require a significant amount of pod-to-pod
communication. Therefore the network bandwidth between the running Pods
translates into the workload execution time, and the cost of running
such workloads. The available bandwidth between the Pods depends on the placement
of the Nodes, running the Pods, in the data center.

We observe that the data centers have a hierarchical structure of their
organizational units, like racks and blocks, where there are multiple nodes
within a rack, and there are multiple racks within a block. Pods running within
the same organizational unit have better network bandwidth than Pods on
different units. We say that nodes placed in different racks are more distant
than nodes placed within the same rack. Similarly, nodes placed in different
blocks are more distant than two nodes within the same block.

In this feature (called Topology-Aware Scheduling, or TAS for short) we
introduce a convention to represent the
[hierarchical node topology information](#node-topology-information), and a set
of APIs for Kueue administrators and users to utilize the information
to optimize the Pod placement.

### Node topology information

We propose a lightweight model for representing the hierarchy of nodes within a
data center by using node labels. In this model the node labels are set up by a
cloud provider, or set up manually by administrators of on-premise clusters.

Additionally, we assume that every node used for TAS has a set of the labels
which identifies uniquely its location in the tree structure. We do not assume
global uniqueness of labels on each level, i.e. there could be two nodes with
the same "rack" label, but in different "blocks".

For example, this is a representation of the data center hierarchy;

|  node  | cloud.provider.com/topology-block | cloud.provider.com/topology-rack |
| :----: | :-------------------------------: | :------------------------------: |
| node-1 |              block-1              |              rack-1              |
| node-2 |              block-1              |              rack-2              |
| node-3 |              block-2              |              rack-1              |
| node-4 |              block-2              |              rack-3              |

Note that, there is a pair of nodes, node-1 and node-3, with the same value of
the "cloud.provider.com/topology-rack" label, but in different blocks.

### Capacity calculation

For each PodSet TAS determines the current free capacity per each topology
domain (like a given rack) by:
- including Node allocatable capacity (based on the `.status.allocatable` field)
  of only ready (with `Ready=True` condition) and schedulable (with `.spec.unschedulable=false`) Nodes,
- subtracting the usage coming from all other admitted TAS workloads,
- subtracting the usage coming from all other non-TAS Pods (owned mainly by
  DaemonSets, but also including static Pods, Deployments, etc.),
- subtracting the physical usage of bound, non-terminal TAS Pods whose
  Workload no longer has an active TAS reservation. Pods covered by an active
  reservation are accounted for by that reservation instead, not twice.

Residual TAS Pod accounting is controlled by `TASResidualPodAccounting`, a beta
feature enabled by default in v0.21. Disabling it restores reservation-only TAS
accounting; non-TAS Pods continue to consume physical capacity. The feature also
defers admission when waiting for releasing Pods can avoid additional preemption.

### Independent PodSet topology groups

{{< feature-state state="alpha" for_version="v0.22" >}}

Platform developers creating prebuilt `Workload` objects can enable
`TASIndependentPodSetGroups` to place two independent PodSets in one shared
topology domain while keeping each member in its own required domain.
The gate is disabled by default and requires `TopologyAwareScheduling` and
`TASNodeFeasibilityForAllLevels`.
This mode uses the native TAS fitter, not `SchedulerLibraryIntegration`.

For example, with a Topology whose levels are `example.org/zone` and
`example.org/rack`, these PodSets share a dynamically selected zone.
All 16 Pods of `first` fit in one rack and all four Pods of `second` fit in
one rack. The racks may differ, or both members may share a sufficiently
large rack.

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Workload
metadata:
  name: independent-pair
spec:
  queueName: queue
  podSets:
  - name: first
    count: 16
    topologyRequest:
      required: example.org/rack
      podSetGroupName: pair
      podSetGroupRequiredTopology: example.org/zone
    template:
      spec:
        restartPolicy: Never
        containers:
        - name: main
          image: registry.k8s.io/pause:3.10
          resources:
            requests:
              cpu: "1"
  - name: second
    count: 4
    topologyRequest:
      required: example.org/rack
      podSetGroupName: pair
      podSetGroupRequiredTopology: example.org/zone
    template:
      spec:
        restartPolicy: Never
        containers:
        - name: main
          image: registry.k8s.io/pause:3.10
          resources:
            requests:
              cpu: "1"
```

Both members must declare the same nonempty group name and group topology
level. The group level must exist in the assigned flavor's Topology at or
above each member's `required` level. Member levels may differ.
The group uses a common flavor and shares capacity accounting, but each
member retains its own resource requests, node constraints, and zero-based
Pod indices. An integration must still create and associate Pods with the
prebuilt Workload; creating a Workload alone does not create Pods.
Without `podSetGroupRequiredTopology`, existing leader/worker grouping is unchanged.

This alpha supports exactly two fixed, positive-count members with required
topology only. Partial admission, reclaimable Pods, partial preemption,
elastic Workloads, slices, subgroups, topology spreading, resource claims,
and admission-check PodSet updates are not supported.
All PodSets in an opted-in Workload are immutable, including counts, templates,
membership, and removal of the opt-in. Use a new Workload revision for changes.
Existing topology assignments cannot be changed in place; drain and readmit
the Workload instead. Replacement Pods retain their member-local ordinal
mapping within the existing reservation.

TAS tries alternative member domains within a shared group domain, committing
capacity only when both members fit. The search permits at most 256 member
fitting attempts per group per call. Exhaustion or cancellation leaves the
Workload pending with an explicit placement failure reason.
Placement inside a candidate member domain uses the existing greedy fitter:
it can conservatively reject a feasible heterogeneous node packing.

### Admin-facing APIs

As an admin, in order to enable the feature you need to:
1. create at least one instance of the `Topology` API
2. reference the `Topology` API from a dedicated ResourceFlavor by the
   `.spec.topologyName` field

#### Example

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: "tas-flavor"
spec:
  nodeLabels:
    cloud.provider.com/node-group: "tas-group"
  topologyName: "default"
```

For a step-by-step administrator guide on setting up a cluster with TAS, see [Setup Topology-Aware Scheduling](/docs/tasks/manage/setup_topology_aware_scheduling/).

### User-facing APIs

Once TAS is configured and ready to be used, you can create Jobs with the
following annotations set at the PodTemplate level:
- `kueue.x-k8s.io/podset-preferred-topology` - indicates that a PodSet requires
	Topology-Aware Scheduling, but scheduling all pods on nodes
	within the same topology domain is a preference rather than requirement.
	The levels are evaluated one-by-one going up from the level indicated by
	the annotation. If the PodSet cannot fit within a given topology domain
	then the next topology level up is considered. If the PodSet cannot fit
	at the highest topology level, then it gets admitted as distributed
	among multiple topology domains. Note that the label specified in the
	annotation must still exist in the flavor's `Topology.spec.levels`; if the
	requested level is not defined in the `Topology`, the flavor is rejected.
- `kueue.x-k8s.io/podset-required-topology` - indicates that a PodSet
  requires Topology-Aware Scheduling, and requires scheduling all pods on nodes
	within the same topology domain corresponding to the topology level
	indicated by the annotation value (e.g. within a rack or within a block).
- `kueue.x-k8s.io/podset-unconstrained-topology` - indicates that a PodSet requires
    Topology-Aware Scheduling, and requires scheduling all pods on any nodes without
    topology considerations. In other words, this considers if all pods could be accommodated 
    within any nodes which helps to minimize fragmentation by filling the small gaps
    on nodes across the cluster.
- `kueue.x-k8s.io/podset-group-name` - indicates the name of the group of PodSets. PodSet Group
    is a unit of flavor assignment and topology domain fitting. This is useful when you want to
    ensure that multiple PodSets are scheduled in the same topology domain. This annotation must
    be used together with `kueue.x-k8s.io/podset-required-topology` or
    `kueue.x-k8s.io/podset-preferred-topology`.
- `kueue.x-k8s.io/podset-slice-required-topology` and `kueue.x-k8s.io/podset-slice-size` - split a
    PodSet into slices of the given size and require each slice to be scheduled within a single
    topology domain at the level indicated by `podset-slice-required-topology`.
- `kueue.x-k8s.io/podset-slice-required-topology-constraints` - defines multi-layer slice
    topology constraints as a JSON-encoded array. Each entry specifies a topology level and
    slice size, ordered from the outermost (coarsest) to the innermost (finest) layer. At most
    3 layers are supported. This annotation is mutually exclusive with
    `kueue.x-k8s.io/podset-slice-required-topology` and `kueue.x-k8s.io/podset-slice-size`.
    Requires the `TASMultiLayerTopology` feature gate.
- `kueue.x-k8s.io/podset-topology-spreading` - defines cross-workload spreading rules
    as a JSON-encoded object. Each rule caps the share of the admitted Workloads matching
    a label selector that one topology domain may already hold for the next PodSet group
    to be placed there, spreading separate workloads across failure domains rather than
    packing them. This annotation must be used together with
    `kueue.x-k8s.io/podset-required-topology`. Requires the `TASTopologySpreading`
    feature gate.

#### Example

```yaml
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-preferred-topology: "cloud.provider.com/topology-block"
```

For detailed instructions and full examples on running TAS workloads as a batch user, see [Run Workloads with Topology-Aware Scheduling](/docs/tasks/run/topology_aware_scheduling/).

#### Implicit TAS and mixed-flavor ClusterQueues

Whether a PodSet without an explicit TAS annotation can use a TAS
`ResourceFlavor` depends on how the target `ClusterQueue` is configured.

If **every** `ResourceFlavor` referenced across all `spec.resourceGroups` of the
`ClusterQueue` has `.spec.topologyName` set (a TAS-only `ClusterQueue`),
unannotated PodSets implicitly use TAS with unconstrained placement at the
lowest topology level (using the `LeastFreeCapacity` strategy, as opposed to
`BestFit` used by `required` and `preferred` annotations).

If any `ResourceFlavor` listed in the `ClusterQueue` (even one with `0`
`nominalQuota`) does not set `.spec.topologyName`, implicit TAS is disabled:
unannotated PodSets can only be assigned non-TAS flavors
(`Flavor "<name>" supports only TopologyAwareScheduling`), and PodSets with an
explicit TAS annotation can only be assigned TAS flavors
(`Flavor "<name>" does not support TopologyAwareScheduling`) for the resources
they request. For example, in a `ClusterQueue` that offers both TAS and non-TAS
flavors in the same `resourceGroup` (such as `[gpu-tas, gpu-standard]`, or
`[gpu-tas, cpu-only]` where `cpu-only` has `0` `nvidia.com/gpu` quota),
workloads that need the TAS flavor **must** set an explicit TAS annotation on
the PodTemplate (see [User-facing APIs](#user-facing-apis)):

```yaml
spec:
  resourceGroups:
  - coveredResources: ["cpu", "nvidia.com/gpu"]
    flavors:
    - name: gpu-tas      # .spec.topologyName set (requires an explicit TAS annotation)
      resources:
      - { name: "cpu", nominalQuota: 64 }
      - { name: "nvidia.com/gpu", nominalQuota: 8 }
    - name: cpu-only     # .spec.topologyName unset (used by unannotated CPU-only Pods)
      resources:
      - { name: "cpu", nominalQuota: 64 }
      - { name: "nvidia.com/gpu", nominalQuota: 0 }
```

{{% alert title="Warning" color="warning" %}}
Because a PodSet cannot mix TAS and non-TAS flavors across the resources it
requests, do **not** put `cpu` in a non-TAS `resourceGroup` and `nvidia.com/gpu`
in a separate TAS `resourceGroup`: a Pod requesting both `cpu` and
`nvidia.com/gpu` cannot be admitted with or without a TAS annotation. A separate
non-TAS `resourceGroup` only works for quota-only resources not present in the
Pod's `resources.requests` (such as resources added by
`ResourceTransformations`).
{{% /alert %}}

### ClusterAutoscaler support

TAS integrates with the [Kubernetes ClusterAutoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler)
through the [Provisioning AdmissionCheck](/docs/concepts/admission_check/provisioning_request/).

When a workload is assigned to the TAS ResourceFlavor with Provisioning
AdmissionCheck, then its admission flow has the following stages:
1. **Quota reservation**: quota is reserved, and the Workload obtains the
  `QuotaReserved` condition. Preemptions are evaluated if configured.
2. **Admission checks**: Kueue waits for all AdmissionChecks, including the
  Provisioning one, to report `Ready` inside the Workload's
  `status.admissionChecks` field.
3. **Topology assignment**: Kueue sets topology assignment, on the Workload
  object, calculated taking into account any newly provisioned nodes.

Check also [PodSet updates in ProvisioningRequestConfig](/docs/concepts/admission_check/provisioning_request/#podset-updates)
to see how you can configure Kueue if you want to restrict scheduling to the
newly provisioned nodes (assuming the provisioning class supports it).

### Hot swap support
{{< feature-state state="beta" for_version="v0.14" >}}
{{% alert title="Note" color="primary" %}}
`TASFailedNodeReplacement` is currently a beta feature and is enabled by default.

You can disable it by editing the `TASFailedNodeReplacement` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

When the lowest level of Topology is set to node, TAS finds a fixed assignment
of pods to nodes and injects a NodeSelector to make sure the pods get scheduled
on the selected nodes. But this means that in case
of any node failures or deletions, which occur during the runtime of a workload,
the workload cannot run on any other nodes. In order to avoid costly re-scheduling
of the entire TAS workload we introduce the node hot swap feature.

With this feature, TAS tries to find a replacement of the failed or deleted node for
all the affected workloads, without changing the rest of the topology assignment.
Currently this works only for a single node failure at the time and in case of multiple failures,
the workload gets evicted.

#### Replace Node on Pod termination 

{{< feature-state state="beta" for_version="v0.14" >}}
{{% alert title="Note" color="primary" %}}
`TASReplaceNodeOnPodTermination` is currently a beta feature and is enabled by default.

You can disable it by editing the `TASReplaceNodeOnPodTermination` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

By default, the node is assumed to have failed if it is missing (removed from the
cluster), or if its `conditions.Status.Ready` is not `True` and the workload's Pods
scheduled on that node are either terminated or terminating. With the
`TASKeepNodeWithSucceededPods` feature gate enabled (the default), a node is not considered
failed when all of the workload's Pods assigned to it have succeeded and have the
`kueue.x-k8s.io/podset-failed-node-with-succeeded-pods: Keep` annotation, because
no other Pod runs in their place. When Kueue starts a job, it sets the annotation to
`Keep` for a batch/v1 Job whose `completions` don't exceed its `parallelism`, unless
the Pod template already has the annotation. With more `completions`, the Job runs its
next Pod in the place of a succeeded one. Kueue doesn't set it for an elastic Job, which
can lower its `parallelism` while it runs. Kueue does the same for the Jobs of a JobSet
that cannot restart. A JobSet cannot restart when it has no `failurePolicy`, or has
`maxRestarts: 0` and no `RestartJobSetAndIgnoreMaxRestarts` or
`RestartJobAndIgnoreMaxRestarts` rule. A TrainJob runs as a JobSet, so the same
rule applies to the JobSet that it creates. This doesn't apply when Kueue can't tell
the Pod index of the Pods, for example for a NonIndexed Job, or for other job
integrations, for example a StatefulSet, which replaces its succeeded Pods. A node with
still-running Pods is not considered failed, no matter how long its
`conditions.Status.Ready` has not been `True`: nodes can recover after an arbitrary
amount of time, and reassigning while the Pods are alive makes the stored assignment
diverge from where the Pods actually run.

If you disable `TASReplaceNodeOnPodTermination`, the node is assumed to have failed as
soon as its `conditions.Status.Ready` is not `True`, regardless of Pod state.

Note that finding a replacement node that meets all the requirements (e.g. the same type of machine placed in the rack that Kueue had previously assigned to the workload) may not always be possible.
If a workload is big enough to cover the whole topology domain (e.g. block or rack) it's inevitable that there will be no replacement within the same domain.
Hence, we recommend using FailFast mode described below or [WaitForPodsReady](/docs/tasks/manage/setup_wait_for_pods_ready/)
and configuring `waitForPodsReady.recoveryTimeout`, to prevent the workloads from
waiting for the replacement indefinitely.

#### Fast Hot swap
{{< feature-state state="beta" for_version="v0.14" >}}
{{% alert title="Note" color="primary" %}}
`TASFailedNodeReplacementFailFast` is currently a beta feature and is enabled by default.

You can disable it by editing the `TASFailedNodeReplacementFailFast` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

With `TASFailedNodeReplacementFailFast` disabled, Kueue keeps trying to find a replacement
until one fits or the workload is evicted, for example when `waitForPodsReady.recoveryTimeout`
expires. With fail-fast enabled, a failed replacement attempt evicts and requeues the
workload unless Kueue can defer the eviction as described below.

##### Deferring fail-fast eviction

`TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions` is a beta feature enabled by
default since v0.21. It applies when node replacement and fail-fast are enabled and
[WaitForPodsReady](/docs/tasks/manage/setup_wait_for_pods_ready/) has a positive
`waitForPodsReady.recoveryTimeout`. If the recovery timeout is omitted, it defaults to
`waitForPodsReady.timeout`. Setting `recoveryTimeout: 0s` disables recovery timeout checking
and prevents this deferral.

If the initial replacement attempt fails, Kueue simulates the removal of workloads already
marked `Evicted` that still hold quota or topology usage. If a replacement fits in the
simulation, Kueue keeps the affected workload admitted and retries placement in subsequent
scheduling cycles. If the simulated replacement still cannot fit, Kueue evicts and requeues
the affected workload. The recovery timeout can still evict a workload whose Pods fail to
become ready again.

#### Replace Node on Node Taints
{{< feature-state state="beta" for_version="v0.17" >}}
{{% alert title="Note" color="primary" %}}
`TASReplaceNodeOnNodeTaints` is currently a beta feature and is enabled by default.

You can disable it by editing the `TASReplaceNodeOnNodeTaints` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

Nodes are sometimes tainted to take them out of service, for example to drain them for
maintenance or to reserve them for a higher-priority workload. When this happens, the
Kubernetes core [taint eviction](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/)
controller may delete the Pods of a running TAS workload, but Kueue's TAS cache still
accounts for the workload on that node. As a result the freed capacity is not reusable until
the workload is eventually evicted (for example by `waitForPodsReady.recoveryTimeout`), which
can take several minutes.

With the `TASReplaceNodeOnNodeTaints` feature gate enabled, a scheduling taint (`NoExecute` or
`NoSchedule`) that the workload does not tolerate can cause Kueue to treat the node as failed and
handle it through the same hot swap flow described above, releasing the stale capacity quickly
instead of waiting for the workload to time out. When the node is treated as failed depends on the
taint effect and whether the workload's Pods are still running on it, as described below.

Only the `NoExecute` and `NoSchedule` taint effects are considered; nodes with other taint
effects (such as `PreferNoSchedule`) are not treated as failed. Whether a taint is tolerated is
evaluated against the effective tolerations of the workload's Pods for that node, including any
tolerations added by admission checks.

When the workload does not tolerate the taint, the node becomes a candidate for replacement.
With `TASReplaceNodeOnPodTermination` enabled (the default), Kueue waits until the workload's
Pods are no longer running on the node (they are terminating, terminated, or were never
scheduled there) before treating it as failed, unless `TASKeepNodeWithSucceededPods` is enabled
and all of the workload's Pods assigned to the node have succeeded and are not replaced, as
described in [Replace Node on Pod termination](#replace-node-on-pod-termination); with `TASReplaceNodeOnPodTermination` disabled,
the node is treated as failed as soon as the untolerated taint is observed. The two scheduling
taint effects differ in how the Pods stop running:

- **`NoExecute`**: The Kubernetes taint eviction controller terminates Pods that do not tolerate
  the taint, so they stop running on their own. If a Pod tolerates the taint with a
  `tolerationSeconds` value, the taint eviction controller keeps that Pod for the given duration
  before evicting it, so the node is treated as failed only after that Pod stops running.
- **`NoSchedule`**: A `NoSchedule` taint does not evict already-running Pods, so under the default
  `TASReplaceNodeOnPodTermination` behavior a workload whose Pods keep running on the tainted node
  is left undisturbed, and Kueue triggers recovery only after those Pods stop running there, for
  example after they are drained manually.

In all cases, Kueue replaces the failed node when `TASFailedNodeReplacement` is enabled, or
evicts the workload if no replacement is possible.

#### Skip reassignment for Workloads owned by a single Pod
{{< feature-state state="beta" for_version="v0.19" >}}
{{% alert title="Note" color="primary" %}}
`SkipReassignmentForPodOwnedWorkloads` is a beta feature enabled by default since v0.19,
and is available as an alpha feature (disabled by default) in supported earlier releases.

You can disable it by editing the `SkipReassignmentForPodOwnedWorkloads` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

Node replacement assumes that the workload's controller re-creates pods within the
same Workload (as Job, JobSet or LeaderWorkerSet do), so that the re-created pods can
follow the updated topology assignment. A Workload owned by a single Pod — bare pods
and, for example, Deployment replicas managed through the
[pod integration](/docs/tasks/run/plain_pods/) — does not have this property: the
Workload is deleted together with its pod, so no future pod can consume a replacement
assignment. Replacing a node for such a Workload only makes its stored assignment
diverge from the node its still-running pod occupies, which corrupts the per-node
capacity accounting: the pod's real node is treated as free and gets over-admitted,
while the replacement node is blocked for other admissions.

With the `SkipReassignmentForPodOwnedWorkloads` feature gate enabled, Kueue keeps the
existing topology assignment of a Workload owned by exactly one Pod instead of
computing a replacement. The failed node is still tracked in
`.status.unhealthyNodes` and the field is cleared on the next successful scheduling
pass. Recovery happens through the pod lifecycle: when the pod terminates, its owning
controller (for example a ReplicaSet) creates a new pod, which arrives as a new
Workload and is admitted with a fresh assignment. Workloads with any other owner,
including pod groups (which can receive user-created replacement pods into the same
Workload), keep the replacement behavior described above.

The gate also covers the eviction requeue path. Without it, a pod-owned Workload
evicted by preemption is requeued and re-admitted with a freshly computed
assignment while its pod is still draining the termination grace period on the
original node — an assignment no pod can consume, blocking the newly assigned
node's capacity for the full grace period. With the gate enabled, evicted pod-owned
Workloads get `Requeued=False` instead: the Workload finishes with its pod, and the
owning controller's replacement pod arrives as a new Workload. This applies only once
the pod's `kueue.x-k8s.io/admission` scheduling gate has been removed. A pod that still
carries that gate at eviction time, for example because an AdmissionCheck was still
pending, has not been placed and is not deleted, so its Workload is requeued as usual.

#### Usage Scenarios

Here are a few scenarios that can happen when both `TASReplaceNodeOnPodTermination` and `TASFailedNodeReplacementFailFast` are enabled:

1. **Node becomes `NotReady`, pods are terminated, and a replacement is found:**
   - A node running a pod from a TAS workload becomes `NotReady`.
   - The pods on that node are terminated.
   - With `TASReplaceNodeOnPodTermination` enabled, Kueue immediately looks for a replacement.
   - A replacement node is available, and Kueue successfully swaps the failed node.
   - The workload continues running on the new node.

2. **Node becomes `NotReady`, pods are terminated, and no replacement is found:**
   - A node running a pod from a TAS workload becomes `NotReady`.
   - The pods on that node are terminated.
   - Kueue immediately looks for a replacement but cannot find one.
   - Kueue evicts and requeues the workload immediately unless
     [deferral applies](#deferring-fail-fast-eviction).

3. **Node gets deleted**
   - Same scenarios apply as in 1. and 2.

4. **The Workload requires the whole rack and one of the nodes becomes `NotReady`:**
   - A node running a pod from a TAS workload becomes `NotReady`.
   - The pods on that node are terminated.
   - Kueue immediately looks for a replacement but since the workload requires the whole rack, it cannot find the replacement.
   - If in-flight evictions cannot free a suitable placement within the rack, Kueue
     evicts and requeues the workload immediately.

##### Feature Gate Interaction Matrix

The following table summarizes the behavior based on the combination of the feature gates.
`TASReplaceNodeOnPodTermination` and `TASFailedNodeReplacementFailFast` depend on `TASFailedNodeReplacement`,
so when `TASFailedNodeReplacement` is `false` they must be `false` too; otherwise Kueue fails to start.

**Feature Gate Legend:**
- **FNR**: `TASFailedNodeReplacement`
- **RNO**: `TASReplaceNodeOnPodTermination`
- **FNFF**: `TASFailedNodeReplacementFailFast`

| `FNR` | `RNO` | `FNFF` | End Behavior |
| :---- | :---- | :---- | :----------- |
| `false` | `false` | `false` | **Hot swap is disabled.**<br>Workloads will not have failed nodes replaced and may get stuck. |
| `true` | `true` | `false` | **Hot Swap**<ul><li>**Trigger**: Node is `NotReady` AND its workload pods are terminating or terminated.</li><li>**Behavior**: Retries replacement until it succeeds or the workload is evicted.</li></ul> |
| `true` | `false` | `false` | **Hot Swap**<ul><li>**Trigger**: Node is `NotReady`.</li><li>**Behavior**: Retries replacement until it succeeds or the workload is evicted.</li></ul> |
| `true` | `true` | `true` | **Fast Hot Swap (default)**<ul><li>**Trigger**: Node is `NotReady` AND its workload pods are terminating or terminated.</li><li>**Behavior**: Evicts the workload after a failed replacement attempt unless [deferral applies](#deferring-fail-fast-eviction).</li></ul> |
| `true` | `false` | `true` | **Fast Hot Swap**<ul><li>**Trigger**: Node is `NotReady`.</li><li>**Behavior**: Evicts the workload after a failed replacement attempt unless [deferral applies](#deferring-fail-fast-eviction).</li></ul> |

While `RNO` is enabled (its default), Pod termination is the only not-ready trigger.
When `RNO` is disabled, the node is treated as failed as soon as it is `NotReady`,
regardless of Pod state. Nodes that are deleted or lack
a `Ready` condition are treated as failed immediately in all configurations. To disable
node replacement entirely, use the `TASFailedNodeReplacement` feature gate instead.

{{% alert title="Note" color="primary" %}}
`TASReplaceNodeOnNodeTaints` adds taints as an additional failure signal on top of the
combinations above. When it is enabled (and `TASFailedNodeReplacement` is `true`), an
untolerated `NoExecute` or `NoSchedule` taint also marks a node as failed, in addition to the
not-ready and pod-termination triggers in the table. As with the not-ready trigger, when the
node is treated as failed depends on `TASReplaceNodeOnPodTermination`: with it enabled (the
default) Kueue waits until the workload's Pods stop running on the node, and with it disabled the
node is treated as failed as soon as the untolerated taint is observed. The workload then follows
the same retry behavior shown for the active combination (controlled by `TASFailedNodeReplacementFailFast`).
See [Replace Node on Node Taints](#replace-node-on-node-taints) for the per-taint details.
{{% /alert %}}

**Recommended configuration**

We recommend keeping all four feature gates enabled to ensure the fastest feedback loop for workloads affected by node failures or tainted nodes.

### Balanced placement
{{< feature-state state="alpha" for_version="v0.15" >}}
{{% alert title="Note" color="primary" %}}
`TASBalancedPlacement` is currently an alpha feature and is disabled by default.

You can enable it by editing the `TASBalancedPlacement` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

The balanced placement algorithm provides an alternative to the greedy packing strategies. Instead of
iterating over the domains sorted from largest to smallest available space (or based on some other criteria)
and trying to pack as many pods/slices as possible to each domain until the request fits, it first finds the
optimal set of domains that fit the request and then distributes the pods/slices as evenly as possible across
these domains.

Greedy placement strategies (such as `BestFit` and `LeastFreeCapacity`) might result in a placement with a small
number of pods assigned to the last considered domain. For example 12 pods distributed among domains with
capacities (10,10) will be placed (10,2). However, in some applications, a more balanced placement (6,6) would
be more efficient. Some examples of such cases would be all-to-all communication procedures (e.g. Allgather)
since more balanced placement leads to more efficient cross-domain traffic.

To use this feature, use the `kueue.x-k8s.io/podset-preferred-topology` annotation on the PodTemplate. Kueue TAS makes
sure that the minimum number of pods (or slices) placed on any domain **one level below** the indicated level
will be maximied. Also (as a second criterion) the number of domains used on the indicated level will be
minimized. However, if the Job would not fit within a single domain **one level above** the indicated level,
Kueue will not perform the balanced placement and will fallback to the standard TAS algorithm.

### Multi-layer topology
{{< feature-state state="beta" for_version="v0.19" >}}
{{% alert title="Note" color="primary" %}}
`TASMultiLayerTopology` is currently a beta feature and is enabled by default.

You can disable it by editing the `TASMultiLayerTopology` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates.
{{% /alert %}}

Multi-layer topology allows you to define up to 3 layers of slice topology constraints,
enabling fine-grained placement across deep topology hierarchies. This is useful in data
centers with multiple topology levels (e.g., datacenter, block, rack) where you need
different slice sizes at each level.

With the single-layer approach (`kueue.x-k8s.io/podset-slice-required-topology` +
`kueue.x-k8s.io/podset-slice-size`), you can only specify one topology level and one
slice size. Multi-layer topology extends this by letting you specify constraints at
multiple levels simultaneously.

For example, if you have 64 pods and want groups of 32 pods within the same block and
groups of 16 pods within the same rack, you can express this with a single annotation:

```yaml
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-slice-required-topology-constraints: |
          [
            {"topology": "cloud.provider.com/topology-block", "size": 32},
            {"topology": "cloud.provider.com/topology-rack", "size": 16}
          ]
```

The constraints are specified as a JSON array ordered from the outermost (coarsest) to
the innermost (finest) topology layer. Each inner slice size must evenly divide the
outer slice size.

This annotation is mutually exclusive with `kueue.x-k8s.io/podset-slice-required-topology`
and `kueue.x-k8s.io/podset-slice-size`.

### Topology Spreading
{{< feature-state state="alpha" for_version="v0.20" >}}
{{% alert title="Note" color="primary" %}}
`TASTopologySpreading` is currently an alpha feature and is disabled by default.

You can enable it by editing the `TASTopologySpreading` feature gate. Refer to the
[Installation guide](/docs/installation/#change-the-feature-gates-configuration)
for instructions on configuring feature gates. It requires `TopologyAwareScheduling`
to be enabled as well.
{{% /alert %}}

The rest of TAS packs the Pods of one workload as densely as possible. Topology
Spreading does the opposite across *separate* workloads: it limits how many of
them may occupy one topology domain, so that losing a single zone or rack does
not take down an entire service. This targets inference serving, where a replica
of a large model is itself a group of co-located Pods - a shape Kubernetes
[Pod Topology Spread Constraints](https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/)
cannot express.

To use this feature, add the `kueue.x-k8s.io/podset-topology-spreading` annotation
alongside `kueue.x-k8s.io/podset-required-topology` on the PodTemplate, which for a
Job means `spec.template.metadata.annotations` rather than the Job's own
`metadata.annotations`:

```yaml
spec:
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-required-topology: "topology.kubernetes.io/zone"
        kueue.x-k8s.io/podset-topology-spreading: |
          {
            "workloadLabelSelectors": [{"key": "app", "operator": "In", "values": ["main-inference-service"]}],
            "rules": [{"topologyKey": "topology.kubernetes.io/zone", "maxShareAllowingPlacement": "0.45", "enforcementMode": "Preferred"}]
          }
```

`workloadLabelSelectors` picks the admitted Workloads that count against each
other; when omitted it defaults to the parent job's `kueue.x-k8s.io/job-uid`,
which groups the replicas of one LeaderWorkerSet, the slices of one
DisaggregatedSet, and the replicas of one Deployment while the
`DeploymentJobUIDLabel` feature gate is enabled (the default). With that gate
disabled, each Deployment Pod's Workload carries its
own UID, so the default groups nothing and a Deployment needs an explicit
selector. Kueue applies that default when it schedules the Workload and does
not write it into the annotation, so the annotation always reads back exactly as
you wrote it. A Workload with no `kueue.x-k8s.io/job-uid` label has no group to
spread within and is scheduled as if it carried no spreading annotation.

{{% alert title="Warning" color="warning" %}}
A selector on your own label, such as the `app` label above, only works if that
label is copied onto the Workload. Kueue copies only the label keys listed in
`integrations.labelKeysToCopy` in the Kueue `Configuration`, and that list is
empty by default:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
integrations:
  labelKeysToCopy:
    - app
```

Without this, the selector matches no Workloads and spreading has no effect —
with no error, event or condition to indicate it. The default
`kueue.x-k8s.io/job-uid` selector needs no such configuration, because the job
integrations set that label on the Workloads they manage rather than copying it
from the job.
{{% /alert %}}

A rule lets a domain take the next PodSet group only while the domain
holds at most `maxShareAllowingPlacement` of what is already placed, so a value
of `V` opens `ceil(1 / V)` domains before any is reused. `Required` (the default)
makes the workload wait rather than crowd a domain; `Preferred` only ranks
crowded domains last. Multi-Pod replicas must share one
`kueue.x-k8s.io/podset-group-name` so a replica counts once. Note that
`ValidatePodSetGroupingTopology` requires exactly two PodSets in a shared group
and requires at least one PodSet with `Count == 1`. Spreading is evaluated at
admission time and counts only Workloads in the same namespace that are admitted
to the same ClusterQueue and ResourceFlavor - admitted workloads are never
rebalanced.

### Partial slices

When the slice size does not evenly divide the number of pods in the PodSet,
the trailing pods form one partial slice, which is placed in a single
topology domain just like a full slice. For example, 10 pods with a slice size
of 4 are placed as two slices of 4 pods and one slice of 2 pods. This behavior
is controlled by the `TASPartialSlices` feature gate, which is enabled by
default.

The partial slice is charged for the pods it actually holds, so a PodSet is
admitted into a topology that has exactly as many free slots as the PodSet has
pods. Kueue takes it into account while it chooses the domains, so a domain that
has room for the full slices but not for the trailing pods is passed over, and
the trailing pods share a domain with full slices whenever one of them has room
for them.

The partial slice is always the last one, so that the pod ranks of every
other slice stay within a single domain.

Partial slices are supported for a single slice layer only. The inner layers
of `kueue.x-k8s.io/podset-slice-required-topology-constraints` subdivide a slice
further, and the trailing pods generally do not divide by their sizes, so the
outermost size still has to evenly divide the PodSet.

### Dynamic Resource Allocation
{{< feature-state state="alpha" for_version="v0.20" >}}
{{% alert title="Note" color="primary" %}}
This feature requires the `KueueDRADeviceFeasibility` feature gate, which is an alpha feature
and is disabled by default.
{{% /alert %}}

By default, TAS cannot tell which nodes have the devices a Pod requests through
[Dynamic Resource Allocation](/docs/concepts/dynamic_resource_allocation/) (DRA):
devices requested through a `ResourceClaimTemplate` are not in the Pod's resource
requests, and an extended resource that only a `DeviceClass` provides is not in any
node's allocatable. With the `KueueDRADeviceFeasibility` feature gate, Kueue checks that
each node it considers can allocate the DRA devices a Pod requests, and drops the nodes
that cannot. For an extended resource, this check replaces the lookup in node
allocatable. See
[Topology-Aware Scheduling with DRA](/docs/concepts/dynamic_resource_allocation/#topology-aware-scheduling-with-dra)
for the prerequisites and limitations.

## Drawbacks

When enabling the feature Kueue starts to keep track of all Pods and all nodes
in the system, which results in larger memory requirements for Kueue.
Additionally, Kueue will take longer to schedule the workloads as it needs to
take the topology information into account.
