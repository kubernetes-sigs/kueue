# KEP-15572: Fast Fallback for RayCluster Worker Groups on Quota Exhaustion

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1: Fast fallback to an alternative worker group](#story-1-fast-fallback-to-an-alternative-worker-group)
    - [Story 2: Recovery after quota becomes available](#story-2-recovery-after-quota-becomes-available)
    - [Story 3: Preserve partial scale-up](#story-3-preserve-partial-scale-up)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Stale ScaleGate Entries](#stale-scalegate-entries)
    - [Stale Feasibility Results](#stale-feasibility-results)
    - [Increased Scheduler Overhead](#increased-scheduler-overhead)
    - [Excessive API Updates](#excessive-api-updates)
    - [Scaling Oscillation](#scaling-oscillation)
    - [Concurrent ScaleGate Ownership](#concurrent-scalegate-ownership)
    - [Thundering Herd](#thundering-herd)
    - [External Dependency Compatibility](#external-dependency-compatibility)
- [Design Details](#design-details)
  - [Architecture Overview](#architecture-overview)
  - [ScaleGate API and Ownership](#scalegate-api-and-ownership)
  - [Minimum Useful Scaling Increment](#minimum-useful-scaling-increment)
    - [Initial Alpha Scope](#initial-alpha-scope)
  - [Scheduler Feasibility Evaluation](#scheduler-feasibility-evaluation)
    - [Integration with Partial Admission](#integration-with-partial-admission)
    - [Evaluation Without a Pending Workload](#evaluation-without-a-pending-workload)
    - [Failure Classification](#failure-classification)
  - [Feasibility Result Communication](#feasibility-result-communication)
    - [Workload Slice Association](#workload-slice-association)
    - [Result Lifecycle](#result-lifecycle)
  - [Gate Reconciliation](#gate-reconciliation)
    - [Idempotency and Concurrent Updates](#idempotency-and-concurrent-updates)
  - [Quota-Change Notification and Reevaluation](#quota-change-notification-and-reevaluation)
    - [Reevaluation with a Pending Workload](#reevaluation-with-a-pending-workload)
    - [Reevaluation without a Pending Workload](#reevaluation-without-a-pending-workload)
    - [Batching and Scalability](#batching-and-scalability)
    - [Periodic Safety Fallback](#periodic-safety-fallback)
  - [Workload Slice Lifecycle](#workload-slice-lifecycle)
    - [Pending Replacement](#pending-replacement)
    - [Successful Replacement](#successful-replacement)
    - [Replacement Withdrawal](#replacement-withdrawal)
    - [Scale-Down and Worker Group Removal](#scale-down-and-worker-group-removal)
  - [Restart Recovery and Stale Results](#restart-recovery-and-stale-results)
    - [Restart Recovery](#restart-recovery)
    - [Feasibility Result Invalidation](#feasibility-result-invalidation)
    - [Stale Result Protection](#stale-result-protection)
  - [Feature Disablement](#feature-disablement)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Rely on the Existing Autoscaler Allocation Timeout](#rely-on-the-existing-autoscaler-allocation-timeout)
  - [Apply a Gate to All Worker Groups on Admission Failure](#apply-a-gate-to-all-worker-groups-on-admission-failure)
  - [Calculate Quota Feasibility in the RayCluster Controller](#calculate-quota-feasibility-in-the-raycluster-controller)
  - [Update ScaleGate Directly from the Scheduler](#update-scalegate-directly-from-the-scheduler)
  - [Persist Feasibility Information in Workload Status](#persist-feasibility-information-in-workload-status)
  - [Periodic-Only Reevaluation](#periodic-only-reevaluation)
  - [Event-Driven-Only Reevaluation](#event-driven-only-reevaluation)
<!-- /toc -->


## Summary

This proposal addresses [Kueue issue #15572](https://github.com/kubernetes-sigs/kueue/issues/15572).

This proposal introduces a mechanism for Kueue to communicate quota-related
scaling constraints to the Ray autoscaler at the worker group level.

When a RayCluster worker group cannot scale up due to insufficient quota,
Kueue signals this constraint through the worker group's ScaleGate. This
allows a compatible Ray autoscaler to fall back to an alternative worker
group without waiting for the allocation timeout.

Kueue reconciles the gate as quota availability and worker group state
change, while preserving existing admission, partial scale-up, and quota
management semantics.



## Motivation

RayClusters can contain multiple worker groups with different resource
requirements and hardware configurations. The Ray autoscaler may prefer
one worker group over another when satisfying application resource demand.

When a preferred worker group requests additional replicas but Kueue
cannot admit them due to insufficient quota, the corresponding Pods may
remain scheduling-gated. The Ray autoscaler cannot readily distinguish
quota-related admission delays from slow resource provisioning.

Consequently, the autoscaler may wait until its allocation timeout before
attempting to satisfy the demand using an alternative worker group,
even when that group could be admitted immediately.

This delay can result in:

- Increased application scaling latency.
- Underutilization of available resources in alternative worker groups.
- Delayed execution of Ray tasks and actors.

A worker-group-level quota signal allows Kueue to communicate admission
constraints directly to a compatible Ray autoscaler, enabling faster
fallback while retaining Kueue's existing quota management policies.

The signal must account for partial scale-up. A worker group should not
be prevented from scaling merely because its full requested capacity
cannot be admitted, provided that a minimum useful scaling increment
can still be admitted.



### Goals

- Enable Kueue to signal quota-related scale-up constraints at the
  RayCluster worker group level.

- Enable a compatible Ray autoscaler to fall back to alternative worker
  groups without waiting for the allocation timeout.

- Preserve partial scale-up by applying the gate only when a worker
  group cannot admit a minimum useful scaling increment due to
  insufficient quota.

- Reevaluate and remove quota-related gates when the corresponding
  worker groups become eligible for scale-up.

- Ensure correct gate reconciliation across Workload slice replacement,
  scale-down, controller restarts, and feature disablement.

- Preserve ScaleGate entries managed by other controllers.

- Maintain existing Kueue quota management, borrowing, fairness,
  priority, and admission semantics.

- Define the scheduler and controller changes required to communicate
  and reconcile worker-group-level quota feasibility.

- Document ScaleGate behavior, compatibility requirements, and
  operational considerations for RayCluster users.


### Non-Goals

- Modify the Ray autoscaler's worker group selection or prioritization
  algorithms.

- Introduce a separate quota allocation or reservation mechanism.

- Guarantee successful admission after a ScaleGate is removed.

- Signal scheduling failures unrelated to quota availability, such as
  node selector incompatibility or topology constraints.

- Migrate existing Ray workers between worker groups.

- Introduce a generic ScaleGate mechanism for other job integrations.

- Redesign the existing elastic Workload slicing and partial admission
  mechanisms.

- Introduce new persistent Workload status fields for feasibility
  information in the initial implementation.

- Redesign partial admission to support multi-host replica granularity
  as part of the initial alpha implementation.



## Proposal

Kueue will manage a quota-related ScaleGate for individual RayCluster
worker groups. The gate indicates that the corresponding worker group
cannot currently scale up due to insufficient quota.

When evaluating a scale-up request, Kueue will determine whether the
worker group can admit a minimum useful scaling increment under the
existing quota management and admission policies.

If the minimum increment cannot be admitted due to insufficient quota,
Kueue will add its quota-related ScaleGate to the corresponding worker
group. A compatible Ray autoscaler can use this signal to consider
alternative worker groups.

If partial scale-up is possible, Kueue will allow the worker group to
make progress without applying the gate solely because the full
requested capacity cannot be admitted.

Kueue will reevaluate gated worker groups when relevant quota or
workload state changes occur and remove its gate when the corresponding
quota constraint no longer applies.

Periodic reevaluation supplements event-driven notifications to
recover from missed or incomplete notifications.

Gate reconciliation will be level-triggered and will account for
Workload slice replacement, scale-down, controller restarts, and
feature disablement.

The absence of a quota-related ScaleGate does not guarantee admission
or reserve quota for the worker group. Actual admission remains subject
to the existing Kueue scheduling policies.

Kueue will manage only its own ScaleGate entry and preserve entries
managed by other controllers.



### User Stories

#### Story 1: Fast fallback to an alternative worker group

As a RayCluster user, I want the Ray autoscaler to consider alternative
worker groups when my preferred worker group cannot scale due to
insufficient quota, so that my application can continue scaling without
waiting for the allocation timeout.

For example, a RayCluster contains two worker groups:

- An H100 worker group preferred by the autoscaler.
- An A100 worker group that can also satisfy the application's resource
  requirements.

When additional H100 workers cannot be admitted due to insufficient
quota, Kueue applies a quota-related ScaleGate to the H100 worker group.

A compatible Ray autoscaler can then consider the A100 worker group
instead of waiting for the H100 allocation timeout.

#### Story 2: Recovery after quota becomes available

As a RayCluster user, I want previously quota-blocked worker groups
to become eligible for scale-up when quota becomes available, without
requiring manual intervention.

When another Workload finishes and releases quota, Kueue reevaluates
the affected gated worker groups and removes its gate where the minimum
useful scaling increment becomes feasible.

The Ray autoscaler can subsequently consider those worker groups
according to its existing selection policies.

#### Story 3: Preserve partial scale-up

As a RayCluster user, I want my worker groups to scale partially when
quota cannot satisfy the full scaling request.

For example, a single-host worker group has four admitted replicas
and requests eight replicas. If quota permits two additional replicas,
Kueue should allow the worker group to scale to six replicas rather
than block the entire scale-up request.

The quota-related ScaleGate should only be applied when no minimum
useful scaling increment can be admitted due to insufficient quota.



### Notes/Constraints/Caveats

- This feature requires a KubeRay API version exposing the worker
  group ScaleGate field and a Ray autoscaler version supporting
  its semantics.

- A ScaleGate is an advisory signal for autoscaler worker group
  selection. It is not a quota reservation or a replacement for
  Workload admission.

- Multi-host worker group support in alpha is conditional on the
  existing admission mechanisms preserving complete replica
  granularity without substantial changes.

- Gate removal must not depend exclusively on the continued existence
  of a pending replacement Workload.

- The interaction between ScaleGate consumption and outstanding replica
  requests must be validated against the compatible Ray autoscaler
  implementation. In particular, it must be established whether the
  autoscaler preserves or withdraws outstanding replica requests after
  observing a ScaleGate.

- The minimum supported KubeRay and Ray autoscaler versions will be
  established before the feature is enabled for users.




### Risks and Mitigations

#### Stale ScaleGate Entries

A worker group may remain gated after sufficient quota becomes
available if relevant state changes are not observed.

Mitigation: Use level-triggered reconciliation, quota-change
notifications, and startup recovery to ensure previously gated
worker groups are reevaluated.

#### Stale Feasibility Results

Quota availability may change between scheduler evaluation and
ScaleGate reconciliation.

Mitigation: Validate the evaluated inputs, invalidate superseded
results, and trigger fresh evaluations following relevant quota
or workload state changes.

#### Increased Scheduler Overhead

Additional per-worker-group feasibility evaluations may increase
scheduler computation, particularly in large cohorts.

Mitigation: Reuse existing scheduling results wherever possible,
limit additional evaluations to relevant worker groups, and
coalesce reevaluation requests.

#### Excessive API Updates

Frequent quota changes may cause repeated ScaleGate transitions
and unnecessary RayCluster API updates.

Mitigation: Coalesce equivalent feasibility results and update
ScaleGate entries only when their desired state changes.

The initial design avoids additional Workload status updates
for feasibility information.

#### Scaling Oscillation

Removing a gate when the autoscaler withdraws an unsuccessful
scale-up request may cause repeated scaling attempts while quota
remains unavailable.

Mitigation: Distinguish withdrawal of unfulfilled scaling demand
from actual scale-down and reevaluate quota feasibility independently
of the existence of a pending replacement Workload.

The actual autoscaler behavior must be validated against the
compatible Ray implementation.

#### Concurrent ScaleGate Ownership

Multiple controllers may manage ScaleGate entries for the same
worker group.

Mitigation: Use Server-Side Apply with a dedicated field manager
and preserve entries owned by other controllers.

#### Thundering Herd

Quota release may make multiple gated worker groups individually
eligible for scale-up, resulting in simultaneous scaling requests.

Mitigation: Use batched and bounded reevaluation while retaining
existing scheduler admission and fairness policies. Additional
mitigation should be considered if scalability testing identifies
excessive scaling activity.

#### External Dependency Compatibility

The feature depends on compatible KubeRay API and Ray autoscaler
implementations.

Mitigation: Document supported versions and validate end-to-end
ScaleGate consumption, fallback, and recovery behavior before
enabling the feature by default.


## Design Details

### Architecture Overview

The proposed design separates quota feasibility evaluation from
ScaleGate reconciliation.

The Kueue scheduler remains responsible for evaluating resource
availability, quota constraints, borrowing, and admission feasibility.

The RayCluster integration consumes structured feasibility information
through an internal mechanism and reconciles the corresponding worker
group's ScaleGate.

The proposed flow is:

1. The Ray autoscaler requests additional worker replicas.
2. The RayCluster integration represents the requested resources
   through the existing Workload and Workload slicing mechanisms.
3. The scheduler evaluates the scale-up request using the existing
   admission and partial scale-up mechanisms.
4. The scheduler produces structured quota feasibility information
   for the relevant worker groups.
5. The RayCluster integration reconciles its ScaleGate entries
   based on valid feasibility information.
6. A compatible Ray autoscaler consumes the ScaleGate and considers
   alternative worker groups when appropriate.

Relevant workload and quota state changes trigger reevaluation
of affected worker groups.

When a gated worker group no longer has a pending replacement
Workload, a scheduler-owned feasibility evaluation may be required
to determine whether the minimum scaling increment is quota-feasible
without creating a new Workload or reserving additional quota.

Quota feasibility evaluation and gate reconciliation are separate
responsibilities. The RayCluster integration must not independently
implement quota accounting or duplicate scheduler admission logic.

The proposed architecture does not introduce an additional quota
reservation mechanism. Removing a ScaleGate indicates that quota
is no longer known to prevent the evaluated scaling increment;
it does not guarantee subsequent admission.

The initial design prefers internal feasibility communication
without introducing new persistent Workload status fields.
The exact communication and evaluation interfaces require further
implementation review.

### ScaleGate API and Ownership

Kueue will use the ScaleGate field exposed by the KubeRay worker
group's scaleStrategy, introduced in
[KubeRay PR #5094](https://github.com/ray-project/kuberay/pull/5094).

The corresponding API design is discussed in
[KubeRay issue #5233](https://github.com/ray-project/kuberay/issues/5233).


The proposed Kueue-owned gate type is:

    kueue.x-k8s.io/quota-exceeded

An example worker group configuration containing the gate is:

```yaml
workerGroupSpecs:
  - groupName: h100-workers
    scaleStrategy:
      scaleGate:
        - type: kueue.x-k8s.io/quota-exceeded
```


The ScaleGate API separates the responsibilities of three components:

- Kueue determines quota feasibility and manages its own gate entry.
- KubeRay preserves the ScaleGate field across reconciliations.
- A compatible Ray Autoscaler consumes the gate to exclude the
  corresponding worker group from scale-up selection.

The gate is a scale-up control signal and does not itself modify
existing worker replicas, Pod scheduling gates, or quota reservations.


The ScaleGate list uses map semantics, with the gate type identifying
individual entries.

Kueue will use Server-Side Apply with a dedicated field manager to
manage its own gate entry.

Kueue must preserve entries managed by other controllers and must
not replace the entire ScaleGate list through read-modify-write
updates.

When removing its gate, Kueue must relinquish ownership of its
ScaleGate entry through Server-Side Apply without removing entries
owned by other field managers.

The implementation must verify field ownership behavior for both
gate creation and removal against the supported KubeRay CRD.

Gate reconciliation must be idempotent. Repeated reconciliation
against an unchanged desired state should not result in unnecessary
API writes.

The gate type and field manager name will be finalized during
implementation review.


### Minimum Useful Scaling Increment

A worker group should not receive a quota-related ScaleGate solely
because its full requested capacity cannot be admitted.

The gate should indicate that the worker group cannot admit even
a minimum useful scaling increment due to insufficient quota.

For a single-host worker group, the minimum increment is one
additional worker replica.

For a multi-host worker group, the minimum increment must account
for the number of hosts required by a complete worker replica.

Conceptually:

    minimumIncrement = max(1, numOfHosts)

The minimum increment is expressed in worker Pods, rather than
Ray worker replicas.

Quota feasibility must account for the resource requests of all
worker Pods required by one complete replica.

The evaluation must account for the effective granted worker count
of the current admitted Workload slice rather than the number of
currently running Pods.

For example, consider a single-host worker group with four granted
replicas and eight requested replicas.

| Feasible additional replicas | Gate required |
|------------------------------|---------------|
| 0, due to insufficient quota | Yes           |
| 1                            | No            |
| 2                            | No            |
| 4                            | No            |


For a multi-host worker group requiring four hosts per replica,
the minimum useful scaling increment is four worker Pods.

For example, if each worker Pod requests eight GPUs, one complete
additional replica requires quota for 32 GPUs, in addition to
its other resource requirements.

| Feasible additional worker Pods | Complete replicas | Gate required |
|---------------------------------|-------------------|---------------|
| 0, due to insufficient quota    | 0                 | Yes           |
| 2, due to insufficient quota    | 0                 | Yes           |
| 3, due to insufficient quota    | 0                 | Yes           |
| 4                               | 1                 | No            |
| 8                               | 2                 | No            |

These decisions assume that the worker group requests additional
capacity and that quota is the relevant blocking constraint.

#### Initial Alpha Scope

The initial alpha implementation prioritizes single-host worker
groups.

Multi-host worker groups may be supported in alpha if the existing
partial admission and Workload slicing mechanisms can safely
preserve complete replica granularity without substantial changes.

If this cannot be established, multi-host worker groups will be
excluded from quota-related ScaleGate evaluation in the initial
implementation and considered in a subsequent extension.

The multi-host example above describes the intended feasibility
semantics rather than a commitment to initial alpha support.

Existing admission and partial scale-up behavior must remain
unchanged for unsupported worker groups.


### Scheduler Feasibility Evaluation

The scheduler will be responsible for determining whether a worker
group can admit a minimum useful scaling increment.

The scheduler will be responsible for determining whether quota
constraints prevent a worker group from admitting a minimum useful
scaling increment under the applicable quota policies.

For elastic Workloads, the evaluation must account for the effective
granted PodSet counts of the current admitted Workload slice.

The scheduler must distinguish between:

- Failure to admit the full requested capacity.
- Failure to admit a minimum useful scaling increment.
- Admission failures unrelated to quota availability.
- Cases where feasibility cannot currently be determined.

Only a quota-related failure to admit a minimum useful scaling
increment should cause a quota-related ScaleGate to be applied.

#### Integration with Partial Admission

The existing partial admission mechanism evaluates reduced PodSet
counts when the full requested capacity cannot be admitted, as
described in [KEP-420](../420-partial-admission/README.md).

For elastic Workloads, this mechanism builds upon the partial
replica scale-up support described in
[KEP-12100](../12100-partial-scaleup-for-elasticjob/README.md).
The proposed design also builds upon the dynamically sized job
mechanisms described in
[KEP-77](../77-dynamically-sized-jobs/README.md).

The proposed implementation should reuse the information produced
during this evaluation wherever possible.

However, an unsuccessful partial admission evaluation does not
necessarily provide sufficient information to identify which
individual worker groups are blocked by quota.

Where existing scheduling results are insufficient, an additional
targeted feasibility evaluation may be required for the corresponding
worker group.

Such an evaluation must account for the existing admitted baseline,
resource flavor eligibility, borrowing constraints, and the minimum
useful scaling increment.

The evaluation must not reserve quota, modify scheduler accounting,
or bypass existing admission policies.

The evaluation must distinguish the quota already accounted for
by the admitted Workload slice from the additional quota required
for the proposed scaling increment.

A successful feasibility evaluation does not guarantee subsequent
admission. Actual quota reservation remains subject to the normal
scheduler admission process and competing Workloads.

#### Evaluation Without a Pending Workload

A worker group may retain a Kueue-owned ScaleGate even when no
pending replacement Workload exists.

If the autoscaler withdraws an outstanding scale-up request after
observing a ScaleGate, the existing Workload scheduling path may
no longer provide an opportunity to reevaluate quota feasibility.

To support gate reconciliation in this scenario, the scheduler
may need to evaluate a hypothetical minimum scaling increment
using the current admitted baseline and relevant worker group
resource requirements.

This evaluation must:

- Reuse existing scheduler quota and resource flavor logic.
- Account for the effective admitted baseline and incremental
  resource requirements.
- Use a consistent view of relevant scheduler state.
- Avoid creating a real replacement Workload.
- Avoid reserving quota or modifying scheduler accounting.
- Return structured quota feasibility information.

The RayCluster integration must not independently calculate
quota feasibility.

The exact scheduler evaluation interface and its integration
with existing scheduling mechanisms require further implementation
review.

Whether this evaluation path is necessary depends on the behavior
of supported Ray autoscaler versions when a ScaleGate is present.

#### Failure Classification

The scheduler must distinguish quota-related failures from other
scheduling failures, including topology constraints, incompatible
resource flavors, and temporary scheduling conditions.

Existing human-readable admission failure messages must not be
parsed to determine whether a worker group is quota-blocked.

The implementation should reuse structured scheduler failure
information where available and introduce additional structured
classification only where necessary.

The scheduler must not interpret a generic NoFit result as
sufficient evidence of quota exhaustion.

Failure classification must account for permitted borrowing
and applicable preemption policies. A temporary inability to
complete admission must not automatically be classified as
quota exhaustion.

When available scheduling information cannot establish whether
quota prevents the minimum useful scaling increment, the
feasibility result must be treated as unknown.

Non-quota admission failures must not create a quota-related
ScaleGate. An existing gate may be removed when a fresh evaluation
establishes that quota is no longer the blocking constraint,
even if other admission constraints remain.



### Feasibility Result Communication

The proposed design introduces structured per-PodSet quota feasibility
information that can be consumed by the RayCluster integration.

The initial design prefers an internal communication mechanism
between the scheduler and the RayCluster integration rather than
introducing new persistent Workload status fields.

Conceptually, the feasibility result should identify:

- The RayCluster and corresponding worker group or PodSet.
- The admitted baseline used during evaluation.
- The minimum scaling increment evaluated.
- The quota feasibility outcome.
- The structured reason for an unsuccessful evaluation.
- The identity and relevant version of the evaluated inputs.
- Information sufficient to distinguish obsolete evaluations.

The feasibility outcome should distinguish between:

- Feasible: quota does not prevent the evaluated minimum scaling
  increment under the applicable quota policies.
- QuotaBlocked: quota prevents the evaluated minimum scaling
  increment under the applicable quota policies.
- Unknown: a valid quota feasibility result is not available.

Failures unrelated to quota must not be classified as QuotaBlocked.
A non-quota failure alone does not establish quota feasibility.

A Feasible result does not guarantee successful admission.

#### Workload Slice Association

Feasibility information should be associated with the RayCluster
worker group and the effective admitted baseline rather than
depend exclusively on the lifetime of a pending replacement slice.

When the admitted baseline changes, previously evaluated results
must not be treated as valid for the new baseline.

Deleting a pending replacement slice must not prevent reevaluation
of an existing Kueue-owned ScaleGate.

#### Result Lifecycle

Feasibility results represent derived state and do not need to
survive a controller or scheduler restart.

After restart, existing Kueue-owned ScaleGate entries can be
discovered from persisted RayCluster objects and reconciled using
fresh feasibility evaluations.

Equivalent evaluations should not generate unnecessary
reconciliation requests or ScaleGate updates.

Results must be invalidated when relevant workload or quota
state changes. Older evaluations must not override newer valid
evaluations.

The exact internal communication mechanism, result lifecycle,
and synchronization requirements require further implementation
review.

Persistent Workload status may be reconsidered if implementation
constraints or observability requirements justify it.


### Gate Reconciliation

ScaleGate reconciliation will be level-triggered.

The RayCluster integration will determine the desired state of its
ScaleGate entry for each worker group using valid quota feasibility
information and the current worker group state.

The reconciliation behavior is:

| Feasibility outcome | Desired gate state |
|---------------------|--------------------|
| QuotaBlocked        | Present            |
| Feasible            | Absent             |
| Unknown             | Preserve existing state pending reevaluation |

A missing or stale feasibility result must not be interpreted as
evidence that a worker group can scale.

Similarly, the absence of a valid feasibility result must not cause
a new quota-related gate to be applied.

When the feasibility result becomes invalid, Kueue must arrange
for a fresh evaluation.

The reconciliation logic must distinguish quota feasibility from
lifecycle cleanup. Worker group removal, confirmed scale-down, and
feature disablement may require cleanup independently of the
previous feasibility outcome.

#### Idempotency and Concurrent Updates

Gate reconciliation must be idempotent and must avoid unnecessary
API writes when the desired gate state has not changed.

The controller must validate the identity and relevant state of
the RayCluster and Workload before applying a feasibility result.

Failed API operations must be retried using current state rather
than replaying obsolete gate transitions.

Kueue must preserve ScaleGate entries owned by other controllers
through Server-Side Apply with a dedicated field manager.


### Quota-Change Notification and Reevaluation

A worker group's quota feasibility can change independently of
changes to its RayCluster or Workload.

For example, quota released by an unrelated Workload may allow a
previously blocked worker group to scale.

The proposed design uses event-driven reevaluation as the primary
mechanism, supplemented by periodic reevaluation as a safety fallback.

The implementation should reuse Kueue's existing quota-change
notification and inadmissible Workload requeue infrastructure
wherever possible.

The existing inadmissible Workload requeue infrastructure provides
a starting point for this mechanism.

In particular, QueueAssociatedInadmissibleWorkloadsAfter and
NotifyRetryInadmissible provide existing notification paths for
changes affecting ClusterQueues and cohorts.

The proposed implementation should evaluate whether these paths
can also notify the gated worker group reevaluation mechanism.

Relevant changes include:

- Workload completion, eviction, or quota release.
- Changes to ClusterQueue quota configuration.
- Changes to cohort membership or borrowing availability.
- Changes to ResourceFlavor configuration.
- Changes to the worker group's resource requirements.
- Changes to the admitted Workload slice or granted PodSet counts.

#### Reevaluation with a Pending Workload

When a pending replacement Workload exists, the existing requeue
mechanism can trigger another scheduling evaluation following
relevant quota changes.

The resulting feasibility information can then be consumed by
the ScaleGate reconciliation logic.

#### Reevaluation without a Pending Workload

A compatible Ray autoscaler may withdraw an unsuccessful scale-up
request after observing a ScaleGate.

If this causes the pending replacement Workload to disappear,
the existing inadmissible Workload requeue mechanism alone may
not be sufficient to trigger gate reevaluation.

One proposed approach is to maintain an index of gated worker
groups associated with their relevant ClusterQueues.

Quota-change notifications would identify affected gated worker
groups and trigger targeted scheduler feasibility evaluations,
including groups without pending replacement Workloads.

For ClusterQueues participating in a cohort, reevaluation must
account for quota changes affecting borrowing availability.

Notifications must account for the relevant cohort hierarchy
rather than only the ClusterQueue in which quota was released.

The implementation should reuse existing cohort-aware notification
routing where possible.

Changes to queue associations must also update the gated worker
group index to prevent missed or incorrectly routed reevaluations.

The exact indexing mechanism and scheduler evaluation interface
require further implementation review.

#### Batching and Scalability

Reevaluation requests should be coalesced and processed in bounded
batches to avoid excessive scheduling computations following
quota changes.

The existing InadmissibleWorkloadRequeuer batching mechanism
should be evaluated for reuse.

Repeated notifications affecting the same worker group should
be coalesced where possible.

Reevaluation should use current scheduler state rather than
quota availability captured when the notification was generated.

Gate removal must not introduce an independent quota allocation
policy. Multiple worker groups may become individually feasible
against the same available quota.

Actual quota reservation and admission remain the responsibility
of the existing scheduler.

#### Periodic Safety Fallback

Periodic reevaluation supplements event-driven notifications
to recover from missed or incomplete notifications and ensure
eventual reconciliation of existing ScaleGate entries.

Periodic reevaluation should:

- Target worker groups with existing Kueue-owned ScaleGate entries.
- Reuse the same scheduler feasibility evaluation mechanism as
  event-driven reevaluation.
- Coalesce duplicate requests from periodic and event-driven
  triggers.
- Process reevaluation requests in bounded batches.
- Evaluate current scheduler state rather than reuse obsolete
  feasibility results.

Periodic reevaluation must not introduce a separate quota
evaluation or gate reconciliation mechanism.

The reevaluation interval and processing limits should be
determined during implementation based on scalability testing,
scheduler overhead, and gate reconciliation latency.

### Workload Slice Lifecycle

Elastic Workloads may have multiple Workload slices representing
the admitted baseline and subsequent scaling requests.

ScaleGate reconciliation must account for the lifecycle of these
slices and must not assume that the most recently created Workload
represents the current admitted baseline.

The implementation should reuse existing Workload slice selection
and effective granted PodSet count mechanisms.

In particular, EnsureWorkloadSlices and normalizeActiveSlices
provide existing mechanisms for identifying and managing active
Workload slices and pending replacements.

FindLatestActiveWorkload and ExtractGrantedPodSetCounts provide
starting points for identifying the quota-reserved baseline and
its effective granted PodSet counts.

The implementation must distinguish quota reservation from full
admission and exclude evicted Workload slices when determining
the active baseline.


#### Pending Replacement

When a replacement Workload requests additional resources, quota
feasibility must be evaluated relative to the effective granted
counts of the current admitted slice.

An unsuccessful replacement must not invalidate the existing
admission or prevent other worker groups from making progress
through partial scale-up.

#### Successful Replacement

When a replacement Workload becomes the active admitted slice,
previous feasibility results associated with the superseded slice
must be invalidated.

A fresh evaluation must account for the new admitted baseline and
current quota availability.

Feasibility results associated with a superseded Workload slice
must not be inherited as valid results by its replacement.

The replacement must be evaluated using its own identity,
effective granted counts, and current scheduler state.

Existing ScaleGate entries should be preserved pending a valid
evaluation unless an independent lifecycle cleanup condition
requires their removal.

#### Replacement Withdrawal

A pending replacement Workload may be deleted when a scaling
request is withdrawn or when Workload slice normalization
determines that the replacement is no longer required.

The disappearance of a pending replacement Workload must not,
by itself, be interpreted as evidence that additional quota
is available.

Previously gated worker groups must remain eligible for
reevaluation even when no pending replacement Workload exists.

#### Scale-Down and Worker Group Removal

Kueue must distinguish an actual scale-down from the withdrawal
of an unsuccessful scale-up request.

When a worker group's requested count decreases below its
previous admitted baseline, the corresponding quota-related
ScaleGate should be removed as part of scale-down cleanup.

A reduction in requested capacity that only withdraws unfulfilled
scaling demand must not automatically remove the gate.

The exact scale-down cleanup point must account for the existing
Workload slice lifecycle and quota accounting mechanisms.

A reduction in effective granted PodSet counts does not necessarily
mean that the corresponding quota has already been released.

Subsequent feasibility evaluations must use current scheduler
quota accounting rather than infer available quota from changes
to requested or granted PodSet counts alone.

When a worker group is removed, its associated feasibility
information and reevaluation tracking must also be removed.


### Restart Recovery and Stale Results

ScaleGate entries are persisted on RayCluster objects and may
outlive individual scheduler or controller processes.

The implementation must recover its reconciliation state after
a Kueue restart without relying on previously observed events
or in-memory feasibility information.

#### Restart Recovery

After the relevant informer caches have synchronized, Kueue
should discover RayCluster worker groups containing its
quota-related ScaleGate.

The proposed gated worker group index should be reconstructed
using persisted RayCluster state and the corresponding
Workload and queue associations.

Previously gated worker groups must be scheduled for fresh
feasibility evaluation during startup recovery.

Recovery must include worker groups that no longer have
pending replacement Workloads.

Recovery must not depend on persistent feasibility results.
Previously evaluated feasibility information is derived state
and must be reconstructed using current scheduler state.

Periodic reevaluation provides an additional recovery mechanism
for gated worker groups whose reevaluation was missed during
startup or subsequent event processing.

#### Feasibility Result Invalidation

Feasibility results can become invalid due to changes in
local workload state or external quota availability.

Local changes include:

- RayCluster replacement or relevant configuration changes.
- Worker group removal or resource requirement changes.
- Workload slice replacement.
- Changes to effective granted PodSet counts.

External changes include:

- Quota reservation or release by other Workloads.
- ClusterQueue quota configuration changes.
- Changes affecting cohort borrowing availability.
- ResourceFlavor configuration changes.

Object identity and generation checks alone are insufficient
to establish feasibility result freshness because quota
availability may change without modifying the evaluated
RayCluster or Workload.

#### Stale Result Protection

The implementation must prevent obsolete feasibility results
from overriding newer gate decisions.

The feasibility evaluation and reconciliation mechanisms
must provide a means to identify invalidated or superseded
results.

An older evaluation must not override a newer valid evaluation
for the same worker group and admitted baseline, even when
the RayCluster identity and generation remain unchanged.

The ordering mechanism must reflect the ordering of evaluated
scheduler state rather than merely the order in which evaluation
results are delivered.

Where possible, existing scheduler state invalidation and
snapshot mechanisms should be reused.

The exact freshness tracking mechanism and ordering guarantees
require further implementation review.

When a result cannot be validated, Kueue should preserve the
existing gate state and arrange for reevaluation rather than
apply an obsolete decision.

Independent lifecycle cleanup, including worker group removal
and feature disablement, must not depend on obtaining a valid
quota feasibility result.

Stale result protection reduces incorrect gate transitions but
cannot guarantee that quota remains available between feasibility
evaluation and ScaleGate reconciliation.

Actual quota reservation remains subject to the existing
scheduler admission process.

### Feature Disablement

The proposed feature will be controlled by the
RayClusterQuotaScaleGate feature gate.

Disabling the feature must prevent Kueue from creating new
quota-related ScaleGate entries.

Existing Kueue-owned ScaleGate entries must be removed to
prevent compatible Ray autoscalers from indefinitely excluding
previously gated worker groups.

Cleanup must:

- Preserve ScaleGate entries owned by other controllers.
- Remain operational when the feature is disabled.
- Account for existing gates following a Kueue restart.
- Retry failed cleanup operations.
- Avoid recreating gates while the feature is disabled.

The implementation must document any limitations associated
with disabling the feature or downgrading to a Kueue version
that does not support ScaleGate cleanup.


### Test Plan

The test plan will verify quota feasibility evaluation, worker group
independence, ScaleGate ownership, lifecycle management, restart
recovery, and compatibility with existing admission mechanisms.

#### Prerequisite testing updates

Existing tests for elastic Workload slicing, partial admission,
RayCluster integration, and inadmissible Workload requeueing should
be reviewed and extended where necessary.

#### Unit tests

Scheduler feasibility evaluation:

- A worker group cannot admit any additional replica due to quota.
- A worker group can admit a minimum useful scaling increment.
- Partial scale-up is possible but full scale-up is not.
- Quota feasibility accounts for permitted cohort borrowing.
- Non-quota failures do not produce a quota-blocked result.
- Multi-host worker groups respect complete replica granularity,
  if multi-host support is included in alpha.
- Unsupported multi-host worker groups retain their existing
  admission behavior without receiving quota-related ScaleGate
  entries.
- Feasibility evaluation does not reserve or modify quota.
- Effective granted counts are used as the admitted baseline.
- Hypothetical minimum-increment evaluation does not create a
  replacement Workload or reserve quota.
- A non-quota admission failure alone does not establish that
  the minimum scaling increment is quota-feasible.

ScaleGate reconciliation:

- Add the Kueue-owned gate for a quota-blocked worker group.
- Remove the gate following a valid feasible result.
- Preserve the existing gate state when feasibility is unknown.
- Do not create a gate based on missing or stale information.
- Repeated reconciliation does not produce unnecessary updates.
- Independent worker groups receive independent gate decisions.
- Preserve ScaleGate entries managed by other controllers.
- Reject obsolete feasibility results.
- An older evaluation cannot override a newer valid evaluation
  for the same worker group and admitted baseline.
- Relevant quota state changes invalidate feasibility results
  even when the RayCluster identity and generation remain unchanged.

Workload slice lifecycle:

- Evaluate pending replacements against the admitted baseline.
- Invalidate feasibility results after successful replacement.
- Preserve reevaluation eligibility after replacement withdrawal.
- Distinguish actual scale-down from withdrawal of scaling demand.
- Clean up tracking information when a worker group is removed.

Reevaluation and recovery:

- Identify gated worker groups affected by quota changes.
- Account for quota changes within the relevant cohort.
- Coalesce duplicate reevaluation requests.
- Periodic reevaluation targets existing Kueue-owned gated
  worker groups.
- Duplicate requests from event-driven and periodic triggers
  are coalesced.
- Changes to queue associations update gated worker group
  tracking.
- Reevaluation requests are processed in bounded batches.
- Reconstruct gated worker group tracking after restart.
- Remove Kueue-owned gates when the feature is disabled.

#### Integration tests

Integration tests should verify interactions between the scheduler,
Workload controllers, and RayCluster integration.

The following scenarios should be covered:

- A quota-blocked worker group receives a ScaleGate while other
  worker groups continue through partial admission.

- A Workload finishes and releases quota, causing an affected
  worker group's ScaleGate to be removed.

- Quota released within a cohort enables a previously blocked
  worker group to become eligible for scale-up.

- A pending replacement Workload disappears while its worker
  group remains gated. Subsequent quota release triggers
  reevaluation without requiring a new scaling request.

- A successful Workload slice replacement invalidates feasibility
  information associated with the previous admitted baseline.

- Concurrent updates by another controller do not cause its
  ScaleGate entries to be removed.

- Failed API updates are retried without applying obsolete
  feasibility results.

- Kueue restart reconstructs gated worker group tracking
  without relying on previous feasibility results and triggers
  fresh reevaluation.

- Periodic reevaluation removes a stale gate following quota
  release when the corresponding event-driven notification
  is missed.

- Internal feasibility communication supports gate reconciliation
  without requiring new persistent Workload status fields.

- Feature disablement removes existing Kueue-owned gates while
  preserving gates managed by other controllers.

#### e2e tests

End-to-end tests should use compatible KubeRay and Ray autoscaler
versions to verify the complete fallback and recovery behavior.

The following scenarios should be covered:

- A preferred worker group cannot scale due to insufficient
  quota, and the autoscaler considers an eligible alternative
  worker group after observing the ScaleGate.

- Fallback occurs without waiting for the normal allocation
  timeout.

- Previously gated worker groups become eligible for autoscaler
  selection after sufficient quota becomes available.

- Partial scale-up continues when a minimum useful scaling
  increment can be admitted.

- Multi-host worker groups are gated according to complete
  replica granularity, if multi-host support is included in alpha.

- Unsupported multi-host worker groups retain their existing
  admission and scaling behavior.

- Autoscaler fallback and subsequent quota recovery do not
  cause persistent scaling oscillation.

- Existing RayCluster admission and scaling behavior remains
  unchanged when the feature is disabled.

Scalability testing should evaluate scheduler computation,
reevaluation latency, API update frequency, and scaling activity
when quota changes affect large numbers of gated worker groups.

Testing should also evaluate the recurring overhead of periodic
reevaluation, the effectiveness of request coalescing, and the
impact of bounded reevaluation processing on gate reconciliation
latency.

The results should inform the selection of reevaluation intervals,
processing limits, and any additional scalability safeguards.


### Graduation Criteria

#### Alpha

- Introduce the RayClusterQuotaScaleGate feature gate, disabled
  by default.
- Implement worker-group-level quota-related ScaleGate management.
- Preserve existing partial admission and quota management behavior.
- Support event-driven gate reevaluation, periodic safety fallback,
  and lifecycle cleanup.
- Validate restart recovery, stale-result protection, and feature
  disablement.
- Verify fallback and recovery behavior using compatible KubeRay
  and Ray autoscaler versions.
- Provide unit, integration, and end-to-end test coverage.
- Document compatible KubeRay and Ray autoscaler versions,
  configuration requirements, and known limitations.

#### Beta

- Demonstrate reliable fallback and recovery behavior using
  supported KubeRay and Ray autoscaler versions.
- Validate restart recovery, feature disablement, and stale
  feasibility result handling.
- Demonstrate acceptable scheduler and API server overhead
  under representative workloads.
- Provide sufficient observability for gate transitions and
  reevaluation failures.
- Resolve significant correctness and scalability issues
  identified during alpha adoption.

#### Stable

- Demonstrate reliable operation across supported deployment
  configurations.
- Address significant issues identified during beta adoption.
- Establish documented operational and compatibility guarantees.
- Confirm that the feature does not introduce unacceptable
  scheduler performance or admission regressions.

## Implementation History

- 2026-12-31: Initial KEP draft.


## Drawbacks

The proposed feature introduces additional coordination between
the scheduler and the RayCluster integration.

Maintaining internal feasibility information introduces additional
state management, synchronization, invalidation, and restart
reconstruction requirements.

Supporting reevaluation without pending replacement Workloads
may require additional indexing, scheduler interfaces, and
controller reconciliation logic.

Per-worker-group feasibility evaluations may increase scheduler
computation beyond that required for normal Workload admission.

Periodic reevaluation introduces recurring computation even
when quota availability has not changed.

The feature also introduces lifecycle management requirements
for stale gates, Workload slice replacement, controller restarts,
feature disablement, and downgrades.

These costs must be evaluated against the expected reduction in
autoscaler fallback latency and improved resource utilization.



## Alternatives

### Rely on the Existing Autoscaler Allocation Timeout

The existing allocation timeout allows the autoscaler to eventually
recover from unsuccessful worker allocation attempts without
additional coordination with Kueue.

However, it does not distinguish quota-related admission failures
from slow resource provisioning and may unnecessarily delay
fallback to alternative worker groups.

### Apply a Gate to All Worker Groups on Admission Failure

A Workload-level admission failure could be used to apply gates
to all worker groups requesting additional resources.

This approach is simpler but may incorrectly block worker groups
that can make progress through partial admission.

It also fails to identify which worker groups are specifically
constrained by quota.

### Calculate Quota Feasibility in the RayCluster Controller

The RayCluster controller could independently evaluate whether
sufficient quota exists for additional worker replicas.

This would avoid introducing structured scheduler feasibility
information but would duplicate scheduler logic, including quota
accounting, flavor assignment, borrowing, and admission policies.

Such duplication risks inconsistent decisions between the
controller and scheduler.

### Update ScaleGate Directly from the Scheduler

The scheduler could directly update the RayCluster ScaleGate
after evaluating a worker group's scaling feasibility.

This avoids persisting an intermediate feasibility result but
introduces job-specific API updates and lifecycle management
responsibilities into the scheduler.

It may also complicate retry handling, restart recovery, and
separation of responsibilities.

### Persist Feasibility Information in Workload Status

Structured per-PodSet quota feasibility information could be
persisted in Workload status and consumed by the RayCluster
integration.

This approach provides direct observability through Kubernetes
APIs and separates scheduler evaluation from controller
reconciliation through persisted state.

However, it introduces additional Workload API fields, status
updates, and lifecycle management requirements associated with
Workload slice replacement.

Persisted feasibility results may become obsolete following
changes to workload configuration or external quota availability.

Fresh feasibility evaluation remains necessary after restart
and relevant state changes.

The initial design therefore prefers internal feasibility
communication. Persistent Workload status may be reconsidered
if implementation constraints or observability requirements
justify the additional complexity.

### Periodic-Only Reevaluation

Kueue could periodically reevaluate all gated worker groups
without integrating reevaluation with quota-change notifications.

This simplifies event coverage but introduces recurring scheduler
computation even when quota availability has not changed.

It also introduces a tradeoff between reevaluation frequency
and recovery latency.

The proposed hybrid approach uses event-driven reevaluation
for responsiveness and periodic reevaluation as a safety fallback.

### Event-Driven-Only Reevaluation

Kueue could rely exclusively on quota-change notifications
and startup recovery to trigger feasibility reevaluation.

This avoids recurring periodic computation and may reduce
scheduler overhead.

However, incomplete event coverage or missed notifications
could leave worker groups gated after the corresponding quota
constraint no longer applies.

The proposed design supplements event-driven reevaluation
with bounded periodic reevaluation to improve resilience
and eventual reconciliation.