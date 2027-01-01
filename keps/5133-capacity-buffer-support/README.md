# KEP-5133: CapacityBuffer support

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
  - [User Experience Goals](#user-experience-goals)
- [Background: How Kueue Works with ProvisioningRequest Today](#background-how-kueue-works-with-provisioningrequest-today)
  - [Flow](#flow)
  - [Admin setup](#admin-setup)
  - [Runtime behavior](#runtime-behavior)
  - [Status signals](#status-signals)
  - [BookingExpired](#bookingexpired)
  - [Failure and retry](#failure-and-retry)
  - [Why this does not work for Karpenter](#why-this-does-not-work-for-karpenter)
- [Proposal](#proposal)
  - [Milestone 1 - Basic integration](#milestone-1---basic-integration)
  - [Milestone 2 - Infeasibility detection](#milestone-2---infeasibility-detection)
  - [Milestone 3 - Capped buffer integration](#milestone-3---capped-buffer-integration)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Overprovisioning](#overprovisioning)
    - [Wrong pod consumption race](#wrong-pod-consumption-race)
    - [Capacity is reported before its nodes are ready](#capacity-is-reported-before-its-nodes-are-ready)
    - [Gated Pods wait when the workload's Pods are not all created](#gated-pods-wait-when-the-workloads-pods-are-not-all-created)
    - [Consolidation before the Pods are scheduled](#consolidation-before-the-pods-are-scheduled)
    - [No infeasibility detection](#no-infeasibility-detection)
    - [Prolonged unavailability holding quota](#prolonged-unavailability-holding-quota)
    - [Kueue caches Pods](#kueue-caches-pods)
    - [CapacityBuffer API is not yet GA](#capacitybuffer-api-is-not-yet-ga)
- [Design Details](#design-details)
  - [CapacityBuffer status conditions](#capacitybuffer-status-conditions)
  - [CapacityBuffer lifecycle](#capacitybuffer-lifecycle)
  - [Holding the Pods](#holding-the-pods)
  - [CapacityBufferConfig](#capacitybufferconfig)
    - [API](#api)
    - [Validation](#validation)
    - [Handling](#handling)
  - [Interactions](#interactions)
  - [Worked example: heterogeneous JobSet](#worked-example-heterogeneous-jobset)
    - [Admin setup](#admin-setup-1)
    - [User workload](#user-workload)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Appendix: Sniping prevention](#appendix-sniping-prevention)
<!-- /toc -->

## Summary

Introduce an [AdmissionCheck](https://github.com/kubernetes-sigs/kueue/tree/main/keps/993-two-phase-admission) that uses [`CapacityBuffer`](https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/proposals/buffers.md) to ensure that there is enough capacity in the cluster before admitting a workload. This enables integration with autoscalers like Karpenter that implement the CapacityBuffer API to provision and verify capacity ahead of workload admission.

## Motivation

Kueue currently supports ensuring there is enough capacity in the cluster before admitting workloads via [ProvisioningRequest](https://github.com/kubernetes-sigs/kueue/tree/main/keps/1136-provisioning-request-support) with Cluster Autoscaler. However, autoscalers like Karpenter do not implement ProvisioningRequest and instead use `CapacityBuffer` as their capacity reservation mechanism. To enable Kueue integration with Karpenter and other autoscalers implementing the CapacityBuffer API, we need an AdmissionCheck backed by CapacityBuffer.

### Goals

* Provide Kueue integration with `CapacityBuffer` as an AdmissionCheck.
* Define a configuration CRD (`CapacityBufferConfig`) that controls how Kueue creates CapacityBuffers from workloads.
* Manage the CapacityBuffer lifecycle to prevent unnecessary capacity overprovisioning after workload admission.

### Non-Goals

* Define underlying cloud-specific behavior.
* Define the capped buffers API (upstream SIG-Autoscaling API evolution). Kueue will integrate with capped buffers once they are available, as a Beta graduation criterion.

### User Experience Goals

* **Workloads are not admitted unless capacity can be provisioned.** Kueue waits for the autoscaler to confirm capacity before admitting. (Milestone 1)
* **Workloads waiting for prolonged unavailability should eventually release quota.** `timeoutSeconds` in CapacityBufferConfig. (Milestone 1)
* **Structurally infeasible workloads are eventually rejected.** Quota is released for other workloads rather than held forever. (Milestone 2 - requires infeasibility signal from autoscaler)

Future:
* **The autoscaler does not overscale for admitted workloads.** Requires capped buffers upstream so the autoscaler knows consumption is intentional and does not refill.
* **Admitted workloads are guaranteed to be bound without being sniped.** See Appendix.



## Background: How Kueue Works with ProvisioningRequest Today

Kueue's existing mechanism for ensuring capacity before admitting workloads is the ProvisioningRequest AdmissionCheck, which integrates with Cluster Autoscaler (CAS).

### Flow

```mermaid
sequenceDiagram
    participant User
    participant K8s as Kubernetes API
    participant Kueue
    participant CAS as Cluster Autoscaler

    Note over User,CAS: Admin setup (one-time)
    User->>K8s: Create ProvisioningRequestConfig
    User->>K8s: Create AdmissionCheck (references ProvisioningRequestConfig)
    User->>K8s: Create ClusterQueue (references AdmissionCheck)
    User->>K8s: Create LocalQueue (references ClusterQueue)

    Note over User,CAS: Runtime flow
    User->>K8s: Submit Job (labeled with queue name)
    Kueue->>K8s: Suspend Job, create Workload
    Kueue->>Kueue: Check quota → passes
    Kueue->>K8s: Create PodTemplate + ProvisioningRequest
    CAS->>K8s: Watch ProvisioningRequest
    CAS->>CAS: Evaluate schedulability, provision nodes
    CAS->>K8s: Set Provisioned=True
    Kueue->>K8s: Mark AdmissionCheck Ready
    Kueue->>K8s: Unsuspend Job (workload admitted)
    User->>K8s: Job completes
    K8s-->>K8s: ProvisioningRequest deleted (ownerRef)
```

### Admin setup

The integration requires four objects configured by the cluster admin:

- **ProvisioningRequestConfig**: Configures how Kueue creates ProvisioningRequests - the provisioning class (check-only vs provision), managed resources, retry strategy, and pod targeting. See [ProvisioningRequestConfig types](https://github.com/kubernetes-sigs/kueue/blob/main/apis/kueue/v1beta2/provisioningrequestconfig_types.go) for the full spec.
- **AdmissionCheck**: References the ProvisioningRequestConfig and registers itself with controller name `kueue.x-k8s.io/provisioning-request`.
- **ClusterQueue**: Lists the AdmissionCheck, so any workload admitted through this queue must pass the capacity check.
- **LocalQueue**: Namespace-scoped entry point that references the ClusterQueue.

### Runtime behavior

When a user submits a Job labeled with a LocalQueue name:

1. Kueue suspends the Job and creates a Workload object.
2. Kueue checks quota against the ClusterQueue. If quota is available, it reserves it.
3. Kueue sees the AdmissionCheck requirement, creates a PodTemplate (shaped from the workload's PodSets) and a ProvisioningRequest referencing it.
4. CAS picks up the ProvisioningRequest, evaluates whether existing capacity satisfies it, and provisions nodes if needed.
5. CAS sets status conditions on the ProvisioningRequest to signal the outcome.

Once CAS sets `Provisioned=True`, it does not revisit the request. Workloads consuming the provisioned nodes do not trigger additional provisioning - there is no ongoing "maintain spare capacity" semantic. The provisioned nodes become regular cluster nodes subject to normal scale-down rules.

### Status signals

| Condition | Meaning | Kueue response |
|-----------|---------|----------------|
| `Provisioned=True` | Capacity is available | Mark AdmissionCheck Ready, admit workload |
| `Provisioned=False` (no terminal condition) | CAS is still working on it (e.g., ICE, waiting for nodes) | Keep waiting |
| `Failed=True` | Structurally infeasible (no node group can satisfy the request) | Retry or reject |
| `BookingExpired=True` | Provisioned capacity was not consumed within the reservation period | Retry or reject |

### BookingExpired

After CAS sets `Provisioned=True`, it starts a 10-minute reservation period. If no pods land on the provisioned nodes within that window (e.g., due to image pull errors, configuration bugs, or delays in workload admission), CAS sets `BookingExpired=True` and releases scale-down protection on the nodes. Empty nodes are then deleted to avoid paying for unused capacity. This is a cost-protection mechanism against ghost provisioning where capacity is successfully created but never utilized.

### Failure and retry

ProvisioningRequest is imperative and one-shot. If CAS sets `Failed=True` or `BookingExpired=True`, the ProvisioningRequest is terminal and cannot be reused. Kueue handles retries by:

1. Deleting the failed ProvisioningRequest.
2. Waiting for a backoff interval (default: exponential starting at 1 minute, up to 30 minutes).
3. Creating a new ProvisioningRequest (suffixed `-2`, `-3`, etc.).
4. After exhausting retries (default: 3 attempts), marking the AdmissionCheck as `Rejected` and releasing quota for other workloads.

Additionally, the `best-effort-atomic-scale-up` provisioning class supports a `ValidUntilSeconds` parameter. This is a timeout measured from the ProvisioningRequest's creation time. If CAS cannot provision capacity within that window, it sets `Failed=True`, triggering the retry/rejection flow above. This prevents a ProvisioningRequest from waiting indefinitely when capacity is persistently unavailable (e.g., prolonged ICE). The timeout is configured in `ProvisioningRequestConfig.parameters` and passed through to the ProvisioningRequest by Kueue.

### Why this does not work for Karpenter

ProvisioningRequest is an imperative, one-shot API. The caller creates it, the autoscaler processes it once, and the result is terminal. This model does not align with Karpenter's architecture:

- **Karpenter is declarative.** It continuously reconciles desired state rather than processing one-shot requests. CapacityBuffer fits this model: the autoscaler watches the buffer and continuously works toward satisfying it.
- **Karpenter does not implement ProvisioningRequest.** The API is CAS-specific and there are no plans to implement it in Karpenter.
- **Retry semantics differ.** With a declarative API, the "temporarily unavailable" case (ICE, quota limits) requires no retry configuration from the Kueue side. The autoscaler keeps reconciling automatically. Only the "structurally infeasible" case requires an explicit signal from the autoscaler so that Kueue can stop waiting (see Milestone 2).

## Proposal

* Introduce a new controller in Kueue that will act as an AdmissionCheck based on the status of created `CapacityBuffer` objects.

* Introduce a new cluster-scoped CRD (`CapacityBufferConfig`) to configure how `CapacityBuffer` objects should be created from workloads.

Milestone 1 is an early-alpha integration, not a final design, with known limitations (see [Risks and Mitigations](#risks-and-mitigations)). Capped buffers, an upstream proposal that lets the autoscaler recognize intended consumption, are the intended long-term solution, and integrating with them is a graduation criterion for Beta.

### Milestone 1 - Basic integration

* On quota reservation, the controller creates a `CapacityBuffer` shaped from the workload's PodSets. The autoscaler provisions capacity and reports readiness, which indicates to Kueue that it can go ahead and admit the workload.

* Because CapacityBuffers today do not support being filled by workloads, the autoscaler refills a buffer whose capacity the workload consumes, which leads to overprovisioning. Kueue therefore deletes the buffer once all Pods of its PodSet exist, and holds those Pods with a scheduling gate until then, so the buffer keeps the capacity while the Pods are created.

* If `timeoutSeconds` is configured and the buffer does not reach `FitsExistingCapacity` within that duration, Kueue sets the AdmissionCheck to `Retry`. This evicts the workload and releases quota. The workload re-enters the queue and on re-admission, a new CapacityBuffer is created.

### Milestone 2 - Infeasibility detection

* The autoscaler signals through the CapacityBuffer status when a request is infeasible, allowing Kueue to reject the AdmissionCheck and release quota for other workloads. Tracked in [kubernetes-sigs/karpenter#3223](https://github.com/kubernetes-sigs/karpenter/issues/3223).

### Milestone 3 - Capped buffer integration

* Kueue integrates with capped buffers so that it no longer deletes the CapacityBuffer or holds the Pods. The autoscaler can then recognize the workload's Pods as the intended consumer of the buffer and does not refill it.

* The capped buffers API is still in the design phase upstream ([kubernetes/autoscaler#9774](https://github.com/kubernetes/autoscaler/issues/9774)) and has not been finalized, so the integration details are intentionally not specified in this KEP. They will be added once the upstream API is agreed on.



### Risks and Mitigations

#### Overprovisioning

CapacityBuffers are designed to maintain a fixed amount of spare capacity in the cluster. When any pod consumes that capacity, the autoscaler refills the buffer, this is working as intended. However, in the Kueue integration, the workload consuming the buffer is the *intended* consumer, and refilling is unnecessary. Because CapacityBuffers today do not support the concept of being "filled" by a matching workload (capped buffers, an upstream proposal, would address this but has not landed), the autoscaler cannot distinguish between intended consumption and unrelated consumption.

Mitigation: Kueue deletes each PodSet's CapacityBuffer once all its Pods exist, and holds those Pods with a scheduling gate until then, so they become schedulable only after the buffer is gone. The workload then uses the capacity instead of the autoscaler counting it for both the buffer and the Pods. Capped buffers would remove the need to delete the buffer.

#### Wrong pod consumption race

While the CapacityBuffer exists, other pods can still be scheduled onto the provisioned nodes, because kube-scheduler does not see the buffer. The autoscaler then provisions replacement capacity for the buffer, so the workload is delayed rather than left without capacity. After the buffer is deleted, the workload Pods are ungated and scheduled within seconds, which leaves a short window. This is the same class of race that exists with ProvisioningRequest today. See Appendix for prevention approaches.

#### Capacity is reported before its nodes are ready

Karpenter sets `FitsExistingCapacity` when the virtual pods fit on existing nodes, including nodes that have launched but have not registered or initialized yet.
Kueue can then admit the workload before those nodes can run Pods.
If a node never becomes ready, the ungated Pods stay pending until Karpenter replaces the node.

Mitigation: an upstream proposal ([kubernetes/autoscaler#10484](https://github.com/kubernetes/autoscaler/pull/10484)) adds a `Provisioned` condition that counts only nodes that are initialized and ready to run Pods.
Once Karpenter sets it, Kueue waits on `Provisioned` instead of `FitsExistingCapacity`.

#### Gated Pods wait when the workload's Pods are not all created

Kueue deletes a PodSet's buffer and ungates its Pods only once all its Pods exist.
If Pod creation stalls, for example because a namespace ResourceQuota allows only some of the Pods, the Pods that exist stay gated, the buffer keeps its nodes, and the workload keeps its quota until it finishes or is evicted.
`timeoutSeconds` does not apply after admission.

Mitigation: enable [`waitForPodsReady`](https://kueue.sigs.k8s.io/docs/tasks/manage/setup_wait_for_pods_ready/).
It evicts a workload whose Pods are not ready within its timeout, which deletes the buffers, and then requeues or deactivates the workload as its `requeuingStrategy` sets.
Capped buffers (Beta) remove the gate.

#### Consolidation before the Pods are scheduled

While the CapacityBuffer exists, Karpenter does not consolidate its nodes. After Kueue deletes the buffer, those nodes count as empty until the ungated Pods are bound. Karpenter's NodePool `consolidateAfter` sets how long a node is protected from consolidation. It is measured from when the node was initialized or a pod was last scheduled on or removed from it, not from when the buffer is deleted. The default is `0s`, which gives no protection.

Mitigation: set `consolidateAfter` to a non-zero value that covers the time from node initialization until the workload Pods are bound, including the wait for the buffer to fit and for the workload to be admitted.

#### No infeasibility detection

Without a clear infeasibility signal from the autoscaler, Kueue cannot distinguish between "still provisioning" and "infeasible." This means a workload with an infeasible request will hold its quota reservation indefinitely while waiting for a check that will never pass.

Mitigation: This is being tracked in [kubernetes-sigs/karpenter#3223](https://github.com/kubernetes-sigs/karpenter/issues/3223). Once resolved, Kueue can detect infeasibility and reject the AdmissionCheck (see Milestone 2).

#### Prolonged unavailability holding quota

Even when a request is not structurally infeasible, capacity may remain unavailable for an extended period (e.g., prolonged ICE across an entire region). During this time, the workload holds its quota reservation, potentially blocking other workloads that could use different capacity. This is the same behavior as ProvisioningRequest when CAS has not yet set `Failed=True` - quota is held until the autoscaler succeeds or signals failure.

Mitigation: `timeoutSeconds` in CapacityBufferConfig. Kueue measures the time since the workload reserved quota and sets the AdmissionCheck to `Retry` if the configured duration is exceeded. Unlike ProvisioningRequest's `ValidUntilSeconds` which is enforced by CAS, this timeout is enforced by Kueue directly, no autoscaler changes needed. If unset, Kueue waits indefinitely (same as ProvisioningRequest without `ValidUntilSeconds`).

With TAS, the timeout also covers the wait for the delayed topology assignment after the check is `Ready`. Kueue measures this wait from the time the check became `Ready`, not from the quota reservation. ProvisioningRequest does not need `ValidUntilSeconds` for this wait, because the autoscaler always ends the booking. CapacityBuffer has no booking, so without `timeoutSeconds` a workload whose topology never fits keeps its quota and its buffers. Set `timeoutSeconds` on configs that TAS flavors use.

#### Kueue caches Pods

Holding the Pods requires kueue-controller-manager to watch Pods, so it caches all Pods in the cluster when `CapacityBufferACC` is enabled, unless another enabled integration already does. On large clusters this adds memory usage. The feature is opt-in and alpha.

#### CapacityBuffer API is not yet GA

The CapacityBuffer API (`autoscaling.x-k8s.io/v1beta1`) has not yet graduated to GA and remains behind a feature gate in autoscaler implementations. GA is tentatively targeted for Kubernetes 1.38. The API may change before GA.

Mitigation: This feature is gated behind `CapacityBufferACC` and tied to alpha stage. API changes will be tracked and adapted as the upstream API evolves.

## Design Details

This section describes how Kueue integrates with the CapacityBuffer API to pre-provision capacity for workloads before admission. The integration follows the same pattern as ProvisioningRequest: create a capacity request, wait for readiness, admit the workload, and clean up.

### CapacityBuffer status conditions

Alpha supports Karpenter only.
The reasons below are set by Karpenter; the CapacityBuffer API does not define them.
Cluster Autoscaler sets `Provisioning=True` with reason `FakePodsInjected` when it adds the virtual pods to its simulation, which does not mean the capacity exists, so the check stays `Pending` there.
With Cluster Autoscaler, the check never becomes `Ready`: after each `timeoutSeconds`, it is set to `Retry` and the workload is evicted and requeued.

Kueue reads the `Provisioning` condition that Karpenter sets:

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `FitsExistingCapacity` | All virtual pods fit on existing nodes, including nodes that have launched but have not registered or initialized yet. |
| `False` | `RequiresNewCapacity` | Virtual pods need new nodes. Karpenter is provisioning them. |
| `False` | `NotReadyForProvisioning` | Karpenter has not resolved the buffer's Pod template and replicas yet. |
| `False` | `BufferEmpty` | The buffer has zero replicas. |

Kueue maps these to AdmissionCheck states:

* `Provisioning=True` with reason `FitsExistingCapacity` - AdmissionCheck `Ready`
* While the check is `Pending`, any other `Provisioning` condition, or none, keeps it `Pending`
* Timeout expires (`timeoutSeconds` exceeded) - AdmissionCheck `Retry` (workload evicted and re-enters queue)
* Infeasibility signal from autoscaler (Milestone 2, exact condition TBD per [#3223](https://github.com/kubernetes-sigs/karpenter/issues/3223); [kubernetes/autoscaler#10484](https://github.com/kubernetes/autoscaler/pull/10484) proposes an `Unsatisfiable` reason) - AdmissionCheck `Rejected` (workload deactivated, admin must fix)

### CapacityBuffer lifecycle

```mermaid
sequenceDiagram
    participant User
    participant K8s as Kubernetes API
    participant Kueue
    participant Karpenter

    Note over User,Karpenter: Admin setup (one-time)
    User->>K8s: Create CapacityBufferConfig
    User->>K8s: Create AdmissionCheck (references CapacityBufferConfig)
    User->>K8s: Create ClusterQueue (references AdmissionCheck)
    User->>K8s: Create LocalQueue (references ClusterQueue)

    Note over User,Karpenter: Runtime flow
    User->>K8s: Submit JobSet (labeled with queue name)
    Kueue->>K8s: Suspend JobSet, create Workload
    Kueue->>Kueue: Check quota passes
    Kueue->>K8s: Create PodTemplate + CapacityBuffer
    Karpenter->>K8s: Watch CapacityBuffer
    Karpenter->>Karpenter: Resolve template, provision nodes
    Karpenter->>K8s: Set Provisioning=True (FitsExistingCapacity)
    Kueue->>K8s: Mark AdmissionCheck Ready
    Kueue->>K8s: Unsuspend JobSet, add scheduling gate to Pod templates
    K8s->>K8s: Job controller creates gated Pods
    Kueue->>K8s: Once a PodSet's Pods exist, delete its CapacityBuffer
    Kueue->>K8s: Remove the scheduling gate from that PodSet's Pods
    User->>K8s: JobSet completes
```

**How it works:**

1. The user submits a JobSet labeled with a queue name. Kueue suspends it and creates a Workload object.
2. Kueue checks quota against the ClusterQueue. If quota is available, it reserves it.
3. Kueue sees the AdmissionCheck requirement. For each PodSet that requests a managed resource, it creates a PodTemplate shaped from the PodSet, with the node labels and tolerations of its assigned ResourceFlavors, and a CapacityBuffer that references it, with `replicas` set to the PodSet's admitted count.
4. Karpenter picks up the CapacityBuffer, resolves the pod template, and provisions nodes to satisfy the buffer's replicas.
5. Once all virtual pods fit on existing capacity, Karpenter sets `Provisioning=True` with reason `FitsExistingCapacity`.
6. Kueue sees the condition, marks the AdmissionCheck as `Ready`, admits the workload, and unsuspends the JobSet. Kueue adds the `kueue.x-k8s.io/capacity-buffer` scheduling gate to the Pod templates, so the Pods are created but not scheduled.
7. Once all Pods of a PodSet exist, Kueue deletes that PodSet's CapacityBuffer and removes the gate from its Pods, which then schedule onto the provisioned capacity. Each PodSet is released on its own, so with a JobSet `InOrder` startup policy, the buffers of later replicated jobs keep their capacity until their Pods are created.
8. Pods created later, for example replacements of failed Pods, are ungated as soon as they appear.

Kueue evicts the workload if any of the following occur. Eviction is Kueue's internal action of revoking admission, it removes the quota reservation, re-suspends the underlying Job, and deletes all associated resources (CapacityBuffers, PodTemplates):

* `timeoutSeconds` elapses before step 5 (buffer does not reach `FitsExistingCapacity` in time)
* A higher-priority workload needs the quota (preemption)
* The ClusterQueue is deactivated by an admin
* The workload is deactivated by the user (`.spec.active` set to `false`)
* An AdmissionCheck is rejected (Milestone 2: infeasibility detected)

After a timeout or preemption, the workload re-enters the queue. A rejected check or `.spec.active: false` deactivates it until it is reactivated. If later re-admitted, new CapacityBuffers are created.

**Why hold the Pods?** While the CapacityBuffer exists, the autoscaler keeps its capacity: it does not consolidate those nodes, and if other pods use them, it provisions replacement capacity. Deleting the buffer at admission would end that until the workload Pods are created and scheduled, which can take a while for large workloads. Holding the Pods until they all exist shortens that gap to the time kube-scheduler needs to bind them.

### Holding the Pods

`PodSetUpdate` has no field for scheduling gates. When the check becomes `Ready`, it adds the `kueue.x-k8s.io/capacity-buffer-gated: "true"` annotation in its `PodSetUpdates` for each PodSet that has a CapacityBuffer. When Kueue starts the job, it adds the `kueue.x-k8s.io/capacity-buffer` scheduling gate to the Pod templates of those PodSets.

A PodSet is complete when the number of its Pods that have not finished reaches its admitted count. Pods that already exist at admission, such as plain Pods, cannot be gated. They count as well, so their buffer is deleted at admission when all its Pods exist.
Integrations that create Pods one at a time after admission, such as a StatefulSet with ordered startup, cannot gate those Pods either, so they use the buffered capacity until the last Pod is created, and the autoscaler can refill the buffer (see [Overprovisioning](#overprovisioning)).

A PodSet whose Pods never all appear keeps its buffer until the workload is evicted, for example by `waitForPodsReady`, or finishes.

**Alternative considered:** a generic `schedulingGates` field in `PodSetUpdate` would let the check set the gate directly, without the annotation. It changes the `v1beta2` API, so this KEP uses the annotation for alpha.

**Ownership.** Each CapacityBuffer and its PodTemplate are owned by the Workload, so they are deleted with it. Kueue does not use or replace a CapacityBuffer or PodTemplate with the same name that the Workload does not own; the check stays `Pending` until that object is removed. Kueue replaces its own PodTemplate when it is out of date. A buffer deleted while the check waits is created again.

### CapacityBufferConfig

The `CapacityBufferConfig` CRD configures how the controller creates `CapacityBuffer` objects from workloads. It is intentionally minimal compared to `ProvisioningRequestConfig`:

| ProvisioningRequestConfig field | CapacityBufferConfig | Rationale |
|---------------------------------|---------------------|------------|
| `provisioningClassName` | Hardcoded | CapacityBuffer has an analogous `provisioningStrategy` field. The only strategy today is `buffer.x-k8s.io/active-capacity`, which actively scales up the cluster by creating placeholder (virtual) pods that trigger the autoscaler to provision nodes. Kueue hardcodes this value when creating CapacityBuffers. If new strategies are introduced upstream, this can be exposed in the config. |
| `parameters` | `timeoutSeconds` | CapacityBuffer does not accept arbitrary key-value parameters. Instead, a dedicated `timeoutSeconds` field is added to CapacityBufferConfig. Unlike ProvisioningRequest where `ValidUntilSeconds` is passed to CAS for autoscaler-side enforcement, this timeout is enforced by Kueue directly. If the buffer does not reach `FitsExistingCapacity` within the configured duration, Kueue sets the AdmissionCheck to `Retry` and releases quota. |
| `managedResources` | **Kept** | Same purpose: only create buffers for PodSets requesting these resources (e.g., only GPUs). |
| `retryStrategy` | **Kept**, without `backoffLimitCount` | After `timeoutSeconds`, Kueue sets the check to `Retry` and requeues the workload after an exponential backoff, so other workloads can use the quota meanwhile. `backoffLimitCount` is dropped: a timeout means the capacity is not available yet, not that it never will be. Kueue rejects a workload only on the autoscaler's infeasibility signal (Milestone 2). |
| `podSetUpdates` | Future | Toleration injection needed when taints are implemented for sniping prevention (see Appendix). |
| `podSetMergePolicy` | Dropped | Always one buffer per PodSet. The autoscaler handles cross-buffer binpacking. |

This leaves `managedResources`, `timeoutSeconds` and `retryStrategy` as the configuration fields. Without `managedResources`, every PodSet would get a CapacityBuffer regardless of whether its resources need pre-provisioning (e.g., a CPU-only dataloader PodSet alongside a GPU trainer). The config lets admins scope the check to expensive or scarce resources. Without `timeoutSeconds`, workloads wait indefinitely for capacity. Without a backoff, a workload whose buffers never fit would reserve quota again right after each timeout.

The CRD follows the same pattern as ProvisioningRequestConfig: it is referenced by an AdmissionCheck and applies to all workloads admitted through the associated ClusterQueue.

#### API

This KEP adds `CapacityBufferConfig` to the `kueue.x-k8s.io/v1alpha1` API.
Its CRD will ship with the opt-in alpha APIs (`crds-alpha.yaml`, or the Helm value `enableAlphaAPIs: true`), so it will not be installed by default.
To use the admission check, admins will need to install the alpha APIs and enable the `CapacityBufferACC` feature gate.

```go
// CapacityBufferConfig is the Schema for the capacitybufferconfig API
// +kubebuilder:resource:scope=Cluster,shortName={cbc}
type CapacityBufferConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec CapacityBufferConfigSpec `json:"spec"`
}

type CapacityBufferConfigSpec struct {
	// managedResources contains the list of resources managed by this check.
	//
	// If empty, all resources are considered managed.
	//
	// If not empty, CapacityBuffers are created only for the podsets that are
	// requesting at least one of them, one CapacityBuffer per podset.
	//
	// If none of the workload's podsets is requesting at least a managed resource,
	// the workload is considered ready.
	//
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=100
	ManagedResources []corev1.ResourceName `json:"managedResources,omitempty"`

	// timeoutSeconds is how long Kueue waits for the CapacityBuffers to reach
	// FitsExistingCapacity before setting the AdmissionCheck to Retry, which
	// evicts the workload and releases its quota. The timeout is measured from
	// the quota reservation, so it also applies when the CapacityBuffers cannot
	// be created. With Topology Aware Scheduling, it also limits the wait for the
	// topology assignment after the check is Ready. That wait is measured from
	// the time the check became Ready.
	//
	// If unset, Kueue waits indefinitely.
	//
	// +optional
	// +kubebuilder:validation:Minimum=1
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// retryStrategy defines how long Kueue waits before it requeues a workload
	// that was evicted after timeoutSeconds.
	//
	// +optional
	RetryStrategy *CapacityBufferRetryStrategy `json:"retryStrategy,omitempty"`
}

type CapacityBufferRetryStrategy struct {
	// backoffBaseSeconds is the base of the exponential backoff for requeuing
	// a workload after a timeout. The delays are about b*2^(n-1), where n is
	// the number of retries.
	//
	// Defaults to 60.
	// +optional
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=0
	BackoffBaseSeconds *int32 `json:"backoffBaseSeconds,omitempty"`

	// backoffMaxSeconds is the maximum backoff.
	//
	// Defaults to 1800.
	// +optional
	// +kubebuilder:default=1800
	// +kubebuilder:validation:Minimum=0
	BackoffMaxSeconds *int32 `json:"backoffMaxSeconds,omitempty"`
}
```

#### Validation

The CRD will reject:

* more than 100 `managedResources`, or duplicate entries;
* a `timeoutSeconds` below 1;
* a negative `backoffBaseSeconds` or `backoffMaxSeconds`.

No validation will depend on the `CapacityBufferACC` feature gate. With the gate off, CapacityBufferConfig objects will be accepted but not used.

All fields will be mutable. A change will not affect admitted workloads. Workloads waiting on the check will be re-evaluated with the new config: a new `timeoutSeconds` will apply from their quota reservation, and podsets that start or stop matching `managedResources` will gain or stop waiting for a CapacityBuffer.

#### Handling

The table lists the proposed behavior for each case.

| Case | What Kueue does | What the user sees |
|------|-----------------|--------------------|
| The AdmissionCheck references a missing CapacityBufferConfig, or a reference with the wrong group or kind | The AdmissionCheck is inactive, so its ClusterQueues are inactive. It becomes active once the config exists. | AdmissionCheck `Active=False`, reason `BadParametersRef` |
| A workload that is not admitted has a check with no config | The check waits, and no CapacityBuffer is created. | Check `Pending`: "the check is not active" |
| The CapacityBufferConfig is deleted while workloads use it | The checks of workloads that are not admitted go back to `Pending`, and their ClusterQueues become inactive. Admitted workloads keep running and their checks stay `Ready`, so their remaining buffers are still released once their Pods exist. | Check `Pending`: "the check is not active" for workloads that are not admitted |
| No podset of the workload requests a managed resource | No CapacityBuffer is created. | Check `Ready`: "the workload has no podsets requesting managed resources" |
| The check is added to the ClusterQueue of an admitted workload | No CapacityBuffer is created and the timeout does not apply, so the workload keeps running. | Check `Ready`: "the workload was admitted before the check was added" |
| CapacityBuffers are created | Kueue waits for every buffer of the check to reach `Provisioning=True` with reason `FitsExistingCapacity`. | Event `CapacityBufferCreated`; check `Pending`: "waiting for CapacityBuffers to fit existing capacity" |
| Every buffer fits existing capacity | The check is `Ready`. Kueue does not read the buffers' condition again, so a buffer that stops fitting later does not change the check. The check marks the PodSets that have a buffer to be gated. After admission, each PodSet's buffer is deleted once all its Pods exist, and its Pods are ungated. | Check `Ready`: "CapacityBuffers fit existing capacity"; Pods have the `kueue.x-k8s.io/capacity-buffer` scheduling gate until their buffer is deleted |
| `timeoutSeconds` passes before every buffer fits | The check is `Retry`, so the workload is evicted and requeued after a backoff of about `backoffBaseSeconds * 2^(n-1)`, capped at `backoffMaxSeconds` (by default 60s, 120s, 240s, … up to 1800s). Kueue keeps retrying at the cap. The buffers are deleted. | Check `Retry` with `requeueAfterSeconds`: "CapacityBuffers did not fit existing capacity within `<n>`s"; the workload's `Evicted` condition |
| `timeoutSeconds` passes after the check became `Ready`, but before the delayed topology is assigned (TAS) | The check is `Retry`, with the same eviction, backoff and buffer deletion as above. This also applies to a check that is `Ready` because no PodSet needs a buffer. | Check `Retry` with `requeueAfterSeconds`: "the topology was not assigned within `<n>`s after the check became Ready"; the workload's `Evicted` condition |
| The `CapacityBufferACC` gate is disabled on a cluster that serves the CapacityBuffer API | The controller is not started, so nothing updates the AdmissionCheck's `Active` condition. An AdmissionCheck that was never active stays inactive, so its ClusterQueues are inactive. An AdmissionCheck that was already `Active` stays `Active`, so workloads still reserve quota and wait on a check that nothing updates. Remove the check from the ClusterQueues to let the waiting workloads be admitted without buffers. To release their quota instead, deactivate them. No CapacityBuffer code runs, so Kueue stops adding the scheduling gate to Pod templates. Pods that have the gate keep it, and Pods created later from a Pod template that Kueue gated get it too. Remove the `kueue.x-k8s.io/capacity-buffer` scheduling gate from them by hand. Kueue keeps the existing CapacityBuffers, so that enabling the gate again resumes where it stopped. They keep their capacity provisioned until their workloads are deleted. To release it sooner, delete them by label. | For a check that was never active, ClusterQueue `Active=False`: "references inactive AdmissionCheck(s): `<name>`"; for a check that was already `Active`, workloads keep the check `Pending`; the gated Pods stay `SchedulingGated`; `kubectl delete capacitybuffers -A -l kueue.x-k8s.io/managed=true` releases the capacity |
| The `CapacityBufferACC` gate is enabled, but the CapacityBuffer or CapacityBufferConfig API is not served | The controller does not start until both APIs are served, so until then the AdmissionCheck's `Active` condition is not updated. As in the previous row, a check that was never active keeps its ClusterQueues inactive, and a check that was already `Active` lets workloads reserve quota and wait. Kueue removes the scheduling gate from Pods that still have it. When both APIs are served, Kueue starts the controller without a restart. | For a check that was never active, ClusterQueue `Active=False`: "references inactive AdmissionCheck(s): `<name>`"; for a check that was already `Active`, workloads keep the check `Pending`; the gated Pods are scheduled; a log line at `V(1)`: "Deferring the capacity buffer controller setup" |
| The check is removed from the ClusterQueue, or the AdmissionCheck is deleted, while PodSets wait for their Pods | The buffers are deleted. Pods that are still gated stay gated. | Pods stay `Pending` with the `kueue.x-k8s.io/capacity-buffer` gate; remove the gate from them by hand |

Every change of the check state will also emit an `UpdatedAdmissionCheck` event on the workload.

### Interactions

| Feature | Behavior |
|---|---|
| TopologyAwareScheduling | The topology assignment is delayed, as for ProvisioningRequest. At quota reservation, Kueue sets `DelayedTopologyRequest=Pending` on the PodSets of TAS flavors that use the check, instead of placing them on the existing nodes, which can be absent before the autoscaler provisions capacity. Kueue assigns the topology in the second scheduling pass, after all admission checks are `Ready`, using the nodes that exist then. The CapacityBuffer does not carry the topology request, so a required topology is satisfied only if the autoscaler provisions the capacity in one domain. TAS also does not know which nodes the autoscaler provisioned for the buffer. The second pass can place the Pods on other free capacity of the flavor, mainly with a preferred topology. The provisioned nodes then stay empty until the autoscaler removes them. If the topology does not fit, the second pass retries, and the workload keeps its quota and its buffers. `timeoutSeconds` also applies to this wait, measured from the time the check became `Ready`: when it passes, the check is `Retry`. A separate start time means that buffers that fit late still get the full timeout for the topology assignment, as the booking of a ProvisioningRequest starts when the capacity is provisioned. So a workload can wait up to twice `timeoutSeconds`: once for the buffers, and once for the topology. Without `timeoutSeconds`, the workload waits until it is deleted or deactivated. This is different from ProvisioningRequest, where the autoscaler always ends the booking and Kueue sets the check to `Retry`. Set `timeoutSeconds` on configs that TAS flavors use. The topology wait must cover the node startup, because an autoscaler can report `FitsExistingCapacity` before the new nodes are `Ready`, and TAS uses only `Ready` nodes. |
| Elastic jobs | Not supported in alpha. |
| DRA and PersistentVolumeClaims | Not supported in alpha: Karpenter does not add a Pod's ResourceClaims or volumes to the virtual Pods of a CapacityBuffer, so their device and volume needs are not considered ([karpenter#3189](https://github.com/kubernetes-sigs/karpenter/issues/3189)). DRA support can be revisited after Karpenter fixes this, and may need changes on the Kueue side. |
| MultiKueue | Not supported in alpha. |
| ConcurrentAdmission | Not supported in alpha. Nothing enforces this yet, so each variant creates its own CapacityBuffers. |
| Partial admission | Each CapacityBuffer uses the PodSet's admitted count. |

### Worked example: heterogeneous JobSet

#### Admin setup

```yaml
apiVersion: kueue.x-k8s.io/v1alpha1
kind: CapacityBufferConfig
metadata:
  name: gpu-buffer-config
spec:
  managedResources:
  - nvidia.com/gpu
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: AdmissionCheck
metadata:
  name: capacity-buffer-check
spec:
  controllerName: kueue.x-k8s.io/capacity-buffer
  parameters:
    apiGroup: kueue.x-k8s.io
    kind: CapacityBufferConfig
    name: gpu-buffer-config
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: gpu-cluster-queue
spec:
  admissionChecksStrategy:
    admissionChecks:
    - name: capacity-buffer-check
  resourceGroups:
  - coveredResources: ["cpu", "memory", "nvidia.com/gpu"]
    # Flavors represent different pools of the same resource (e.g., on-demand vs spot,
    # or different GPU types). A single "default" flavor is the simplest configuration.
    flavors:
    - name: default
      resources:
      - name: "cpu"
        nominalQuota: 100
      - name: "memory"
        nominalQuota: 1000Gi
      - name: "nvidia.com/gpu"
        nominalQuota: 64
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: LocalQueue
metadata:
  name: user-queue
  namespace: training
spec:
  clusterQueue: gpu-cluster-queue
```

#### User workload

Consider a training JobSet with two PodSets requesting different resource shapes:

```yaml
apiVersion: jobset.x-k8s.io/v1alpha2
kind: JobSet
metadata:
  name: training-job
  labels:
    kueue.x-k8s.io/queue-name: user-queue
spec:
  replicatedJobs:
  - name: trainer
    replicas: 4
    template:
      spec:
        template:
          spec:
            containers:
            - name: trainer
              resources:
                requests:
                  nvidia.com/gpu: 8
                  memory: 128Gi
  - name: dataloader
    replicas: 2
    template:
      spec:
        template:
          spec:
            containers:
            - name: loader
              resources:
                requests:
                  cpu: "16"
                  memory: 64Gi
```

When this workload passes quota, Kueue evaluates each PodSet against `managedResources: [nvidia.com/gpu]`:

1. `trainer` requests `nvidia.com/gpu` - **matches**. Kueue creates a CapacityBuffer with a PodTemplate requesting `nvidia.com/gpu: 8, memory: 128Gi`, replicas: 4.
2. `dataloader` requests only `cpu` and `memory` - **does not match**. No CapacityBuffer created for this PodSet.

The AdmissionCheck is marked `Ready` when the trainer buffer reaches `Provisioning=True` with reason `FitsExistingCapacity`. The dataloader pods rely on normal scheduling.

If the admin wanted both PodSets buffered (e.g., in a capacity-constrained cluster), they would add `cpu` to `managedResources`. In that case, Kueue creates one buffer per matching PodSet, and the check is `Ready` only when **all** buffers reach `Provisioning=True` with reason `FitsExistingCapacity`. Each CapacityBuffer references a single PodTemplate, so heterogeneous PodSets require one buffer per shape. The autoscaler handles cross-buffer binpacking when scheduling virtual pods.


### Test Plan

#### Unit tests

* Controller logic for creating CapacityBuffers from workload PodSets.
* Status condition handling (mapping buffer conditions to admission check states).
* Buffer lifecycle: a PodSet's buffer is kept until all its Pods exist, then deleted; buffers are deleted on eviction.
* Scheduling gate: added only to the PodSets the check marked and only with the feature gate on; not added to existing plain Pods; removed once the PodSet's buffer is deleted, including from Pods created later.
* Gate removal when the controller does not run.
* ManagedResources filtering (skipping podsets that don't request managed resources).
* TAS: a workload on a TAS flavor reserves quota with `DelayedTopologyRequest=Pending`, and gets its topology assignment in the second pass once the check is `Ready`.
* TAS: a `Ready` check of a workload that still waits for its topology assignment is set to `Retry` when `timeoutSeconds` passes after the check became `Ready`, and is kept without `timeoutSeconds`. Buffers that fit after the timeout get the full timeout for the topology assignment.

#### Integration tests

* End-to-end flow: workload submitted, buffer created, check Ready, workload admitted, buffer kept until the PodSet's Pods exist, then deleted and the Pods ungated.
* Workload eviction: buffer cleaned up, re-created on re-admission.
* Timeout: buffer pending beyond `timeoutSeconds` leads to check Retry and re-queue.
* ManagedResources: workload with no managed resources passes check immediately.
* Config created after its AdmissionCheck: the check becomes active, and the waiting workloads get their CapacityBuffers.
* PodSets are released one at a time.
* Gate removal when the CapacityBuffer API is not served.
* TAS: a workload on a TAS flavor with no matching nodes reserves quota with a delayed topology request, and is admitted with a topology assignment after the nodes exist and the buffer fits existing capacity.

#### e2e tests

The e2e tests will run on kind without an autoscaler. They will set the CapacityBuffer status in place of the autoscaler.

* A Job's Pods are created gated and run once the CapacityBuffer fits existing capacity and is deleted.
* A JobSet with an `InOrder` startup policy starts, with each replicated job's buffer released once its Pods exist.
* After `timeoutSeconds`, the Job is evicted and requeued, and it runs once a new CapacityBuffer fits.

### Graduation Criteria

This feature will follow the standard Kueue graduation process:

* Alpha: behind `CapacityBufferACC` feature gate, basic integration (Milestone 1). This is an early-alpha approach that works around the lack of capped buffers by deleting the CapacityBuffer once the workload's Pods exist and holding the Pods until then, and has the known limitations described in [Risks and Mitigations](#risks-and-mitigations).
* Beta:
  * Kueue integrates with capped buffers, so it no longer deletes the CapacityBuffer or holds the Pods. The autoscaler can recognize intended consumption and does not refill.
  * In the release that stops gating Pods, Kueue still removes the `kueue.x-k8s.io/capacity-buffer` scheduling gate from Pods gated by earlier versions. The next release drops the removal, with an `ACTION REQUIRED` release note asking admins to check that no Pods still have the gate before upgrading.
  * Infeasibility detection is available (Milestone 2).
  * Kueue waits on the shared `Provisioned` condition instead of `FitsExistingCapacity`, once the node autoscaler sets it. It counts only nodes that are ready to run Pods.
  * Review `retryStrategy` based on user feedback.
  * The `CapacityBufferConfig` CRD is installed by default, so that the `CapacityBufferACC` gate can be enabled by default.
* Stable:
  * The upstream CapacityBuffer API has reached GA.
  * `CapacityBufferConfig` is promoted from `v1alpha1` to a stable API version.

## Appendix: Sniping prevention

Between the buffer capacity being provisioned and the workload pods being scheduled, an unrelated pod could consume the buffered capacity (sniping). Today, sniping is recovered from but not prevented:

- If sniping occurs **after** the buffer is deleted: the ungated workload Pods are pending, and Karpenter provisions new nodes through normal autoscaling.
- If sniping occurs **before the check is `Ready`**: Karpenter can set the buffer back to `RequiresNewCapacity` and add capacity, and the check stays `Pending` until the buffer fits again. If Kueue read `FitsExistingCapacity` just before the buffer changed, it can still set the check to `Ready`, and the next case applies.
- If sniping occurs **after the check is `Ready`**: Kueue does not read the buffer's condition again, so the workload is admitted and its Pods fall back to normal autoscaling recovery.

Preventing sniping entirely requires node-level exclusion. One approach is using a dedicated NodePool with static taints. The admin creates a NodePool with a taint (e.g., `dedicated=ml-buffer:NoSchedule`), and the buffer's PodTemplate includes a matching toleration and nodeSelector targeting that NodePool. Kueue would inject the same toleration into workload pods via `podSetUpdates`. This works with existing Karpenter machinery but has trade-offs:

* Higher orchestration cost (admin must create and manage dedicated NodePools for buffer workloads)
* Not per-buffer isolation (all buffers on the same NodePool share the same taint, so cross-buffer sniping is still possible)
* Node underutilization: tainted nodes only accept pods with the matching toleration. Spare capacity on those nodes (CPU, memory not consumed by the workload) cannot be used by other pods, leading to wasted resources for the lifetime of the node.

This is not part of the current proposal but may be explored in a future iteration.

