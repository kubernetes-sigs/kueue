---
title: "Concurrent Admission"
linkTitle: "Concurrent Admission"
date: 2026-05-05
weight: 8
description: >
  Migrate admitted workloads to more preferred ResourceFlavors and run flavor-scoped admission checks concurrently.
---

{{< feature-state state="alpha" for_version="v0.18" >}}

Concurrent Admission lets Kueue keep several admission attempts for the same
[Workload](/docs/concepts/workload), each constrained to a different
[ResourceFlavor](/docs/concepts/resource_flavor). This lets a Workload start on
an admitted flavor while Kueue continues pursuing more preferred flavors.

Concurrent Admission consists of two main components:

- **Event-driven migration:** Kueue can move a running Workload to a more
  preferred ResourceFlavor as soon as that flavor becomes available.
- **Concurrent multi-flavor pursuit:** A Workload can independently pursue
  multiple ResourceFlavors at the same time.

Kueue implements this by creating Variants of the original Workload, which is
called the Parent Workload. Each Variant is a copy of the Parent Workload
assigned to a specific ResourceFlavor, allowing Variants to try scheduling
concurrently and independently on their respective ResourceFlavors. The order of
ResourceFlavors within a ClusterQueue's ResourceGroups dictates their
preference, with the first ResourceFlavor being the most preferred.

Use Concurrent Admission when workloads can tolerate disruption and you want to
trade extra scheduling work for faster placement, concurrent admission checks,
or migration to a preferred flavor, such as a reservation.

## Flavor preference and migration

The only supported migration mode is `TryPreferredFlavors`. In this mode, if a
Workload starts on a less preferred flavor, Kueue keeps pursuing Variants for
more preferred flavors. If a Variant assigned to a more preferred flavor is
admitted later, Kueue migrates the Workload to that flavor.

If you want to limit migration to flavors above a certain preference threshold,
use the `lastAcceptableFlavorName` API. It defines the last acceptable flavor a
Workload can migrate to.

For example, using this policy a Workload can migrate from `spot` to
`reservation`, and from `on-demand` to `reservation`, but not from `spot` to
`on-demand`:

```yaml
concurrentAdmissionPolicy:
  migration:
    mode: TryPreferredFlavors
    constraints:
      lastAcceptableFlavorName: reservation
```

In a reservation with homogeneous fallback flavors setup,
`lastAcceptableFlavorName` lets workloads migrate to the reservation if it
becomes available, without migrating between homogeneous fallback flavors.

For example, a Workload running on `zone-b` can migrate to `reservation`, but it
doesn't migrate to `zone-a`:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: cluster-queue
spec:
  namespaceSelector: {}
  concurrentAdmissionPolicy:
    migration:
      mode: TryPreferredFlavors
      constraints:
        lastAcceptableFlavorName: reservation
  resourceGroups:
  - coveredResources: ["cpu", "memory"]
    flavors:
    - name: reservation
      resources:
      - name: cpu
        nominalQuota: 4
      - name: memory
        nominalQuota: 16Gi
    - name: zone-a
      resources:
      - name: cpu
        nominalQuota: 8
      - name: memory
        nominalQuota: 32Gi
    - name: zone-b
      resources:
      - name: cpu
        nominalQuota: 8
      - name: memory
        nominalQuota: 32Gi
    - name: zone-c
      resources:
      - name: cpu
        nominalQuota: 8
      - name: memory
        nominalQuota: 32Gi
  admissionChecksStrategy:
    admissionChecks:
    - name: capacity-check
      onFlavors: [zone-a, zone-b, zone-c]
```

### Explicit Variants

By default, Kueue creates one Variant for each ResourceFlavor, and each Variant
can use only its flavor. Thus, all pod sets of a Workload must fit on the same
flavor. Use `explicitVariants` when the pod sets need different flavors.

When `explicitVariants` is set, Kueue creates only the listed Variants. Each
entry has these fields:

- `name` identifies the Variant. Kueue uses it in the name of the Variant
  Workload.
- `allowedResourceFlavors` lists the flavors that the pod sets of the Variant
  can use. Kueue tries them for each pod set in the `resourceGroup` order. The
  first flavor identifies the Variant. Put the flavor that the Variants race
  for first, then the shared flavors.
- `createDelaySeconds` sets how long to wait before trying this Variant.
  Omit it or set it to zero to start immediately.

The list order sets the preference for the migration: the first Variant is the
most preferred. Also, keep these rules in mind:

- Shared quota counts as free only after Kueue admits a Variant. A more
  preferred Variant then counts the quota of the admitted Variant as free,
  because the migration evicts it. Before that, each Variant charges the
  shared quota.
- `concurrentAdmissionPolicy` is immutable. Thus, the `resourceGroup` must keep
  each flavor that `explicitVariants` uses. To remove such a flavor, re-create
  the `ClusterQueue`.

For example, a RayJob has a CPU head and GPU workers. Only the workers tolerate
the taint of the GPU flavors, and `cpu-flavor` is first in the `resourceGroup`.
Thus, Kueue puts the head on `cpu-flavor` and the workers on the GPU flavor of
the Variant. If `gpu-a100` has no capacity, the Workload starts on `gpu-h100`.
When `gpu-a100` has capacity, the Workload migrates to it:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: gpu-a100
spec:
  nodeLabels:
    gpu-type: a100
  nodeTaints:
  - key: nvidia.com/gpu
    value: "present"
    effect: NoSchedule
---
# gpu-h100 is the same as gpu-a100, with the gpu-type: h100 node label.
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: cluster-queue
spec:
  namespaceSelector: {}
  concurrentAdmissionPolicy:
    migration:
      mode: TryPreferredFlavors
    explicitVariants:
    - name: a100
      allowedResourceFlavors: [gpu-a100, cpu-flavor]
    - name: h100
      allowedResourceFlavors: [gpu-h100, cpu-flavor]
  resourceGroups:
  - coveredResources: ["cpu", "memory", "nvidia.com/gpu"]
    flavors:
    - name: cpu-flavor
      resources:
      - name: cpu
        nominalQuota: 16
      - name: memory
        nominalQuota: 64Gi
      - name: nvidia.com/gpu
        nominalQuota: 0
    - name: gpu-a100
      resources:
      - name: cpu
        nominalQuota: 64
      - name: memory
        nominalQuota: 256Gi
      - name: nvidia.com/gpu
        nominalQuota: 8
    - name: gpu-h100
      resources:
      - name: cpu
        nominalQuota: 64
      - name: memory
        nominalQuota: 256Gi
      - name: nvidia.com/gpu
        nominalQuota: 8
```

The `ClusterQueue` must also cover `memory`, because the KubeRay submitter Pod
requests memory.

### Giving a reservation a head start

For a ClusterQueue with reserved and on-demand flavors in one resource group,
this policy lets only the reservation Variant pursue a Workload for its
first hour. The clock starts when the parent Workload is created.

```yaml
spec:
  concurrentAdmissionPolicy:
    migration:
      mode: TryPreferredFlavors
    explicitVariants:
    - name: reservation
      allowedResourceFlavors: [reserved-p4de]
    - name: on-demand
      allowedResourceFlavors: [on-demand-g7]
      createDelaySeconds: 3600
```

If reserved quota becomes available after 30 minutes, the reservation Variant
can admit the Workload then. While the parent waits, the on-demand Variant
cannot reserve quota or start admission checks until the hour is up. At that
point it can try even if nothing in the cluster has changed. Both Variants
still need quota and must pass their admission checks.

A controller restart preserves the deadline. Preemption by another Workload
starts a new delay; migration between sibling Variants does not. The delay
does not change flavor preference or the configured migration policy.

## Parent and Variant Workloads

When Concurrent Admission is enabled for the `ClusterQueue`, Kueue marks the
original Workload as a Parent and creates Variant Workloads owned by that Parent.
Each Variant is constrained to one ResourceFlavor, or to the flavors of its
entry in `explicitVariants`.

Parent Workloads are labeled with `kueue.x-k8s.io/concurrent-admission-parent`
set to `"true"`. A Parent Workload can have metadata like this:

```yaml
metadata:
  name: sample-job
  labels:
    kueue.x-k8s.io/concurrent-admission-parent: "true"
```

Variant Workloads reference the Parent Workload through `ownerReferences`. A
Variant Workload can have metadata like this:

```yaml
metadata:
  name: sample-job-variant-spot-a2342
  ownerReferences:
  - apiVersion: kueue.x-k8s.io/v1beta2
    kind: Workload
    name: sample-job
    uid: 7a9a0d5e-2c9c-4b3a-9c62-2b64a72f6a3f
    controller: true
    blockOwnerDeletion: true
```

The Parent Workload is the object that job integrations watch for admission.
Variant Workloads are internal admission attempts. Do not create or edit Parent
labels or Variant annotations manually.

## Performance

A separate Variant Workload is created for every resource flavor in the
ClusterQueue, even ones that do not match the Workload and so cannot admit it.
This creates additional work for the controller and may cause it to perform
differently than expected when under heavy load.

This seems especially apparent when the number of ClusterQueues that are
present is especially large (in the thousands). Test the load characteristics
of the controller with concurrent admission enabled and realistic peak load to
ensure that controller performance is appropriate for your use case.

## Constraints

Concurrent Admission currently has the following constraints:

- The feature is available on the `v1beta2` ClusterQueue API.
- The `ConcurrentAdmission` feature gate must be enabled.
- A `ClusterQueue` with `.spec.concurrentAdmissionPolicy` must use the
  `BestEffortFIFO` queueing strategy. `StrictFIFO` is not supported.
- A `ClusterQueue` with `.spec.concurrentAdmissionPolicy` must have exactly one
  `resourceGroup`.
- The `resourceGroup` can contain at most 32 ResourceFlavors.
- The `concurrentAdmissionPolicy` field is immutable after the `ClusterQueue` is
  created.
- `TryPreferredFlavors` is the only supported migration mode.
- Without `explicitVariants`, each Variant admits all pod sets of the Workload
  to the same single ResourceFlavor. If the pod sets of a Workload need
  different flavors, such as a RayJob with a CPU head pod and GPU worker pods,
  use [Explicit Variants](#explicit-variants).
- `explicitVariants` cannot be set together with `lastAcceptableFlavorName`.

## What's next?

- [Set up Concurrent Admission](/docs/tasks/manage/setup_concurrent_admission).
- Learn about [ClusterQueue flavor order](/docs/concepts/cluster_queue#flavors-and-resources).
- Read the [Workload concept](/docs/concepts/workload) to understand Parent and
  Variant Workloads.
- Read the [API reference](/docs/reference/kueue.v1beta2/#kueue-x-k8s-io-v1beta2-ConcurrentAdmissionPolicy)
  for `ConcurrentAdmissionPolicy`.
