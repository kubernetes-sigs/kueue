# KEP-14977: DRA Capacity Provider for Dynamic Quota Orchestration

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: New devices sit idle until someone edits quota](#story-1-new-devices-sit-idle-until-someone-edits-quota)
    - [Story 2: Preserve equal shares when device capacity shrinks](#story-2-preserve-equal-shares-when-device-capacity-shrinks)
    - [Story 3: Quota lags behind device nodes moved between clusters](#story-3-quota-lags-behind-device-nodes-moved-between-clusters)
    - [Story 4: One quota pool for whole and partitioned devices](#story-4-one-quota-pool-for-whole-and-partitioned-devices)
    - [Story 5: Shared devices run several jobs each](#story-5-shared-devices-run-several-jobs-each)
    - [Story 6: CPU and memory from Nodes, devices from ResourceSlices](#story-6-cpu-and-memory-from-nodes-devices-from-resourceslices)
    - [Story 7: Make device shortages easier to explain](#story-7-make-device-shortages-easier-to-explain)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Counting units that differ from Workload charging](#counting-units-that-differ-from-workload-charging)
    - [A ResourceSlice writer can raise quota](#a-resourceslice-writer-can-raise-quota)
    - [Devices reachable from several flavors](#devices-reachable-from-several-flavors)
    - [A resource reported by both local-capacity and this provider](#a-resource-reported-by-both-local-capacity-and-this-provider)
    - [Pools being republished make quota dip](#pools-being-republished-make-quota-dip)
    - [Many ResourceSlice updates](#many-resourceslice-updates)
- [Design Details](#design-details)
  - [Which devices count](#which-devices-count)
  - [Calculation](#calculation)
  - [Controller](#controller)
  - [Changes to DQO](#changes-to-dqo)
  - [Conditions and observability](#conditions-and-observability)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Examples](#examples)
  - [Track the devices of one flavor](#track-the-devices-of-one-flavor)
  - [Shared device pool for several teams](#shared-device-pool-for-several-teams)
  - [Partitionable devices](#partitionable-devices)
  - [Shared devices](#shared-devices)
  - [CPU and memory from Nodes, devices from ResourceSlices](#cpu-and-memory-from-nodes-devices-from-resourceslices)
  - [Nodes moving between clusters](#nodes-moving-between-clusters)
  - [Explaining device shortages](#explaining-device-shortages)
- [Future work](#future-work)
  - [Quota for the idle devices of ProvisioningRequest nodes](#quota-for-the-idle-devices-of-provisioningrequest-nodes)
- [Alternatives](#alternatives)
  - [Extend the local-capacity provider](#extend-the-local-capacity-provider)
  - [Count the devices each flavor's nodes can reach](#count-the-devices-each-flavors-nodes-can-reach)
  - [Export the mapping's selector configuration from <code>pkg/dra</code>](#export-the-mappings-selector-configuration-from-pkgdra)
  - [Approximate partitions in device-count mappings](#approximate-partitions-in-device-count-mappings)
  - [Report double counting only in the condition message](#report-double-counting-only-in-the-condition-message)
  - [A separate mapping in <code>spec.parameters</code>](#a-separate-mapping-in-specparameters)
  - [External controller only](#external-controller-only)
- [Appendix: Dependency support](#appendix-dependency-support)
<!-- /toc -->

## Summary

This KEP adds a built-in capacity provider for Dynamic Quota Orchestration (DQO,
[KEP-12382](../12382-dynamic-quota-orchestration/README.md)) that derives
capacity from the DRA `ResourceSlice` objects in the cluster.

An administrator creates a `CapacityProvider` with
`controllerName: kueue.x-k8s.io/dra-capacity` and lists the ResourceFlavors to
track. For each flavor, a new controller in kueue-controller-manager counts the
DRA devices on the healthy Nodes that match the flavor's `nodeLabels`, in the
same units that `deviceClassMappings` already charge Workloads with, and
publishes the totals in `CapacityProvider.status.capacity`. The existing DQO
controller then distributes that capacity as quota across a Cohort/ClusterQueue
tree.

No new API types or fields are introduced. The feature uses only the existing
`CapacityProvider`, `DynamicQuotaOrchestrator` and `ResourceFlavor` APIs, and the
existing `resources.deviceClassMappings` in the Kueue Configuration.

## Motivation

Dynamic Quota Orchestration splits quota management into two parts:

- **CapacityProviders** discover capacity from a source and publish it per
  `(ResourceFlavor, resource)` in `CapacityProvider.status.capacity`.
- **DQO** aggregates the capacity of the providers it references and distributes
  it as effective quota across a Cohort/ClusterQueue tree. The scheduler then
  admits Workloads against that quota.

DQO leaves the concrete providers to separate KEPs. Each one reads a different
source:

```
 Nodes            ──▶ local-capacity provider  (KEP-10270) ─┐
 Worker clusters  ──▶ MultiKueue provider      (KEP-17401) ─┼──▶ DQO ──▶ effective quota ──▶ scheduler
 ResourceSlices   ──▶ DRA capacity provider    (this KEP)  ─┘
```

None of the existing providers covers DRA-enabled devices. They are published
in `ResourceSlice` objects, not in Node `status.allocatable`, so the
local-capacity provider
([KEP-10270](../10270-dqo-local-capacity-provider/README.md)) cannot see them,
and their quota is still a static number that administrators keep in sync with
the device pool by hand:

- when nodes with devices are added, removed, or break;
- when a device is repartitioned, for example a GPU with MIG;
- when shared devices, such as video transcoders, are added to the pool.

If quota is higher than the real number of devices, workloads are admitted but
their pods stay Pending. If it is lower, devices sit idle.

KEP-12382 assigns the discovery of DRA `ResourceSlice` capacity to
CapacityProvider controllers
([Resource transformations and DRA resource mappings](../12382-dynamic-quota-orchestration/README.md#resource-transformations-and-dra-resource-mappings)),
and KEP-10270 lists DRA as a non-goal and points to
[#14977](https://github.com/kubernetes-sigs/kueue/issues/14977). This is that
KEP.

Counting devices naively is wrong. Take two flavors, `a100` with two nodes of 8
GPUs and `h100` with one node of 8 GPUs, where one H100 GPU is split with MIG
into 4 devices, and 2 fabric-attached GPUs that any node can attach
([example from #14977](https://github.com/kubernetes-sigs/kueue/issues/14977#issuecomment-6479029103)):

```
   flavor a100                    flavor h100
 ┌────────────┐ ┌────────────┐   ┌───────────────────────────┐
 │ a1: 8 GPU  │ │ a2: 8 GPU  │   │ h1: 7 GPU + 1 MIG GPU     │
 └─────┬──────┘ └─────┬──────┘   │     (listed as 4 devices) │
       │              │          └─────────────┬─────────────┘
       └──────────────┴────────┬───────────────┘
                               │ any node can attach
                     ┌─────────┴─────────┐
                     │ fabric: 2 GPU     │
                     └───────────────────┘

 physical GPUs:        16 + 8 + 2              = 26
 devices reachable:    a100 = 16 + 2 fabric    = 18
                       h100 = 11 + 2 fabric    = 13   → 31
```

Counting the devices that each flavor's nodes can reach reports 31 GPUs for 26
physical ones: the MIG GPU counts as 4, and both flavors count the fabric
GPUs. DQO trusts the reported capacity, so it would hand out quota for 5 GPUs
that do not exist. This KEP counts each device at most once, and skips devices
it cannot count correctly.

### Goals

- GPU and other DRA device quota tracks the devices actually present on the
  healthy nodes of each ResourceFlavor.
- Capacity is denominated exactly like Workload usage, by reusing the
  `deviceClassMappings` and the DRA accounting code that charge Workloads.
- Reuse DQO for aggregation, headroom (`effectiveCapacityMultiplier`) and
  distribution. The provider only reports capacity.
- Compose with the local-capacity provider, so one flavor can get CPU and memory
  from Nodes and devices from ResourceSlices.
- Count each device at most once in the reported capacity, and do not report a
  fake zero when the controller cannot observe ResourceSlices.
- Add no new API objects.

### Non-Goals

- Counting devices that are not tied to exactly one node, such as
  fabric-attached devices published with `allNodes` or a `nodeSelector`. They
  are skipped and reported. See [Beta](#beta).
- Subtracting allocated devices. ResourceSlices describe total capacity, and
  Kueue already tracks usage against quota. Quota that follows idle devices is
  [Future work](#future-work).
- Changing how Workloads are charged, including capacity-backed DeviceClasses
  in `firstAvailable` alternatives, tracked in
  [#20059](https://github.com/kubernetes-sigs/kueue/issues/20059).
- Counting devices that do not exist yet, such as autoscaler maximums.
- Evicting running workloads when capacity drops.
- GPU time-slicing or MPS shares, tracked in
  [#15550](https://github.com/kubernetes-sigs/kueue/issues/15550).

## Proposal

1. A new controller in kueue-controller-manager serves every `CapacityProvider`
   whose `spec.controllerName` is `kueue.x-k8s.io/dra-capacity`. It ignores
   providers addressed to other controllers.
2. For each flavor in the provider's `spec.orchestratedFlavors`, the controller
   finds the eligible Nodes with the same rules as the local-capacity provider,
   attributes to them the DRA devices that are tied to exactly one of them, and
   reports, for each quota resource of `deviceClassMappings`, the capacity of
   those devices in the unit that the mapping charges Workloads.
3. The counting reuses the code that charges Workloads, so that capacity and
   usage share the same mapping, device matching and pool validation.
4. A new feature gate, `DQODRACapacityProvider` (alpha, disabled by default),
   which requires `DynamicQuotaOrchestration` and `KueueDRAIntegration`.
   Enabling it without them fails at startup.

Object ownership and opt-in follow
[KEP-12382](../12382-dynamic-quota-orchestration/README.md): the administrator
writes every spec, and this controller writes only `CapacityProvider.status`.

### User Stories

#### Story 1: New devices sit idle until someone edits quota

As a cluster administrator, I add nodes with DRA-enabled devices to a pool
shared by several teams. Today the new devices sit idle until someone raises
`nominalQuota`. When a node breaks, quota stays too high, and workloads are
admitted but stay Pending until someone lowers it again.

With this KEP, a Cohort holds all the discovered device capacity and every team
borrows from it. Quota follows the devices as nodes join, break or are
repaired, and nobody edits `nominalQuota`: the spec value is set once, as the
fallback before DQO first writes effective quota.
See [Shared device pool for several teams](#shared-device-pool-for-several-teams).

#### Story 2: Preserve equal shares when device capacity shrinks

As a cluster administrator, I want two teams to share the devices of a flavor
equally. Teams can borrow unused devices from each other and reclaim them when
needed.

For example, the flavor has 16 devices, so each team has a nominal quota of 8.
An outage then leaves 8 devices, all used by Team A. Team A is still within its
nominal quota, so Team B cannot reclaim its half of the remaining devices.

With this KEP, the team ClusterQueues hold only the ratio, and DQO splits the
devices that are present. After the outage each team gets 4, so Team A is
borrowing 4 and `reclaimWithinCohort: Any` lets Team B take them back. When the
devices come back, both teams' quotas grow again. Unequal shares work the same
way, whatever the size of the pool.
See [Track the devices of one flavor](#track-the-devices-of-one-flavor).

#### Story 3: Quota lags behind device nodes moved between clusters

As an administrator replacing cluster A with cluster B, I move nodes with
DRA-enabled devices over a few at a time. Today both clusters' quota must be
edited after every batch, and until then cluster A admits work for devices it
no longer has.

With this KEP, both clusters run the same setup with the same flavor labels.
Cordoning a node on cluster A removes its devices from A's quota immediately,
and when the node joins cluster B and its driver publishes the devices, B's
quota grows. At every step, each cluster's quota matches the devices it
actually has.

#### Story 4: One quota pool for whole and partitioned devices

As a cluster administrator, I charge device memory with a counter-based
mapping, so whole devices and their partitions, such as the MIG partitions of a
GPU, share one quota pool
([KEP-2941](../2941-DRA/README.md#partitionable-devices)). The driver publishes
every partition as a separate device, so the number of devices says nothing
about the capacity.

With this KEP, the provider sums the counter of each device's counter set once,
however the device is partitioned. Ten GPUs with 80Gi of memory each report
`gpu.memory: 800Gi`. See [Partitionable devices](#partitionable-devices).

#### Story 5: Shared devices run several jobs each

As a cluster administrator, I run video transcoder cards that are published
with `allowMultipleAllocations: true` and a consumable `pixel` capacity. An
encoding job requests the pixel rate of its output, so one card runs several
jobs at once. A device count would hand out far less quota than the cards can
run ([use case from #14977](https://github.com/kubernetes-sigs/kueue/issues/14977#issuecomment-7293712460)).

With this KEP, a capacity-backed mapping charges Workloads in pixels, and the
provider reports the sum of the `pixel` capacity of each card once. See
[Shared devices](#shared-devices).

#### Story 6: CPU and memory from Nodes, devices from ResourceSlices

As a cluster administrator, I want all quota of a flavor to follow the cluster:
CPU and memory from the nodes, and DRA-enabled devices from their
ResourceSlices.

With this KEP, a local-capacity provider and a DRA capacity provider orchestrate
the same flavor, and one DQO references both. DQO sums the capacity of its
providers per `(ResourceFlavor, resource)` pair, and each provider can have its
own `effectiveCapacityMultiplier`. See
[CPU and memory from Nodes, devices from ResourceSlices](#cpu-and-memory-from-nodes-devices-from-resourceslices).

#### Story 7: Make device shortages easier to explain

As a cluster administrator using TAS with DRA device feasibility
(`KueueDRADeviceFeasibility`), I want quotas to reflect the devices that are
present, so users can understand why their workloads cannot run.

Today a team may have unused nominal quota while the nodes of the flavor do not
have the devices. TAS correctly prevents admission, but users ask me why their
jobs stay Pending despite having quota.

With this KEP, quota tracks the devices on healthy nodes, so most of these
questions can be answered with quota information users already see. When
devices exist but do not count, the `CapacitySynchronized` condition message
says why, for example `a100: 2 nodes; h100: 1 node; skipped: NotNodeLocal=2`.

### Notes/Constraints/Caveats

- **Only device resources are reported.** The provider reports the quota
  resources of `deviceClassMappings`, and the extended resources of
  DeviceClasses without a mapping (see below). Resources of the flavor that
  devices do not provide, such as CPU, are reported as 0 by this provider. To
  get them from Nodes, add a local-capacity provider for the same flavor to the
  same DQO
  ([Story 6](#story-6-cpu-and-memory-from-nodes-devices-from-resourceslices)).
  Otherwise keep them on a flavor that is not orchestrated.
- **Mapping changes need a restart.** `deviceClassMappings` are read at startup
  and are immutable at runtime, as for Workload charging.
- **Excluded DeviceClasses are not counted.** DeviceClasses in
  `resources.excludeDeviceClassNames` are not charged, so they are not counted
  either.
- **Extended-resource requests are covered.** A request for an extended
  resource that resolves to a DeviceClass with a device-count mapping reuses
  that mapping ([KEP-2941](../2941-DRA/README.md#extended-resources)), so the
  reported capacity covers it too. Counter and capacity mappings need
  ResourceClaimTemplates: Kueue rejects an extended-resource request that
  resolves to a counter mapping while `KueueDRAIntegrationPartitionableDevices`
  is enabled, or to a capacity mapping while
  `KueueDRAIntegrationConsumableCapacity` is enabled. If the DeviceClass has no
  mapping, Workload charging charges the extended resource name itself, so the
  provider counts that DeviceClass's devices, one per device, under that name
  (see [Calculation](#calculation)). When several DeviceClasses set the same
  `extendedResourceName`, charging uses only the newest one, or the first by
  name if they were created at the same time, as kube-scheduler does, and the
  provider counts only that one. Requests that use the implicit name of a
  DeviceClass without a mapping get 0 quota on an orchestrated flavor, so such
  DeviceClasses need a mapping.
- **Disabling only this feature gate leaves the last capacity in place.** As for
  the local-capacity provider, the controller is then not started, and the
  CapacityProvider keeps its last `status.capacity` and its
  `CapacitySynchronized=True` condition. DQO cannot see that the gate is
  disabled, so it keeps distributing the last capacity and renewing
  `expirationTime`, and `effectiveQuotasTTLSeconds` does not make it expire.
  Removing the provider from the DQO does not always bring back the spec quota:
  if another provider still reports the flavor, as in
  [Story 6](#story-6-cpu-and-memory-from-nodes-devices-from-resourceslices),
  the device resources get 0. To use `spec.resourceGroups` again, the admin does
  these steps, as in [KEP-17401](../17401-dqo-multikueue-provider/README.md):
  1. Remove the DQO's `spec.capacityDistribution`
     ([DQO Discovery-only mode](../12382-dynamic-quota-orchestration/README.md#dqo-discovery-only-mode)),
     so that DQO stops writing `status.effectiveQuotas`.
  2. Then remove `status.effectiveQuotas` from the ClusterQueues and Cohorts of
     the subtree
     ([Stale Effective Quota](../12382-dynamic-quota-orchestration/README.md#stale-effective-quota)).

### Risks and Mitigations

Risks of DQO itself, such as stale quota when a provider stops updating, are
inherited and handled as described in
[KEP-12382](../12382-dynamic-quota-orchestration/README.md#risks-and-mitigations).
DQO does not detect two distributing DQOs that read the same CapacityProvider:
each would hand out the provider's full capacity, so a CapacityProvider must feed
at most one distributing DQO.
The risks of flavor labels set by an untrusted component, of overlapping
flavors, and of quota based on current capacity blocking ProvisioningRequest
scale-up are the same as in
[KEP-10270](../10270-dqo-local-capacity-provider/README.md#risks-and-mitigations),
because this provider attributes devices to flavors through their nodes. The
risks below are specific to deriving capacity from ResourceSlices.

#### Counting units that differ from Workload charging

If capacity is counted in a different unit than usage, quota is wrong in a way
that no condition reveals.

Mitigation: the provider does not have its own mapping configuration. It counts
with the same `deviceClassMappings`, DeviceClass selectors, `deviceSelector`s and
pool validation as Workload charging, implemented once for both.

#### A ResourceSlice writer can raise quota

Whoever can write the ResourceSlices of a node, usually its DRA driver, can
publish extra or fake devices. Today that affects only which pods are placed on
that node. With this provider, those devices also raise the quota of the whole
subtree, and each published device adds CEL evaluation to every reconcile. This
is the same widening as for the node labels in
[KEP-10270](../10270-dqo-local-capacity-provider/README.md#a-node-can-label-itself-into-a-flavor).

Mitigation: document that only trusted DRA drivers may write the ResourceSlices
of nodes of orchestrated flavors. Reconciles are coalesced, as described in
[Many ResourceSlice updates](#many-resourceslice-updates).

#### Devices reachable from several flavors

A device that is not tied to one node, such as a fabric-attached GPU, can be
used by pods on nodes of several flavors. Counting it for each of them
overcounts.

Mitigation: such devices are skipped and reported as `NotNodeLocal`. The
provider undercounts them instead of guessing.

#### A resource reported by both local-capacity and this provider

DQO sums its providers. A flavor can be orchestrated by a local-capacity
provider and by this provider while its nodes move from a device plugin to DRA,
for example for `nvidia.com/gpu`. kube-scheduler serves an extended resource
from the device plugin on a node that has it in `status.allocatable`, and
through DRA only on nodes where it is 0. So local-capacity counts the nodes that
still use the device plugin, this provider counts the nodes that use DRA, and
their sum is the real total. Only a node that has the resource both in
`status.allocatable` and in counted devices is counted twice.

Mitigation: the provider sets `Misconfigured` when a node of a flavor that a
local-capacity provider also orchestrates has the same quota resource both in
`status.allocatable` and in its counted devices. The message names the node and
the resource. This does not depend on whether a DQO reads both providers:
counting one resource of a node in two providers is a configuration error, and
a DQO can start reading both at any time.

#### Pools being republished make quota dip

A driver republishes a pool by writing the slices of a new generation one by
one, and the DRA allocator does not use a pool until it is complete. Dropping
the pool's devices for that short time would lower quota, which can make a
ClusterQueue appear to borrow and lets other ClusterQueues reclaim from it.

Mitigation: while a pool with devices on nodes of orchestrated flavors is
incomplete, the provider keeps counting what it last counted for that pool on
each node, for at most 1 minute, in the flavor that node matches now. After
that it publishes without the pool and reports it as `IncompletePool`. The hold
is per pool and node, not per flavor, so a node that moves to another flavor
during the hold is not counted in both flavors of the provider's status.
[Controller](#controller) describes how the hold starts and ends.

#### Many ResourceSlice updates

ResourceSlices change more often than Nodes, and a cluster can have many of
them.

Mitigation: reconciles are coalesced by the workqueue, status writes that
change nothing are skipped, and Beta includes a scale test and enqueuing only
the providers a ResourceSlice can affect.

## Design Details

### Which devices count

A device counts toward a flavor only if all of the following hold:

- it is in an eligible pool, that is a complete and valid pool at its highest
  observed generation, the same rule the DRA allocator and Workload charging
  use;
- it is tied to exactly one node: the slice sets `nodeName`, or the slice sets
  `perDeviceNodeSelection: true` and the device sets `nodeName`;
- that node exists and matches the flavor, using the same rules as the
  local-capacity provider: it matches all of the flavor's `nodeLabels`, has a
  label for every level of the flavor's Topology if it is a TAS flavor, and is
  `Ready`, not `unschedulable` and not being deleted;
- it matches a DeviceClass of a mapping, as described in
  [Calculation](#calculation).

A node that matches more than one flavor orchestrated by `dra-capacity`
providers makes the provider `Misconfigured`, as in KEP-10270.

Device taints, including taints from `DeviceTaintRules`, do not exclude a
device, the same way node taints do not exclude a node in KEP-10270: whether a
workload can use a tainted device depends on its own tolerations.

Devices that do not count are reported in the condition message by reason:

| Reason | Devices |
|---|---|
| `NotNodeLocal` | slices or devices with `allNodes` or a `nodeSelector` |
| `NodeNotFound` | tied to a node that does not exist |
| `NotReady`, `Unschedulable`, `Deleting` | on a node that is not eligible |
| `IncompletePool` | in a pool that stayed incomplete for more than 1 minute |
| `InvalidPool` | in an invalid pool, for example with duplicate device names or a missing counter set; such a pool is skipped at once, not held like an incomplete pool |
| `OverlappingPartitions` | a device that shares a counter set with another matching device of a device-count mapping, a `capacity` source or an extended resource; such partitions cannot all be allocated together. The message recommends a `counter` source |
| `OverlappingMappings` | a device or counter set that another mapping, or the selected DeviceClass of an unmapped `extendedResourceName`, reaches through a different DeviceClass, for example whole GPUs and their MIG partitions; allocating one uses up the other |
| `ExclusiveDevice` | a device without `allowMultipleAllocations` that a `capacity` source matches; it serves one claim, while each claim is charged only its request. The message recommends `device.allowMultipleAllocations == true` in the `deviceSelector`, as [KEP-2941](../2941-DRA/README.md#risks-and-mitigations) does, or a device-count mapping |
| `SharedDevice` | a counter set that a device with `allowMultipleAllocations` consumes under a `counter` source; counters do not describe shared devices. The message recommends a `capacity` source |
| `MultipleCounterSets` | each counter set that a matching device consumes a `counter` source's counter from, when it consumes it from more than one; Workload charging charges only its largest consumption from one counter set |
| `CombinedDimensions` | a device or counter set that more than one source of one mapping reaches; each dimension has its own limit, so no sum is correct. The message recommends one mapping per dimension |
| `CELRuntimeError` | a mapping selector fails on the device at runtime; Workload charging reports the selector error |
| `InvalidCapacity` | the device or its counter set publishes a negative counter or capacity; Workload charging clamps such a value to 0 |

Devices on nodes that match no orchestrated flavor are ignored.

Applied to the example in [Motivation](#motivation), with a counter-based
mapping, where each GPU publishes a counter set with `memory: 80Gi`:

```
 a100    a1: 8 + a2: 8 counter sets               16 × 80Gi = 1280Gi
 h100    h1: 7 GPUs + 1 MIG GPU = 8 counter sets   8 × 80Gi =  640Gi
 fabric  2 counter sets                           → skipped, NotNodeLocal
                                                  ──────────────────────
                                                  24 of 26 GPUs, each once
```

### Calculation

For each mapping in `deviceClassMappings`, and for each extended resource name
whose selected DeviceClass has no mapping, the provider computes the capacity
of its quota resource per flavor. The selected DeviceClass of a name is the one
Workload charging uses: the newest DeviceClass that sets it as
`extendedResourceName`, or the first by name if several were created at the
same time. A device matches a mapping when it matches the
selectors of one of the mapping's `deviceClassNames`, and, for a source, also
the source's `driver` and `deviceSelector`. This is the same rule Workload
charging uses, without the request's own selectors.

A device or counter set counts only in the cases of this table. In every case,
only one source of its mapping may reach it, and no other mapping, nor the
selected DeviceClass of an unmapped `extendedResourceName`, may reach it through
a different DeviceClass. A DeviceClass that is in two mappings is not such an
overlap: validation allows it only for sources of the same kind with different
names, which are two dimensions of one device in two quota resources, so both
count. Everything else is skipped, with the reason from
[Which devices count](#which-devices-count) that names the condition it fails.
The cases are those in which Workload charging charges at least what a Workload
can use of the counted device or counter set.

| Mapping | Workload is charged | Counts only | Capacity is |
|---|---|---|---|
| No `sources` (device count) | 1 per requested device | a device that shares no counter set with another matching device | 1 per device |
| `counter` source | per requested device, the largest consumption of the counter among the devices the request matches | a counter set whose matching devices are all exclusive and consume the counter from that counter set only | the smaller of the counter and the sum of what its matching devices consume of it |
| `capacity` source | per requested device, the largest capacity charge among the devices the request matches, rounded by each device's `requestPolicy` | a device with `allowMultipleAllocations` that shares no counter set with another matching device | the device's capacity |
| None, selected DeviceClass of an `extendedResourceName` | 1 per requested device, under the extended resource name | a device that shares no counter set with another matching device | 1 per device |

- A counter set counts toward the flavor of the node of the devices that
  consume it. If those devices are not all tied to the same node, the counter
  set is skipped as `NotNodeLocal`.
- For a `counter` source, a counter set counts at most what its matching devices
  consume of it. For example, if the mapping matches only one 10Gi partition of
  an 80Gi GPU, the counter set counts 10Gi, not 80Gi: Workload charging charges
  each request 10Gi, and that partition can be allocated only once. A mapping
  that matches all partitions of a GPU counts the full counter.
- A mapping with several sources sums them into its quota resource, as Workload
  charging does. Because one source only may reach each device or counter set,
  a mapping can sum the same dimension across device types, but not two
  dimensions of one device.
- Running workloads are not subtracted, nor are devices used outside Kueue's
  quota, for example through a DeviceClass that no mapping names (see
  [Non-Goals](#non-goals)). DQO applies `effectiveCapacityMultiplier`
  afterwards.
- Skipping a device does not change Workload charging. A request whose
  selectors match only skipped devices is still charged, against quota that
  the counted devices supply, so it can be admitted although it cannot run on
  them. The skip reason in the message shows the administrator which devices to
  fix. Changing Workload charging is a [Non-Goal](#non-goals).
- Every orchestrated flavor is published. A flavor without counted devices is
  published with empty `resources`, and DQO then distributes 0 for its
  resources.

The counting is done by the same code that charges Workloads, so it uses the
same mapping configuration, CEL device matching and pool validation, without a
copy. It reports the capacity and the skipped devices per node, so that the
controller can leave out the devices of nodes of other flavors, and can hold
the last capacity of an incomplete pool on each node.

The controller only attributes nodes to flavors and writes the status. Both
providers use the same rules for node eligibility and flavor matching, so a
node counts the same way for both.

### Controller

The controller watches
`CapacityProvider`, `ResourceSlice`, `DeviceClass`, `Node`, `ResourceFlavor` and
`Topology` objects. Any change to one of them reconciles all `dra-capacity`
providers together, because it may affect any of them through overlap detection
or a node that moves between their flavors. Node updates are filtered as in the local-capacity provider: only
changes to labels, `unschedulable`, deletion, readiness or `allocatable` are
considered.

The reconcile loop handles all `dra-capacity` providers together:

1. Reads all `dra-capacity` CapacityProviders, the local-capacity providers'
   `orchestratedFlavors`, ResourceFlavors, Topologies, Nodes, DeviceClasses and
   ResourceSlices from the informer cache.
2. Checks the configuration: `spec.parameters` is not set, every orchestrated
   flavor and its Topology exist, no flavor is orchestrated by more than one
   `dra-capacity` provider, every DeviceClass named by a mapping exists, and
   there is something to count: at least one mapping, or a DeviceClass that
   sets `extendedResourceName`. Mappings may be empty. With neither, the
   provider is `Misconfigured` instead of publishing no devices, so a missing
   configuration does not drop the device quota of its flavors to zero.
3. Computes the device capacity per node, with the counting that Workload
   charging uses, and holds incomplete pools as described below.
4. Attributes each node to the orchestrated flavor it matches, and sums the
   capacity of the eligible nodes of each of the provider's flavors.
5. Writes each provider's `status.capacity` and `CapacitySynchronized`
   condition, skipping writes that change nothing, in two steps: first every
   value that goes down, then every value that goes up. DQO reads all of its
   providers in one snapshot (see [Changes to DQO](#changes-to-dqo)), so it
   does not read a node that moves between the flavors of two providers in both
   of them.

Flavors whose nodes can move between them are best orchestrated by one
provider, so that a move is a single status write. The write order covers only
`dra-capacity` providers; ordering them with local-capacity or external
providers belongs to DQO
([KEP-12382](../12382-dynamic-quota-orchestration/README.md)).

The provider remembers, in memory, what it last counted on each node of each
complete pool.
When it first sees a pool incomplete, it records the time and requeues itself
for 1 minute later, so the hold ends even if no object changes again:

| Event during the hold | Result |
|---|---|
| The pool completes | The hold ends, and the pool is counted from its new slices |
| The pool's slices are deleted | The hold ends, and nothing is counted for the pool |
| The driver starts another generation while the pool is incomplete | The hold keeps its first deadline, so a driver that keeps republishing cannot hold capacity longer |
| A node of the pool moves to another orchestrated flavor | That node's held capacity counts in the new flavor only |
| A node of the pool no longer matches an orchestrated flavor | That node's held capacity is dropped |
| 1 minute passes | The provider publishes without the pool and reports it as `IncompletePool` |
| kueue-controller-manager restarts | The memory is lost, so the provider publishes without the pool until it completes |

The controller needs `get/list/watch` on ResourceSlices, DeviceClasses, Nodes,
ResourceFlavors, Topologies and CapacityProviders, and `get/update/patch` on
`capacityproviders/status`. Kueue already has all of them.

### Changes to DQO

Currently DQO reads each CapacityProvider of a DynamicQuotaOrchestrator with a
separate read of its cache, so one pass can combine an older status of one
provider with a newer status of another. With this KEP, DQO reads all the
providers of a DynamicQuotaOrchestrator in one read of its cache, which returns
their statuses as of one point in time. This applies to every provider kind and
changes the discovery step of
[KEP-12382](../12382-dynamic-quota-orchestration/README.md). A relist does not
break this: with the client-go `AtomicFIFO` feature, beta and enabled by default
since client-go 1.36, a relist replaces the cache contents at once.

This covers what DQO reads, not what it writes. DQO writes the effective quota of
each ClusterQueue and Cohort separately, and continues when one write fails.
Until its next successful pass, or until the effective quota expires when
`effectiveQuotasTTLSeconds` is set, one flavor can keep its old quota while the
other already has its new quota, so the devices of a moved node can count for
both. Kueue does not evict Workloads admitted meanwhile, as described in
[KEP-12382](../12382-dynamic-quota-orchestration/README.md#overcommitted-quota-after-a-capacity-reduction).

### Conditions and observability

| State | `CapacitySynchronized` condition |
|---|---|
| Normal, including zero devices | `True`, `Synchronized`, with a message summarizing counted nodes per flavor and skipped devices by reason |
| ResourceSlices, DeviceClasses or Nodes cannot be read | `False`, `SourceUnavailable`; the last capacity is kept |
| `spec.parameters` set, missing flavor, Topology or DeviceClass, nothing to count (no mappings and no DeviceClass that sets `extendedResourceName`), flavor claimed twice, node matching several flavors, a node whose resource is also counted by local-capacity, or more than 64 resources in a flavor | `False`, `Misconfigured`, with a message naming the object; the last capacity is kept |

Because DQO requires `CapacitySynchronized=True`, a provider in any `False` state
makes DQO stop redistributing every resource of the DQO, including those of its
other providers, and keep the last effective quotas until they expire. With
`effectiveQuotasTTLSeconds` set, DQO stops renewing them, and once they expire
Kueue falls back to the spec quota; without it, they stay. For this reason,
problems of a single device, such as a CEL runtime error or a negative value, do
not set `False`: the device is skipped with a reason, as described in
[Which devices count](#which-devices-count). Workload charging keeps its own
behavior: a mapping selector that fails at runtime fails the device match, so
the Workload cannot be admitted.

For Beta we plan to add events for skipped devices, and metrics for counted and
skipped devices per flavor and the time of the last successful sync.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- `pkg/dra`: device-count, counter and capacity mappings; MIG and other
  partitions; counter sets counted once across several DeviceClasses of one
  mapping; overlapping partitions in a device-count mapping; capacity counted
  once per device with `allowMultipleAllocations`; exclusive devices skipped
  for `capacity` sources, shared devices for `counter` sources, and devices
  that consume a counter from two counter sets, skipped with their counter
  sets; several sources of one mapping, and devices or counter sets that
  several of its sources reach; `nodeName`,
  `perDeviceNodeSelection`, `nodeSelector` and `allNodes`
  slices; counter sets consumed from several nodes; incomplete and invalid
  pools; excluded DeviceClasses; DeviceClasses without a mapping counted under
  their `extendedResourceName`, only the selected one when several set the same
  name; partitions of one counter set matched by a `capacity` source; counter
  sets capped by what their matching devices consume; devices and counter sets
  that two mappings, or a mapping and an unmapped extended-resource
  DeviceClass, reach; devices and counter sets outside the counted cases skipped
  with the reason of the failed condition; CEL runtime errors and negative
  values skipped with a reason.
- `pkg/controller/core/dracapacity`: flavor attribution, node eligibility,
  overlap detection, flavors claimed twice, missing flavors, Topologies and
  DeviceClasses, no mappings with and without a DeviceClass that sets
  `extendedResourceName`, `spec.parameters` rejected, a node whose resource is
  also counted by local-capacity, holding capacity per incomplete pool and node
  until its deadline without further events, one node of a pool that spans
  nodes moving to another flavor during the hold, a node moving between the
  flavors of two providers counted in at most one provider status after each
  write, a failure to list ResourceSlices keeping the last capacity
  (`SourceUnavailable`), unchanged status not rewritten, providers of
  other controllers ignored, feature gate disabled.
- `pkg/controller/core/dqo`: discovery reads all providers of a
  DynamicQuotaOrchestrator in one read of its cache, so it does not read a node
  that moves between two providers' flavors in both.

#### Integration tests

- Adding or removing ResourceSlices, or making their node NotReady, updates the
  CapacityProvider, then DQO, then the Cohort and ClusterQueue
  `effectiveQuotas`.
- Removing all devices of a flavor drops quota to 0, not back to the spec value.
- A local-capacity provider and a DRA capacity provider on one flavor give CPU
  from Nodes and GPUs from ResourceSlices.
- A node with the same resource in `allocatable` and in counted devices, while
  local-capacity also orchestrates its flavor, sets `Misconfigured`, and
  effective quotas stay unchanged. A flavor whose nodes use either a device
  plugin or DRA for that resource does not.
- A Workload that requests the extended resource of a DeviceClass without a
  mapping is admitted against the devices counted under its
  `extendedResourceName`.
- With the `DQODRACapacityProvider` feature gate disabled, the provider's status
  is not updated and DQO keeps the last capacity. Removing the DQO's
  `spec.capacityDistribution`, and then `status.effectiveQuotas`, brings back the
  spec quota.
- Devices with `allNodes` are skipped and reported.
- Overlapping flavors set `Misconfigured` and effective quotas stay unchanged.
- The scheduler admits workloads according to the device-derived quota.

#### e2e tests

- Extend the DRA e2e suites (`test/e2e/dra/whole-device`, `counter` and
  `capacity`), which use the DRA example driver: adding or removing devices
  changes which workloads are admitted.
- Disabling the `DynamicQuotaOrchestration` feature gate falls back to spec
  quota.

### Graduation Criteria

#### Alpha

- The controller, the counting shared with Workload charging and the
  `DQODRACapacityProvider` feature gate are implemented.
- The tests above are implemented.
- Documentation describes the user stories and the skip reasons.

#### Beta

- The `DQODRACapacityProvider` feature gate is enabled by default.
- All reported bugs are fixed, and user feedback is addressed.
- A scale test with thousands of ResourceSlices.
- Reconcile only the providers that a ResourceSlice or Node change can affect,
  keeping the write order described in [Controller](#controller).
- Events and metrics for skipped devices and sync time.
- A way to attribute devices that are not tied to one node to a flavor, for
  example a pool-to-flavor mapping in `spec.parameters`.
- An option to exclude devices with specific taints.
- Decide whether the time capacity is held for incomplete pools needs to be
  configurable.
- Decide whether device-count mappings need an approximation for partitions
  (see [Approximate partitions in device-count mappings](#approximate-partitions-in-device-count-mappings)).
- Freshness and expiry of effective quota are revisited together with DQO.
- Re-evaluate marking the provider not synchronized when the
  `DQODRACapacityProvider` feature gate is disabled, as in
  [KEP-17401](../17401-dqo-multikueue-provider/README.md).
- Decide whether Workload charging marks a request inadmissible when it matches
  only devices that the provider skips.

## Implementation History

- 2026-09-01: [#14977](https://github.com/kubernetes-sigs/kueue/issues/14977)
  opened.
- 2026-10-28: Design sketch in the issue.
- 2026-11-30: Consumable capacity use case added in the issue.
- 2026-12-03: Initial draft.

## Drawbacks

- Devices that are not tied to one node do not count, so quota can be lower
  than the devices that exist.
- Each flavor needs two providers to follow both node and device capacity.
- The two providers of such a flavor share one failure domain: when either one
  is not synchronized, DQO stops redistributing every resource of the DQO,
  including CPU and memory
  ([Story 6](#story-6-cpu-and-memory-from-nodes-devices-from-resourceslices)).
- Mapping changes need a restart of kueue-controller-manager.
- ResourceSlice churn adds reconciles.

## Examples

These are usage examples, not design alternatives. Each example is a separate
setup, and the objects that its text names already exist. The Kueue
Configuration of each example enables the `DynamicQuotaOrchestration` and
`DQODRACapacityProvider` feature gates.
[CPU and memory from Nodes, devices from ResourceSlices](#cpu-and-memory-from-nodes-devices-from-resourceslices)
also enables `DQOLocalCapacityProvider`, which is alpha and disabled by
default. `KueueDRAIntegration` is beta and enabled by default.

### Track the devices of one flavor

For [Story 2](#story-2-preserve-equal-shares-when-device-capacity-shrinks),
here with unequal shares: the ClusterQueues `team-a` and `team-b` in the
`research` Cohort hold a `nominalQuota` of `10` and `6` for `example.com/gpu`,
and the Cohort holds `0`. They already exist; the YAML adds the mapping, the
flavor, the provider and the DQO.

```yaml
# Kueue Configuration
resources:
  deviceClassMappings:
  - name: example.com/gpu
    deviceClassNames: [gpu.example.com]
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: a100
spec:
  nodeLabels:
    example.com/gpu-type: a100
---
apiVersion: kueue.x-k8s.io/v1alpha1
kind: CapacityProvider
metadata:
  name: gpus
spec:
  controllerName: kueue.x-k8s.io/dra-capacity
  orchestratedFlavors:
  - name: a100
---
apiVersion: kueue.x-k8s.io/v1alpha1
kind: DynamicQuotaOrchestrator
metadata:
  name: research
spec:
  capacityDiscovery:
    providers:
    - name: gpus
  capacityDistribution:
    subtreeRootQuotaRef: {kind: Cohort, name: research}
```

The controller then reports the devices on the healthy nodes:

```yaml
status:
  capacity:
    flavors:
    - name: a100
      resources:
        example.com/gpu: "16"
  conditions:
  - type: CapacitySynchronized
    status: "True"
    reason: Synchronized
    message: "a100: 2 nodes"
```

| Event | Reported `example.com/gpu` | team-a (ratio 10) | team-b (ratio 6) |
|---|---|---|---|
| 2 nodes | 16 | 10 | 6 |
| node `a2` NotReady | 8 | 5 | 3 |
| node `a3` added | 16 | 10 | 6 |

### Shared device pool for several teams

For [Story 1](#story-1-new-devices-sit-idle-until-someone-edits-quota). The
Cohort is the only participant with a non-zero spec value, so DQO gives it all
the device capacity, and the team ClusterQueues borrow from it. The Cohort's
spec value is the fallback before DQO first writes effective quota, so set it
to today's static quota. It reuses the `a100` ResourceFlavor and the `gpus`
CapacityProvider of
[Track the devices of one flavor](#track-the-devices-of-one-flavor), and
replaces its `research` DQO: delete that DQO first, because a CapacityProvider
must feed at most one distributing DQO
(see [Risks and Mitigations](#risks-and-mitigations)).

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Cohort
metadata:
  name: shared-pool
spec:
  resourceGroups:
  - coveredResources: [example.com/gpu]
    flavors:
    - name: a100
      resources:
      - {name: example.com/gpu, nominalQuota: "16"}
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: team-a        # the same for team-b, team-c
spec:
  cohortName: shared-pool
  namespaceSelector: {}
  resourceGroups:
  - coveredResources: [example.com/gpu]
    flavors:
    - name: a100
      resources:
      - {name: example.com/gpu, nominalQuota: "0"}
---
apiVersion: kueue.x-k8s.io/v1alpha1
kind: DynamicQuotaOrchestrator
metadata:
  name: shared-pool
spec:
  capacityDiscovery:
    providers:
    - name: gpus
  capacityDistribution:
    subtreeRootQuotaRef: {kind: Cohort, name: shared-pool}
```

When a node with 8 devices joins, the Cohort's effective quota grows from 16 to
24 as soon as the node is Ready and its driver publishes the devices. Nobody
edits `nominalQuota`.

### Partitionable devices

For [Story 4](#story-4-one-quota-pool-for-whole-and-partitioned-devices). The
driver publishes a counter set with `memory: 80Gi` for each GPU, and a device
for each partition that consumes from it:

```yaml
# Kueue Configuration
resources:
  deviceClassMappings:
  - name: gpu.memory
    deviceClassNames: [gpu.nvidia.com, mig.nvidia.com]
    sources:
    - counter:
        name: memory
        driver: gpu.nvidia.com
        deviceSelector:
          cel:
            expression: "device.driver == 'gpu.nvidia.com'"
```

With ten GPUs on the nodes of the flavor, the provider reports
`gpu.memory: 800Gi`, whether the GPUs are whole, partitioned, or listed with
every possible partition.

### Shared devices

For [Story 5](#story-5-shared-devices-run-several-jobs-each). The numbers are
illustrative: each card publishes `pixel: 3686400`, which fits four 720p
encodes of `921600`.

```yaml
# Kueue Configuration
resources:
  deviceClassMappings:
  - name: example.com/pixel
    deviceClassNames: [transcoder.example.com]
    sources:
    - capacity:
        name: pixel
        driver: transcoder.example.com
        deviceSelector:
          cel:
            expression: "device.driver == 'transcoder.example.com' && device.allowMultipleAllocations == true"
```

With three cards, the provider reports `example.com/pixel: "11059200"`, which
admits twelve 720p encodes. A device-count mapping would admit three.

### CPU and memory from Nodes, devices from ResourceSlices

For [Story 6](#story-6-cpu-and-memory-from-nodes-devices-from-resourceslices). The
`a100` flavor is orchestrated by both providers, and the DQO references both,
with headroom for DaemonSets on the node capacity only:

```yaml
apiVersion: kueue.x-k8s.io/v1alpha1
kind: CapacityProvider
metadata:
  name: nodes
spec:
  controllerName: kueue.x-k8s.io/local-capacity
  orchestratedFlavors:
  - name: a100
---
apiVersion: kueue.x-k8s.io/v1alpha1
kind: CapacityProvider
metadata:
  name: gpus
spec:
  controllerName: kueue.x-k8s.io/dra-capacity
  orchestratedFlavors:
  - name: a100
---
apiVersion: kueue.x-k8s.io/v1alpha1
kind: DynamicQuotaOrchestrator
metadata:
  name: research
spec:
  capacityDiscovery:
    providers:
    - name: nodes
      effectiveCapacityMultiplier: "0.95"
    - name: gpus
  capacityDistribution:
    subtreeRootQuotaRef: {kind: Cohort, name: research}
```

The local-capacity provider reports `cpu`, `memory` and the other allocatable
resources of the nodes, and this provider reports `example.com/gpu`, so
`DynamicQuotaOrchestrator.status.effectiveCapacity` has all of them for `a100`.

### Nodes moving between clusters

For [Story 3](#story-3-quota-lags-behind-device-nodes-moved-between-clusters),
both clusters run the `gpus` CapacityProvider and the `a100` ResourceFlavor of
[Track the devices of one flavor](#track-the-devices-of-one-flavor). When one of
cluster A's two 8-GPU nodes is cordoned, cluster A reports:

```yaml
status:
  capacity:
    flavors:
    - name: a100
      resources:
        example.com/gpu: "8"
  conditions:
  - type: CapacitySynchronized
    status: "True"
    reason: Synchronized
    message: "a100: 1 node; skipped: Unschedulable=8"
```

Once the node joins cluster B and its driver publishes the devices, cluster B
reports `example.com/gpu: "8"` for `a100`, with the message `a100: 1 node`.

### Explaining device shortages

For [Story 7](#story-7-make-device-shortages-easier-to-explain), a `gpus`
CapacityProvider orchestrates `a100` and `h100`. Two `a100` nodes and one
`h100` node count, and two fabric-attached devices are published with
`allNodes`:

```yaml
status:
  capacity:
    flavors:
    - name: a100
      resources:
        example.com/gpu: "16"
    - name: h100
      resources:
        example.com/gpu: "8"
  conditions:
  - type: CapacitySynchronized
    status: "True"
    reason: Synchronized
    message: "a100: 2 nodes; h100: 1 node; skipped: NotNodeLocal=2"
```

Quota follows these totals, and the message shows that the two fabric-attached
devices do not count.

## Future work

### Quota for the idle devices of ProvisioningRequest nodes

ProvisioningRequests bring up nodes of a fixed size, so a request for 2 devices
can get a node with 8, and 6 stay idle. Low-priority jobs could use the idle
devices through a second flavor with the same `nodeLabels`. This KEP does not
support that: the provider counts all devices of the nodes, not the idle ones,
so the second flavor would get quota for devices that high-priority jobs use,
and Kueue could admit work for more devices than the nodes have. It needs quota
that subtracts the devices that other flavors' Workloads use, which is a
[Non-Goal](#non-goals) of this KEP.

## Alternatives

### Extend the local-capacity provider

The local-capacity provider could also read ResourceSlices.

**Reasons for rejecting:** it is a different derivation, with different inputs
and units. A separate controller has its own feature gate and can graduate on
its own.

### Count the devices each flavor's nodes can reach

**Reasons for rejecting:** it overcounts partitioned devices and devices that
are shared between nodes, as shown in [Motivation](#motivation).

### Export the mapping's selector configuration from `pkg/dra`

`pkg/dra` could export the driver, counter or capacity name and
`deviceSelector` of each mapping, and the controller could count devices
itself
([suggested in #14977](https://github.com/kubernetes-sigs/kueue/issues/14977#issuecomment-5516327005)).

**Reasons for rejecting:** the controller would also need the CEL device
matching and the pool validation of `pkg/dra`, so the counting rules would
exist in two places. Sharing the counting with Workload charging keeps them in
one place.

### Approximate partitions in device-count mappings

For a device-count mapping that matches several partitions of one counter set,
the provider could report the largest number of matching partitions that fit
in the counter set together.

**Reasons for deferring:** the result depends on which partitions are allocated
first, so it can promise more devices than the allocator can deliver. A counter
source already gives exact capacity for partitionable devices.

### Report double counting only in the condition message

When a node's resource is counted by both local-capacity and this provider, the
provider could stay `Synchronized` and only mention the problem in the message.

**Reasons for rejecting:** DQO would distribute the double-counted quota, and
workloads would be admitted for devices that do not exist. `Misconfigured`
keeps the last good quota until the configuration is fixed.

### A separate mapping in `spec.parameters`

A configuration object referenced from `spec.parameters` could describe how to
count devices for each provider.

**Reasons for rejecting:** it duplicates `deviceClassMappings`, and capacity
counted with a different mapping than usage is wrong without any visible
signal. `spec.parameters` stays reserved for options such as attributing shared
devices (see [Beta](#beta)).

### External controller only

Leave DRA capacity to external controllers, which DQO already supports.

**Reasons for rejecting:** an external controller cannot see the
`deviceClassMappings` that Kueue charges Workloads with, so it would have to
copy them and the device matching rules of `pkg/dra`.

## Appendix: Dependency support

The design depends on these APIs, controllers and libraries outside Kueue.
Kueue's e2e tests run on Kubernetes 1.35, 1.36 and 1.37.

| Dependency | Needed for | Kubernetes feature gate | Maturity | Implementations |
|---|---|---|---|---|
| DRA partitionable devices (counter sets) | [Story 4](#story-4-one-quota-pool-for-whole-and-partitioned-devices), `counter` sources | `DRAPartitionableDevices` | alpha, off by default, since 1.33; beta, on by default, since 1.36 | The DRA example driver v0.5.0, which Kueue's DRA counter e2e tests run with GPU partitions |
| DRA consumable capacity | [Story 5](#story-5-shared-devices-run-several-jobs-each), `capacity` sources | `DRAConsumableCapacity` | alpha, off by default, since 1.34; beta, on by default, since 1.36 | The DRA example driver v0.5.0, which Kueue's DRA capacity e2e tests run with shared GPUs |
| Extended resources backed by DRA | DeviceClasses that set `extendedResourceName` | `DRAExtendedResource` | alpha since 1.34, beta since 1.36, GA in 1.37 | kube-scheduler |
| Atomic informer relist | DQO's single read of its providers ([Changes to DQO](#changes-to-dqo)) | client-go `AtomicFIFO` | beta, on by default, since client-go 1.36 | client-go v0.37.3, which Kueue uses |

On Kubernetes 1.35, Stories 4 and 5 and extended resources backed by DRA need
these feature gates enabled in the cluster. Other DRA drivers are not verified.
