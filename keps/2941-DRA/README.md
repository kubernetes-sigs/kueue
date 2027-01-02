# KEP-2941: DRA Support in Kueue

<!--
This is the title of your KEP. Keep it short, simple, and descriptive. A good
title can help communicate what the KEP is and should be considered as part of
any review.
-->

<!--
A table of contents is helpful for quickly jumping to sections of a KEP and for
highlighting any additional information provided beyond the standard KEP
template.

Ensure the TOC is wrapped with
  <code>&lt;!-- toc --&rt;&lt;!-- /toc --&rt;</code>
tags, and then generate with `hack/update-toc.sh`.
-->

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Background](#background)
    - [DRA Example](#dra-example)
    - [Workload Example](#workload-example)
    - [Example Driver Cluster Resources](#example-driver-cluster-resources)
      - [ResourceSlices](#resourceslices)
      - [DeviceClasses](#deviceclasses)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories (Optional)](#user-stories-optional)
    - [Story 1](#story-1)
    - [Story 2](#story-2)
    - [Story 3](#story-3)
    - [Story 4](#story-4)
    - [Story 5](#story-5)
    - [Story 6](#story-6)
    - [Story 7](#story-7)
    - [Story 8](#story-8)
    - [Story 9: GPU Pods packed onto a node with too few devices](#story-9-gpu-pods-packed-onto-a-node-with-too-few-devices)
    - [Story 10: A Job waits for 512 devices when it needs eight](#story-10-a-job-waits-for-512-devices-when-it-needs-eight)
  - [Notes/Constraints/Caveats (Optional)](#notesconstraintscaveats-optional)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [The cluster creates a separate claim for every Pod](#the-cluster-creates-a-separate-claim-for-every-pod)
- [Design Details](#design-details)
  - [Configuration API Extension for DRA](#configuration-api-extension-for-dra)
  - [Device Class Resolution and Conflict Prevention](#device-class-resolution-and-conflict-prevention)
    - [Device Class Mapping Uniqueness](#device-class-mapping-uniqueness)
  - [Excluded DeviceClasses](#excluded-deviceclasses)
  - [RBAC Requirements](#rbac-requirements)
  - [CEL Expression Validation](#cel-expression-validation)
    - [Performance Implications](#performance-implications)
  - [Workloads](#workloads)
    - [DRA-Specific Workload Processing](#dra-specific-workload-processing)
    - [Workload Processing Flow](#workload-processing-flow)
    - [Workload Rejection When DRA Is Disabled](#workload-rejection-when-dra-is-disabled)
  - [Extended Resources](#extended-resources)
    - [Configuration](#configuration)
    - [Path Separation](#path-separation)
    - [Processing Flow](#processing-flow)
    - [Same Hardware with Both Paths](#same-hardware-with-both-paths)
    - [DeviceClass Resolution via Field Indexer](#deviceclass-resolution-via-field-indexer)
    - [DeviceClass Lifecycle Scenarios](#deviceclass-lifecycle-scenarios)
    - [Late DeviceClass Creation](#late-deviceclass-creation)
  - [Partitionable Devices](#partitionable-devices)
    - [ResourceSlice Structure](#resourceslice-structure)
    - [User Workload](#user-workload)
    - [Configuration](#configuration-1)
    - [Processing Flow](#processing-flow-1)
    - [Path Interactions](#path-interactions)
    - [Counter Lifecycle Scenarios](#counter-lifecycle-scenarios)
    - [Validation](#validation)
  - [Consumable Capacity](#consumable-capacity)
    - [ResourceSlice Structure](#resourceslice-structure-1)
    - [User Workload](#user-workload-1)
    - [Configuration](#configuration-2)
    - [Processing Flow](#processing-flow-2)
    - [Path Interactions](#path-interactions-1)
    - [Capacity Lifecycle Scenarios](#capacity-lifecycle-scenarios)
    - [Validation](#validation-1)
  - [DRA Device Feasibility](#dra-device-feasibility)
    - [What the check does](#what-the-check-does)
    - [Devices taken in the snapshot](#devices-taken-in-the-snapshot)
    - [Device taints](#device-taints)
    - [Extended resources](#extended-resources-1)
    - [Requeue](#requeue)
    - [Cost](#cost)
      - [Counting](#counting)
      - [Caching](#caching)
      - [Taking](#taking)
    - [The allocator](#the-allocator)
    - [What the check does not decide](#what-the-check-does-not-decide)
    - [Validation](#validation-2)
  - [Architecture Details](#architecture-details)
    - [Queue Manager Extensions](#queue-manager-extensions)
  - [<code>firstAvailable</code> Quota](#firstavailable-quota)
    - [Terminology](#terminology)
    - [How it works](#how-it-works)
    - [What is rejected](#what-is-rejected)
    - [Interaction with other scheduling features](#interaction-with-other-scheduling-features)
    - [Feature gate and version skew](#feature-gate-and-version-skew)
    - [Observability](#observability)
    - [Limitations](#limitations)
      - [The charge lands on one flavor](#the-charge-lands-on-one-flavor)
      - [A reservation is not bound to the claim that gets created](#a-reservation-is-not-bound-to-the-claim-that-gets-created)
  - [Quota for PodGroup claims](#quota-for-podgroup-claims)
    - [API](#api)
    - [Validation](#validation-3)
    - [Handling](#handling)
    - [Interactions](#interactions)
  - [Integration with Admission Fair Sharing](#integration-with-admission-fair-sharing)
  - [MultiKueue Integration](#multikueue-integration)
    - [Prioritized list](#prioritized-list)
  - [Test Plan](#test-plan)
      - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [PodGroup claim tests](#podgroup-claim-tests)
    - [Unit Tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [E2E Test](#e2e-test)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
      - [KueueDRAIntegration](#kueuedraintegration)
      - [KueueDRAIntegrationExtendedResource](#kueuedraintegrationextendedresource)
      - [KueueDRAIntegrationPartitionableDevices](#kueuedraintegrationpartitionabledevices)
      - [KueueDRAIntegrationConsumableCapacity](#kueuedraintegrationconsumablecapacity)
      - [KueueDRADeviceFeasibility](#kueuedradevicefeasibility)
      - [KueueDRAIntegrationDeviceTaints](#kueuedraintegrationdevicetaints)
      - [KueueDRAIntegrationPrioritizedList](#kueuedraintegrationprioritizedlist)
      - [KueueDRAExcludeDeviceClasses](#kueuedraexcludedeviceclasses)
      - [KueueDRAIntegrationSharedClaims](#kueuedraintegrationsharedclaims)
    - [Beta](#beta)
      - [KueueDRAIntegration](#kueuedraintegration-1)
      - [KueueDRAIntegrationExtendedResource](#kueuedraintegrationextendedresource-1)
      - [KueueDRAIntegrationPartitionableDevices](#kueuedraintegrationpartitionabledevices-1)
      - [KueueDRAIntegrationConsumableCapacity](#kueuedraintegrationconsumablecapacity-1)
      - [KueueDRADeviceFeasibility](#kueuedradevicefeasibility-1)
      - [KueueDRAIntegrationDeviceTaints](#kueuedraintegrationdevicetaints-1)
      - [KueueDRAIntegrationPrioritizedList](#kueuedraintegrationprioritizedlist-1)
      - [KueueDRAExcludeDeviceClasses](#kueuedraexcludedeviceclasses-1)
      - [KueueDRAIntegrationSharedClaims](#kueuedraintegrationsharedclaims-1)
    - [GA](#ga)
      - [KueueDRAIntegration](#kueuedraintegration-2)
      - [KueueDRAIntegrationExtendedResource](#kueuedraintegrationextendedresource-2)
      - [KueueDRAIntegrationPartitionableDevices](#kueuedraintegrationpartitionabledevices-2)
      - [KueueDRAIntegrationConsumableCapacity](#kueuedraintegrationconsumablecapacity-2)
      - [KueueDRAIntegrationPrioritizedList](#kueuedraintegrationprioritizedlist-2)
      - [KueueDRADeviceFeasibility](#kueuedradevicefeasibility-2)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Adding the dynamicresources Plugin to the Simulated Filters](#adding-the-dynamicresources-plugin-to-the-simulated-filters)
  - [Charging alternatives that differ in count](#charging-alternatives-that-differ-in-count)
  - [Webhook Rewriting Extended Resources to ResourceClaimTemplates](#webhook-rewriting-extended-resources-to-resourceclaimtemplates)
  - [ResourceClaim By Count](#resourceclaim-by-count)
  - [Using devices in ResourceSlice to Count](#using-devices-in-resourceslice-to-count)
  - [Using a CEL expression](#using-a-cel-expression)
  - [Defining DeviceClass mapping in ClusterQuota](#defining-deviceclass-mapping-in-clusterquota)
  - [Using ResourceFlavor for DeviceClass Mapping](#using-resourceflavor-for-deviceclass-mapping)
  - [Creating a new CRD for device class mapping](#creating-a-new-crd-for-device-class-mapping)
  - [User Annotation as Primary Counter Consumption Mechanism](#user-annotation-as-primary-counter-consumption-mechanism)
  - [Separate counterMappings Struct](#separate-countermappings-struct)
  - [Device-Count Quota with Dual Tracking](#device-count-quota-with-dual-tracking)
  - [Auto-discovery of Counters Without Configuration](#auto-discovery-of-counters-without-configuration)
  - [Skipping every unmapped DeviceClass](#skipping-every-unmapped-deviceclass)
  - [A pass-through entry in deviceClassMappings](#a-pass-through-entry-in-deviceclassmappings)
  - [Mapping companion classes to a resource with a large quota](#mapping-companion-classes-to-a-resource-with-a-large-quota)
- [Appendix](#appendix)
  - [KEP-4816 Prioritized Alternatives in Device Requests](#kep-4816-prioritized-alternatives-in-device-requests)
  - [KEP-5941 Shared Consumable Capacity](#kep-5941-shared-consumable-capacity)
  - [KEP-5963 Device Compatibility Groups](#kep-5963-device-compatibility-groups)
<!-- /toc -->

## Summary

[Dynamic Resource Allocation (DRA)](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/)
is a major effort to improve device support in Kubernetes. It changes how one can request resources in a myriad of ways.

This KEP supports four approaches for DRA integration with Kueue:
1. **ResourceClaimTemplates**: Pods explicitly reference ResourceClaimTemplates that specify device requests.
2. **Extended Resources**: Pods request DRA devices via standard `resources.requests` (e.g., `example.com/gpu: 1`), and kube-scheduler automatically creates ResourceClaims when the DeviceClass has an `extendedResourceName` field set.
3. **Partitionable Devices**: Counter-based quota for devices that can be dynamically
   partitioned (e.g., NVIDIA MIG). Instead of counting devices, Kueue tracks counter
   consumption (e.g., GPU memory) from the `SharedCounters` and `ConsumesCounters` fields
   defined by [KEP-4815](https://github.com/kubernetes/enhancements/issues/4815).
4. **Consumable Capacity**: Capacity-based quota for devices that allow software-level
   sharing. Kueue tracks consumed capacity dimensions such as GPU memory and compute
   cores from the device's `Capacity` field as defined by
   [KEP-5075](https://github.com/kubernetes/enhancements/issues/5075).

## Motivation

Dynamic Resource Allocation (DRA) provides the groundwork for more sophisticated device allocations to Pods.
Quota management is about enforcing rules around the use of resources.
For example, GPUs are resource constrained and a popular request is the ability to enforce fair sharing of GPU
resources.
With these devices, many users want access and sometimes some users want the ability to preempt other users if their
workloads have a higher priority. Kueue provides support for this.

DRA provides a future where users could schedule partitionable GPU devices (MIG) or time slicing. As devices gain a
more robust way to schedule, it is important to walk through how support of DRA will work with Kueue.

### Background

DRA has four APIs that are relevant for a Kueue:

- ResourceClaims
- ResourceClaimTemplates
- DeviceClasses
- ResourceSlices

#### DRA Example

The easiest way to test DRA is to
use [dra example driver repository](https://github.com/kubernetes-sigs/dra-example-driver). Cloning that repo and
running
`make setup-e2e` will create a Kind cluster with the DRA feature gate and install a mock dra driver. This does not use
actual GPUs so it is perfect for a test environment for exploring Kueue and DRA integration.

#### Workload Example

An example workload that uses DRA:

```yaml
---

apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  namespace: gpu-test1
  name: single-gpu
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.example.com
---
apiVersion: batch/v1
kind: Job
metadata:
  namespace: gpu-test1
  name: job0
  labels:
    app: job
    kueue.x-k8s.io/queue-name: user-queue
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: ctr0
        image: ubuntu:22.04
        command: ["bash", "-c"]
        args: ["export; sleep 9999"]
        resources:
          claims:
          - name: gpu
          requests:
            cpu: 1
            memory: "200Mi"
      resourceClaims:
      - name: gpu
        resourceClaimTemplateName: single-gpu
```

#### Example Driver Cluster Resources

The dra-example-driver creates a ResourceSlice for each node and a DeviceClass named `gpu.example.com` for the entire
cluster.

##### ResourceSlices

ResourceSlices are meant for communication between drivers and the control planes. These are not expected to be used for
workloads.

##### DeviceClasses

Each driver creates a device class and every resource claim will reference the device class. The dra-example-driver has
a simple device class named `gpu.example.com`. This will be the way to enforce quota limits.

### Goals

- Users can submit workloads using ResourceClaimTemplates and Kueue can monitor the usage.
- Users can submit workloads using extended resource requests (e.g., `example.com/gpu: 1`) and
  Kueue can account for quota when the DeviceClass has `extendedResourceName` set.
- Admins can enforce the quota for number of devices for a given DeviceClass.
- Admins can enforce counter-based quota for partitionable devices (e.g., GPU memory quota
  instead of device count quota for MIG profiles).
- Admins can enforce capacity-based quota for devices that allow software-level sharing
  (e.g., GPU memory and compute cores quota for time-sliced or fractional GPU devices).
- With `KueueDRADeviceFeasibility` and its dependencies enabled, Kueue does not reserve
  quota for a Workload whose devices no single node can supply, whether the Pod names a
  ResourceClaimTemplate or requests a DRA-backed extended resource.
- Admins can enforce quota for `firstAvailable` requests whose alternatives all ask for the same
  `count` on one logical resource.
- With `KueueDRAExcludeDeviceClasses` enabled, admins can list DeviceClasses that Kueue
  does not charge. A Pod can then take companion devices, such as every RDMA NIC on its
  node with `allocationMode: All`, while Kueue keeps managing quota for its accelerators.

### Non-Goals

- `firstAvailable` alternatives that differ in `count`, map to different logical resources, or
  use a `counter` or `capacity` source. Kueue rejects them; the
  [Beta criteria](#kueuedraintegrationprioritizedlist-1) say what supporting each one takes.
- Quota accounting for DRADeviceTaints is not included: a tainted device is charged like
  any other. The per-node feasibility check honors taints instead, as
  [Device taints](#device-taints) describes.
- Multi-host partitionable devices (e.g., NVLink fabrics spanning multiple nodes) are not
  supported.
- Kubernetes DRA features that change what kube-scheduler computes outside the allocator
  are not modeled. [DRA Device Feasibility](#dra-device-feasibility) lists which, and why.
- Quota accounting stays independent of Topology Aware Scheduling: the two are computed
  separately and neither reads the other's result. The only place they meet is the per-node
  device feasibility check in [DRA Device Feasibility](#dra-device-feasibility), which runs
  inside the TAS assignment.

## Proposal

This proposal extends Kueue to support workloads using DRA APIs for quota management, borrowing and preemptable
scheduling. This includes:

1. Extending the existing Kueue Configuration API with `DeviceClassMappings` to map device classes to logical resource
   names
2. Supporting workloads that use ResourceClaimTemplates (ResourceClaims are not supported in alpha)
3. Supporting workloads that use extended resource requests backed by DRA DeviceClasses,
   named either by the class's `extendedResourceName` or by the implicit name every class
   carries (requires the Kubernetes `DRAExtendedResource` feature gate, stable in k8s 1.37)
4. Allowing admins to define quota for DRA resources in ClusterQueues using the logical resource names from device class
   mappings
5. Implementing validation to prevent device class conflicts and ensure predictable quota behavior
6. Extending `deviceClassMappings` with a `sources` field to support counter-based quota for
   partitionable devices (requires Kubernetes `DRAPartitionableDevices` feature gate, beta in
   K8s 1.36). This builds on CEL expression support which adds ResourceSlice access and
   device matching to Kueue.
7. Supporting capacity-based quota for devices that allow multiple allocations via the
   `capacity` source type on `deviceClassMappings` (requires Kubernetes
   `DRAConsumableCapacity` feature gate, beta in K8s 1.36). Kueue charges the workload's
   `capacity.requests` rounded per the device's `RequestPolicy`.
8. Supporting quota for `firstAvailable` requests whose alternatives ask for the same `count` on
   one logical resource, behind `KueueDRAIntegrationPrioritizedList`.
9. Supporting an `excludeDeviceClassNames` list in the Kueue Configuration, behind
   `KueueDRAExcludeDeviceClasses`. Kueue does not charge requests for the listed DeviceClasses,
   and does not reject them for their allocation mode or a missing mapping
   ([#18171](https://github.com/kubernetes-sigs/kueue/issues/18171)).
10. Charging each [PodGroup claim](#quota-for-podgroup-claims) once, even as individual Pods finish
    ([#14235](https://github.com/kubernetes-sigs/kueue/issues/14235)).

More details are documented in [Design Details](#design-details)

### User Stories (Optional)

#### Story 1

As a Kueue user, I want to use DRA devices for batch workloads in Kubernetes using Kueue

#### Story 2

As an administrator of Kueue with ClusterQueue, I have a DRA driver installed in the cluster. I would like to enforce
queuing, quota management and preemptable workloads for cluster users.

#### Story 3

As a cluster administrator, I want clear validation feedback when I misconfigure device class mappings so I can quickly
identify and fix configuration conflicts before they affect workload scheduling.

#### Story 4

As a Kueue user, I want to request DRA devices using standard resource requests (e.g., `resources.requests: {"example.com/gpu": 1}`)
instead of ResourceClaimTemplates, so my existing workloads can benefit from DRA without modification when the cluster
administrator configures DeviceClasses with `extendedResourceName`.

#### Story 5

As a cluster administrator, I want to enforce GPU memory quota for MIG partitions so that teams
sharing a pool of partitionable GPUs get fair access based on counter consumption, not
just device counts. A team requesting a 1g.10gb MIG profile should consume about 9856Mi of
GPU memory quota, while a team requesting a 7g.80gb profile should consume 80Gi.

#### Story 6

As a user whose job needs one A100 per Pod and does not care how the card is exposed, I want one
claim that asks for a full card or else the whole-card MIG slice, so my Pods run on normal nodes
and on nodes in MIG mode alike.

On a normal node the driver publishes the A100 as a full device. On a node in MIG mode it
publishes the same card as one whole-card slice (`7g.80gb`) under another DeviceClass. The
administrator maps both DeviceClasses to one logical resource and covers both kinds of node with
one flavor:

```yaml
# Kueue Configuration
resources:
  deviceClassMappings:
  - name: example.com/a100
    deviceClassNames: [a100.example.com, a100-mig.example.com]
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: a100
spec:
  nodeLabels:
    example.com/gpu-model: a100   # on normal nodes and on nodes in MIG mode
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: team-a
spec:
  resourceGroups:
  - coveredResources: ["example.com/a100"]
    flavors:
    - name: a100
      resources:
      - name: example.com/a100
        nominalQuota: 8
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: full-card-or-whole-slice
spec:
  spec:
    devices:
      requests:
      - name: gpu
        firstAvailable:
        - name: full
          deviceClassName: a100.example.com
          count: 1
        - name: slice
          deviceClassName: a100-mig.example.com
          count: 1
          selectors:
          - cel:
              expression: 'device.attributes["example.com"].profile == "7g.80gb"'
```

A four-Pod Job using this template is charged 1 per Pod on `example.com/a100`, 4 in total. Each
Pod gets a full card on a normal node or the whole-card slice on a node in MIG mode. Either way it
uses one card, so the charge matches what runs, whatever mix of nodes the Pods land on.

Adding a B300 alternative that the administrator budgets under its own logical resource would make
the request span two logical resources, which Kueue rejects. If the administrator instead maps the
B300 DeviceClass to `example.com/a100`, a B300 is charged as one `example.com/a100`, because the
mapping, not the request, decides which devices share a budget.

#### Story 7

As a cluster administrator, I run training jobs that request GPUs or TPUs as extended
resources, such as `nvidia.com/gpu`, and Kueue manages quota for them. Each Pod also takes
companion devices through ResourceClaimTemplates. GKE DRANET's `all-mrdma` and `all-netdev`
templates take every RDMA NIC or every secondary NIC on the node with `allocationMode: All`.
For multi-node NVLink, the NVIDIA DRA driver's ComputeDomain channel template asks for one
device with `ExactCount`.
I do not want quota for these companion devices. With the DRA integration on, Kueue rejects
these Workloads. It cannot charge `All` requests, and the classes are not mapped. I want to
list these DeviceClasses so that Kueue skips them and admits the Workloads on their
accelerator quota:

```yaml
# Kueue Configuration
featureGates:
  KueueDRAExcludeDeviceClasses: true
resources:
  excludeDeviceClassNames: [mrdma.google.com]
---
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: all-mrdma
spec:
  spec:
    devices:
      requests:
      - name: req-0
        exactly:
          deviceClassName: mrdma.google.com
          allocationMode: All
---
# Pod template of the Job
spec:
  resourceClaims:
  - name: rdma
    resourceClaimTemplateName: all-mrdma
  containers:
  - name: worker
    resources:
      limits:
        nvidia.com/gpu: 8
      claims:
      - name: rdma
```

Kueue charges each Pod 8 `nvidia.com/gpu` and nothing for the `rdma` claim. kube-scheduler
still gives the Pod every RDMA NIC on its node.

#### Story 8

As a batch user, I run Jobs through MultiKueue on three worker clusters. Each worker is in a
different region or cloud provider: one has H200 GPUs, one has B300 GPUs and one has L4 GPUs. I
want to submit one Job that takes one GPU of the model that the worker has, without knowing which
worker runs it.

The administrator maps the three DeviceClasses to one logical resource on the manager. The
manager's ResourceClaimTemplate lists them as `firstAvailable` alternatives with the same `count`:

```yaml
# Kueue Configuration on the manager
resources:
  deviceClassMappings:
  - name: example.com/gpu
    deviceClassNames: [h200.example.com, b300.example.com, l4.example.com]
---
# ResourceClaimTemplate on the manager
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: any-gpu
spec:
  spec:
    devices:
      requests:
      - name: gpu
        firstAvailable:
        - name: h200
          deviceClassName: h200.example.com
          count: 1
        - name: b300
          deviceClassName: b300.example.com
          count: 1
        - name: l4
          deviceClassName: l4.example.com
          count: 1
```

The manager charges 1 `example.com/gpu` per Pod. Each worker reads its own ResourceClaimTemplate
named `any-gpu`, and the administrator picks one of two setups for the workers:

- **The same template on every worker.** Each worker gets a copy of the manager's template and
  mapping. Each worker needs all three DeviceClasses, even the two with no devices on that worker.
  The worker's kube-scheduler picks the alternative that the worker's devices satisfy.
- **One template per worker.** Each worker has an `any-gpu` template with one `exactly` request for
  its own DeviceClass, and a mapping of that DeviceClass to `example.com/gpu` with no `sources`, as
  on the manager. Each worker needs only its own DeviceClass. Kueue does not compare the templates,
  so the administrator keeps the `count` and the logical resource of each worker's template equal
  to the manager's. Otherwise the manager and the worker charge different amounts.

```yaml
# ResourceClaimTemplate on the B300 worker, in the second setup
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: any-gpu
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: b300.example.com
          count: 1
```

In both setups, a four-Pod Job is charged 4 `example.com/gpu` on the manager and on the worker that
admits it. All three models share one logical resource, so Kueue charges an L4 the same as an
H200. For a separate budget per model, the administrator maps each DeviceClass to its own logical
resource, and Kueue then rejects a `firstAvailable` request that spans them.

#### Story 9: GPU Pods packed onto a node with too few devices

As a user, I run an 8-Pod training Job with one GPU per Pod on nodes that have 4 GPUs each.
My ClusterQueue has quota for 8 GPUs. I want Kueue to place 4 Pods on each of two nodes, not
all 8 on one node where only 4 can run. When a higher-priority Job needs those GPUs, I want
Kueue to preempt only as many Workloads as free them.

```yaml
# Pod template of the Job, with parallelism: 8
metadata:
  annotations:
    kueue.x-k8s.io/podset-preferred-topology: kubernetes.io/hostname
spec:
  resourceClaims:
  - name: gpu
    resourceClaimTemplateName: one-gpu
```

This story is for `KueueDRADeviceFeasibility`.

#### Story 10: A Job waits for 512 devices when it needs eight

A training Job runs 64 Pods. They all use one claim for eight devices.
The Job declares the same entry on its PodGroup and Pod template.

```yaml
apiVersion: batch/v1
kind: Job
spec:
  parallelism: 64
  completions: 64
  scheduling:
    resourceClaims:
    - name: pool
      resourceClaimTemplateName: eight-devices
  template:
    spec:
      resourceClaims:
      - name: pool
        resourceClaimTemplateName: eight-devices
```

Currently Kueue counts the template once per Pod.
With [PodGroup claim accounting](#quota-for-podgroup-claims) enabled, the Job
should fit its device quota when eight devices are available.
Finishing one Pod should not release a fraction of the shared claim.

### Notes/Constraints/Caveats (Optional)

- The `ResourceClaims` and `ResourceClaimTemplates` APIs for DRA in k8s are immutable.
- ResourceClaims are not supported in alpha - workloads must use ResourceClaimTemplates.
  Direct ResourceClaim references will result in inadmissible workloads.
- Device class uniqueness is enforced. Each device class can only map to one resource name to prevent quota ambiguity. Counter-based mappings relax this when counter names differ, and capacity-based mappings when capacity names differ.
- A counter mapping and a capacity mapping cannot share a quota resource name or a DeviceClass.
  A counter charges what the device consumes and a capacity source charges what the request
  asks for, so one quota resource fed by both would mix two charging models.
- Configuration-based approach - device class mappings are configured through the Kueue Configuration API
- Quota accounting is independent of Kueue's Topology Aware Scheduling feature. The only
  place the two meet is the per-node device check in
  [DRA Device Feasibility](#dra-device-feasibility).
- DRA resource preprocessing is not scoped by ResourceFlavor node constraints. Counter
  charges and device matching are computed globally before flavor assignment.
- AdminAccess requests are skipped in quota counting (zero charge) since they provide
  shared read-only access to already-allocated devices. `firstAvailable` quota under source-less
  mappings is supported behind `KueueDRAIntegrationPrioritizedList`.
  DRADeviceTaints does not change quota; see [Device taints](#device-taints).
- Requests with `allocationMode: All` are rejected, because Kueue cannot know the device
  count before a node is picked. AdminAccess requests and requests for a DeviceClass in
  `excludeDeviceClassNames` are neither charged nor rejected. See
  [Excluded DeviceClasses](#excluded-deviceclasses).
- **Single-node partitionable devices (e.g., MIG) are supported** via counter-based
  quota. See [Partitionable Devices](#partitionable-devices). Multi-host partitionable
  devices are not supported.
- **Extended Resources** covers a DeviceClass named by its `spec.extendedResourceName` or
  by the implicit name every class carries. This depends on the Kubernetes
  `DRAExtendedResource` feature gate (stable in k8s 1.37).
  When enabled, kube-scheduler automatically creates ResourceClaims for pods requesting extended resources.
  Extended resources support in Kueue is gated behind the `KueueDRAIntegrationExtendedResource` feature gate.
- **GPU time-slicing and MPS via extended resources are not supported in Alpha.**
  Time-slicing and MPS sharing modes require opaque parameters on the DeviceClass
  (e.g., `GpuConfig` with `sharing.strategy: TimeSlicing`). When kube-scheduler creates
  ResourceClaims from extended resource requests, correct quota accounting for shared
  devices requires [consumable capacity](https://github.com/kubernetes/enhancements/issues/5075)
  integration with both the DRA driver and Kueue. MPS additionally requires
  [KEP-5691 (Restricted Sharing)](https://github.com/kubernetes/enhancements/issues/5691)
  to restrict sharing to the same namespace. These stay out of scope until the upstream
  dependencies are available, tracked in
  [#15550](https://github.com/kubernetes-sigs/kueue/issues/15550).
  With structured parameters, GPU sharing is supported via ResourceClaimTemplates where
  containers within the same pod share a GPU. Cross-pod sharing via direct ResourceClaims
  is not supported.
- **Kueue does not validate DeviceClass existence at config load time.** Admins should
  create DeviceClasses before submitting workloads but strict ordering is not enforced.
  Except on a MultiKueue manager, a workload whose ResourceClaimTemplate names a missing
  DeviceClass is not admitted. Kueue re-evaluates a pending workload when a DeviceClass is
  created or deleted.

- **When a DeviceClass is referenced by both `deviceClassMappings` and has an
  `extendedResourceName`, Kueue unifies quota** using the `deviceClassMappings` logical
  name as the quota key for both paths, preventing over-allocation.

- CEL selectors in ResourceClaimTemplates are validated against cluster devices (ResourceSlices) at quota reservation
  time on a best-effort basis. Workloads with CEL selectors that match fewer devices than requested are rejected
  to prevent quota leaks. [How it works](#how-it-works) says when Kueue checks a
  `firstAvailable` request.
  This validation uses the upstream DRA CEL compiler from [`k8s.io/dynamic-resource-allocation/cel`](https://github.com/kubernetes/dynamic-resource-allocation/tree/master/cel).
  On the other hand, devices can be allocated between Kueue's check and scheduling, and new ResourceSlices published after
  validation can make previously-unsatisfiable workloads satisfiable.
  `WaitForPodsReady` serves as the safety net for cases where the validation state
  diverges from actual device availability at scheduling time.
  When a request falls short, the check tries other device choices for the claim. Kueue
  retries a Workload that still falls short with backoff. If the search reaches its limit,
  Kueue lets the claim through, because kube-scheduler still decides per node.
  For MultiKueue manager behavior, see [MultiKueue Integration](#multikueue-integration).

- The CEL device check asks whether the cluster has enough devices that match the selectors,
  not whether they are free. It ignores allocations, so preemption does not change its result.
  It runs in the workload controller for a pending Workload, not in the scheduling cycle,
  because it lists ResourceSlices and evaluates CEL for each device. Until the Workload is
  admitted, Kueue keeps its charge only in memory. Kueue records a rejection in the
  `QuotaReserved` and `Requeued` conditions.

### Risks and Mitigations

**Silent quota bypass when DRA is disabled**: When the `DynamicResourceAllocation` feature
gate is disabled, DRA workloads are admitted without any device resource accounting, allowing
unlimited GPU consumption outside Kueue's control. The `KueueDRARejectWorkloadsWhenDRADisabled` feature gate
(default: enabled, Beta) mitigates this by rejecting DRA workloads when the DRA feature is off.
See [Workload Rejection When DRA Is Disabled](#workload-rejection-when-dra-is-disabled).

With `firstAvailable`, Kueue reserves quota before kube-scheduler selects an alternative. The
mitigation approach is documented here:
1. Kueue admits only requests whose alternatives ask for the same `count` on one logical resource,
   so the charge equals whichever alternative runs. Everything else is rejected; see
   [What is rejected](#what-is-rejected).
2. AdminAccess requests are skipped in quota counting. This feature can only be enabled in
   admin namespaces (gated by the `resource.kubernetes.io/admin-access` label), and provides
   shared read-only access to already-allocated devices. Charging quota would double-count the
   device. This matches the Kubernetes scheduler which excludes AdminAccess from `allocatedDevices`.
3. Requests with allocation mode `All` are rejected, because the device count is not known
   before a node is picked. Requests on a DeviceClass in `excludeDeviceClassNames` are not
   charged, so Kueue admits them. See [Excluded DeviceClasses](#excluded-deviceclasses).
4. For Extended Resources: if a DeviceClass is created or updated between Kueue admitting a
   workload and kube-scheduler scheduling it, the two components may pick different DeviceClasses
   for the same `extendedResourceName` (a TOCTOU gap). This can happen during valid operational
   scenarios. KEP-5004 documents a transition pattern where two DeviceClasses temporarily
   coexist (create new class, then clear old mapping), and the scheduler picks the newer one.
   There are two failure modes:
   - **Scheduling failure**: the scheduler cannot allocate devices. `waitForPodsReady` catches
     this by timing out the Pending pod and evicting/re-queuing the workload.
     Users deploying DRA with Kueue should enable `waitForPodsReady`.
   - **Quota drift**: the scheduler allocates from a different DeviceClass than Kueue charged
     quota against, but the pod runs successfully. `waitForPodsReady` does not catch this.
     Since the extended resources path resolves the quota key from the selected DeviceClass,
     the mapped logical name when that class is in `deviceClassMappings` and the
     `extendedResourceName` otherwise, a class switch drifts the quota key itself whenever the
     two classes map to different logical resources, and not only the physical device behind a
     stable key.
   To mitigate:
   - Kueue uses a controller-runtime field indexer on `DeviceClass` by `spec.extendedResourceName`
     to resolve DeviceClasses deterministically.
   - Per KEP-5004, admins should ensure one `extendedResourceName` maps to at most one
     DeviceClass.
   - On a DeviceClass change, only pending Workloads (`QuotaReserved=False`) are requeued.
     Workloads that have already reserved quota keep their admission-time charge and are
     not revisited, because dropping an existing reservation to re-admit would need the
     DeviceClass the scheduler actually allocated from, which the workload controller
     does not watch today.
   - TAS + DRA is the longer-term path to closing this admission-scheduling gap.
     [DRA Device Feasibility](#dra-device-feasibility) closes the part where no node can
     satisfy the claims at all; a device that disappears between admission and scheduling
     is still not covered.

**Consumable capacity under-charge on exclusive devices**: if the `deviceSelector` matches
devices without `AllowMultipleAllocations`, the scheduler consumes the entire device while
Kueue charges only the partial `capacity.requests` amount. This is specific to capacity
sources because the charge comes from the workload's request, not the device (counter
sources charge from the device's `consumesCounters` and do not have this issue).
Mitigation: include `device.allowMultipleAllocations == true` in the `deviceSelector`.
The general admission-scheduling timing gap applies equally to all DRA source types.
`waitForPodsReady` catches scheduling failures and evicts the workload so quota is
released.

**Excluded classes escape quota**: Kueue does not charge ResourceClaimTemplate requests for a
DeviceClass in `excludeDeviceClassNames`, or requests for an extended resource it backs. If an
admin lists a GPU class by mistake, its devices escape quota. A listed class that backs an
extended resource through `extendedResourceName` also stops the containers' requests for that
name being charged on every node, including nodes where a device plugin serves it.
Mitigation: the list is opt-in and takes exact names, not prefixes. Validation rejects a class
that is also in `deviceClassMappings`. The user documentation says to list only companion
devices that need no quota, and to check a class's `extendedResourceName` before listing it.

#### The cluster creates a separate claim for every Pod

A Job can retain the sharing declaration even when Kubernetes ignores it.
Charging eight devices while three Pods each receive eight would let one tenant
consume 24 devices and delay other tenants.
Before enabling shared accounting, the administrator must verify that Kubernetes
and each participating workload controller honor `DRAWorkloadResourceClaims`.
Use a test workload to check that all Pods reference the same PodGroup-owned claim.
Leave the feature disabled on clusters with mixed support.
Replacing a template between reservation and claim creation is a separate risk
tracked in [#13842](https://github.com/kubernetes-sigs/kueue/issues/13842).

Kueue can release quota before the devices in a shared claim become available.
On Kubernetes 1.38, the [Job controller](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/controller/job/job_scheduling_manager.go#L140-L147)
deletes the PodGroup on suspension. A completed Job can retain its PodGroup
until the Job is deleted. The [ResourceClaim controller](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/controller/resourceclaim/controller.go#L1531-L1580)
keeps the reservation for that PodGroup while it exists.
On [Kubernetes 1.37](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/controller/job/job_scheduling_manager.go#L121-L159),
the PodGroup also survives suspension, so an evicted Job can retain devices.
In either case, the next admitted Job may have to wait for those devices.

## Design Details

Feature gates controlling DRA support in Kueue:
- `KueueDRAIntegration` (Beta, default on since v0.18): gates ResourceClaimTemplate-based
  DRA quota accounting. Uses `deviceClassMappings` for DeviceClass-to-quota-resource mapping.
- `KueueDRAIntegrationExtendedResource` (Alpha): gates extended resources support, including
  DeviceClass auto-discovery via `extendedResourceName`. Requires `KueueDRAIntegration`.
- `KueueDRAIntegrationPartitionableDevices` (Alpha): gates counter-based quota for
  partitionable devices. Enables the `counter` source type on `deviceClassMappings` entries.
  Requires `KueueDRAIntegration`. Also requires the Kubernetes `DRAPartitionableDevices`
  feature gate (beta in K8s 1.36).
- `KueueDRAIntegrationConsumableCapacity` (Beta, default on since v0.21): gates capacity-based quota for devices
  that allow multiple allocations. Enables the `capacity` source type on
  `deviceClassMappings` entries. Requires `KueueDRAIntegration`. Also requires the
  Kubernetes `DRAConsumableCapacity` feature gate (beta in K8s 1.36).
- `KueueDRAIntegrationPrioritizedList` (Beta, default on since v0.21): gates quota accounting for
  `firstAvailable` requests whose alternatives ask for the same `count` on one logical resource.
  Requires `KueueDRAIntegration`. Also requires the Kubernetes `DRAPrioritizedList` feature gate
  (on by default since K8s 1.34). Other `firstAvailable` requests are rejected.
- `KueueDRARejectWorkloadsWhenDRADisabled` (Beta, default on since v0.18): rejects workloads
  that use DRA resources (ResourceClaimTemplates or ResourceClaims) when `KueueDRAIntegration`
  is disabled. Without this gate, DRA workloads submitted while `KueueDRAIntegration` is off
  are silently admitted with zero device resource usage, bypassing quota enforcement entirely.
  See [Workload Rejection When DRA Is Disabled](#workload-rejection-when-dra-is-disabled).
- `KueueDRADeviceFeasibility` (Alpha): gates per-node device availability checking before
  admission, so a Workload using ResourceClaimTemplates is not admitted when no node can
  satisfy its claims. Requires `KueueDRAIntegration`, `TopologyAwareScheduling` and
  `TASNodeFeasibilityForAllLevels`.
  See [DRA Device Feasibility](#dra-device-feasibility).
- `KueueDRAIntegrationDeviceTaints` (Alpha): gates device taints and tolerations in the
  per-node device check, for taints published in ResourceSlices and taints applied by
  DeviceTaintRules. Requires `KueueDRADeviceFeasibility`.
  See [Device taints](#device-taints).
- `KueueDRAIntegrationSharedClaims` (Alpha, disabled by default) requires `KueueDRAIntegration`.
  It enables shared accounting for new reservations. Existing reservations retain
  their accounting mode until quota release.
  See [Quota for PodGroup claims](#quota-for-podgroup-claims).

The following sections will explain the design in detail.

### Configuration API Extension for DRA

DRA device class mappings are configured through the existing Kueue Configuration API rather than a standalone CRD.
This approach provides a centralized configuration mechanism and avoids the complexity of managing additional CRDs.

```golang
// Resources struct in the Configuration API
type Resources struct {
    // DeviceClassMappings defines mappings from device classes to logical resources
    // for Dynamic Resource Allocation support.
    // +optional
    DeviceClassMappings []DeviceClassMapping `json:"deviceClassMappings,omitempty"`
}

// DeviceClassMapping holds device class to logical resource mappings
// for Dynamic Resource Allocation support.
type DeviceClassMapping struct {
    // Name is referenced in ClusterQueue.nominalQuota and Workload status.
    // Must be a valid fully qualified name consisting of an optional DNS subdomain prefix
    // followed by a slash and a DNS label, or just a DNS label.
    // DNS labels consist of lower-case alphanumeric characters or hyphens,
    // and must start and end with an alphanumeric character.
    // DNS subdomain prefixes follow the same rules as DNS labels but can contain periods.
    // The total length must not exceed 253 characters.
    Name corev1.ResourceName `json:"name"`

    // DeviceClassNames enumerates the DeviceClasses represented by this resource name.
    // Each device class name must be a valid qualified name consisting of an optional DNS subdomain prefix
    // followed by a slash and a DNS label, or just a DNS label.
    // DNS labels consist of lower-case alphanumeric characters or hyphens,
    // and must start and end with an alphanumeric character.
    // DNS subdomain prefixes follow the same rules as DNS labels but can contain periods.
    // The total length of each name must not exceed 253 characters.
    DeviceClassNames []corev1.ResourceName `json:"deviceClassNames"`
}
```

The cluster admin defines the mappings from device classes to logical resource names, which can then be used to
define quotas in ClusterQueues.

**Configuration Example:**
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kueue-controller-manager-config
  namespace: kueue-system
data:
  config.yaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    namespace: kueue-system
    manageJobsWithoutQueueName: false
    resources:
      deviceClassMappings:
      - name: whole-gpus
        deviceClassNames:
        - gpu.example.com
      - name: shared-gpus
        deviceClassNames:
        - ts-shard-gpus.example.com
        - sp-shared-gpus.example.com
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: "default-gpu-flavor"
spec:
  # No changed needed here
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: "gpus-cluster-queue"
spec:
  resourceGroups:
  - coveredResources: ["cpu", "memory", "whole-gpus", "shared-gpus"]
    flavors:
    - name: "default-gpu-flavor"
      resources:
      - name: "cpu"
        nominalQuota: 9
      - name: "memory"
        nominalQuota: "1200Mi"
      - name: 'whole-gpus'
        nominalQuota: 2
      - name: 'shared-gpus'
        nominalQuota: 2
```

The above ClusterQueue is an example configuration of a queue, with half quota configured for single allocation of
example
GPUs, and half quota configured for GPUs that are shared by workloads. Similarly, when KueueDRAIntegrationPartitionableDevices feature
is supported in kubernetes, GPUs partitions can be represented by a single device class.

### Device Class Resolution and Conflict Prevention

#### Device Class Mapping Uniqueness

To ensure predictable and deterministic quota enforcement, Kueue enforces strict uniqueness constraints on device class
mappings. Each device class can only map to one resource name across all device class mappings in the configuration,
unless every mapping that names it has counter sources with distinct counter names, or every mapping has capacity
sources with distinct capacity names (see the note below).

Kueue prevents ambiguous configurations through validation at configuration load time. The following configuration
would be rejected:

```yaml
# INVALID - This configuration will be rejected during validation
apiVersion: v1
kind: ConfigMap
metadata:
  name: kueue-controller-manager-config
  namespace: kueue-system
data:
  config.yaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    resources:
      deviceClassMappings:
      - name: whole-gpus
        deviceClassNames:
        - gpus.example.com          # Appears here
      - name: fast-gpus
        deviceClassNames:
        - gpus.example.com          # ERROR: Duplicate device class name
```

Example of valid configuration:
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kueue-controller-manager-config
  namespace: kueue-system
data:
  config.yaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    resources:
      deviceClassMappings:
      - name: whole-gpus
        deviceClassNames:
        - whole-gpus.example.com     # Unique device class
      - name: fast-gpus
        deviceClassNames:
        - fast-gpus.example.com      # Different device class
```

This validation approach eliminates ambiguity at configuration time rather than requiring
complex runtime resolution logic, ensuring predictable and efficient workload admission.

**Note**: A single mapping can have multiple capacity sources that sum into one quota
resource, which does not violate this constraint. Tracking independent capacity
dimensions as separate quota resources (same DeviceClass, different resource names)
works when the capacity names differ, as it does for counter-based mappings with
distinct counter names.

### Excluded DeviceClasses

Some DeviceClasses name companion devices that admins do not budget, such as the RDMA NICs
on a node or an NVIDIA ComputeDomain channel. The accelerators in the same Pod are requested
and charged another way, for example as `nvidia.com/gpu`. Kueue rejects such Workloads today
([#18171](https://github.com/kubernetes-sigs/kueue/issues/18171)):

- GKE DRANET's `all-mrdma` and `all-netdev` templates use `allocationMode: All`, which Kueue
  rejects even for a mapped class.
- The ComputeDomain channel template asks for one device with `ExactCount`, so it fails only
  because its class is not mapped. Mapping the class to a resource with a large `nominalQuota`
  works around this today, but that quota has no meaning.

With `KueueDRAExcludeDeviceClasses` enabled, admins list these classes in the Kueue
Configuration:

```golang
type Resources struct {
    // ...

    // ExcludeDeviceClassNames lists DeviceClasses that Kueue does not charge quota for.
    // Kueue does not reject a request for a listed class because of its allocation mode
    // or a missing mapping.
    // A DeviceClass listed here must not appear in DeviceClassMappings.
    // At most 16 names.
    // Requires the KueueDRAExcludeDeviceClasses feature gate.
    // +optional
    ExcludeDeviceClassNames []corev1.ResourceName `json:"excludeDeviceClassNames,omitempty"`
}
```

```yaml
resources:
  excludeDeviceClassNames:
  - mrdma.google.com
  - netdev.google.com
  - compute-domain-default-channel.nvidia.com
```

For an `exactly` request on a listed class, Kueue:

- charges no quota, whatever its allocation mode
- does not reject it for its allocation mode or for a missing mapping
- skips the CEL device availability check against `ResourceSlices`
- still compiles its CEL selectors, so a syntax error is reported before admission

Other requests in the same ResourceClaimTemplate are processed as before.

A `firstAvailable` request whose alternatives all name listed classes is skipped the same way,
whether or not `KueueDRAIntegrationPrioritizedList` is enabled, since Kueue charges nothing for
it. Any other `firstAvailable` request follows [`firstAvailable` Quota](#firstavailable-quota),
where a listed class counts as unmapped. So a request that mixes listed and other classes is
rejected, because its charge would depend on which alternative kube-scheduler allocates.

Validation at startup rejects:

- a class that is both listed and in `deviceClassMappings`
- more than 16 names
- a duplicate or invalid name, using the same name rules as `deviceClassNames`
- a non-empty list while `KueueDRAExcludeDeviceClasses` is disabled

So while the list is set, turning the gate off fails startup. A downgrade to a Kueue version
without the field fails startup too, because the Configuration is decoded strictly and that
version does not know the gate. The administrator removes the list first, and for a downgrade
the gate entry too.

Workloads that already reserved quota keep the usage recorded in `status.admission`. So a change
to the list only affects Workloads that reserve quota after Kueue restarts with it.

Interactions:

- **Extended resources**: with `KueueDRAIntegrationExtendedResource` enabled, a request for
  an extended resource that a listed class backs through `extendedResourceName` is not
  charged either. Kueue drops the containers' requests for it from the Workload's quota
  requests, as it does when it charges a mapped class instead. Also as for a mapped class, a
  Pod overhead under that name and the output of a resource transformation that reads it are
  still charged. Kueue decides this per resource name, not per node, so the request is not
  charged on a node where a device plugin advertises the same name either. With that
  gate disabled, Kueue does not know the resource is DRA-backed and charges it under its own
  name, as it does today.
- **DRA Device Feasibility**: with `KueueDRADeviceFeasibility` on, the per-node check for
  ClusterQueues with a TAS flavor still simulates the claims on listed classes. So TAS
  picks nodes with those devices free, and places no more `All` Pods on a node than its
  devices can take. Two cases leave a gap (see
  [What the check does not decide](#what-the-check-does-not-decide)):
  - the Topology does not declare `kubernetes.io/hostname`. An admitted Workload then takes
    no devices until its Pods bind, so another Workload can be placed on that node
  - the ClusterQueue uses the scheduler library's assignment planner, which
    `SchedulerLibraryDeepIntegration` allows. The check does not run

  In those cases, and without the check, a Pod with an `All` claim on a listed class should
  fill its node. Otherwise TAS can admit several onto one node, only the first gets the
  devices, and the rest stay Pending while holding quota.
- **MultiKueue**: the manager charges quota too, so the manager and the workers need the
  same list. If the manager lists a class that a worker does not, that worker can reject its
  copy. The manager's admission check then stays Pending without a reason, unless another
  worker admits the Workload. For extended resources, the listed DeviceClass must also exist
  on the manager.
- **DRA disabled**: unchanged. The list only applies when `KueueDRAIntegration` is enabled.
  [Workload Rejection When DRA Is Disabled](#workload-rejection-when-dra-is-disabled) works
  as before.
- **ProvisioningRequest**: unchanged. The ProvisioningRequest gets the Pod template with its
  claims, listed classes included.
- **ConcurrentAdmission**: unchanged. No flavor is charged for a listed request.
- **WaitForPodsReady**: unchanged. A Pod waiting for a listed device counts against the
  timeout like any other Pending Pod.
- **Preemption and fair sharing**: unchanged. Listed requests add no usage, so they do not
  change preemption or fair sharing decisions.
- **Direct ResourceClaims**: unchanged. A direct ResourceClaim reference is rejected, listed
  class or not.

### RBAC Requirements

DRA support requires additional RBAC permissions for the Kueue controller to access DRA resources:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kueue-controller-role
rules:
# ... existing permissions ...

# DRA-specific permissions
- apiGroups: ["resource.k8s.io"]
  resources: ["resourceclaims"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["resource.k8s.io"]
  resources: ["resourceclaimtemplates"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["resource.k8s.io"]
  resources: ["resourceslices", "deviceclasses"]
  verbs: ["get", "list", "watch"]
```

**Required Permissions:**
- `resourceclaims`: Read access to validate ResourceClaim references (though not supported for quota)
- `resourceclaimtemplates`: Read access to process ResourceClaimTemplates and extract device class information
- `resourceslices`: Read access to list cluster devices for CEL selector validation and `consumesCounters` reading.
  Kueue only reads device attributes for CEL matching and counter values for quota.
- `deviceclasses`: Read access to resolve DeviceClass selectors for device pre-filtering during CEL evaluation

**Security Considerations:**
- Kueue only requires read permissions - no create, update, or delete access to DRA resources
- Permissions are cluster-scoped to allow processing workloads across all namespaces
- No elevated privileges required beyond standard Kueue controller permissions

### CEL Expression Validation

ResourceClaimTemplates may include CEL (Common Expression Language) selectors that constrain which devices
can satisfy a request. Kueue validates these CEL selectors before admitting a workload to prevent quota from
being consumed by workloads whose pods can never be scheduled.

The validation has two stages:

1. **CEL Compilation**: Each CEL expression in the request's selectors is compiled using the upstream DRA CEL
   compiler ([`k8s.io/dynamic-resource-allocation/cel`](https://github.com/kubernetes/dynamic-resource-allocation/tree/master/cel)). This catches syntax errors, type errors, and other
   compilation issues before quota reservation.

2. **CEL Evaluation Against Cluster Devices**: Kueue lists all ResourceSlices in the cluster and evaluates
   the compiled CEL selectors against actual devices. For each request:
   - The DeviceClass is resolved and its selectors are compiled to pre-filter devices by class, avoiding
     CEL evaluation against unrelated devices (e.g., NICs when requesting GPUs).
   - The request's CEL selectors are evaluated against matching devices.
   - If fewer devices match than the requested count, the workload is marked inadmissible with a descriptive
     error indicating that no matching devices exist in the cluster, preventing quota consumption for
     unsatisfiable requests. The `QuotaReserved` condition message clearly distinguishes between device-based inadmissibility
     (e.g., "insufficient matching devices for CEL selector") and quota-based inadmissibility so that users
     know whether they need to adjust their CEL selectors / request admin hardware changes, or wait for
     quota to become available. For how a MultiKueue manager handles Stage 2, see
     [MultiKueue Integration](#multikueue-integration).

**Example**: A ResourceClaimTemplate requesting 2 GPUs with `device.capacity["gpu.example.com"].memory.compareTo(quantity("80Gi")) >= 0`
will be checked against actual devices in the cluster. If only 1 device matches, the workload is rejected
before consuming quota.

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: large-gpu
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.example.com
          count: 2
          selectors:
          - cel:
              expression: 'device.capacity["gpu.example.com"].memory.compareTo(quantity("80Gi")) >= 0'
```

**Dependencies**: This feature imports [`k8s.io/dynamic-resource-allocation/cel`](https://github.com/kubernetes/dynamic-resource-allocation/tree/master/cel) for CEL compilation and
evaluation. This package provides the same CEL environment used by the Kubernetes scheduler for DRA device
matching.

#### Performance Implications

In clusters with large number of ResourceSlices, it may be necessary to index the slices based on DeviceNames.
This work will be deferred to beta.

Its not entirely clear if this is a performance bottleneck at this time due to the number of ResourceSlices being small.

When a request falls short, the CEL device check tries other device choices for the claim, up to
1,000,000 device visits. It runs in the workload controller, never in the scheduling cycle.

### Workloads

#### DRA-Specific Workload Processing

DRA workloads require special handling to ensure proper resource validation and quota enforcement. Unlike standard
workloads that are processed immediately in event handlers, DRA workloads are processed in the controller's Reconcile
loop to enable proper error handling and retry logic.


1. Event Handler Behavior: When a DRA workload is created or updated, the event handlers detect the presence of
   ResourceClaimTemplates or ResourceClaims and if feature gate is enabled, skip normal queue operations, deferring
   processing to the Reconcile loop.
2. Reconcile Loop Processing: The Reconcile method handles all DRA-specific logic including:
   - Feature gate validation
   - ResourceClaim vs ResourceClaimTemplate support validation
   - Device class mapping resolution
   - Resource preprocessing and queue admission
3. Error Handling: DRA processing errors are properly handled with exponential backoff retry logic.

#### Workload Processing Flow

When a user submits a workload and DynamicResourceAllocation feature gate is enabled, Kueue processes it as follows:
1. DRA Detection: Kueue detects DRA workloads by checking for ResourceClaimTemplates or ResourceClaims in
   podSpec.resourceClaims.
2. Feature Gate Validation: Verify that the DynamicResourceAllocation feature gate is enabled. If disabled, continue
   with legacy behavior.
3. ResourceClaim Support Validation: Check if the workload uses ResourceClaims (not supported in alpha) or
   ResourceClaimTemplates (supported):
   - ResourceClaims: Mark workload as inadmissible with an error message
   - ResourceClaimTemplates: Continue processing
4. Device Class Resolution: For each ResourceClaimTemplate:
   - Read the ResourceClaimTemplate from the same namespace as the workload
   - Extract deviceClassName from each request in the template spec
   - Look up the corresponding resource name using the device class mappings from the Configuration API
   - Reject workloads that name a DeviceClass, in a request or in any `firstAvailable` alternative, that
     does not exist. kube-scheduler fails the whole claim in this case. The MultiKueue manager skips this
     check, as it skips the CEL device check.
5. CEL Selector Validation: For requests with CEL selectors:
   - Compile CEL expressions and reject workloads with invalid syntax
   - Evaluate CEL selectors against actual devices from ResourceSlices, pre-filtering by DeviceClass
     (see [MultiKueue Integration](#multikueue-integration) for MultiKueue manager behavior)
   - Reject workloads where fewer devices match than requested count
6. Resource Preprocessing:
   - Calculate total device count per device class across all containers and init containers
   - Map device classes to resource names using the configuration
   - Generate preprocessed resource requests for queue admission
7. Queue Reservation: Add the workload to the queue with preprocessed DRA resources.
8. Status Update: Once the quota is reserved, the workload status reflects the assigned flavors and resource usage, including DRA resources.

Note: The flow above applies to the ResourceClaimTemplate path (`DynamicResourceAllocation` gate).
When the `KueueDRAIntegrationExtendedResource` gate is also enabled, workloads with extended resources in
`resources.requests` follow a separate resolution path through the ExtendedResourceCache.
See [Extended Resources](#extended-resources) for details. Both paths can be active simultaneously
for workloads that use both ResourceClaimTemplates and extended resources.

#### Workload Rejection When DRA Is Disabled

When the `DynamicResourceAllocation` feature gate is disabled, the DRA processing pipeline
is skipped entirely. Without additional safeguards, workloads that reference
ResourceClaimTemplates or ResourceClaims are silently admitted based on CPU/memory only,
with zero device resource usage recorded. This allows unlimited DRA workloads to bypass
quota enforcement, since the Kubernetes DRA scheduler still allocates devices directly.

The `KueueDRARejectWorkloadsWhenDRADisabled` feature gate (default: enabled, Beta) closes this gap. When
enabled and `DynamicResourceAllocation` is disabled, Kueue detects workloads with DRA
resources (via `HasDRA()` which checks for `ResourceClaimTemplateName` or
`ResourceClaimName` in any PodSet) and rejects them as inadmissible.

The rejection is enforced in the Reconcile loop: workloads are marked with
`WorkloadQuotaReserved=False` (reason: `WorkloadInadmissible`) and `WorkloadRequeued=False`,
with a message indicating that the `DynamicResourceAllocation` feature gate is not enabled.

Administrators who intentionally want to admit DRA workloads without Kueue quota
management can disable `KueueDRARejectWorkloadsWhenDRADisabled` and `DynamicResourceAllocation` to restore the previous behavior.

The steps above are reflected in the complete configuration and workload example below:

```yaml
# Step 1: Configure device class mappings in Kueue Configuration
apiVersion: v1
kind: ConfigMap
metadata:
  name: kueue-controller-manager-config
  namespace: kueue-system
data:
  config.yaml: |
    apiVersion: config.kueue.x-k8s.io/v1beta2
    kind: Configuration
    namespace: kueue-system
    resources:
      deviceClassMappings:
      - name: whole-gpus
        deviceClassNames:
        - gpu.example.com # Maps gpu.example.com -> whole-gpus
---
# Step 2: Define ClusterQueue with DRA resource quotas
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: "gpus-cluster-queue"
spec:
  resourceGroups:
  - coveredResources: ["cpu", "memory", "whole-gpus"]
    flavors:
    - name: "default-gpu-flavor"
      resources:
      - name: "cpu"
        nominalQuota: 9
      - name: "memory"
        nominalQuota: "1200Mi"
      - name: 'whole-gpus' # References the resource name from Configuration
        nominalQuota: 2
---
# Step 3: Create ResourceClaimTemplate (only templates are supported)
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  namespace: gpu-test1
  name: single-gpu
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.example.com # Device class from the mapping
---
# Step 4: Submit workload using ResourceClaimTemplate
apiVersion: batch/v1
kind: Job
metadata:
  namespace: gpu-test1
  name: job0
  labels:
    app: job
    kueue.x-k8s.io/queue-name: user-queue
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: ctr0
        image: ubuntu:22.04
        command: ["bash", "-c"]
        args: ["export; sleep 9999"]
        resources:
          claims:
          - name: gpu # Reference to the resource claim
          requests:
            cpu: 1
            memory: "200Mi"
      resourceClaims:
      - name: gpu
        resourceClaimTemplateName: single-gpu # Must use template, not direct claim
---
# Step 5: Resulting Workload status after admission
apiVersion: kueue.x-k8s.io/v1beta2
kind: Workload
metadata:
  name: job-job0-6f46e
  namespace: gpu-test1
# ... spec omitted for brevity ...
status:
  admission:
    clusterQueue: gpus-cluster-queue
    podSetAssignments:
    - count: 1
      flavors:
        cpu: default-gpu-flavor
        memory: default-gpu-flavor
        whole-gpus: default-gpu-flavor # DRA resource assigned to flavor
      name: main
      resourceUsage:
        cpu: "1"
        memory: "200Mi"
        whole-gpus: "1" # DRA device count reflected in status
```

### Extended Resources

This section is gated behind the `KueueDRAIntegrationExtendedResource` Kueue feature gate.

Kueue also supports workloads requesting DRA devices via `resources.requests` (e.g., `example.com/gpu: 1`).
kube-scheduler automatically creates ResourceClaims for a DeviceClass addressed by its
`spec.extendedResourceName` or by the implicit name every class carries.
This requires the Kubernetes `DRAExtendedResource` feature gate (stable in k8s 1.37).

An extended resource can be identified by verifying that qualified resource names containing `/` are not in the `kubernetes.io/` or `requests.` namespaces and are not standard resources like `cpu`, `memory`, `ephemeral-storage`, or `hugepages-*`.

#### Configuration

The extended resources path does not require `deviceClassMappings`. Kueue auto-discovers
DeviceClasses via a field indexer on `spec.extendedResourceName` and uses the
`extendedResourceName` as the default quota key. If the DeviceClass is also in
`deviceClassMappings`, Kueue uses the mapped logical name instead to unify quota
with the ResourceClaimTemplate path.

DeviceClass with `extendedResourceName` (DeviceClass API is v1/GA, but the `extendedResourceName`
field requires the Kubernetes `DRAExtendedResource` feature gate):
```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: gpu.example.com
spec:
  extendedResourceName: example.com/gpu
```

ClusterQueue uses the `extendedResourceName` directly as the quota resource:
```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: gpu-queue
spec:
  resourceGroups:
  - coveredResources: ["example.com/gpu"]
    flavors:
    - name: default
      resources:
      - name: example.com/gpu
        nominalQuota: 8
```

No Kueue configuration changes are needed. No `deviceClassMappings` entry is required for
extended resources. This is a clean separation from the ResourceClaimTemplate path, which
continues to use `deviceClassMappings`.

#### Path Separation

The two DRA paths resolve quota independently:
1. **Extended resources** (`KueueDRAIntegrationExtendedResource` gate): auto-discovers DeviceClass via
   field indexer. Uses `extendedResourceName` as the default quota key. If the resolved
   DeviceClass is also present in `deviceClassMappings`, Kueue uses the mapped logical
   name instead to unify quota with the ResourceClaimTemplate path. If the mapping has
   counter sources configured, the workload is marked inadmissible because extended resources
   do not carry the profile-level information needed for counter-based charging.
2. **ResourceClaimTemplates** (`KueueDRAIntegration` gate): uses `deviceClassMappings`
   to map DeviceClass names to logical resource names. When the mapping has counter sources
   configured, charges counter units instead of device count.

#### Processing Flow

1. Kueue detects extended resources in the PodSet spec and aggregates each original
   name using `resourcehelpers.PodRequests` (overhead excluded; sidecars add to the
   app-container total, they are not maxed as ordinary inits).
2. Looks up DeviceClasses by `extendedResourceName` by field indexer
3. If no matching DeviceClass is found, the resource is not DRA-backed and Kueue
   processes it through the standard resource quota path (counted via `node.Status.Allocatable`)
4. If one or more DeviceClasses match, picks the one the scheduler would use: the latest
   creation time wins, and the name breaks ties when they were created in the same second.
   Uses that class's `deviceClassMappings` entry as the quota key, or falls back to
   `extendedResourceName` when the selected class is not mapped.
5. If the mapping has counter sources configured, the workload is marked inadmissible.
   Extended resources do not carry profile-level information for counter-based charging.
   Otherwise charges device count.
6. Subtracts the original extended resource from the workload's effective resource
   requests (tracked internally per PodSet) to avoid double-counting. Only the
   translated container amount is subtracted; Pod overhead and transformation output
   under the same name remain.
7. Admits the Workload against the resulting requests

The extended resource translation reads directly from the workload spec before
`excludeResourcePrefixes` filtering is applied. The processing order:
1. Extended resource translation runs first, reading the original spec
2. `excludeResourcePrefixes` filters the pod's `resources.requests`
3. The translated container amount is removed from the workload's effective resource
   requests, so it is not double-counted
4. Translated resource is added through `preprocessedDRAResources`

This ensures no overlap or double-counting between the two mechanisms.

#### Same Hardware with Both Paths

When the same hardware needs to serve both ResourceClaimTemplate users and extended resource
users, both paths resolve to one logical device count, so that name carries the quota.
Assuming a cluster with 1 node and 8 GPU devices available:

```yaml
# DeviceClass
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: gpu.example.com
spec:
  extendedResourceName: example.com/gpu
---
# Kueue config: the ResourceClaimTemplate path needs deviceClassMappings, and
# the extended-resource path reuses the same entry when one covers its DeviceClass
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
resources:
  deviceClassMappings:
  - name: gpu-claims
    deviceClassNames:
    - gpu.example.com
---
# ClusterQueue with quota for both paths
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: gpu-queue
spec:
  resourceGroups:
  - coveredResources: ["gpu-claims"]
    flavors:
    - name: default
      resources:
      - name: gpu-claims          # both paths charge here
        nominalQuota: 8
```

`gpu-claims` is the device count both populations draw from. A container asking for
`example.com/gpu` resolves its DeviceClass through the same `deviceClassMappings` entry,
so it is charged to `gpu-claims` alongside the ResourceClaimTemplate users rather than to
its own name.

The original name needs quota of its own only where something other than the containers'
request survives under it, a chargeable pod overhead or a resource transformation output.
Size that for the residue, not for devices.

#### DeviceClass Resolution via Field Indexer

Kueue resolves `extendedResourceName` to DeviceClasses using a controller-runtime field indexer
on `DeviceClass` by `spec.extendedResourceName`. This provides fast lookups without adding
dependencies on non-staging k8s repos.

Even when multiple DeviceClasses share the same `extendedResourceName` (which K8s
[permits with deterministic tiebreaking](https://github.com/kubernetes/kubernetes/blob/v1.35.0/staging/src/k8s.io/api/resource/v1/types.go#L1816-L1820)),
Kueue still treats the resource as DRA-backed, and the selected class determines the charge.
Kueue picks the class the scheduler would use and reads the quota key from it, so the charge
follows the allocation rather than whichever class the lookup happened to return first.

#### DeviceClass Lifecycle Scenarios

1. Two DeviceClasses with the same `extendedResourceName`: per KEP-5004, admins should ensure
   one `extendedResourceName` maps to at most one DeviceClass.

2. New DeviceClass created after Kueue admits a workload: a TOCTOU gap exists where Kueue
   and the scheduler may resolve differently. `waitForPodsReady` handles scheduling failures.
   See [Risks and Mitigations](#risks-and-mitigations) for the full breakdown.

3. DeviceClass `extendedResourceName` updated: the DeviceClass event handler triggers the
   workload controller's Reconcile, and the pending workloads requesting the affected
   `extendedResourceName` are requeued (resolved via the workload index). The same TOCTOU
   considerations as scenario 2 apply.

#### Late DeviceClass Creation

If a DeviceClass does not exist when a workload is created, the extended resource
is treated as a normal (non-DRA) extended resource and may become inadmissible if the
ClusterQueue only has quota for the DeviceClass-mapped logical name.

The workload controller watches DeviceClass objects for create, update, and delete events.
When a DeviceClass changes, the pending workloads requesting the specific
`extendedResourceName` from that DeviceClass are requeued for re-evaluation. When a
DeviceClass is created, deleted, or its spec changes, every pending workload that uses
ResourceClaimTemplates is also requeued, so Kueue checks the DeviceClasses it names again.
Workloads with domain-qualified resources that are not DRA-backed (e.g., `example.com/gpu`
without a corresponding DeviceClass) skip DRA processing entirely.

### Partitionable Devices

This section is gated behind the `KueueDRAIntegrationPartitionableDevices` Kueue feature gate.

Kueue supports counter-based quota for partitionable DRA devices as defined by
Kubernetes [KEP-4815](https://github.com/kubernetes/enhancements/issues/4815). Instead of
counting devices, Kueue tracks counter consumption (e.g., GPU memory) from the
`SharedCounters` and `ConsumesCounters` fields on ResourceSlices.

Counter-based resources fit into Kueue's existing (Flavor, Resource) quota model.
Borrowing, lending, cohorts, preemption, and fair sharing work with counter resources.
The `deviceSelector` ensures accurate charging by narrowing the accounting
domain. See [Processing Flow](#processing-flow-1) for details. A `firstAvailable` alternative
whose DeviceClass mapping configures a counter source is rejected; see
[What is rejected](#what-is-rejected).

#### ResourceSlice Structure

Starting in K8s 1.35, `SharedCounters` and `Devices` are mutually exclusive in a single
ResourceSlice (`+zeroOrOneOf=ResourceSliceType`). Drivers must split them into separate
slices in the same pool. On K8s 1.34 (where partitionable devices are alpha) this
validation does not apply and some drivers put both in one slice
(`resourceSliceCount: 1`). Pool completeness checks `len(slices) == resourceSliceCount`
so both layouts work.

The example below shows the separate-slice layout. Only the `memory` counter is shown.
The driver also
publishes `multiprocessors` and `memory-slice-0` through `memory-slice-7` which the
kube-scheduler uses for MIG placement but Kueue does not need for quota:

```yaml
# ResourceSlice 1: SharedCounters (total capacity for this GPU)
spec:
  driver: gpu.nvidia.com
  pool:
    name: node1-gpu0
    generation: 1
    resourceSliceCount: 2
  sharedCounters:
  - name: gpu-0-counter-set
    counters:
      memory:
        value: 80Gi
      # Driver also publishes multiprocessors, memory-slice-0 through
      # memory-slice-7 - used by kube-scheduler, not by Kueue.
---
# ResourceSlice 2: Devices with ConsumesCounters
spec:
  driver: gpu.nvidia.com
  pool:
    name: node1-gpu0
    generation: 1
    resourceSliceCount: 2
  nodeName: node1
  devices:
  - name: gpu-0-mig-1g.10gb-0
    attributes:
      gpu.nvidia.com/profile:
        string: "1g.10gb"
    consumesCounters:
    - counterSet: gpu-0-counter-set
      counters:
        memory:
          value: 9856Mi
  - name: gpu-0-mig-7g.80gb-0
    attributes:
      gpu.nvidia.com/profile:
        string: "7g.80gb"
    consumesCounters:
    - counterSet: gpu-0-counter-set
      counters:
        memory:
          value: 80Gi
```

#### User Workload

Users request MIG profiles via CEL selectors on ResourceClaimTemplates. Counter tracking
is transparent to the user:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: mig-1g-10gb
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: mig.nvidia.com
          selectors:
          - cel:
              expression: "device.attributes['gpu.nvidia.com'].profile == '1g.10gb'"
```

#### Configuration

The existing `DeviceClassMapping` struct is extended with an optional `sources` field.
When a counter source is present, Kueue tracks quota in counter units (e.g., GPU memory)
instead of device count. This can allow whole-GPU and MIG DeviceClasses to share a single
quota pool. See [Path Interactions](#path-interactions) for caveats on unified pool charging.

The `DeviceClassMapping` struct is extended:

```golang
type DeviceClassMapping struct {
    // ...existing fields (Name, DeviceClassNames)...

    // Sources configures resource accounting sources for this mapping.
    // Each source defines how quota is tracked for this DeviceClass.
    // Counter sources require KueueDRAIntegrationPartitionableDevices.
    // Capacity sources require KueueDRAIntegrationConsumableCapacity.
    // Extended resource requests that resolve to a DeviceClass with sources
    // configured are marked inadmissible.
    // +optional
    Sources []DeviceClassSourceConfig `json:"sources,omitempty"`
}

// DeviceClassSourceConfig defines a resource accounting source for a DeviceClassMapping.
// Exactly one of the source types must be set.
type DeviceClassSourceConfig struct {
    // Counter configures counter-based quota for partitionable devices.
    // Maps a DRA driver counter to the parent DeviceClassMapping's Kueue quota resource.
    // +optional
    Counter *DeviceClassCounterSource `json:"counter,omitempty"`

    // Capacity configures capacity-based quota for devices that allow
    // multiple allocations (consumable capacity).
    // +optional
    Capacity *DeviceClassCapacitySource `json:"capacity,omitempty"`
}

// DeviceClassCounterSource configures counter-based quota tracking
// for partitionable devices (KEP-4815).
type DeviceClassCounterSource struct {
    // Name identifies the counter dimension to track for quota
    // (e.g., "gpu.memory").
    // Must be a valid QualifiedName; the name part must not exceed
    // 63 characters.
    // +required
    Name string `json:"name"`

    // Driver is the DRA driver name used to filter relevant ResourceSlices.
    // Must match the spec.driver field on ResourceSlice objects.
    // Must not exceed 63 characters (DriverNameMaxLength).
    // +required
    Driver string `json:"driver"`

    // DeviceSelector scopes which devices are eligible for quota accounting.
    // Typically matches a GPU model (e.g., productName) so all partition
    // profiles on that model share one quota pool.
    // The selector is compiled at config load time using the upstream dracel
    // compiler.
    // +required
    DeviceSelector resourcev1.DeviceSelector `json:"deviceSelector"`
}

// DeviceClassCapacitySource configures capacity-based quota tracking
// for devices that allow multiple allocations (KEP-5075).
type DeviceClassCapacitySource struct {
    // Name identifies the capacity dimension to track for quota
    // (e.g., "gpu.example.com/memory").
    // Must be a valid DRA QualifiedName.
    // +required
    Name resourcev1.QualifiedName `json:"name"`

    // Driver is the DRA driver name used to filter relevant ResourceSlices.
    // Must match the spec.driver field on ResourceSlice objects.
    // Must not exceed 63 characters (DriverNameMaxLength).
    // +required
    Driver string `json:"driver"`

    // DeviceSelector scopes which devices are eligible for quota accounting.
    // Matches devices whose capacity dimensions should be tracked against
    // the quota pool.
    // The selector is compiled at config load time using the upstream dracel
    // compiler.
    // +required
    DeviceSelector resourcev1.DeviceSelector `json:"deviceSelector"`
}
```

Multi-profile MIG setup sharing a single `gpu.memory` quota pool. The
`deviceSelector` scopes the accounting domain to devices from the configured
driver. Per-workload charging comes from the workload's own ResourceClaimTemplate selector, which narrows
to the requested profile:

```yaml
# Kueue Configuration
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  KueueDRAIntegration: true
  KueueDRAIntegrationPartitionableDevices: true
resources:
  deviceClassMappings:
  - name: gpu.memory
    deviceClassNames: [mig.nvidia.com]
    sources:
    - counter:
        name: memory
        driver: gpu.nvidia.com
        deviceSelector:
          cel:
            expression: "device.driver == 'gpu.nvidia.com'"
---
# ClusterQueue: 10 A100 GPUs worth of memory
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: gpu-queue
spec:
  resourceGroups:
  - coveredResources: ["gpu.memory"]
    flavors:
    - name: a100-pool
      resources:
      - name: gpu.memory
        nominalQuota: "800Gi"
```

Workloads requesting different MIG profiles share the same `gpu.memory` quota. Kueue
matches devices using both the DeviceClass selectors and the workload's ResourceClaimTemplate selectors
(step 4 in [Processing Flow](#processing-flow-1)), then reads `consumesCounters.memory`
from the matched devices:

```yaml
# Workload A: requests 1g.10gb profile
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: mig-small
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: mig.nvidia.com
          count: 1
          selectors:
          - cel:
              expression: "device.attributes['gpu.nvidia.com'].profile == '1g.10gb'"
---
# Workload B: requests 7g.80gb profile
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: mig-large
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: mig.nvidia.com
          count: 1
          selectors:
          - cel:
              expression: "device.attributes['gpu.nvidia.com'].profile == '7g.80gb'"
```

Resulting quota usage against `gpu.memory: 800Gi`:

| Workload | ResourceClaimTemplate selector | consumesCounters.memory | Charge |
|----------|-------------|------------------------|--------|
| A | `profile == '1g.10gb'` | 9856Mi | `gpu.memory: 9856Mi` |
| B | `profile == '7g.80gb'` | 80Gi | `gpu.memory: 80Gi` |

The `deviceSelector` does not select the MIG profile. It scopes which devices
are eligible for counter-based accounting. The workload's own ResourceClaimTemplate selector narrows to the
requested profile. Different profiles produce different charges against the same quota
because Kueue reads the actual `consumesCounters` value from the matched devices. When a
workload uses a broad ResourceClaimTemplate selector matching multiple profiles, Kueue charges conservatively
using the maximum `consumesCounters` value across matched devices.

`deviceSelector` is required when a counter source is configured. Single-profile
DeviceClasses that match devices with identical counter values do not need counter-based
quota and can use device-count quota instead.

When `sources` is absent on a mapping, the mapping behaves exactly as today (device-count
quota). This is backward compatible and covers non-GPU DRA devices where device count is
the appropriate unit.

Counter names are driver-specific, so the counter source's `name` maps them to the Kueue
quota resource name. The admin chooses which counters to track for quota.

#### Processing Flow

Partitionable devices reuses the upstream `dracel` compiler from the CEL expression
support but performs its own
ResourceSlice listing with pool-aware processing, since the CEL validation path does not
return matched device objects or do pool grouping:

1. Kueue looks up the ResourceClaimTemplate's DeviceClass in `deviceClassMappings`
2. If the mapping has counter sources configured, enters the counter-based path
3. Lists ResourceSlices for the configured driver, groups them by pool and checks completeness
4. Filters devices by `deviceSelector` to narrow the candidate pool
5. From filtered devices, matches using DeviceClass selectors and the workload's
   ResourceClaimTemplate request selectors using the `dracel` compiler
6. For each matched device, resolves the counter charge:
   - Device has `consumesCounters` containing the configured `name`: uses the
     actual value (e.g., 9856Mi for a 1g.10gb MIG profile)
   - Device has `consumesCounters` but `name` is not found: workload is
     marked inadmissible
   - Device has no `consumesCounters`: workload is marked inadmissible
7. Uses the maximum consumption across matched devices as the per-device counter charge
8. For requests with `count > 1`, multiplies per-device consumption by count

Counter resources are injected through the existing `WithPreprocessedDRAResources` path.

In Alpha, partitionable devices performs its own ResourceSlice listing independently from
the CEL validation path because the two have different requirements: CEL validation only
needs a match count, while counter processing needs matched device objects and pool-aware
grouping. In Beta, these can be consolidated into a shared ResourceSlice listing layer.

The workload is marked inadmissible if the matching device count is less than the
requested count, or if ResourceSlice data is unavailable. Workloads are never admitted
with zero counter charge when counter sources are configured. For each pool, Kueue only
considers ResourceSlices with the latest generation. If a pool's slice count is less
than its `resourceSliceCount`, the pool is incomplete and its devices are excluded from
matching.

For `count > 1`, the per-device consumption is multiplied by count.

The Kubernetes API limits each device to 2 `consumesCounters` entries
(`ResourceSliceMaxDeviceCounterConsumptionsPerDevice`), each referencing a different counter
set. In Alpha, only single-node partitionable devices are supported where each device
consumes from a single local counter set. Multi-counter-set semantics (e.g., a device
consuming from both a local GPU pool and a shared NVLink fabric pool) will be addressed
with multi-host support in future work.

#### Path Interactions

A `deviceClassMappings` entry uses either device-count or source-based quota, determined
by whether `sources` is set. A DeviceClass appears in exactly one mapping entry, unless every
mapping that names it has counter sources with distinct counter names, or every mapping has
capacity sources with distinct capacity names.

When a counter source is set, the charge comes from the matched device's `consumesCounters`.
If the device has no `consumesCounters`, the workload is marked inadmissible.

**Extended resources and counter sources are not supported together:**

If an extended resource request resolves to a DeviceClass whose mapping has counter sources
configured, the workload is marked inadmissible. Extended resources carry only a device
count (e.g., `nvidia.com/gpu: 1`) without profile-level CEL selectors, so Kueue cannot
determine an accurate counter charge. Workloads requiring counter-based quota should use
ResourceClaimTemplates with CEL selectors.

**Unified quota pools:**

Whole-GPU and MIG DeviceClasses can share one mapping entry with counter sources configured.
The `deviceSelector` must be compatible with both request shapes for unified
charging to work. Workloads that need both a whole GPU and a MIG slice from the same
counter pool should use ResourceClaimTemplates for both.

**Cohort and borrowing:**

Counter resources participate in Cohort borrowing and lending like any other resource.
`nominalQuota`, `borrowingLimit`, and `lendingLimit` are all in counter units. A
ClusterQueue with `nominalQuota: "0"` borrows counter capacity from other ClusterQueues
or the Cohort. Counter resources use a distinct resource name (e.g., `gpu.memory`) so
borrowing only operates within the same resource.

#### Counter Lifecycle Scenarios

1. **No counter data on matched devices**: the driver published devices without
   `consumesCounters` entries. The workload is marked inadmissible. Drivers using
   partitionable devices must publish `consumesCounters` on all devices for counter-based
   quota to work.

2. **Non-existent counter name**: the configured `name` does not match any entry in
   matched devices' `consumesCounters`. The workload is marked inadmissible.

3. **ResourceSlice changes after admission**: Kueue does not re-evaluate admitted workloads.
   If ResourceSlices change and the scheduler cannot find a matching device, the pod stays
   pending and `waitForPodsReady` evicts the workload. If the scheduler allocates a smaller
   partition than what Kueue charged, the pod runs fine but quota stays over-reserved until
   the workload finishes.

4. **Driver restart**: ResourceSlices may temporarily disappear. Workloads submitted during
   this window are marked inadmissible. The ResourceSlice controller watches for
   create/update/delete events on ResourceSlices matching configured drivers and
   triggers requeuing of inadmissible workloads when device availability changes.

#### Validation

- At config load time: each counter source requires the `KueueDRAIntegrationPartitionableDevices`
  feature gate; each capacity source requires `KueueDRAIntegrationConsumableCapacity`.
  A mapping can have several counter sources or several capacity sources, and their charges
  sum into one quota resource (see [Consumable Capacity Validation](#validation-1)).
  Counter and capacity sources must not be mixed within the same mapping. Each source is validated for
  required fields (`name`, `driver`, `deviceSelector`). The `deviceSelector` CEL expression
  is compiled at config load time using the upstream `dracel` compiler to catch syntax
  and type errors early. Exactly one source type must be set per entry.
- Duplicate `(driver, name)` tuples within a single mapping's `sources` are
  rejected. Mappings for different DeviceClasses can use the same `(driver, name)`, because a
  request names one DeviceClass and is charged only by that class's mappings. Mappings for the
  same DeviceClass cannot share a counter or capacity name, so nothing is charged twice. This supports
  separate quota for GPU models that share a driver and counter name (e.g., A100 vs H100).
- At runtime: no cross-validation between `name` and actual ResourceSlice counter
  names. This is consistent with how `deviceClassMappings` does not validate DeviceClass
  existence at config load time.
- At runtime: for each source, at least the requested count of devices in the ResourceSlices
  must match its driver and selector together with the DeviceClass and request selectors.
  Otherwise the Workload is not admitted, and Kueue retries it with backoff.
- `KueueDRAIntegrationPartitionableDevices` requires `KueueDRAIntegration` to be enabled. Validated
  at startup in `pkg/config/validation.go`.
- Tightened driver name max length from 253 to 63 to match resourcev1.DriverNameMaxLength since Kueue v0.19.0

### Consumable Capacity

This section is gated behind the `KueueDRAIntegrationConsumableCapacity` Kueue feature gate.

Kueue supports capacity-based quota for DRA devices that allow software-level sharing as
defined by Kubernetes [KEP-5075](https://github.com/kubernetes/enhancements/issues/5075).
Kueue tracks consumed capacity dimensions such as GPU memory and compute cores from the
device's `Capacity` field and the workload's `capacity.requests` on `ExactDeviceRequest`.

Only `ExactDeviceRequest` with `count` is supported. A `firstAvailable` alternative whose
DeviceClass mapping configures a capacity source is rejected; see
[What is rejected](#what-is-rejected).

#### ResourceSlice Structure

Unlike partitionable devices where `SharedCounters` and `Devices` are in separate
ResourceSlices, consumable capacity puts `Capacity` directly on the `Device` alongside
`AllowMultipleAllocations` in a single ResourceSlice:

```yaml
# ResourceSlice: GPU devices with consumable capacity
spec:
  driver: gpu.example.com
  pool:
    name: node1-gpu0
    generation: 1
    resourceSliceCount: 1
  nodeName: node1
  devices:
  - name: gpu-0
    attributes:
      gpu.example.com/model:
        string: "A100-80GB"
    allowMultipleAllocations: true
    capacity:
      gpu.example.com/memory:
        value: "80Gi"
        requestPolicy:
          default: "80Gi"
          validRange:
            min: "1Mi"
            max: "80Gi"
      gpu.example.com/cores:
        value: "100"
        requestPolicy:
          default: "100"
          validValues: ["10", "20", "30", "50", "100"]
```

The `Capacity` field on each device defines the total capacity per dimension. A device
may publish multiple capacity dimensions (memory, cores), but Kueue only tracks the
dimensions explicitly configured in `deviceClassMappings` sources. The `RequestPolicy`
constrains how workloads consume that capacity:
- `Default`: the charge applied when a workload's request omits this capacity dimension
- `ValidValues`: a discrete set of acceptable request amounts (max 10, sorted ascending)
- `ValidRange`: a continuous range with optional `Step` for rounding granularity

#### User Workload

Users request shared capacity via `capacity.requests` on the `ExactDeviceRequest` within
a ResourceClaimTemplate:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: gpu-share-small
spec:
  spec:
    devices:
      requests:
      - name: gpu
        exactly:
          deviceClassName: gpu.example.com
          count: 1
          selectors:
          - cel:
              expression: "device.attributes['gpu.example.com'].model == 'A100-80GB'"
          capacity:
            requests:
              gpu.example.com/memory: "4Gi"
              gpu.example.com/cores: "30"
```

If `capacity.requests` is omitted, the kube-scheduler applies the `RequestPolicy.Default`
value for each capacity dimension, or charges the full `Capacity.Value` if no policy is
set. Kueue applies the same defaults for accurate quota charging.

#### Configuration

The `DeviceClassSourceConfig` struct includes both `Counter` and `Capacity` fields
(see [Partitionable Devices Configuration](#configuration-1) for the full type
definitions). When a capacity source is present, Kueue tracks quota in capacity
units instead of device count.

GPU fractional sharing setup with capacity-based `gpu.memory` quota:

```yaml
# Kueue Configuration
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  KueueDRAIntegrationConsumableCapacity: true
resources:
  deviceClassMappings:
  - name: gpu.memory
    deviceClassNames: [gpu.example.com]
    sources:
    - capacity:
        name: "gpu.example.com/memory"
        driver: gpu.example.com
        deviceSelector:
          cel:
            expression: "device.driver == 'gpu.example.com'"
---
# ClusterQueue: 10 GPUs worth of memory (80Gi each)
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: gpu-queue
spec:
  resourceGroups:
  - coveredResources: ["gpu.memory"]
    flavors:
    - name: a100-pool
      resources:
      - name: gpu.memory
        nominalQuota: "800Gi"
```

Quota usage examples against `gpu.memory: 800Gi`:

| Workload | capacity.requests | RequestPolicy (from device) | Effective Charge | Quota Charge |
|----------|-------------------|-----------------------------|------------------|--------------|
| A | `memory: 4Gi` | ValidRange(min=1Mi, max=80Gi) | `4Gi` | `gpu.memory: 4Gi` |
| B | `memory: 20Gi` | ValidRange(min=1Mi, max=80Gi) | `20Gi` | `gpu.memory: 20Gi` |
| C | (omitted) | Default=80Gi | `80Gi` | `gpu.memory: 80Gi` |
| D | `memory: 90Gi` | ValidRange(min=1Mi, max=80Gi) | inadmissible | (rejected) |

When `sources` is absent on a mapping, the mapping behaves exactly as today (device-count
quota). This is backward compatible.

A single mapping can have multiple capacity sources, whose charges are summed into the
mapping's quota resource. Each source should track the same dimension (e.g., `gpu.memory`)
with different `deviceSelector` scopes, for example, aggregating memory from two GPU
models into one pool. Mixing different dimensions (e.g., memory + cores) into one mapping
produces a meaningless sum and is not a supported use case. Independent dimensions require
separate mappings with distinct resource names.

Independent dimension tracking (same DeviceClass, different resource names, different
mappings) relaxes the DeviceClass uniqueness validation when the capacity names differ,
as partitionable devices do for different counter names.

#### Processing Flow

The device matching pipeline (steps 1-6) is identical to partitionable devices. Only
the charge computation (step 7) differs: capacity reads the charge from the workload's
request, while counters read it from the device's `consumesCounters`.

Each PodSet in the workload is processed independently. Multi-PodSet workloads (e.g.,
RayJob with head and worker PodSets) can have different capacity requests per PodSet,
and each PodSet's charges are tracked separately in `resourceUsage`.

1. Kueue looks up the ResourceClaimTemplate's DeviceClass in `deviceClassMappings`
2. If the mapping has a capacity source configured, enters the capacity-based path
3. Reads the workload's `capacity.requests` from the `ExactDeviceRequest` for the
   configured capacity dimension name
4. Lists ResourceSlices for the configured driver, groups them by pool and checks
   completeness. Device listing is needed to read `RequestPolicy` for rounding and
   `Default` for omitted requests
5. Filters devices by `deviceSelector` to narrow the candidate pool
6. From filtered devices, matches using DeviceClass selectors and the workload's
   ResourceClaimTemplate request selectors using the `dracel` compiler
7. Resolves the effective charge per device independently, then takes the
   maximum across all matched devices:
   - For each matched device with the capacity dimension, determines the
     base charge: `capacity.requests[<name>]` if specified, otherwise the
     device's own `RequestPolicy.Default` if set, otherwise the device's
     `Capacity.Value`
   - Rounds the base charge against the device's own `RequestPolicy`.
     If the device has no `RequestPolicy`, the base charge is used as-is.
     `ValidValues` rounds up to the smallest valid value >= base;
     `ValidRange` rounds up to `Min` if below, aligns to `Min + n*Step`
     if `Step` is set. If the rounded value exceeds `Max` or all valid
     values, the device is skipped (it cannot satisfy the request)
   - Takes the maximum rounded charge across all devices. This ensures
     Kueue never under-charges even if the `deviceSelector` matches
     heterogeneous devices with different Defaults or policies
   - If no matched device has the capacity dimension or can satisfy the
     request, the workload is marked inadmissible
8. For `count > 1`, multiplies per-device charge by count using saturating
   arithmetic (capped at `MaxInt64` rather than wrapping)

The rounded charge (not the raw request) appears in
`status.admission.podSetAssignments[].resourceUsage`, preserving the quantity format
from the rounded value. Rounding prevents under-charging: the kube-scheduler rounds
requests per `RequestPolicy` before allocating, so Kueue must apply the same rounding
to keep quota charges aligned with actual device consumption.

Inadmissibility rules follow the same pattern as partitionable devices: insufficient
matched devices, unavailable ResourceSlice data, and incomplete pools (latest generation,
`resourceSliceCount` check) all result in inadmissible status.

#### Path Interactions

A `deviceClassMappings` entry uses either device-count, counter-based, or capacity-based
quota, determined by whether and what type of `sources` is set. When counter or capacity
sources are configured for a DeviceClass, the device-count charge is skipped for that
class to avoid double-counting.

**Consumable capacity and partitionable devices:**

`DeviceClassSourceConfig` enforces exactly one source type per entry. Counter sources
track partitioned devices via `consumesCounters`, capacity sources track shared devices
via `Capacity`. These serve different device types and are not combined on a single
mapping entry.

Each mapping must have a unique resource name and counter and
capacity sources cannot be mixed within the same mapping. This means a unified
quota pool across both device types (e.g., partitioned and time-sliced GPUs both
charging `gpu.memory`) is not supported. [Beta](#beta) keeps it that way, because a
counter and a capacity source charge in different ways. The same DeviceClass can appear
in different mappings when the counter names differ, or when the capacity names
differ. For device-count mappings, DeviceClass uniqueness remains enforced.

**Extended resources and capacity sources are not supported together:**

Same rationale as partitionable devices. Extended resource requests carry only a device
count without `capacity.requests`, so Kueue cannot determine an accurate capacity charge.

**Cohort and borrowing:**

Capacity resources participate in Cohort borrowing and lending like any other resource.
`nominalQuota`, `borrowingLimit`, and `lendingLimit` are all in capacity units.

#### Capacity Lifecycle Scenarios

1. **No capacity data on matched devices**: the driver published devices without the
   configured capacity dimension. The workload is marked inadmissible.

2. **RequestPolicy violation**: the workload requests more capacity than
   `ValidRange.Max` or exceeds all `ValidValues`. The workload is marked inadmissible.

3. **Request omits capacity**: For each matched device, Kueue charges the device's
   own `RequestPolicy.Default` if set, or the device's full `Capacity.Value` if
   `Default` is unset or no `RequestPolicy` exists. The maximum charge across all
   devices is used.

4. **AllowMultipleAllocations not set**: the apiserver enforces that `RequestPolicy`
   requires `AllowMultipleAllocations: true`. If the `deviceSelector` also matches
   exclusive devices, the kube-scheduler consumes the entire device while Kueue charges
   only the partial request. Admins should include
   `device.allowMultipleAllocations == true` in the `deviceSelector`.

Scenarios for ResourceSlice changes after admission and driver restart are the same as
[Counter Lifecycle Scenarios](#counter-lifecycle-scenarios) 3-4. The existing ResourceSlice
controller is reused: capacity source drivers are added to the watched driver set at
startup, so create/update/delete events on those ResourceSlices trigger the same
inadmissible workload requeuing. No new controller logic is needed.

#### Validation

- At config load time: when a `capacity` source is present on a `deviceClassMappings`
  entry, the `KueueDRAIntegrationConsumableCapacity` feature gate must be enabled.
  Each source entry must be either a counter or a capacity source (not both). Multiple
  counter sources or multiple capacity sources are allowed per mapping (summed into one
  quota resource). Two sources with the same `(driver, name)` are rejected. Counter and
  capacity sources must not be mixed within the same mapping. Each source is validated for
  required fields (`name`, `driver`, `deviceSelector`). The `deviceSelector` CEL expression
  is compiled at config load time using the upstream `dracel` compiler to catch syntax and
  type errors early.
- At runtime: no cross-validation between `name` and actual ResourceSlice capacity keys.
  This is consistent with how `deviceClassMappings` does not validate DeviceClass
  existence at config load time.
- At runtime: each capacity source must match at least the requested count of devices in the
  ResourceSlices, as for counter sources. Otherwise the Workload is not admitted, and Kueue
  retries it with backoff.
- `KueueDRAIntegrationConsumableCapacity` requires `KueueDRAIntegration` to be enabled.
  Validated at startup in `pkg/config/validation.go`.

### DRA Device Feasibility

This section is gated behind the `KueueDRADeviceFeasibility` Kueue feature gate.

Quota limits how many devices a ClusterQueue admits, not where those devices are. Without
a per-node check, a Workload whose ResourceClaims no single node can satisfy is admitted
on quota alone. Kueue then removes the scheduling gate, kube-scheduler finds no node that
can allocate the claims, and the Pods remain Pending while the Workload holds quota.

#### What the check does

Before admission, Kueue tries to allocate the PodSet's claims on each candidate node and
drops the nodes where that allocation fails. On the nodes that remain, it counts how many of
the PodSet's Pods the devices can take, and topology places no more Pods on a node than
that count. When no node is left, the Workload stays pending and its condition message
counts the nodes dropped for devices as `draNoFit`, separately from a generic no-fit.

To count, Kueue allocates one Pod's claims, takes those devices and allocates again, up
to the PodSet's Pod count. The allocator has no capacity query, so repeating is the only
way to count. Cluster Autoscaler counts the Pods that fit on a node the same way. With
`TASLeaderPodSetFeasibility` on, the default, and a leader Pod in the PodSet group,
Kueue also counts the workers that fit next to the leader, after the leader takes its
own devices.

#### Devices taken in the snapshot

For each scheduling cycle, Kueue builds the set of devices it treats as taken. Simulations
change that state and undo their changes, as Cluster Autoscaler does with its DRA snapshot.
A device is taken when:

- an allocated ResourceClaim holds it.
- an admitted Workload's Pod will get it, but the Pod is not bound yet. Kueue allocates
  its claims on the assigned node, so the next Workload counts those devices as taken.
  kube-scheduler picks the devices itself and can pick others on that node. Then a later Pod
  whose claim needs the device that Kueue counted free stays Pending until that device is
  freed or `waitForPodsReady` evicts its Workload. A bound Pod holds its devices through its
  claims. `ReclaimablePods` frees devices by the rule it uses for topology usage: once all
  Pods of a PodSet finish, Kueue no longer takes devices for that PodSet.
- Kueue placed a Pod on it earlier in the cycle, for an earlier PodSet group of the same
  Workload, or for a Workload admitted earlier without preemption by a ClusterQueue that
  TAS places for. A Workload that the scheduler library's assignment planner admits takes
  no devices in the cycle it is admitted. A Workload placed again, to replace a failed
  node or in its second pass, takes devices again only for its Pods that are not bound
  yet. With
  `ElasticJobsViaWorkloadSlicesWithTAS` on, an elastic slice takes over the devices of the
  slice it replaces.

Kueue takes the devices of an admitted Workload on the nodes its assignment names. When the
Topology does not declare `kubernetes.io/hostname`, the assignment names domains, not nodes,
so only the PodSet groups of one Workload take devices from each other. See
[What the check does not decide](#what-the-check-does-not-decide).

Preemption gives devices back. When a preemption simulation removes a Workload from the
snapshot, its devices are free for the rest of that simulation. The check for "would this
fit if every Workload were preempted" keeps only the devices that Kueue cannot match to a
Workload.

kube-scheduler can use these devices only after the resourceclaim controller deallocates
the claims, after the Pods are gone, so the preemptor waits for the next cycle. With
`TASResidualPodAccounting` on, Kueue treats claims being deallocated as free when it
decides whether to wait, as it does for Pods being deleted or whose reservation was
released, so it does not choose a second victim for the same devices. With it off, the
claims hold the devices until they are deallocated and nothing makes the preemptor wait,
so it can preempt more Workloads than it needs. The user documentation tells users to keep
it on with the check.

Kueue matches Pods to Workloads by the rule topology uses for the Pods of released
reservations: the Workload name on the Pod, the slice name of an elastic Job, the parent of
a ConcurrentAdmission variant, and the owner of the Pod. Preemption gives back a claim only
when all its Pods match the same admitted Workloads by an exact owner match. The slices of
an elastic Job share the slice name and the owner, so preempting either slice gives the
claim back. An exact owner match needs the Pod and the Workload to have the same owner.
The Pods of a JobSet, a TrainJob or a RayJob are owned by a child object, a Job or a
RayCluster, so preempting them gives back no devices.

#### Device taints

This section is gated behind the `KueueDRAIntegrationDeviceTaints` Kueue feature gate.
Device taints come from [KEP-5055](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5055-dra-device-taints-and-tolerations),
a Kubernetes feature with its own lifecycle. They get their own gate, named after the
Kubernetes `DRADeviceTaints` gate, so they graduate separately from the check.

A device is tainted in one of two ways, and a request can tolerate either.

- A DRA driver writes the taint into the device in its ResourceSlice.
- An admin writes a `DeviceTaintRule`, which names devices by driver, pool and device.
  Kueue applies the rules to the ResourceSlices before allocating, as kube-scheduler does
  through `resourceslice/tracker`. Rules are read only while the Kubernetes
  `DRADeviceTaintRules` gate is on, and only as `resource.k8s.io/v1`, which Kubernetes
  serves by default from 1.37. Kubernetes 1.35 and 1.36 serve the rules only as alpha and
  beta versions; Kueue does not read those.

The check hands the slices to the allocator kube-scheduler uses. It skips a device with a
`NoSchedule` or `NoExecute` taint that the request does not tolerate. `None` taints are
informational and ignored.

With the gate off, Kueue ignores device taints and tolerations, as kube-scheduler does
with `DRADeviceTaints` off. kube-scheduler still applies them while its own gate is on, and
Kubernetes plans to lock that gate on in 1.38. So Kueue can admit a Workload onto a tainted
device that kube-scheduler then refuses. The same gap exists for rules on Kubernetes 1.35
and 1.36. To match kube-scheduler, enable this gate together with
`KueueDRADeviceFeasibility`.

#### Extended resources

A Pod that requests a DRA-backed extended resource names no claim of its own, because
kube-scheduler creates one for it only after Kueue has admitted. The check derives the
same claim from the DeviceClass that declares the extended resource, so both paths are
filtered alike. It asks for the whole Pod's devices in one request per extended resource,
on the DeviceClass that resource resolves to. That is enough to decide whether a node fits,
because the requests it derives carry no selectors of their own.
That count can exceed what kube-scheduler ultimately requests, since it lets an init
container reuse a later container's devices, so the check stays restrictive rather than
over-admitting.

A DeviceClass that declares an extended resource is what supplies it, so a Node usually
does not advertise it. On a node that does, the check drops the derived claim and the
node serves the resource from its allocatable, as kube-scheduler does. Topology stops
counting the resource against a domain's capacity, leaving it to the device check.
kube-scheduler leaves the same resources to its own DRA filter. With the check disabled
the resource keeps being counted, which is why such a Workload finds no domain unless a
device plugin advertises the resource.

#### Requeue

A Workload that fails the check waits until the devices change. Kueue requeues it when:

- a ResourceSlice or DeviceClass is created, updated or deleted. These change rarely, and
  even a delete can help: of two DeviceClasses for one extended resource the newer one
  resolves, so deleting it switches the Workload to the other.
- a DeviceTaintRule is created, updated or deleted, while `KueueDRAIntegrationDeviceTaints`
  is on.
- a ResourceClaim loses its allocation or is deleted while allocated. Claims change with
  every Pod, so only a claim that frees its devices counts, as in kube-scheduler.

Only the ClusterQueues that use a TAS flavor are requeued, since only those run the check,
and events within a second of each other are merged into one.

#### Cost

An attempt is one allocation of one Pod's claims on one node.
The cost of the check in a scheduling cycle is

```text
Attempts       = Attempts_count + Attempts_take

A_node         = A_count + A_beside

Attempts_count = sum of A_count + sum of A_beside
                 over each PodSet check that does not reuse its feasible nodes,
                 and each candidate node.
                 A PodSet that does not fit is checked again on the empty
                 cluster in the same cycle when the Workload has no
                 unhealthy nodes, so one such PodSet can be checked
                 twice per flavor.
                 A Workload with unhealthy nodes, as when it is placed
                 again after a node failure, is not checked on the empty
                 cluster.
                 A cached A_count or A_beside adds 0

Attempts_take  = sum of A_place + sum of A_admit + sum of A_preempt + sum of A_bound
                 over groups placed in the cycle,
                 Workloads whose devices are checked or taken in the cycle,
                 including a preempting or DeferredFit Workload and a failed
                 device-fit check,
                 and admitted Workloads whose Pods are not bound yet
```

A candidate node is a node that reached the device check.
Recording a take is a separate allocation from counting.
[Counting](#counting) defines `A_count` and `A_beside`.
[Caching](#caching) sets a cached `A_count` or `A_beside` to `0`.
The two counts are cached separately, so one can hit while the other misses.
[Taking](#taking) defines `A_place`, `A_admit`, `A_preempt`, and `A_bound`.
The formulas count attempts.
A slow DeviceClass selector still stretches the cycle, which
[What the check does not decide](#what-the-check-does-not-decide) leaves unbounded.

##### Counting

For one PodSet on one node, `P` is its Pod count and `F` is how many of those Pods fit
on the devices still free there, with `0 ≤ F ≤ P`.
`A_count` is the attempts that find `F`:

| Case | `A_count` |
|---|---|
| The Pod names no claim and requests no DRA-backed extended resource | `0` |
| The first allocation takes no devices, as with admin access | `1` |
| Otherwise, `F` Pods fit | `min(F + 1, P)` |

The first matching row wins.
When the first allocation takes no devices, counting stops after that attempt,
so the last row does not apply.
On the last row, `F + 1` is one attempt for each Pod that fits and one for the
first Pod that does not.
When `F = P` on that row, every Pod fits and `A_count = P`.
The `0` case skips the allocator and does not build the device state.
A resource that no DeviceClass backs is the `0` case.
A DRA-backed extended resource that a node advertises is not allocated on that node.
On a cache miss the check still allocates the claims that remain, which can be none.

When each Pod takes one whole device, the devices do not share capacity or counters, and
the node has `M` such devices free, `F ≤ M`, so `A_count ≤ min(M + 1, P)`.
A shared device can serve more than one Pod, so this bound does not apply.
The bound is for one PodSet on one node.
Eight Pods that each take one whole device on an 8-device node take 8 attempts, and any
larger PodSet on that node takes 9, when the devices do not share capacity or counters.
If the devices share a counter and each Pod consumes one quarter of it, only four fit
and the fifth attempt fails.

When `TASLeaderPodSetFeasibility` is on, the default, the workers have claims, the
leader has claims, and at least one worker fits, the node adds `A_beside`.
The leader Pod costs one attempt.
When that attempt fits, `A_beside` is that attempt plus the `A_count` of the workers
on the devices the leader left.
When it does not fit, `A_beside = 1`.
When the gate is off, the group has no leader, the workers name no claim and request
no DRA-backed extended resource, the leader has no claims, or no worker fits,
`A_beside = 0`.
Workers with no claims are not checked beside the leader, even when the leader has
claims.
An admin-access leader has claims, so once a worker with claims fits it still costs
that one attempt plus the workers.
On one node, `A_node = A_count + A_beside`.

On 100 candidate nodes, with 8 independent devices and one whole device per Pod, no
cache hit, and no leader, one check adds 800 attempts for a PodSet of 8 and 900 for a
PodSet of 10,000.
Other checks in the cycle, such as the empty-cluster check or another PodSet, add their
own attempts.
A check that asks only whether one Pod fits costs 100 attempts on those nodes when the
PodSet count is one.
A partial admission of one Pod from a larger PodSet still counts up to that PodSet's
full count.

##### Caching

Two caches turn a repeated count into `0`.

- Kueue keeps each count, per node and set of claim specs, across scheduling cycles. A
  count is reused only if the node's labels, the DeviceClasses, the ResourceSlices in the
  pools the node can use, and the devices and capacity taken in those pools are all as
  they were when the Pods were counted. The slices include any taints Kueue adds from
  DeviceTaintRules. A count expires after a short time, and Kueue keeps a bounded number
  of them across all nodes. Workloads with the same claim specs share these counts, so the
  counts are kept apart from the feasible nodes cached per Workload and PodSet.
  A cached `A_count` or `A_beside` adds `0`.
  The worker count and the count beside the leader use different keys, so one can
  hit while the other misses.
- With `TASCacheNodeMatchResults` on, the default, the feasible nodes of a Workload's
  PodSet are reused within the cycle until the devices or the simulated Pods change.
  A reused PodSet adds no `A_node`.
  A PodSet group placed after an earlier group of the same Workload took devices counts
  again.

The allocator computes the counters left in a pool once and keeps them.
On a node whose pools use shared counters, as partitionable devices do, Kueue builds a
new allocator from that node's slices after its devices change.

##### Taking

A take is one attempt per Pod, because the allocator takes one Pod's claims at a time.
`P_placed` is the Pods placed in a PodSet group.
`P_admit` is the Pods of a Workload whose devices are checked or taken in the cycle.
That includes a Workload that preempts or waits in DeferredFit and is not admitted yet.
`P_unbound` is the Pods of an admitted Workload that are not bound yet.
All three count Pods that reach the allocator.
A Pod that names no claim and requests no DRA-backed extended resource adds nothing.
A cached count drops the repeated count only.
Checking or taking that Pod's devices still counts.

| Term | When | Attempts |
|---|---|---|
| `A_place` | A later PodSet group of the same Workload follows | `P_placed` |
| `A_place` | No later group follows | `0` |
| `A_admit` | No preemption, and the assignment names nodes | up to `4 × P_admit` |
| `A_preempt` | Preempts or waits in DeferredFit, and the assignment names nodes | up to `4 × P_admit` |
| `A_bound` | Admitted, the assignment names nodes, Pods not bound yet, each later cycle that runs the check | `P_unbound` |

`A_admit` and `A_preempt` do not both apply to one Workload.
`A_admit` is two passes when the first device-fit check succeeds, no recomputation
runs, and the Workload is booked with no preemption.
One pass checks that the devices are still free after Workloads booked earlier in the
cycle, and one pass takes them.
When that check fails and `TASRecomputeAssignmentWithinSchedulingCycle` is on, the
default, and the assignment is not recomputed for overlapping targets or preemption
limits, Kueue assigns again, checks the new assignment, and can take its devices.
Those are three passes.
`A_preempt` is those passes for a Workload that preempts.
Victims are removed only while the assignment is in Preempt mode.
Enabling `ConfigurablePreemptionLimits` alone does not add a pass.
A successful first check does not stop a limits recomputation.
That recomputation runs when the gate is on, the targets do not overlap another
Workload's, and they exceed the remaining preemption limits.
If the recomputed assignment is Fit, the simulated removals are restored before
that check, so it keeps the victims' devices.
If that check fails, the Workload enters DeferredFit.
If it succeeds, Kueue checks once more.
When that check also succeeds, it takes the devices with no preemption, so these
passes are `A_admit`, four in all, and the bound is `4 × P_admit`.
A Workload already in DeferredFit skips the device-fit check and takes the free
devices, one pass.
Checks made before it entered DeferredFit still count.
On an overlap recomputation, Kueue checks the original assignment, and that check
counts.
It changes the recomputed Fit assignment to DeferredFit before the next device-fit
check, so that check is skipped, and then takes the free devices.
A Workload with several PodSet groups adds `A_place` for each group that a later group
follows, and adds `A_admit` or `A_preempt` when its devices are checked or taken.

[Devices taken in the snapshot](#devices-taken-in-the-snapshot) lists the cases that
leave a take at `0`.
The scheduler library's assignment planner admits a Workload with `A_place = 0`,
`A_admit = 0`, and `A_preempt = 0` in that cycle.
When the Topology does not declare `kubernetes.io/hostname`, the assignment names
domains, so `A_admit`, `A_preempt`, and `A_bound` are `0`.
`A_place` still runs between the PodSet groups of one Workload.

#### The allocator

The check allocates with `structured.Allocator` from
`k8s.io/dynamic-resource-allocation`, which is what kube-scheduler's `dynamicresources`
plugin builds as well, so the same claims against the same ResourceSlices produce the same
answer on both sides.

That allocator is configured by the Kubernetes DRA feature gates, not the Kueue ones:
the Kueue gates decide what quota charges, while the Kubernetes gates decide which
devices the allocator may pick, and which of its three implementations (`stable`,
`incubating`, `experimental`) it selects. Kueue and kube-scheduler therefore have to run
with the same values, and Kueue does not compare them. The one exception is device
taints, which the allocator also applies only with `KueueDRAIntegrationDeviceTaints` on.

#### What the check does not decide

Two cases delay the check rather than skip it, both because topology itself is delayed.
A Workload in a ClusterQueue with a MultiKueue admission check has its topology assigned
on the worker cluster, so the check is the worker's to run and the manager reserves quota
without it. A Workload waiting on a ProvisioningRequest has topology delayed on the first
scheduling pass only; the second pass, once quota is reserved, runs the check as usual.

- reads the Kubernetes DRA gates from Kueue's own process, not from the API server, and
  does not check that the two agree or enforce a minimum Kubernetes version
- rebuilds device state when first needed in each scheduling cycle; the counts of Pods
  that fit on a node can still be reused in later cycles ([Cost](#cost))
- a ClusterQueue that uses the scheduler library's assignment planner, which
  `SchedulerLibraryDeepIntegration` allows, places Workloads without the check
- a Workload that preemption only shrinks, with `PartialPreemption`, keeps all its devices,
  so shrinking it frees no devices for the preemptor
- preempting a Workload whose Pods have a child object as their controller, such as a
  JobSet, frees none of its devices in the simulation, so a preemptor that needs those
  devices stays pending
- when the Topology does not declare `kubernetes.io/hostname`, an assignment names domains,
  not nodes. Kueue still counts per node, and a PodSet group sees the devices that earlier
  groups of the same Workload took. But an admitted Workload, even one admitted earlier in
  the cycle, takes no devices until its Pods bind
- a PodSet whose Pods only partly finished keeps all its devices, as topology keeps all its
  usage, because the nodes of the finished Pods are not recorded
- Pods and claims come from different informers, so a Pod seen bound before its claim's
  allocation is seen is counted by neither until the next cycle
- a claim counts as being deallocated when none of its Pods runs. A Pod that is still being
  bound is not seen either, so a preemptor can wait one cycle longer than it needs to
- with `KueueDRAIntegrationPrioritizedList` on, a node is feasible for a `firstAvailable`
  request when any alternative fits on it; the check does not pick the alternative
- per-node allocation attempts are not bounded. kube-scheduler gives its own attempt a
  deadline and treats a timeout as retryable; here a slow DeviceClass selector stretches
  the scheduling cycle instead

These Kubernetes DRA features change what kube-scheduler does without changing what Kueue
predicts, so a cluster running one of them gets a different answer than this check gives:

| Feature | Effect | What it waits on |
|---|---|---|
| `DRADeviceTaintRules` on Kubernetes 1.35 and 1.36 | admits onto a node whose devices a rule has tainted | Kubernetes 1.37, which serves the rules as `v1` |
| `DRAFractionalCapacityRange` | charges whole units for a fractional policy | charging in the policy's own units |
| `DRAOptionalNodeOperations` | never admits: the device is rejected on every node | carrying the node's declared features |
| `DRAWorkloadResourceClaims` | the per-node check can count the same claim on each Pod and spread Pods that need one node | [Group quota](#quota-for-podgroup-claims) does not establish placement |
| `DRANodeAllocatableResources` | a domain looks emptier than it is, so it takes more Pods than fit | knowing the device, which Kueue admits without |
| `DRADeviceBindingConditions` | admits, then waits for the devices to become ready | knowing the device, as above |

#### Validation

- `KueueDRADeviceFeasibility` requires `KueueDRAIntegration`, `TopologyAwareScheduling`
  and `TASNodeFeasibilityForAllLevels`. Enabling it without them is rejected while the
  feature gates are parsed, before the manager starts. It does not require
  `SchedulerLibraryIntegration`: the check wraps whichever simulator is in use, so a
  cluster not running the scheduler library gets it too.
- `KueueDRAIntegrationDeviceTaints` requires `KueueDRADeviceFeasibility`, and enabling it
  while `KueueDRADeviceFeasibility` is off is rejected the same way.
- A claim reaches the check from a ResourceClaimTemplate or from a DRA-backed extended
  resource request. A Workload that references a ResourceClaim directly is marked
  inadmissible by the workload controller before scheduling, which is what depending on
  `KueueDRAIntegration` guarantees.
- With the gate disabled, no per-node device check runs and a Workload using
  ResourceClaimTemplates is admitted on quota alone.
- The extended resource path needs `KueueDRAIntegrationExtendedResource`. Without it no
  extended resource is treated as DRA-backed, so a Workload requesting one is left to the
  node filters, which is also what happens for a resource a device plugin advertises.

The three required gates are not alike:

| Gate | Why it is required |
|---|---|
| `KueueDRAIntegration` | marks a Workload referencing a ResourceClaim directly inadmissible, which the check relies on rather than repeating |
| `TopologyAwareScheduling` | the check runs while a topology domain is chosen, so without it nothing asks |
| `TASNodeFeasibilityForAllLevels` | makes every leaf a single node; without it a leaf can span several, leaving no node to ask about, and the check is skipped silently |

### Architecture Details

#### Queue Manager Extensions

The queue manager has been extended to support DRA resource preprocessing through the InfoOption pattern:

```golang
// Extended method signatures
func (m *Manager) AddOrUpdateWorkload(wl *kueue.Workload, opts ...workload.InfoOption) error
func (m *Manager) UpdateWorkload(oldWl, newWl *kueue.Workload, opts ...workload.InfoOption) error

// DRA-specific InfoOption
func WithPreprocessedDRAResources(
	draResources map[kueue.PodSetReference]corev1.ResourceList,
	replacedExtendedResources map[kueue.PodSetReference]sets.Set[corev1.ResourceName],
) workload.InfoOption
```

Processing Flow:
1. DRA Preprocessing: Controller processes ResourceClaimTemplates and calculates resource requirements
2. InfoOption Creation: Preprocessed resources are wrapped in `WithPreprocessedDRAResources` option
3. Queue Integration: Queue manager receives workload with preprocessed DRA data
4. Scheduler Access: Scheduler gets workload with DRA resources already calculated and validated

This architecture separates concerns between DRA processing (controller) and queue management (scheduler), enabling robust error handling and retry logic for DRA-specific operations.

### `firstAvailable` Quota

Kubernetes locks `firstAvailable` on from 1.37, but it has not settled how quota and
`firstAvailable` fit together
([kubernetes/kubernetes#141510](https://github.com/kubernetes/kubernetes/issues/141510)). So
Kueue charges only the `firstAvailable` requests it can charge exactly.

`KueueDRAIntegrationPrioritizedList` (Beta, default on since v0.21) lets Kueue charge quota for a
`firstAvailable` request whose alternatives all ask for the same `count` on one logical resource.
Every other `firstAvailable` request stays rejected, except one whose alternatives all name a
class in `excludeDeviceClassNames`, which Kueue skips (see
[Excluded DeviceClasses](#excluded-deviceclasses)). The Kubernetes API is summarized in the
[Appendix](#kep-4816-prioritized-alternatives-in-device-requests).

#### Terminology

- **Alternative**: one `.spec.spec.devices.requests[*].firstAvailable[*]` entry of a
  ResourceClaimTemplate.
- **Logical resource**: the `name` of a `deviceClassMappings` entry, which is the resource a
  ClusterQueue sets quota for, such as `example.com/a100` in [Story 6](#story-6).
- **Source-less mapping**: a `deviceClassMappings` entry without `sources`, charged by device
  count.

#### How it works

When every alternative costs the same, Kueue charges that cost once. A `firstAvailable` request is
charged when all of these hold:

1. every alternative uses `allocationMode: ExactCount`;
2. every alternative's DeviceClass has a source-less mapping to the same logical resource;
3. every alternative asks for the same `count`.

The request is then charged that `count` on that logical resource, as an `exactly` request with
that `count` is. Whichever alternative kube-scheduler allocates, the Pod uses what was charged.

Kueue runs the CEL device check, which matches the request against the devices in the cluster,
only when every alternative has a CEL selector, because kube-scheduler can fall back to an
alternative without one.
It tries the alternatives in order and keeps the first one that matches enough devices, unless
a later request of the claim then falls short and another alternative lets it fit.
If no alternative matches enough devices, the Workload gets the conditions in
[What is rejected](#what-is-rejected).
A `capacity` requirement on an alternative does not change the charge, because a source-less
mapping charges by device count.

For [Story 6](#story-6):

| Alternative | DeviceClass | Logical resource | `count` |
|---|---|---|---|
| `full` | `a100.example.com` | `example.com/a100` | 1 |
| `slice` | `a100-mig.example.com` | `example.com/a100` | 1 |
| **Charge per Pod** | | `example.com/a100` | **1** |

#### What is rejected

| Request | Why |
|---|---|
| alternatives whose `count` differs, such as one H100 or else two A100s | no single charge is right before kube-scheduler picks; see [Charging alternatives that differ in count](#charging-alternatives-that-differ-in-count) |
| alternatives mapped to different logical resources, such as an A100 or else a B300 budgeted apart | charging every resource makes a fallback harder to admit than no fallback |
| an alternative whose mapping has a `counter` or `capacity` source | those sources charge `exactly` requests only |
| an unmapped DeviceClass, or an `allocationMode` other than `ExactCount` | no finite charge |
| a direct ResourceClaim reference | rejected for `exactly` requests today |

A request whose alternatives all name a class in `excludeDeviceClassNames` is skipped, not
rejected. One unsupported alternative rejects the whole request, because kube-scheduler could
still pick it.

A rejected Workload gets `{type: "QuotaReserved", status: "False", reason: "DRAResourcesUnresolved"}`
and `{type: "Requeued", status: "False", reason: "DRAResourcesUnresolved"}` with a message naming the
rejected field. A direct ResourceClaim reference gets `QuotaReserved` reason `Misconfigured` and
`Requeued` reason `Inadmissible` instead. With `UnadmittedWorkloadsObservability` disabled, every
reason is `Inadmissible`.
The Workload is pushed into neither the active nor the inadmissible queue.
Kueue retries a Workload that the CEL device check rejects with backoff. It does not retry the
rejections in the table above on a timer.
Once the cause is resolved, the Workload gets
`{type: "Requeued", status: "True", reason: "DRAResourcesResolved"}` and moves to the scheduling
flow. This is how an `exactly` request with unresolved DRA resources is handled today.

Where each check runs:

| Component | Checks |
|---|---|
| Kubernetes API server | the ResourceClaimTemplate shape: `exactly` or `firstAvailable`, list sizes, `allocationMode` values, selector syntax |
| Kueue Workload webhook | none; it does not read ResourceClaimTemplates |
| Kueue workload controller | every row of the table above, and the CEL device check in [How it works](#how-it-works), before the Workload is queued |
| Kueue scheduler | quota for the charge, as for any other resource |
| kube-scheduler | which alternative is allocated, and on which node |

#### Interaction with other scheduling features

Kueue stores the charge in the Workload's requests the same way it stores an `exactly` charge, so
only features that read the claim or the Pod spec can tell the two apart.

| Feature | With `firstAvailable` | Why |
|---|---|---|
| Preemption, Fair Sharing, Admission Fair Sharing, cohort borrowing | Same as an `exactly` request with the same `count`. | The charge equals what the Pod uses, so nothing is over-accounted. |
| Topology Aware Scheduling | Same as an `exactly` request. | TAS places Pods by the requests in the Pod spec, which do not include ResourceClaimTemplate devices; which nodes can supply the devices is decided by `KueueDRADeviceFeasibility`. |
| ResourceFlavor | The charge lands on the one flavor the PodSet is assigned. | See [The charge lands on one flavor](#the-charge-lands-on-one-flavor). |
| ConcurrentAdmission | One variant per flavor, never per alternative, each with the same charge. | Variants differ in flavors, not in claims; see [Alternatives](#charging-alternatives-that-differ-in-count). |
| `KueueDRADeviceFeasibility` | A node is feasible when one alternative fits on it by itself; devices from different alternatives do not add up.| The check does not pick the alternative; kube-scheduler does, so Pods of one PodSet can use different alternatives. |
| ProvisioningRequest | Unchanged. The ProvisioningRequest carries the PodSet's template with its claim, as for an `exactly` request. | The autoscaler, not Kueue, decides which alternative, and so which instance type, to provision for. |
| Partial admission, reclaimable Pods, elastic Workload slices | Same as an `exactly` request. | They change the Pod count, not the charge per Pod. |
| Resource transformations, `excludeResourcePrefixes`, `quotaCheckStrategy` ([KEP-7513](../7513-quota-check-strategy/README.md)) | Same as an `exactly` request. | The charge is a DRA charge like any other. |
| MultiKueue | Same as an `exactly` request. | A worker charges the Workload again with its own feature gate, mappings and ResourceClaimTemplates, so a worker missing any of them rejects the remote Workload. |

#### Feature gate and version skew

- The feature needs `KueueDRAIntegration`, and a cluster serving `firstAvailable` (on by default
  since Kubernetes 1.34).
- Turning the gate off, or downgrading to v0.20 where it is off by default, rejects pending
  `firstAvailable` Workloads again. Kueue still skips a request whose alternatives all name a
  class in `excludeDeviceClassNames`. An admitted Workload keeps its charge, which is recorded in
  `status.admission`.
- Before downgrading Kueue to a version before v0.20, which lacks this feature, release the
  `firstAvailable` Workloads and remove the gate from the configuration. An unknown feature gate
  stops kueue-controller-manager from starting.
- A MultiKueue manager with the gate on and workers with the gate off reserves quota for a
  `firstAvailable` Workload that no worker admits. The Workload holds that quota on the manager
  and does not run. Once the gate is Beta in v0.21, this happens with a v0.21 manager and v0.20
  workers. Turn the gate on in the workers before the manager.
- Once the gate is Beta in v0.21, an upgrade turns it on unless the configuration turns it
  off, so `firstAvailable` Workloads rejected under v0.20 become eligible for admission.
- From v0.21 the CEL device check also applies to `firstAvailable` requests, with the limits in
  [Notes/Constraints/Caveats](#notesconstraintscaveats-optional). It has no gate of its own.

#### Observability

An admitted Workload records its charge in `status.admission`, so the existing ClusterQueue usage
metrics include it. A rejected Workload is visible through the `Requeued` condition and its message.

#### Limitations

##### The charge lands on one flavor

Kueue assigns a PodSet one flavor per resource group, and its Pods carry that flavor's node labels.
When each alternative's devices sit behind a different flavor, only the alternative on the assigned
flavor can run, so the fallback happens between flavors rather than between devices. The charge is
the same either way. A fallback within one flavor needs that flavor's nodes to carry both kinds of
device, as in [Story 6](#story-6).

##### A reservation is not bound to the claim that gets created

A ResourceClaimTemplate deleted and recreated under the same name between the reservation and the
claim creation can produce a claim that differs from the one charged
([#13842](https://github.com/kubernetes-sigs/kueue/issues/13842)). This also holds for `exactly`
requests today.

### Quota for PodGroup claims

On Kubernetes 1.37, enable `GenericWorkload` and `DRAWorkloadResourceClaims`
and ensure the API server serves `scheduling.k8s.io/v1beta1` Workloads and PodGroups.
For a Job, also enable `WorkloadWithJob` in Kubernetes. For a JobSet, enable
`JobSetWorkloadAwareSchedulingAPI` in the JobSet controller (v0.13.1).

A Kueue Workload owns the charge for one PodGroup.
Before admission, a suspended Job may have no runtime PodGroup.
Read `spec.scheduling.resourceClaims` on a Job or the corresponding
`spec.scheduling.replicatedJobs[].job.resourceClaims` on a JobSet.
Check the controller owner UID and match the PodSet's count and claim references
against the owner. The group identity is scoped to that owner and reservation.

Match each Pod claim to a group entry by `name`, `resourceClaimName` and
`resourceClaimTemplateName`, following [KEP-5729](https://github.com/kubernetes/enhancements/issues/5729).
A matching entry contributes once to the group.
An unmatched Pod entry contributes once per Pod.
Two entries with different names generate two claims even if they use the same template.
Two Workloads using the same template each pay for their own group.

#### API

In `kueue.x-k8s.io/v1beta2`, record which Pod claims are shared in the Workload spec.
Each name refers to an entry in the same PodSet's `template.spec.resourceClaims`,
which already records the template reference. An empty set means all claims are
charged per Pod.

```go
type PodSet struct {
    // Existing fields omitted.

    // sharedResourceClaimNames lists the Pod claims charged once per PodGroup.
    // +listType=set
    // +optional
    SharedResourceClaimNames []string `json:"sharedResourceClaimNames,omitempty"`
}
```

Keep `resourceUsage` as the total reserved at admission.
Record the shared portion in the same status update so a new leader can recover
the charge even if the template has been deleted or replaced under the same name.

```go
type PodSetAssignment struct {
    // Existing fields omitted.

    // sharedResourceUsage is the part of resourceUsage charged once for the group.
    // If absent, all usage scales with the Pod count.
    // +kubebuilder:validation:MaxItems=256
    // +listType=map
    // +listMapKey=name
    // +optional
    SharedResourceUsage []SharedResourceUsage `json:"sharedResourceUsage,omitempty"`
}

type SharedResourceUsage struct {
    // name identifies the logical resource in resourceUsage.
    // +required
    Name corev1.ResourceName `json:"name,omitempty"`

    // quantity is the sum of the group's charges for this resource.
    // +required
    Quantity resource.Quantity `json:"quantity,omitempty"`
}
```

#### Validation

- Require explicit opt-in for new shared reservations. Enabling `AllAlpha` alone
  cannot confirm cluster support. With the gate off, new reservations use per-Pod accounting.
- Alpha supports a Job or a JobSet with one ReplicatedJob and one replica.
  Require one directly owned Workload, one fixed-size PodSet and one PodGroup.
  Reject ambiguous ownership, unmatched group entries and direct ResourceClaim references.
  Accept only template-generated group claims with count-based `exactly` requests.
- Before charging a claim once, verify that the recorded names exactly match the
  owner's shared entries using the name and template checks above. A Workload
  cannot opt into a lower charge by supplying names on its own.
- Only the scheduler writes the shared portion. It is immutable for the reservation.
  Require a positive admission count, a unique resource name with an assigned
  flavor and a positive whole quantity no greater than the total for that resource.
  On every update while quota is reserved, including status updates, the Workload
  webhook subtracts the recorded shared portion before checking divisibility by
  the admitted Pod count. This check applies even with `KueueDRAIntegrationSharedClaims` off.

#### Handling

When creating a Workload, Kueue records the shared claim names from the owner
and uses that set to calculate quota. Before resuming the owner, Kueue compares
the recorded set with the current declaration, alongside the Pod template and
count. Comparing totals alone would miss a switch between two equal-cost claims.

A suspended JobSet can change its sharing declaration without changing the Pod
template or count. On a mismatch, Kueue updates an unreserved Workload in place.
If quota is already reserved, Kueue deletes the stale Workload and creates a
replacement on a subsequent reconciliation. The JobSet stays suspended until
the replacement is admitted. If the JobSet changes after the comparison, the
resource version check on the resume patch forces Kueue to retry.

1. Before queueing, separate group and per-Pod charges for each logical resource.
   Include both in scheduling equivalence checks.
   If the group cannot be resolved or the combination is unsupported, keep the Workload
   out of the queue with `QuotaReserved=False`, `Requeued=False` and a warning event
   identifying the offending claim or configuration. Retry on input changes.
   A transient read error retries reconciliation without assuming a per-Pod charge.
2. Multiply the per-Pod charge by the number of Pods still counted and add the
   group charge once. Reserve both together. Repeated reconciliation and claim
   order must give the same result. Aggregate by logical resource after matching
   the entries, and write only nonzero shared quantities in resource name order.
3. On reclaim or cache rebuild, derive the per-Pod charge from the recorded
   total, shared portion and positive admission count.
   Divide the total minus the shared portion by that count.
   For 64 Pods using one device each
   plus eight shared devices, the reservation starts at 72. When 32 Pods become
   reclaimable, usage falls to 40. Keep the last eight until the reservation is released.
4. A gate change alone must preserve existing reservations. For a shared reservation,
   keep comparing the recorded names with the owner's current declaration even
   when the gate is off. For an existing per-Pod reservation, ignore the new field
   during comparison until quota release. Recompute on readmission.
   Before downgrading to a version that cannot read the new fields, disable new
   shared reservations and drain the existing ones. During upgrade, keep the gate
   off until the CRD and all managers support both fields.

#### Interactions

| Feature | Behavior for a shared claim in Alpha |
|---|---|
| Fair Sharing and Admission Fair Sharing | Use the same logical resource totals as quota accounting. |
| WaitForPodsReady and whole-Workload preemption | Keep the group charge through eviction until quota release. |
| TAS and DRA device feasibility | Reject both explicit TAS requests and implicit TAS in a TAS-only ClusterQueue before reserving quota. Per-node checks cannot model one allocation across Pods. |
| MultiKueue and ProvisioningRequest | Reject dispatch or provisioning for a shared claim until the target can honor the same scope. |
| Partial admission, partial preemption, elastic Workload slices and Concurrent Admission | Reject these combinations because they can split or duplicate the charge. |
| Capacity, counters and `firstAvailable` | Reject these requests on group entries. Per-Pod entries keep their existing valuation. |

Keep the existing exclusions for admin access and excluded DeviceClasses.
Other Job integrations keep their existing accounting until they provide the
[controller declaration](https://github.com/kubernetes-sigs/kueue/issues/13707)
and a unique [group mapping](https://github.com/kubernetes-sigs/kueue/issues/14201).

### Integration with Admission Fair Sharing

DRA logical resources participate in Admission Fair Sharing (AFS) when both DRA and AFS are enabled.
The logical resource from `deviceClassMappings.name` lands in the workload's admitted `ResourceUsage`,
and the AFS penalty accounting mechanism applies weights to all resources without filtering for DRA. This means
the existing `AdmissionFairSharing.ResourceWeights` configuration handles DRA resources naturally
without any additional API fields.

**Configuration Example:**
```yaml
admissionFairSharing:
  usageHalfLifeTime: 10m
  usageSamplingInterval: 5m
  resourceWeights:
    whole-gpus: 5.0  # GPUs are weighted 5x compared to default resources
resources:
  deviceClassMappings:
  - name: whole-gpus
    deviceClassNames:
    - gpu.example.com
```

When a workload with DRA resources is admitted, the logical resource usage (e.g., `whole-gpus`) is
tracked in `LocalQueue.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources` and factored
into admission ordering decisions. Administrators can use `resourceWeights` to express that GPU time
is more valuable than CPU time for fair sharing purposes.

### MultiKueue Integration

DRA workloads are supported with MultiKueue through the existing workload synchronization mechanism.
ResourceClaimTemplates and DeviceClasses must be deployed on worker clusters by users, and each worker needs the DRA driver, which publishes the `ResourceSlices`. Kueue does not sync any of these.
The manager and each worker read their own ResourceClaimTemplate of the same name, and Kueue does
not compare them. Users keep what these templates charge the same, or the manager and the worker
charge different amounts.

For a Workload in a ClusterQueue with a MultiKueue admission check, the manager cluster typically
does not have hardware nodes or DRA drivers publishing `ResourceSlices`. On the manager:
- **Source-less (device-count) mappings**: Kueue compiles CEL selectors in ResourceClaimTemplates to
  reject invalid expressions early, but leaves the CEL device availability check against
  `ResourceSlices` to the worker cluster (just as
  [DRA Device Feasibility](#what-the-check-does-not-decide) leaves the per-node device check to the
  worker). Like the TAS device check on a MultiKueue manager, this behavior is ungated. The manager
  reserves quota using the request's `count`, and each worker cluster runs the CEL availability
  check against its own `ResourceSlices` before admitting the dispatched Workload. If no worker has
  matching devices, the manager holds quota and each worker copy stays at `QuotaReserved=False` with
  reason `DRAResourcesUnresolved`.
- **Counter-based and capacity-based mappings**: Kueue still reads `ResourceSlices` on the manager
  to resolve `consumesCounters` or `RequestPolicy` values for quota charging. The counter and
  capacity charge paths have their own device count check, so even with this skip a manager without
  matching `ResourceSlices` stays at `QuotaReserved=False` with reason `DRAResourcesUnresolved`.

#### Prioritized list

Users do not need to know which alternative in `firstAvailable` a worker picks. They can create
the same ResourceClaimTemplate on every worker, and each worker's kube-scheduler picks the
alternative that its devices satisfy. Each worker needs every DeviceClass that an alternative
names, even one with no devices on that worker. kube-scheduler marks a Pod unschedulable when the
DeviceClass of any alternative does not exist, and it does not try the next alternative. Kueue on
the worker checks every DeviceClass before it reserves quota, so a worker without one keeps its
copy of the Workload inadmissible, and another worker can admit it.

Users can also give each worker a template with one `exactly` request for its own DeviceClass,
with the same `count` and logical resource, as [Story 8](#story-8) shows.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

##### Prerequisite testing updates

<!--
Based on reviewers feedback describe what additional tests need to be added prior
implementing this enhancement to ensure the enhancements have also solid foundations.
-->

#### PodGroup claim tests

- Unit and property tests permute claim entries, repeat reconciliation and vary Pod
  counts. Check exact matching, two names on one template and duplicate resource rejection.
  Switching which of two equal-cost claims is shared must invalidate the match.
- Integration tests cover both integrations, gate on and off, unsupported combinations
  and recovery from missing templates. Check 8 versus 512 and two groups charged 16.
  Test partial reclaim from 72 to 40 with a Job. For a single-replica JobSet,
  verify that finishing some Pods releases no quota before the child Job succeeds.
- For a suspended 64-Pod JobSet, remove the shared entry while leaving the Pod
  template unchanged. Before reservation, verify an in-place update. Repeat with
  an admission check holding an eight-device reservation. Completing the old check
  must not resume the JobSet. Verify release of the old reservation and a replacement
  Workload requesting 512 devices.
- Toggle the gate with a reservation in each mode. Verify that the reservation
  survives the toggle and that removing a shared entry still prevents stale admission.
  With the gate off, update the status of a Workload holding 72 devices for 64 Pods.
  The webhook must accept the update because subtracting the eight shared devices leaves 64.
- Verify that a shared claim gets no reservation with an explicit topology request
  or in a TAS-only ClusterQueue without a topology request.
- Add a dedicated variant of `test-e2e-dra-baseline` for shared claims. Keep the DRA
  example driver and CDI configuration. Generate one kind configuration with both
  `resource.k8s.io/v1` and `scheduling.k8s.io/v1beta1` enabled in the same API server
  runtime configuration. Enable `GenericWorkload`, `WorkloadWithJob` and
  `DRAWorkloadResourceClaims` in Kubernetes, `JobSetWorkloadAwareSchedulingAPI` in
  JobSet, and both `KueueDRAIntegration` and `KueueDRAIntegrationSharedClaims` in Kueue.
  Verify that all Pods reference one claim. Replace the template after allocation
  and restart Kueue. Compare the old and new claims with queue usage through
  eviction, quota release and readmission. After Job completion, check the claim
  and queue usage separately before and after deleting the Job.

#### Unit Tests

<!--
In principle every added code should have complete unit test coverage, so providing
the exact set of tests will not bring additional value.
However, if complete unit test coverage is not possible, explain the reason of it
together with explanation why this is acceptable.
-->

<!--
Additionally, try to enumerate the core package you will be touching
to implement this enhancement and provide the current unit coverage for those
in the form of:
- <package>: <date> - <current test coverage>

This can inform certain test coverage improvements that we want to do before
extending the production code to implement this enhancement.
-->
- pkg/cache/queue/manager.go: 09/17/2025 - 61.5%
- pkg/config/validation.go: 09/17/2025 - 97.3%
- pkg/controller/core/workload_controller.go: 09/17/2025 - 55.8%
- pkg/dra/claims.go: 09/17/2025 - 83.3%
- pkg/dra/extended_resources.go: TODO (pkg/dra overall: 89.6%)
- pkg/workload/workload.go: 09/17/2025 - 72.3%
- pkg/cache/scheduler/simulator: 09/16/2026 - 80.0%

Package coverage this scope touches, measured on 2026-09-02 with `go test -cover`:

- pkg/cache/queue: 83.3%
- pkg/config: 89.9%
- pkg/controller/core: 53.8%
- pkg/dra: 66.7%
- pkg/workload: 63.2%

#### Integration tests

Integration tests in Kueue use controller-runtime's envtest framework, which provides a real Kubernetes API server
without requiring kubelet or other cluster components. While DRA device allocation requires kubelet plugins, the core
DRA integration functionality for Kueue can be tested at the integration level by:

- Testing Configuration API validation for device class mappings
- Verifying workload admission logic with DRA ResourceClaimTemplates
- Testing quota enforcement against device class mappings
- Validating resource counting and flavor assignment for DRA resources
- Testing error scenarios (feature gate disabled, unsupported ResourceClaims, unmapped device classes)
- Verifying DRA workload processing in Reconcile loop vs event handlers

The integration tests focus on Kueue's quota management and admission logic rather than actual device allocation,
using mock ResourceClaimTemplates and DeviceClasses to simulate DRA workloads. Key test scenarios include:

- Configuration validation: Testing device class conflict detection
- Workload inadmissibility: Testing various error conditions and proper WorkloadInadmissible condition setting
- Resource preprocessing: Verifying correct device count calculation from ResourceClaimTemplates
- Queue integration: Testing workload admission with preprocessed DRA resources
- Extended Resources: Testing extended resource detection, DeviceClass lookup, and resource translation
- Late DeviceClass creation: Testing workload inadmissibility when DeviceClass does not exist
- CEL validation: Testing CEL compilation errors, evaluation against ResourceSlice devices, and rejection
  of workloads with unsatisfiable CEL selectors, as well as leaving the ResourceSlice availability
  check to the worker (while still rejecting invalid CEL syntax on the manager) when the
  ClusterQueue has a MultiKueue admission check
- DRA disabled rejection: Testing that workloads with ResourceClaimTemplates or ResourceClaims are
  rejected as inadmissible when `DynamicResourceAllocation` is off and `KueueDRARejectWorkloadsWhenDRADisabled` is on,
  and that non-DRA workloads are still admitted normally
- Partitionable devices: Testing `sources` config validation on `deviceClassMappings`
  (required fields, duplicate driver+name tuples, device selector CEL compilation
  at config load time, exactly one source type set)
- Extended resources with counter sources rejection: extended resource request resolved to a
  DeviceClass with counter sources is marked inadmissible
- Counter consumption: Verifying counter charge from matched devices' `consumesCounters`,
  device selector-based pre-filtering,
  maximum consumption across matched devices, count multiplication for `count > 1`
- Unified quota: Whole-GPU and MIG DeviceClasses sharing one quota pool via single
  `deviceClassMappings` entry with counter sources
- Counter inadmissibility: Workload inadmissible when ResourceSlice data is unavailable,
  pool is incomplete, configured `name` has no match in devices, or device has no
  `consumesCounters` not present on matched device
- ResourceSlice handling: Pool completeness via generation and resourceSliceCount,
  correct filtering by driver name
- Consumable capacity: Explicit capacity request charged correctly, default charge
  when no capacity request specified, rounding per `ValidValues` policy,
  `ValidRange` with `Step` alignment, `Max`/`ValidValues` exceeded marked inadmissible,
  count multiplication for `count > 1`, negative and overflow clamping
- Capacity validation: Capacity source rejected when CC gate disabled, valid
  multi-dimension capacity sources accepted, counter+capacity mixing rejected,
  capacity source field validation (name, driver, deviceSelector)
- Extended resources with capacity sources rejection: extended resource request
  resolved to a DeviceClass with capacity sources is marked inadmissible
- Capacity device-count skip: device-count charge skipped when capacity sources
  are configured for the DeviceClass (prevents double-counting)
- DRA device feasibility: a Workload whose ResourceClaims no node can satisfy stays pending
  and reports `draNoFit` rather than a generic no-fit, one whose claims a single node can
  satisfy is assigned to that node, and a Workload without claims is assigned to any node
- DRA device counts, in the scheduler-library suite: a Workload whose Pods need more devices
  than any node has stays pending, a Workload is not admitted onto the devices of an
  admitted Workload whose Pods are not bound yet, and a higher-priority Workload preempts
  the Workload holding the devices and is admitted on them
- `firstAvailable`: a Workload charged the `count` its alternatives share once; Workloads
  rejected for alternatives whose `count` differs and for alternatives mapped to different
  logical resources; a Workload rejected while no alternative matches enough devices,
  and admitted on a retry after a matching ResourceSlice appears; and, with
  `KueueDRADeviceFeasibility` on, a node feasible when one alternative fits on it by itself
- Excluded DeviceClasses: a Workload whose claim takes every device of a listed class with
  `allocationMode: All` is admitted on its other quota and charged nothing for that class.
  An `ExactCount` request on a listed class is not charged either. A listed class with a CEL
  selector and no matching `ResourceSlices` is admitted. A `firstAvailable` request whose
  alternatives are all listed is admitted with `KueueDRAIntegrationPrioritizedList` off, and
  one mixing listed and other classes is rejected. A request for an extended resource backed
  by a listed class is not charged, with or without other charged requests. The
  kube-apiserver rejects a `ResourceClaimTemplate` with an invalid CEL selector, so unit tests
  cover that case

#### E2E Test

Use existing dra-example-driver or Kubernetes test driver for e2e testing. For partitionable
devices, integration tests create ResourceSlice objects directly via the API since no test
driver publishes `SharedCounters` yet
([kubernetes-sigs/dra-example-driver#150](https://github.com/kubernetes-sigs/dra-example-driver/pull/150)
tracks adding this). This follows the same pattern as upstream K8s integration tests in
`test/integration/dra/`.

For `firstAvailable`, an e2e test added for Beta forces the fallback: two Pods ask for one device
of a preferred DeviceClass or else one of a fallback DeviceClass, on a node with one device of
each. It asserts that each alternative is allocated once and that the Workload is charged 2.
A MultiKueue e2e test dispatches a `firstAvailable` Workload to a worker and asserts that the
worker charges the shared `count`. A second one gives the workers different devices: the preferred
DeviceClass is missing on one worker and matches no device on the other. It asserts that the
Workload runs on the second worker with the fallback alternative and is charged the shared `count`.

For `KueueDRADeviceFeasibility`, the `test/e2e/dra/tas` suite runs the dra-example-driver
with two GPUs on each of two nodes. It asserts that four Pods of one GPU each run two per
node, that two Jobs of two such Pods admitted one after the other run on different nodes,
and that a higher-priority Job preempts one Job, not two, to get its devices.

### Graduation Criteria

#### Alpha

##### KueueDRAIntegration

###### v0.14

- ResourceClaimTemplate-based DRA quota accounting
- support v1 API of DRA in core k8s
- initial e2e tests for baseline scenario

##### KueueDRAIntegrationExtendedResource

###### v0.17

- DeviceClass auto-discovery via field indexer on `extendedResourceName`
- extended resource detection and resource translation
- double-counting prevention with `deviceClassMappings`

###### v0.18

- event-driven DeviceClass tracking for late DeviceClass creation
- DRABackedResources cache to ensure non-DRA workloads with domain-qualified resources
  skip DRA processing
- workload index by extended resource names for targeted DeviceClass event handling
- integration and e2e tests for DeviceClass lifecycle scenarios

##### KueueDRAIntegrationPartitionableDevices

###### v0.18

- support for partitionable devices via counter-based quota (KEP-4815, beta in k8s 1.36)
- CEL expression validation against ResourceSlice devices
- event-driven requeuing of inadmissible workloads on ResourceSlice changes

##### KueueDRAIntegrationConsumableCapacity

###### v0.19

- support for consumable capacity devices via capacity-based quota (KEP-5075, beta in k8s 1.36)
- rounding per RequestPolicy (ValidValues and ValidRange with Step) to prevent quota gaming
- multiple capacity sources on a single mapping (same dimension, different device
  selectors, summed into one quota resource)
- reuses the existing ResourceSlice controller from partitionable devices; capacity
  source drivers are added to the watched driver set at startup
- integration and e2e tests

##### KueueDRADeviceFeasibility

###### v0.20

- per-node device feasibility for Workloads using ResourceClaimTemplates or DRA-backed
  extended resources, so quota is not reserved for a Workload kube-scheduler cannot place
- requires `KueueDRAIntegration`, `TopologyAwareScheduling` and
  `TASNodeFeasibilityForAllLevels`; enabling it without them is rejected at startup
- requeue Workloads rejected for devices when ResourceSlices, DeviceClasses or
  ResourceClaims change
- unit and integration tests

###### v0.21

- per-node device counts
- take the devices of admitted Workloads whose Pods are not bound yet, and of Workloads
  placed earlier in the same scheduling cycle
- release a preempted Workload's devices, and with `TASResidualPodAccounting` on, count
  claims the resourceclaim controller is still deallocating as free when deciding whether to
  wait. KEP-5690 tracks the same gap for kube-scheduler
- unit, integration and e2e tests for device counts, devices of admitted Workloads and
  release on preemption

##### KueueDRAIntegrationDeviceTaints

###### v0.20

- honor device taints and request tolerations in the per-node device check, for taints
  published in ResourceSlices and taints applied by DeviceTaintRules
- apply DeviceTaintRules served as `resource.k8s.io/v1` to the ResourceSlices, as
  kube-scheduler's `resourceslice/tracker` does
- with the gate off, the check ignores device taints and tolerations
- requeue Workloads rejected for tainted devices when a DeviceTaintRule is created, updated
  or deleted
- requires `KueueDRADeviceFeasibility`; enabling it while that gate is off is rejected at
  startup
- unit and integration tests

##### KueueDRAIntegrationPrioritizedList

###### v0.20

- quota for `firstAvailable` requests whose alternatives ask for the same `count` on one logical
  resource under source-less mappings (KEP-4816, GA in k8s 1.36)
- reject every other `firstAvailable` request as [What is rejected](#what-is-rejected) lists, with
  a message naming the rejected field
- requires `KueueDRAIntegration`; enabling it without that gate is rejected at startup
- user documentation stating that the feature is experimental and not for production use
- unit and integration tests

##### KueueDRAExcludeDeviceClasses

###### v0.21

- `excludeDeviceClassNames` in the Kueue Configuration, validated as
  [Excluded DeviceClasses](#excluded-deviceclasses) describes
- no charge and no rejection for requests on a listed class, including `firstAvailable` requests
  whose alternatives are all listed, and no `ResourceSlice` CEL check for them
- requires `KueueDRAIntegration`. Enabling it without that gate is rejected at startup
- user documentation stating that the feature is experimental, that MultiKueue managers and
  workers need the same list, and that without per-node device counts TAS can place more
  `All` Pods on a node than will run, and preemption does not free a victim's devices
- unit and integration tests

##### KueueDRAIntegrationSharedClaims

- The gate defaults to off and documentation includes a cluster compatibility check.
- The [WAS concepts page](../../site/content/en/docs/concepts/workload_aware_scheduling.md)
  has a section explaining when Kueue reads shared claim declarations from
  `spec.scheduling` for Jobs and JobSets and how it counts them.
- The [PodGroup claim tests](#podgroup-claim-tests) pass for each applicable integration.

#### Beta

##### KueueDRAIntegration

###### v0.18

- feature gate enabled by default
- support integration with MultiKueue
- e2e tests
- CEL expression validation against ResourceSlice devices

##### KueueDRAIntegrationExtendedResource

- feature gate enabled by default

##### KueueDRAIntegrationPartitionableDevices

- feature gate enabled by default
- consolidate ResourceSlice listing between CEL validation and counter processing
  into a shared request-scoped cache, eliminating duplicate API calls within a
  single workload reconciliation.
- extend CEL validation path to use driver-based indexed ResourceSlice listing for
  DeviceClasses with counter sources, instead of listing all ResourceSlices
  unfiltered. When a broader listing is already cached, per-driver requests filter
  from cached results.
- iterate all ConsumesCounters entries per device, consistent with the upstream K8s
  allocator behavior. Takes MAX across all matching counter sets per device.
- support multi-counter tracking by relaxing the DeviceClass uniqueness constraint
  across mappings when both have counter sources with different counter names,
  allowing memory and compute as separate quota resources for the same DeviceClass

##### KueueDRAIntegrationConsumableCapacity

- feature gate enabled by default
- support independent capacity dimensions by relaxing the DeviceClass uniqueness
  constraint across mappings when both have capacity sources with different capacity
  names, allowing memory and cores as separate quota resources for the same DeviceClass
- keep counter and capacity mappings on separate quota resources. A counter charges
  what the device consumes and a capacity source charges what the request asks for,
  so one quota resource fed by both would mix two charging models
- share ResourceSlice listing between CEL validation, counter and capacity processing
  through the request-scoped cache that partitionable devices added
- measure the capacity charge per reconciliation with
  `BenchmarkDetermineCapacityResourcesForWorkload` before caching `deviceSelector` or
  `RequestPolicy` results. At 512 matched devices, listing ResourceSlices takes about
  half of the time and `deviceSelector` evaluation about 40%. `RequestPolicy` rounding
  takes under 1%, so Kueue adds no cache
- show the rounded charge in the Workload's `status.resourceRequests` and
  `status.admission`, and log when rounding raises an explicit request, without a new
  event or condition

##### KueueDRADeviceFeasibility

- feature gate enabled by default
- with the gate on, Workloads that use no devices are placed and preempted as with it
  off
- with the gate on, Workloads that use no devices, including ones that request extended
  resources a device plugin serves, cost at most 1% more allocations per scheduling cycle
  than with it off, measured with `BenchmarkSchedulerTAS` run with the gate on and off
- integration tests with `SchedulerLibraryIntegration` off as well as on
- decide how the check works for a ClusterQueue that uses the scheduler library's
  assignment planner, which places Workloads without it: run it there, or reject the
  combination
- give back the devices of a preempted Workload whose Pods have a child object as their
  controller, such as a JobSet, for example by following the owner chain from the Pod to
  the Workload
- decide how to take the devices of admitted Workloads when the Topology does not declare
  `kubernetes.io/hostname`
- decide whether to bound per-node allocation attempts, as kube-scheduler bounds its own
  with a deadline
- decide how to keep kube-scheduler from picking other devices than Kueue took for an
  admitted Pod that is not bound yet, for example by nominating the devices on the
  ResourceClaim once Kubernetes supports it
- reduce the allocations of the check in each scheduling cycle by at least 20% from v0.21.
  The quantity is `Attempts_count` + `Attempts_take` in [Cost](#cost). `BenchmarkSchedulerTAS`
  times a scheduling cycle and does not report these counts, and neither it nor the
  scheduler performance tests create ResourceSlices with shared counters. The comparison
  counts allocator calls during those runs and includes a shared-counter case. In each cycle, Kueue:
  - lists and copies every ResourceSlice, ResourceClaim and DeviceClass, and every
    DeviceTaintRule while `KueueDRAIntegrationDeviceTaints` is on, once a Workload that
    uses devices is checked

  Options include keeping these objects and the taken devices across cycles, and counting
  the matching devices directly for requests without constraints or counters

##### KueueDRAIntegrationDeviceTaints

- feature gate enabled by default. This waits for `KueueDRADeviceFeasibility` to be enabled
  by default, because a gate that is on by default cannot depend on one that is off.
- apply the rules to a cached copy of the ResourceSlices instead of listing and patching
  them every scheduling cycle
- decide how Kueue handles an admitted Workload whose Pods a `NoExecute` rule evicts
- e2e tests covering that a rule keeps a Workload off the devices it taints, and that
  removing the rule lets the Workload in

##### KueueDRAIntegrationPrioritizedList

- feature gate enabled by default
- keep rejecting these alternatives, so the Beta default does not change:
  - alternatives whose `count` differs
  - alternatives mapped to different logical resources, such as an A100 or else a B300 budgeted
    apart
  - alternatives with a `counter` or `capacity` source
- supporting any of the alternatives above needs its own Alpha feature gate, and first needs:
  - no over-accounting: quota, borrowing, Fair Sharing, the Admission Fair Sharing entry penalty,
    and preemption for both the preemptor and its victims see the alternative that runs, not the
    largest. The allocator constraint proposed upstream
    ([kubernetes/kubernetes#141510](https://github.com/kubernetes/kubernetes/issues/141510),
    [kubernetes/kubernetes#142339](https://github.com/kubernetes/kubernetes/pull/142339)) targets
    custom schedulers rather than kube-scheduler, so Kueue solves this itself: by charging each
    flavor only for the alternatives its nodes can run, as the per-node device check can tell, by
    adjusting the charge once the claims are allocated, or both
  - TAS features that place Pods by count (`TASBalancedPlacement`, `TASTopologySpreading`,
    `TASMultiLayerTopology`, `TASNodeFeasibilityForAllLevels`) count devices per alternative once
    they count devices, or reject such Workloads
  - a ProvisioningRequest provisions for the alternative Kueue charged
- check a `firstAvailable` request with a CEL selector on every alternative against the devices
  in the cluster, as for `exactly` requests
- support MultiKueue as for `exactly` requests
  ([MultiKueue Integration](#multikueue-integration)), with an e2e test
- keep the charge unbound to the claim that gets created, as for `exactly` requests
  ([#13842](https://github.com/kubernetes-sigs/kueue/issues/13842), see
  [A reservation is not bound to the claim that gets created](#a-reservation-is-not-bound-to-the-claim-that-gets-created))
- keep rejection in the workload controller, as for `exactly` requests. The Workload webhook does
  not read ResourceClaimTemplates, and a template can be created after its Workload
- user documentation drops the experimental note and describes the CEL device check and
  MultiKueue support
- e2e tests covering that kube-scheduler falls back to the next alternative and that the
  Workload is charged the shared `count` either way

##### KueueDRAExcludeDeviceClasses

- feature gate enabled by default
- feedback from users running companion devices, such as RDMA NICs or ComputeDomain
  channels, alongside accelerator quota
- TAS places no more `All` Pods on a node than will run, and preemption frees a victim's
  devices, through the v0.21 work for [KueueDRADeviceFeasibility](#kueuedradevicefeasibility), or
  that gate is still disabled by default. The user documentation names the two cases where
  this does not hold: a Topology that does not declare `kubernetes.io/hostname`, and a
  ClusterQueue that uses the scheduler library's assignment planner
- e2e tests covering a Pod with an `allocationMode: All` claim on a listed class next to a
  charged device

##### KueueDRAIntegrationSharedClaims

- Kueue can verify effective group sharing before reservation without an administrator assertion.
- Each integration that declares group claims supplies an unambiguous mapping or rejects them.
- Upgrade, downgrade and template replacement tests cover existing reservations.
- All reported accounting bugs are fixed before the gate defaults to on.

#### GA

##### KueueDRAIntegration

- the feature gate in stable
- TAS + DRA integration and testing
- re-evaluate support for AdminAccess requests
- re-evaluate support for AllocationMode All
- re-evaluate closing the admission-scheduling timing gap via scheduler-library
  integration
- re-evaluate requeueing a Workload that the CEL device check rejected when a matching
  ResourceSlice appears, instead of waiting for the error backoff

##### KueueDRAIntegrationExtendedResource

- the feature gate in stable
- user adoption feedback confirms stability
- re-evaluate DeviceClass watcher performance at scale

##### KueueDRAIntegrationPartitionableDevices

- the feature gate in stable
- user adoption feedback with MIG workloads confirms counter-based quota accuracy
- re-evaluate MAX-based counter charging for heterogeneous device profiles. Accurate
  charging requires knowing which device the scheduler will allocate. Depends on
  scheduler-library integration ([#12422](https://github.com/kubernetes-sigs/kueue/issues/12422)).
- re-evaluate pool-aware flavor assignment for counter resources. Connecting
  ResourceSlice pools to flavors requires scheduler-library awareness of which
  node a workload will land on. Depends on scheduler-library integration
  ([#12422](https://github.com/kubernetes-sigs/kueue/issues/12422)).

##### KueueDRAIntegrationConsumableCapacity

- the feature gate in stable
- re-evaluate MAX-based capacity charging across devices with different `RequestPolicy`.
  Accurate charging requires knowing which device the scheduler will allocate, as for
  partitionable devices
- charge a `DRAFractionalCapacityRange` policy in its own units instead of whole units

##### KueueDRAIntegrationPrioritizedList

- the feature gate in stable
- user adoption feedback confirms the charge matches what runs

##### KueueDRADeviceFeasibility

- the feature gate in stable
- re-evaluate running kube-scheduler's `dynamicresources` plugin with the other simulated
  node filters, with Kueue serving its device state as the `SharedDRAManager`, once
  `SchedulerLibraryIntegration` graduates. This also covers Workloads that the
  scheduler-library places with `SchedulerLibraryDeepIntegration`

## Implementation History

- Initial draft on September 16th 2024 by @kannon92
- Implementation development: September-December 2024
- Design evolution from standalone CRD to Configuration API approach: October 2024
- Alpha implementation completed: December 2024
- KEP updated to reflect actual implementation: September 2025 by @alaypatel07
- Extended Resources implementation: January 2026 by @sohankunkerkar
- Integration with Admission Fair Sharing: April 2026 — added integration tests and documentation
  confirming DRA logical resources work with existing `AdmissionFairSharing.ResourceWeights`
- CEL expression validation support added: April 2026 by @kannon92
- Promoted KueueDRAIntegration to Beta: May 2026 by @sohankunkerkar
- Partitionable devices support: May 2026 by @sohankunkerkar
- `KueueDRARejectWorkloadsWhenDRADisabled` feature gate added: May 2026 by @kannon92 — rejects DRA workloads
  when the `DynamicResourceAllocation` feature gate is disabled to prevent silent quota bypass
  (see [#10504](https://github.com/kubernetes-sigs/kueue/issues/10504))
- Promoted KueueDRAIntegrationExtendedResource to Beta: July 2026 by @PannagaRao
- Consumable capacity design: July 2026 by @sohankunkerkar — added KEP-5075 integration
  for software-level device sharing
- Promoted KueueDRAIntegrationPartitionableDevices to Beta: July 2026 by @PannagaRao
- `firstAvailable` quota design: July 2026 by @thc1006 and @sohankunkerkar
  (see [#13599](https://github.com/kubernetes-sigs/kueue/issues/13599))
- DRA device feasibility: September 2026 by @sohankunkerkar — added per-node device
  checking before admission, so quota is not reserved for unplaceable Workloads
- Device taints in device feasibility: September 2026 by @sohankunkerkar, gated by
  `KueueDRAIntegrationDeviceTaints` so they graduate separately from the check
- Skip DRA CEL availability check on MultiKueue manager: October 2026 by @ekam-walia —
  skip `ResourceSlice` CEL availability check for ClusterQueues with a MultiKueue admission check
  (see [#17769](https://github.com/kubernetes-sigs/kueue/issues/17769))
- Promoted KueueDRAIntegrationConsumableCapacity to Beta: October 2026 by @sohankunkerkar
- Consumable capacity per-dimension quota: October 2026 by @sohankunkerkar
- Excluded DeviceClasses: November 2026 by @7xuanlu, following the design by
  @sohankunkerkar in [#18171](https://github.com/kubernetes-sigs/kueue/issues/18171)
- Promoted KueueDRAIntegrationPrioritizedList to Beta: November 2026 by @sohankunkerkar
- Device counts, devices of admitted Workloads and release on preemption for
  `KueueDRADeviceFeasibility`: November 2026 by @sohankunkerkar

**Key Design Evolution:**
- **Original Design**: Standalone DynamicResourceAllocationConfig CRD with runtime ambiguity resolution
- **Final Implementation**: Configuration API extension with strict validation and conflict prevention
- **Architecture Decision**: DRA processing moved to Reconcile loop for proper error handling
- **Scope Refinement**: ResourceClaims support removed, focus on ResourceClaimTemplates only
- **Extended Resources**: Added support for workloads requesting DRA devices via `resources.requests`
  using DeviceClass `extendedResourceName` field (alpha in k8s 1.35)

## Drawbacks

**Configuration Restart Requirement**: Changes to device class mappings require controller restart, which may cause brief service interruption. This is acceptable for alpha feature but should be addressed in future versions.

**ResourceClaims Not Supported**: Users with existing ResourceClaim-based workloads cannot use Kueue quota management and must migrate to ResourceClaimTemplates.

**Limited Dynamic Reconfiguration**: Unlike some other Kueue features, DRA configuration cannot be changed dynamically and requires controller restart.

## Alternatives

### Adding the dynamicresources Plugin to the Simulated Filters

Kueue already runs kube-scheduler's node filters through the scheduler-library:
`nodeunschedulable`, `tainttoleration`, `nodeaffinity` and `nodeports`. Adding
`dynamicresources` to that set would cover devices through the same mechanism as the other
filters, instead of a second code path.

It does not work before the Pods exist. The plugin walks `pod.Spec.ResourceClaims` and
fetches the ResourceClaim object each entry names; for a template-backed entry that object
is created by the Pod controller when the Pods are created, and its generated name is read
from `pod.Status.ResourceClaimStatuses`. Kueue decides before any of that exists, when it
has only the PodSet template.

The scheduler-library now lets the caller supply the `SharedDRAManager` that the plugin
reads claims through ([scheduler-library#35](https://github.com/kubernetes-sigs/scheduler-library/pull/35)).
Two things still stop Kueue from using the plugin:

- Kueue's virtual Pods keep the template's claim references, but no ResourceClaim exists
  for them, and their status has no `ResourceClaimStatuses`. Kueue would have to make up
  both for each candidate Pod and serve the claims through the manager.
- The plugin could run only in the scheduler-library simulator, which
  `SchedulerLibraryIntegration` gates, and that simulator does not enable it today. That
  gate is Alpha, and a check that is on by default at Beta cannot depend on it.

Kueue therefore calls `structured.Allocator` directly, the same allocator the plugin
builds, and resolves the claims from the PodSet template instead of from Pod status.
Re-evaluating the plugin with the other node filters is a GA criterion. Running it would keep
the two in step by construction rather than by sharing an allocator.

### Charging alternatives that differ in count

Kueue rejects a request whose alternatives differ in `count`. The charges considered:

- **The largest `count`**, which Kubernetes `ResourceQuota` uses. It never under-charges, but the
  fallback costs quota for the Workload's life: "one device, else two" reserves two, preempts for
  two and is accounted two under Fair Sharing while it may run on one. It stays a candidate once
  the over-accounting criterion for alternatives whose `count` differs is met.
- **The first alternative's `count`**: rejected, since "one device, else two" reserves one and can
  be allocated two.
- **Deferring the charge, or shrinking it after allocation**: deferred until these alternatives
  are supported. Quota is reserved
  before any ResourceClaim exists, and shrinking needs a way to observe the claims and update
  admitted usage.
- **The worst case of `allocationMode: All`**, the 32 devices Kubernetes `ResourceQuota` assumes:
  rejected, because reserving 32 devices for a request that may take one blocks admission for
  capacity nobody uses.

A charge below the largest `count` is correct only if the alternative that runs is the one Kueue
charged. The mechanisms considered to make them match:

- **Picking the alternative per flavor at admission**: deferred until these alternatives are
  supported. A flavor whose nodes run only one alternative is charged for it, and the fallback
  moves from kube-scheduler to Kueue. Nodes that run several alternatives still need shrinking.
- **Predicting kube-scheduler's choice with the same allocator**: rejected as the only mechanism.
  After admission, another Pod or a device failure can make kube-scheduler fall back to an
  alternative that Kueue did not charge.
- **Kueue writing the allocation into the ResourceClaim**: rejected. Kueue cannot see the
  allocations kube-scheduler holds in flight, so two Pods can get one device, and kube-scheduler
  can clear the allocation when the Pod fits no node.
- **A ConcurrentAdmission variant per alternative**
  ([KEP-8691](../8691-concurrent-admission/README.md)): rejected. A variant is the same Pod spec
  against other flavors, and ResourceClaimTemplates are immutable, so Kueue cannot give a variant
  a claim with one alternative. kube-scheduler can still pick any alternative, whichever variant
  was charged.

### Webhook Rewriting Extended Resources to ResourceClaimTemplates

For extended resources support, an alternative approach was considered: use Kueue's existing
mutating webhook to rewrite extended resource requests (e.g., `example.com/gpu: 1`) into
ResourceClaimTemplate references at admission time. This would eliminate the need for a
separate DeviceClass resolution path in Kueue, since the existing ResourceClaimTemplate
processing would handle quota accounting.

This approach was rejected for several reasons:
1. Creating a ResourceClaimTemplate from a webhook is a side effect, violating the
   `sideEffects: None` declaration on Kueue webhooks.
2. Late DeviceClass creation cannot be handled. If the DeviceClass does not exist when the
   webhook fires, the webhook must either reject the workload (creating an ordering
   dependency on admin configuration) or pass it through unchanged (requiring a controller
   fallback that duplicates the logic).
3. Webhook ordering and reinvocation issues with external frameworks that modify pod specs
   after Kueue's webhook runs.
4. DRA processing in Kueue follows the pattern of handling logic in the Reconcile loop
   rather than event handlers or webhooks, enabling proper error handling and retry.
5. It goes against the architectural direction of reducing webhook surface area in Kueue.

### ResourceClaim By Count

Keeping a tally of the resource claims for a given workload could be another mechanism for enforcing quota.
However, the issue with this is that resource claims are namespaced scoped, to enforce quota usage across namespaces
kueue need to rely on a cluster-scope resource.

Additionally, ResourceClaims capture the intent of the user on what kind of device is request. The request could mean
anything from one small allocatable device to several devices or entire resource pool. Therefore, tracking the number
of requests becomes non-intuitive. The need is to count devices going to be allocated to those requests.

### Using devices in ResourceSlice to Count

DRA drivers publish resources for each node, which could be used as a mechanism for counting resources. However, in DRA
implementation, ResourceSlices are used for driver/scheduler communication. The only way users can request dynamic
resources is via ResourceClaims. ResourceClaims does not have the notion of what devices will be allocated a priori.

Enforcing quota requires two inputs, 1) user request and 2) system usages. With using ResourceSlice, the first
requirement
is missing.

### Using a CEL expression

Cluster admin might have to create new deviceclass for narrowing set of target devices in existing device class for
setting quota. Moreover, when existing users use the old device classes, they might have to migrate to the new
deviceclass.
For example, assume gpu.example.com deviceclass exists, and each device has device attribute "memory" there are existing
users who have resourceclaims with the deviceclass and selector like this:
```yaml
kind: ResourceClaim
name: one-large-gpu
spec:
  devices:
    requests:
    - name: gpu-large
      exactly:
        deviceClassName: gpu.example.com
        selectors:
        - cel:
            expression: device.attributes["memory"] >= 80g
```

Now, if Kueue admin wants to set quota for gpu.example.com devices with device.attribute["memory"]>=80g, Kueue admin
might have to create a device class and use the new device class in clusterqueue:

```yaml
kind: DeviceClass
name: large-gpu.example.com
spec:
  selectors:
  - cel:
      expression: device.driver == "gpu.example.com" && device.attributes["memory"] >= 80g
```

Then, existing users might have to migrate/switch their ResourceClaim with large-gpu.example.com device class from
existing one.

For minimizing user impact, there could be an API change that allows CEL expression along with deviceclass name in
defining the Kueue quota, like this:
```yaml
kind: Device
nominalQuota: 2
devices:
  # We might be able to extend this object to support
  # partitionable devices, etc. in the future??
- className: gpu.example.com
  selectors:
  - cel:
      expression: device.attributes["memory"] >= 80g
```

This indeed improves the user experience, but with a cel expression like that, whether a device having attributes that
evaluates the cel expression to true or not, will only be available after the scheduler allocates the device for the
claim. Kueue needs to know the device and count it before admitting the workload and hence before it hits the
kube-scheduler. Any inclusion relationship between two boolean formulae in ResourceClaim and ClusterQueue cannot be
assumed.

For example, assume the following ResourceClaim and ClusterQueue exist. In this situation, it is clear that there could
be both cases where the allocation result consumes and does not consume the quota (i.e. this means we have to wait for
the allocation result).

```yaml
kind: ResourceClaim
name: one-mid-or-large-gpu
spec:
  devices:
    requests:
    - name: middle-or-large-gpu
      exactly:
        deviceClassName: gpu.example.com
        selectors:
        - cel:
            expression: 50g < device.attributes["memory"] and device.attributes["memory"] <= 100g
---
kind: Device
devices:
- className: gpu.example.com
  selectors:
  - cel:
      expression: device.attributes["memory"] <= 80g
```

### Defining DeviceClass mapping in ClusterQuota

The definition of what DeviceClasses construct a DRA device could be in ClusterQuota just before declaring the nominal
count for the device.

```golang
type DynamicResourceMapping struct {
	// Name is the resource name of this mapping. This will be referred in ClusterQueue
	// and Workload status
	Name corev1.ResourceName `json:"name"`

	// deviceClassNames lists the names of all the device classes that will count against
	// the quota defined in this resource
	// +listType=atomic
	DeviceClassNames []corev1.ResourceName `json:"deviceClassNames"`
}

type ResourceFlavorSpec struct {
	// dynamicResources defines Kubernetes Dynamic Resource Allocation resources
	// +optional
	// +featureGate=DynamicResourceStructuredParameters
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	DynamicResources []DynamicResourceMapping `json:"dynamicResources,omitempty"`
}
```

This presents a problem where the same resource name could be used to define DeviceClasses A and B in one ClusterQueue
and DeviceClasses C, D and E in another ClusterQueue leading to conflicts. Since the mapping resource name to list of
DeviceClasses is not shared, it is hard to implement borrowing as it becomes very non-deterministic. Hence, this
approach
is not feasible.

### Using ResourceFlavor for DeviceClass Mapping

An earlier design considered embedding device class mappings directly in the ResourceFlavor API instead of creating
a separate DynamicResourceAllocationConfig CRD:

```golang
type DynamicResourceMapping struct {
	// Name is the resource name of this mapping. This will be referred in ClusterQueue
	// and Workload status
	Name corev1.ResourceName `json:"name"`

	// deviceClassNames lists the names of all the device classes that will count against
	// the quota defined in this resource
	// +listType=atomic
	DeviceClassNames []corev1.ResourceName `json:"deviceClassNames"`
}

type ResourceFlavorSpec struct {
	// dynamicResources defines Kubernetes Dynamic Resource Allocation resources
	// +optional
	// +featureGate=DynamicResourceStructuredParameters
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	DynamicResources []DynamicResourceMapping `json:"dynamicResources,omitempty"`
}
```

However, this design had a major drawback. The biggest issue was semantic confusion - a dynamicResource like `gpu` in
ResourceFlavor1 could have deviceClass gpu-a.example.com while the same dynamicResource name in ResourceFlavor2 could
have the completely different deviceClass gpu-b.example.com. This creates significant confusion for cluster
administrators because the same resource name would have different meanings depending on which ResourceFlavor was being
referenced. The singleton DynamicResourceAllocationConfig CRD approach addresses this by providing a single source of
truth for all device class mappings in the cluster.

### Creating a new CRD for device class mapping

```golang
// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// DynamicResourceAllocationConfig is a singleton CRD that maps resource names to device classes
// used in ClusterQueue resource quotas. It is singleton as "default" is the only allowed named for the CRD instance in
// Kueue namespace.
type DynamicResourceAllocationConfig struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitempty"`
    // Spec defines the desired state of DynamicResourceAllocationConfig
    Spec DynamicResourceAllocationConfigSpec `json:"spec"`
}
// DynamicResourceAllocationConfigSpec defines the mappings between resource names and device classes
type DynamicResourceAllocationConfigSpec struct {
    // Resources is a list of mappings from resource name to device classes
    // +listType=map
    // +listMapKey=name
    // +kubebuilder:validation:MaxItems=16
    Resources []DynamicResource `json:"resources"`
}
// DynamicResource defines a mapping from a resource name to a list of device classes
type DynamicResource struct {
    // Name is the resource name that will be referred to in ClusterQueue and Workload admission status.
    Name corev1.ResourceName `json:"name"`
    // DeviceClassNames lists the names of all the device classes that will count against
    // the quota defined for this resource name
    // +listType=set
    // +kubebuilder:validation:MaxItems=8 
    DeviceClassNames []corev1.ResourceName `json:"deviceClassNames"`
}
```
However, this approach was introducing a significant amount of complexity in implementing the feature so it was rejected.

### User Annotation as Primary Counter Consumption Mechanism

Users could declare counter consumption via a pod annotation like
`kueue.x-k8s.io/counter-requests: '{"gpu.memory": "20Gi"}'`. Kueue trusts the annotation,
scheduler handles actual allocation. The problem is the annotation can drift from the CEL
selectors. If the CEL matches a 7g.80gb profile but the annotation says 20Gi, quota is
undercharged. Reading `consumesCounters` from matched devices avoids this because it stays
in sync with what the CEL actually selects.

### Separate counterMappings Struct

Counter config could be a separate top-level `counterMappings` struct alongside
`deviceClassMappings`. This aligns the config surface with data sources (DeviceClasses vs
ResourceSlices) but creates two independent quota pools for the same physical hardware.
Whole-GPU and MIG workloads end up in separate quota dimensions with no way to borrow,
fair-share, or preempt across them.

### Device-Count Quota with Dual Tracking

Quota in device units with Kueue maintaining both device count and counter budget as two
coupled dimensions at runtime. A MIG workload would consume a fractional device (e.g.,
0.25) and a counter value simultaneously, requiring borrowing, preemption, and fair
sharing to reason about both dimensions. The adopted approach uses counter-unit
`nominalQuota` directly, tracking only counter units internally.

### Auto-discovery of Counters Without Configuration

Kueue could read counter names directly from ResourceSlices without needing any
counter config. But counter names are driver-specific (NVIDIA uses `memory`,
others might use `gpu-mem`) and there is no way to connect them to the admin-chosen quota
resource names in the ClusterQueue (e.g., `gpu.memory`) without an explicit mapping.

### Skipping every unmapped DeviceClass

For [Excluded DeviceClasses](#excluded-deviceclasses), Kueue could skip any request whose class
is not in `deviceClassMappings`, with no new field. This was rejected because an unmapped GPU
class would then escape quota without anyone noticing, which is why Kueue rejects unmapped
classes ([#10504](https://github.com/kubernetes-sigs/kueue/issues/10504)).

### A pass-through entry in deviceClassMappings

A `deviceClassMappings` entry could mark its classes as not charged, instead of a separate
list. This was rejected because every other mapping names a logical resource that a
ClusterQueue sets quota for. A separate list keeps one meaning for mappings, and validation
can check the two against each other.

### Mapping companion classes to a resource with a large quota

Admins can map a companion class to its own resource and give it a large `nominalQuota`. This
works for `ExactCount` requests, such as the ComputeDomain channel, but not for
`allocationMode: All`, which Kueue rejects even for a mapped class. It also adds a resource
with no meaning to every ClusterQueue that admits these Pods.

## Appendix

### KEP-4816 Prioritized Alternatives in Device Requests

[KEP-4816](https://github.com/kubernetes/enhancements/issues/4816), gated by `DRAPrioritizedList`
(alpha in Kubernetes 1.33, on by default in 1.34, GA in 1.36, locked on in 1.37), lets a device
request carry `firstAvailable`, an ordered list of up to eight alternatives, in place of `exactly`.
Each alternative names a DeviceClass and a `count`, and may add selectors, tolerations and a
`capacity` requirement. kube-scheduler allocates exactly one alternative per request, the first
that the node it is placing the Pod on can satisfy, and records the choice as
`<request>/<subrequest>` in the claim's allocation results.

[KEP-4816](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/4816-dra-prioritized-list/README.md#resource-quota)
says the feature "will not serve as a quota management feature". Kubernetes `ResourceQuota` and
Kueue charge it differently:

| Request | Kubernetes `ResourceQuota` | Kueue |
|---|---|---|
| One `firstAvailable` request | per DeviceClass, the largest `count` among its alternatives | the `count` all alternatives share; rejected if they differ |
| Several requests | summed per DeviceClass | summed per logical resource |
| Alternatives with different DeviceClasses | each DeviceClass charged | charged once if they map to one logical resource; rejected otherwise |
| `allocationMode: All` | 32 devices, the API's limit | rejected |
| Unknown `allocationMode` | not charged | rejected |

### KEP-5941 Shared Consumable Capacity

[KEP-5941](https://github.com/kubernetes/enhancements/issues/5941) (alpha in K8s 1.37)
adds request-driven consumption against shared counter sets via a `valueFrom` mapping on
`consumesCounters`. This is different from KEP-5075: KEP-5075 tracks capacity on the
device itself via `Device.Capacity`, while KEP-5941 tracks request-driven amounts against
parent-scoped `SharedCounters`. When KEP-5941 ships, Kueue can extend the existing
counter source to understand `valueFrom` mappings since the charge still flows through
`consumesCounters`. The capacity source designed in this KEP is not affected.

### KEP-5963 Device Compatibility Groups

[KEP-5963](https://github.com/kubernetes/enhancements/issues/5963) (alpha in K8s 1.37)
adds `compatibilityGroups` on `consumesCounters` entries to express mutual exclusion
between partitioning schemes on the same counter set. This is a partitionable devices
concern: it lives on `DeviceCounterConsumption` and only applies to devices sharing a
counter set. Consumable capacity devices that use `Device.Capacity` without
`consumesCounters` are not affected. Kueue would handle compatibility groups as part
of the counter source path. Kueue rejects `firstAvailable` alternatives on a mapping with a
`counter` source, so
compatibility groups do not interact with `firstAvailable` quota.
