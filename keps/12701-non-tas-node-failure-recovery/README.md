# Recover non-TAS Jobs after node failure

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
  - [User story](#user-story)
- [Design details](#design-details)
  - [Eligibility and recovery](#eligibility-and-recovery)
  - [Confirming the capacity used for admission](#confirming-the-capacity-used-for-admission)
  - [Configuration](#configuration)
  - [API](#api)
  - [Validation](#validation)
  - [Handling](#handling)
  - [Interactions](#interactions)
  - [Risks and mitigations](#risks-and-mitigations)
  - [Test plan](#test-plan)
  - [Graduation criteria](#graduation-criteria)
- [Implementation history](#implementation-history)
<!-- /toc -->

## Summary

Allow an opted-in Kueue installation to requeue an admitted non-TAS Job
earlier after node failure and use the capacity still available to its queue
when admitting it again.

## Motivation

An unreachable node can leave an admitted Job holding quota while its Pods
wait to recover. Even if Local Capacity Provider and Dynamic Quota
Orchestration (DQO) already reduced the effective quota, the Job still waits
for the normal `WaitForPodsReady` recovery timeout.

With static quota in a Kind reproduction, a high-priority Job retried but its
replacement Pods remained pending while a lower-priority Job held the healthy
worker. With local capacity and DQO enabled, effective quota dropped from four
simulated GPUs to two after the node became unreachable. The high-priority
Job still waited for its 90-second recovery window. After the retry, Kueue
preempted the lower-priority Job and the replacement Pods became Ready.

### Goals

- Let an affected Job replace its Pods during a configurable recovery window.
- Requeue an eligible Job earlier when it still needs capacity on a
  healthy node.
- Apply the existing queue preemption policy using effective quota that
  reflects the failure.

### Non-goals

- Automatic changes to configured nominal quota.
- Failure recovery policy for TAS, MultiKueue, or externally provided
  capacity in Alpha.
- Changes to preemption eligibility or victim selection.

## Proposal

An administrator enables early recovery for non-TAS `batch/v1 Job` workloads
on directly managed ClusterQueues that use a single Local Capacity Provider.
When a previously ready Job loses Pods to a failed node, Kueue gives the Job a
shorter recovery window. Once the Job still needs replacement Pods and the
scheduler has observed an effective quota that reflects the failed node,
Kueue evicts the Workload and requeues it. Normal admission decides whether it
can fit or can preempt another Workload.

### User story

A high-priority serving Job loses its worker while a lower-priority batch
Job occupies the surviving worker. Each worker advertises two GPUs.
Both Jobs use a standalone ClusterQueue and a LocalQueue named `gpu-queue`
that points to it. The local CapacityProvider covers the GPU ResourceFlavor,
and a single-provider DQO targets this ClusterQueue directly.

Configure the recovery feature gates and grace period shown below in
Configuration. The following relevant manifest fields show the preemption
policy and Workload priorities. Each Job has two Pods requesting one GPU each.
The Pods use the same Kubernetes Pod priority.

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: gpu-pool
spec:
  namespaceSelector: {}
  preemption:
    withinClusterQueue: LowerPriority
  resourceGroups:
  - coveredResources: [example.com/gpu]
    flavors:
    - name: gpu
      resources:
      - name: example.com/gpu
        nominalQuota: "4"
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: WorkloadPriorityClass
metadata:
  name: serving
value: 1000
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: WorkloadPriorityClass
metadata:
  name: batch
value: 100
---
apiVersion: batch/v1
kind: Job
metadata:
  name: serving
  labels:
    kueue.x-k8s.io/queue-name: gpu-queue
    kueue.x-k8s.io/priority-class: serving
spec:
  parallelism: 2
  completions: 2
  backoffLimit: 100
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: serving
        image: busybox:1.37.0
        command: ["sh", "-c", "trap 'exit 1' TERM; while true; do sleep 1; done"]
        resources:
          limits:
            example.com/gpu: "1"
---
apiVersion: batch/v1
kind: Job
metadata:
  name: batch
  labels:
    kueue.x-k8s.io/queue-name: gpu-queue
    kueue.x-k8s.io/priority-class: batch
spec:
  parallelism: 2
  completions: 2
  backoffLimit: 100
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: batch
        image: busybox:1.37.0
        command: ["sh", "-c", "trap 'exit 1' TERM; while true; do sleep 1; done"]
        resources:
          limits:
            example.com/gpu: "1"
```

When the serving Job cannot recover after the grace period and its capacity
observation confirms the failure, Kueue evicts its Workload with reason
`NodeFailures`. Normal admission can then preempt the lower-priority batch
Workload. If confirmation remains unavailable, ordinary recovery applies at
the effective recovery timeout.

## Design details

### Eligibility and recovery

Require a previously ready and still admitted Workload whose Pods are
waiting for recovery. Correlate affected Pods to the owning Job by UID and
check that the non-ready, non-terminal Pods still belong to a single node
whose Ready condition is False or Unknown. A pending replacement Pod may
recover normally. Alpha requires a capacity snapshot containing the failed
node instance and its observed Ready transition.

Alpha requires `WaitForPodsReady` with a recovery timeout, an
administrator-configured node failure recovery grace period shorter than that
timeout, a directly targeted ClusterQueue without Cohort borrowing, and an
active, single-source local DQO. The existing recovery timeout remains the
fallback if early recovery does not qualify or if capacity confirmation does
not arrive before that timeout. The early path uses the existing Job
suspension and Workload quota release flow.

### Confirming the capacity used for admission

The local provider needs to identify the Node snapshot it used to compute
capacity. DQO must propagate that identity with the effective quota, and the
scheduler must load both into the same snapshot. A change in GPU count is
insufficient evidence because unrelated capacity changes can offset a node
failure. The presence of effective quota on the ClusterQueue API is also
insufficient because the scheduler cache updates independently.

The proposed Alpha design is to carry the opaque Node LIST resource version
and provider identity through the effective quota. This requires a consistent
Node LIST with a resource version supplied by the API server. Before using
the early path, verify in that exact Node snapshot that the node has the
recorded UID and the recorded unhealthy Ready transition. An absent node or
a different UID could belong to a snapshot from before that node existed.
An expired snapshot or an unavailable validation read also leaves the failure
unconfirmed. A refreshed observation can be tried before the recovery deadline.

A Kubernetes v1.37 Kind test read the same node at two exact LIST revisions
and observed Ready=True before the failure and Ready=Unknown afterward.
This experiment covered a single node and recent revisions.

Persist the failed node identity on an expedited Workload as part of eviction
so it survives quota release, backoff and controller restart. At admission,
validate the observation attached to the scheduler snapshot again. A different
local provider can supply that evidence if its snapshot confirms the same
failure. If effective quota expires, falls back to spec, or lacks a confirming
observation, keep the Workload pending until a confirming observation arrives
or the ordinary recovery deadline permits fallback. Clear the recovery state
once the Workload reserves quota again.

### Configuration

Use `nodeFailureRecoveryGracePeriod` to opt in. Its value must be positive
and shorter than `recoveryTimeout`. Only queues whose effective quota
comes entirely from a single local provider are eligible.

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  DynamicQuotaOrchestration: true
  DQOLocalCapacityProvider: true
  NonTASNodeFailureRecovery: true
waitForPodsReady:
  timeout: 3m
  recoveryTimeout: 90s
  nodeFailureRecoveryGracePeriod: 15s
```

### API

The v1beta2 `Configuration.waitForPodsReady` gains:

```go
// NodeFailureRecoveryGracePeriod is the time a previously ready non-TAS
// Job can recover after losing readiness before Kueue may requeue it early
// using confirmed local dynamic quota. It must be shorter than the
// recovery timeout. When unset, early recovery is disabled.
// Requires the NonTASNodeFailureRecovery feature gate.
// +optional
NodeFailureRecoveryGracePeriod *metav1.Duration `json:"nodeFailureRecoveryGracePeriod,omitempty"`
```

The v1alpha1 `CapacityProvider.status.capacity` gains:

```go
// nodeListResourceVersion is the opaque resource version of the Node list
// used by the built-in local capacity provider to compute these flavors.
// An unset value means this capacity has no verifiable Node snapshot.
// +optional
// +kubebuilder:validation:MaxLength=128
NodeListResourceVersion *string `json:"nodeListResourceVersion,omitempty"`
```

The v1beta2 `ClusterQueue.status.effectiveQuotas` gains:

```go
// localCapacityObservation identifies the Node snapshot used to compute
// these quotas from a single local capacity provider. When unset, this
// quota does not confirm a Node snapshot for early failure recovery.
// +optional
LocalCapacityObservation *LocalCapacityObservation `json:"localCapacityObservation,omitempty"`

type LocalCapacityObservation struct {
	// providerUID identifies the local CapacityProvider instance.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ProviderUID string `json:"providerUID,omitempty"`

	// nodeListResourceVersion is the opaque resource version of the Node list
	// used to compute effective quota.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeListResourceVersion string `json:"nodeListResourceVersion,omitempty"`
}
```

The v1beta2 `Workload.status` gains:

```go
// nodeFailureRecovery records the node that caused an early eviction
// until the scheduler reserves quota for the workload again.
// +optional
NodeFailureRecovery *NodeFailureRecoveryStatus `json:"nodeFailureRecovery,omitempty"`

type NodeFailureRecoveryStatus struct {
	// nodeName identifies the failed node.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	NodeName string `json:"nodeName,omitempty"`
	// nodeUID identifies the failed node instance.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	NodeUID string `json:"nodeUID,omitempty"`
	// failedSince identifies the Ready transition for this failure.
	// +required
	FailedSince metav1.Time `json:"failedSince,omitempty,omitzero"`
	// recoveryDeadline is the deadline at which the ordinary recovery
	// timeout would have allowed the workload to requeue.
	// +required
	RecoveryDeadline metav1.Time `json:"recoveryDeadline,omitempty,omitzero"`
}
```

### Validation

Setting the cluster-wide grace period requires `NonTASNodeFailureRecovery`
and enabled `WaitForPodsReady`. Its duration must be positive and strictly
less than the configured cluster-wide recovery timeout.

The required status identifiers are non-empty strings. Node names are limited
to 253 characters. UIDs and resource versions are limited to 128 characters.
`failedSince` and `recoveryDeadline` are timestamps.

### Handling

The local provider writes the capacity and Node LIST version together. DQO
propagates the observation when it computes all quota for a standalone
ClusterQueue from a single local source. During early eviction Kueue records
the recovery state and reports the `NodeFailures` reason. The scheduler
rechecks that evidence before admission. To disable
`NonTASNodeFailureRecovery`, remove
`waitForPodsReady.nodeFailureRecoveryGracePeriod` from the controller
configuration before disabling the feature gate. If the field remains set
while the gate is disabled, configuration validation returns a `Forbidden`
error and the controller fails to start. With the field removed and the gate
disabled, early eviction stops and ordinary admission handles already queued
Workloads.

### Interactions

**WaitForPodsReady and workload-level timeouts.** A valid
`recoveryTimeoutSeconds` override takes precedence over the cluster-wide
recovery timeout and sets the ordinary recovery deadline. If the effective
timeout exceeds the grace period, early recovery can run after the grace
period and before that deadline. At or below the grace period, only ordinary
recovery applies. Cluster configuration validation allows either override.

**DynamicQuotaOrchestration and DQOLocalCapacityProvider.** Early recovery
depends on both gates and a currently active observation from a single local
provider. Static quota and Cohort borrowing use the ordinary recovery path.
This proposal amends KEP-10270 and KEP-12382 for eligible Jobs on a failed node
when early recovery is enabled. A capacity decrease alone does not trigger
eviction.

**TopologyAwareScheduling and MultiKueue.** This Alpha path applies to
locally running non-TAS Jobs. Existing TAS recovery and remote Workload
handling continue independently.

### Risks and mitigations

Shortening the recovery window can restart a Job that would soon have
recovered without interruption. Require administrator opt-in and recheck
current Pod readiness before eviction.

Node watches and confirmation reads add work during widespread failure.
The controller and scheduler space out confirmation retries. Each confirmation
read has a two-second timeout, capped by the remaining recovery window.
Changes to Node Ready status or transition time refresh observations when
early recovery is enabled.

### Test plan

- Unit: lost node identity, recovered Pods, feature disabled, missing
  confirmation, quota fallback and valid confirmation at an unchanged
  aggregate quota.
- Integration: stall propagation into the scheduler cache independently of
  DQO status. The retry must wait on the old snapshot and resume on the
  confirmed snapshot. Cover controller restart and preemption disabled.
- Kind: use the two simulated GPU workers, Jobs, priorities, standalone
  ClusterQueue and single-source local DQO from the user story, with
  `withinClusterQueue: LowerPriority` and the recovery settings in Configuration.
  Stop the high-priority Job's worker, compare recovery time with the ordinary
  timeout and require replacement Pods Ready on the surviving worker. Repeat
  with `withinClusterQueue: Never` and require the low-priority Job to continue.

### Graduation criteria

- Alpha: disabled by default, documented opt-in, and tests for delayed quota
  propagation and successful recovery.
- Beta: enabled by default, with all reported bugs fixed. Measure confirmation
  read cost and recovery latency under multi-node failure and validate behavior
  on controller restart.

## Implementation history

- 2026-12-15: Reproduced the existing behavior and drafted the Alpha design
  for [#12701](https://github.com/kubernetes-sigs/kueue/issues/12701).
- 2026-12-15: In a Kind test with the Alpha path enabled, the effective GPU
  quota dropped from four to two about 45 seconds after stopping the worker.
  The affected Job was evicted with the NodeFailures reason at about 61
  seconds and both replacement Pods were Ready at about 64 seconds.
