# Recover non-TAS Jobs after node failure

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [Eligibility and recovery](#eligibility-and-recovery)
  - [Confirming the capacity used for admission](#confirming-the-capacity-used-for-admission)
  - [Configuration](#configuration)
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

## Design details

### Eligibility and recovery

Require a previously ready and still admitted Workload whose Pods are
waiting for recovery. Correlate affected Pods to the owning Job by UID and
check that the non-ready, non-terminal Pods still belong to a single node
whose Ready condition is False or Unknown. A pending replacement Pod may
recover normally. Alpha requires an observed failed node before eviction and
can confirm its disappearance from a later capacity snapshot.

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
the early path, verify in that exact Node snapshot that the affected node UID
was absent or unhealthy. An expired snapshot or an unavailable validation
read cannot authorize early recovery. A refreshed observation can be tried
while the existing timeout still permits early recovery.

A Kubernetes v1.37 Kind test read the same node at two exact LIST revisions
and observed Ready=True before the failure and Ready=Unknown afterward.
This experiment covered a single node and recent revisions.

Persist the failed node identity on an expedited Workload as part of eviction
so it survives quota release, backoff and controller restart. At admission,
validate the observation attached to the scheduler snapshot again. If the
effective quota has expired, fallen back to spec or changed to another
provider, keep the expedited Workload pending until a valid observation
arrives or the normal recovery deadline permits the existing fallback.
Clear the recovery state once the Workload reserves quota again.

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

### Risks and mitigations

Shortening the recovery window can restart a Job that would soon have
recovered without interruption. Require administrator opt-in and recheck
current Pod readiness before eviction.

Node watches and confirmation reads add work during widespread failure.
Rate-limit retries and reuse a confirmation for the same Node snapshot and
failed node UID within a scheduler cycle.

### Test plan

- Unit: lost node identity, recovered Pods, feature disabled, missing
  confirmation, quota fallback and valid confirmation at an unchanged
  aggregate quota.
- Integration: stall propagation into the scheduler cache independently of
  DQO status. The retry must wait on the old snapshot and resume on the
  confirmed snapshot. Cover controller restart and preemption disabled.
- Kind: stop the worker running a high-priority Job with two simulated GPUs
  per worker. Compare the existing recovery timeout with the expedited path
  and require replacement Pods Ready on the surviving worker.

### Graduation criteria

- Alpha: disabled by default, documented opt-in, and tests for delayed quota
  propagation and successful recovery.
- Beta: measure confirmation read cost and recovery latency under multi-node
  failure and validate behavior on controller restart.

## Implementation history

- 2026-12-15: Reproduced the existing behavior and drafted the Alpha design
  for [#12701](https://github.com/kubernetes-sigs/kueue/issues/12701).
- 2026-12-15: In a Kind test with the Alpha path enabled, the effective GPU
  quota dropped from four to two about 45 seconds after stopping the worker.
  The affected Job was evicted with the NodeFailures reason at about 61
  seconds and both replacement Pods were Ready at about 64 seconds.
