---
title: "Topology"
date: 2026-01-29
weight: 6
description: >
  A cluster-scoped resource that represents the hierarchical topology of nodes in a data center.
---

A `Topology` is a cluster-scoped object that defines the hierarchical structure
of nodes in a data center. It enables
[Topology Aware Scheduling](/docs/concepts/topology_aware_scheduling) by
providing a model for representing the hierarchy of organizational units
(such as zones, blocks, and racks) using node labels.

The `Topology` object is referenced from a [ResourceFlavor](/docs/concepts/resource_flavor)
via the `.spec.topologyName` field to associate the flavor with a specific
topology structure.

A `Topology` definition looks like the following:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Topology
metadata:
  name: "default"
spec:
  levels:
  - nodeLabel: "topology.kubernetes.io/zone"
  - nodeLabel: "cloud.provider.com/topology-block"
  - nodeLabel: "cloud.provider.com/topology-rack"
  - nodeLabel: "kubernetes.io/hostname"
```

## Topology levels

The `.spec.levels` field defines the hierarchy of topology levels, ordered from
the highest (coarsest) level to the lowest (finest) level. Each level is
identified by a node label that nodes in your cluster must have.

For example, in a typical data center:
- **Zone level**: Regions or zones, identified by a label like
  `topology.kubernetes.io/zone`
- **Block level**: Groups of racks, identified by a label like
  `cloud.provider.com/topology-block`
- **Rack level**: Individual racks within blocks, identified by a label like
  `cloud.provider.com/topology-rack`
- **Node level**: Individual nodes, typically identified by `kubernetes.io/hostname`

Pods running within the same topology domain (for example, the same rack) have
better network bandwidth than Pods on different domains.

### Validation rules

The `levels` field has the following constraints:

- **Minimum items**: 1
- **Maximum items**: 16
- **Mutability**: The field can only be changed when `kubernetes.io/hostname`
  is the lowest (last) level both before and after the change; otherwise it is
  immutable
- **Uniqueness**: Each level must have a unique `nodeLabel`
- **Hostname restriction**: The `kubernetes.io/hostname` label can only be used
  at the lowest (last) level

### Changing the levels of a Topology in use

When `kubernetes.io/hostname` is the lowest level, levels above it can be
renamed, reordered, added or removed while workloads are admitted: their
recorded usage is keyed by hostname and is preserved across the change, and
already admitted workloads are not evicted. Pending workloads are automatically
retried against the new levels. Keep in mind:

- **When adding a level, label all nodes first, then add the level.** The
  scheduler only considers nodes that carry the labels of every topology level,
  so nodes missing the new label are excluded (together with their usage) until
  they are labeled, which temporarily shrinks the available capacity.
- **Removing a level makes it unschedulable for workloads that request it.**
  Workloads with a required or preferred topology request for a removed level
  can no longer be nominated (or re-nominated, for example during failed node
  replacement) until the level is restored. Already admitted workloads keep
  running; admission-time constraints are not re-validated retroactively.

## Referencing a Topology from a ResourceFlavor

To enable Topology Aware Scheduling, reference a `Topology` from a
`ResourceFlavor` using the `.spec.topologyName` field:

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

When a ResourceFlavor references a Topology:

- **At least one nodeLabel is required**: The ResourceFlavor must have at least
  one entry in `.spec.nodeLabels`.
- **Restricted mutability**:
  - **Kueue v0.22 and later**: `.spec.topologyName` can be unset in place (and
    set again later), while changing it directly from one `Topology` to another
    remains disallowed. To switch a `ResourceFlavor` to a different `Topology`,
    unset `.spec.topologyName` first and then set the new name; if the new
    `Topology` defines different levels, wait for workloads admitted under the
    earlier `Topology` to finish first so existing `TopologyAssignment` domains
    remain compatible.
  - **Kueue v0.20 and later**: `.spec.nodeLabels` (as long as at least one
    label remains), `.spec.nodeTaints`, and `.spec.tolerations` can be updated
    in place. In Kueue v0.20 and v0.21 specifically, `.spec.topologyName` remains
    immutable once set (clearing or changing it is rejected by the `v1beta2`
    CRD).
  - **Kueue v0.18 and v0.19**: `.spec.nodeLabels`, `.spec.tolerations`, and
    `.spec.topologyName` are immutable once `.spec.topologyName` is set.

While `TopologyAwareScheduling` is enabled, Kueue adds the
`kueue.x-k8s.io/resource-in-use` finalizer to each `Topology` and removes it
only once no `ResourceFlavor` references that `Topology`. The TAS controllers
that manage this finalizer do not run while `TopologyAwareScheduling` is
disabled, so a `Topology` that already has the finalizer stays in `Terminating`
if it is deleted while TAS is disabled, until TAS is re-enabled. When
`TopologyAwareScheduling` is enabled, Kueue also marks any `ClusterQueue` that
uses a flavor whose `Topology` does not exist as inactive (`TopologyNotFound`),
so create the `Topology` before referencing it from a `ResourceFlavor`.

### Disabling TAS on an existing ResourceFlavor

Starting in Kueue v0.22, you can disable TAS on an existing `ResourceFlavor` in
place by unsetting `.spec.topologyName` (as an alternative to blue/green
`ResourceFlavor` replacement):

- Admitted workloads keep running and are not evicted by unsetting
  `.spec.topologyName`.
- New unannotated workloads admitted on that flavor receive no
  `TopologyAssignment`. In a multi-flavor `ClusterQueue`, unsetting
  `.spec.topologyName` on one flavor makes the `ClusterQueue` a
  [mixed-flavor `ClusterQueue`](/docs/concepts/topology_aware_scheduling/#implicit-tas-and-mixed-flavor-clusterqueues),
  which disables implicit TAS on any remaining TAS flavors. New workloads with
  explicit TAS annotations cannot use the flavor without `.spec.topologyName`
  for resources requested by the PodSet (a separate non-TAS `resourceGroup` may
  still provide quota-only resources added by `ResourceTransformations`) and
  stay pending (if no other TAS flavor fits) with
  `Flavor "<name>" does not support TopologyAwareScheduling`.
- For workloads admitted earlier through TAS, recreated Pods continue to be
  ungated by the TAS topology ungater with the topology domain labels recorded
  in `status.admission` (pinning a Pod to a single node when
  `kubernetes.io/hostname` is the lowest level, or constraining it to matching
  nodes in the assigned domain otherwise); non-TAS Pods admitted in the meantime
  may already occupy capacity on nodes in that domain. If an assigned node fails
  while `.spec.topologyName` is unset (`TASFailedNodeReplacement`), Kueue cannot
  compute a replacement domain on that flavor: both explicit-TAS and
  implicit-TAS workloads are evicted immediately when
  `TASFailedNodeReplacementFailFast` is enabled (so an implicit-TAS workload can
  re-admit as non-TAS onto a healthy node), or retried in the second-pass queue
  otherwise.
- If a `ClusterQueue` uses the alpha `KubeSchedulerDeepIntegration` assignment
  planner (`kueue.x-k8s.io/scheduling-assignment-planner: KubeSchedulerDeepIntegration`),
  remove that annotation before unsetting `.spec.topologyName`; `KubeSchedulerDeepIntegration`
  currently requires every assigned flavor to have a TAS cache entry and reports
  an assignment error otherwise.
- Keep `TASResidualPodAccounting` enabled (the default) when unsetting
  `.spec.topologyName` while TAS Pods are still running on nodes shared with
  other TAS flavors. Existing bound TAS Pods retain their TAS annotations (so
  they are excluded from ordinary non-TAS Pod usage), and unsetting
  `.spec.topologyName` deletes that flavor's TAS reservation cache immediately:
  with `TASResidualPodAccounting` enabled, overlapping TAS flavors still account
  those bound Pods as physical usage; if `TASResidualPodAccounting` is
  disabled, overlapping TAS flavors lose visibility of that physical usage
  during the unset interval, so drain running TAS workloads on the flavor before
  unsetting `.spec.topologyName`. Even with `TASResidualPodAccounting` enabled,
  residual accounting only tracks bound Pods (`spec.nodeName` set); on nodes
  shared with other TAS flavors, wait for recently admitted TAS Pods on the
  flavor to bind before unsetting `.spec.topologyName` so overlapping TAS
  flavors do not admit onto those nodes ahead of them.
- If an unannotated elastic `Job` (`ElasticJobsViaWorkloadSlices`) was admitted
  through implicit TAS, Kueue injects
  `kueue.x-k8s.io/podset-unconstrained-topology: "true"` onto its PodTemplate.
  After `.spec.topologyName` is unset, scaling that running `Job` up creates a
  replacement `WorkloadSlice` with an explicit unconstrained TAS request, which
  cannot be admitted on the unset flavor
  (`Flavor "<name>" does not support TopologyAwareScheduling`).
- Setting `.spec.topologyName` again restores TAS domain reservations for
  still-running workloads that retain a `TopologyAssignment` (for compatible
  topology levels). PodSets admitted without a `TopologyAssignment` while
  `.spec.topologyName` was unset have their bound running Pods accounted on
  their nodes as non-TAS usage, while their unbound Pods consume only
  `ClusterQueue` quota (other PodSets of the same `Workload` that explicitly
  request TAS on another TAS flavor in a mixed `ClusterQueue` can still receive
  a `TopologyAssignment`).

When disabling TAS cluster-wide via feature gates instead (by setting
`TopologyAwareScheduling: false` and disabling dependent `TAS*` feature gates,
see [Topology-Aware Scheduling](/docs/concepts/topology_aware_scheduling)), the
TAS topology ungater stops running. Jobs already admitted through TAS retain
the `kueue.x-k8s.io/topology` scheduling gate in their PodTemplate, so Pods
created or recreated while the gate is off remain `SchedulingGated` until the
Workload is evicted (for example, via `waitForPodsReady.recoveryTimeout`) and
re-admitted.

## What's next?

- Learn how to use [Topology Aware Scheduling](/docs/concepts/topology_aware_scheduling)
- Read the [API reference](/docs/reference/kueue.v1beta2/#kueue-x-k8s-io-v1beta2-Topology) for `Topology`
