# KEP-19830: Limit Finished WorkloadSlice History

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
- [Proposal](#proposal)
- [Design Details](#design-details)
  - [API](#api)
  - [Validation](#validation)
  - [Handling](#handling)
  - [Baseline Protection](#baseline-protection)
  - [Existing Features and Configuration](#existing-features-and-configuration)
  - [Risks and Mitigations](#risks-and-mitigations)
  - [Test Plan](#test-plan)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Add `objectRetentionPolicies.workloads.finishedSliceLimit` to limit finished
WorkloadSlice history per elastic job while preserving predecessors needed for
admission.

## Motivation

Long-running elastic jobs, such as SparkApplications with dynamic allocation,
can accumulate many finished WorkloadSlices through repeated scale-ups.
This increases etcd storage and Kueue's memory usage.
The existing `afterFinished` policy limits retention time, not object count:
a short TTL removes useful debugging history, while a long TTL allows many
slices to accumulate during frequent scaling.

[KEP-77](../77-dynamically-sized-jobs/README.md) identifies limiting slice
history as future work.
This KEP defines that policy as an extension to the retention configuration from
[KEP-1618](../1618-optional-gc-of-workloads/README.md).

### Goals

- Limit the number of finished WorkloadSlices retained per elastic job.

## Proposal

Let administrators configure the number of inactive finished slices to retain.
Kueue deletes the oldest excess slices and excludes protected predecessors from
the count.

## Design Details

### API

Add one optional field to `WorkloadRetentionPolicy` in
`config.kueue.x-k8s.io/v1beta2`:

```go
type WorkloadRetentionPolicy struct {
	// Existing fields are omitted.

	// FinishedSliceLimit is the number of inactive finished WorkloadSlices
	// retained for each elastic workload slice chain.
	// A value of 0 retains no inactive history.
	// A nil value disables count-based WorkloadSlice cleanup.
	// WorkloadSlices that are still needed as the admitted-capacity baseline
	// for an in-flight replacement do not count towards this limit.
	// +optional
	FinishedSliceLimit *int32 `json:"finishedSliceLimit,omitempty"`
}
```

For example, an administrator retains one recent slice for debugging:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  ElasticJobsViaWorkloadSlices: true
objectRetentionPolicies:
  workloads:
    finishedSliceLimit: 1
```

After sequential admissions of `w1`, `w2`, and `w3`, Kueue keeps active `w3`
and finished `w2`, and deletes `w1`.
The example assumes a supported job opted into WorkloadSlices through
`kueue.x-k8s.io/elastic-job: "true"` and meets its integration's prerequisites.

### Validation

The field accepts non-negative `int32` values.
Negative values are rejected; values that cannot decode as `int32` are invalid.

### Handling

| Value | Behavior |
| --- | --- |
| Omitted or `null` | Disable count-based cleanup. |
| `0` | Retain no inactive history. |
| Positive `N` | Retain at most the newest `N` inactive history entries. |

An inactive history entry is an unprotected WorkloadSlice with `Finished=True`
and reason `WorkloadSliceReplaced` or `OutOfSync`.
History is collected from WorkloadSlices owned by the elastic job.
Workloads belonging to another job are not counted or deleted.

Cleanup runs in common job reconciliation for supported elastic integrations:

1. Collect finished slice history owned by the job, excluding protected slices
   and objects already marked for deletion.
2. If the count exceeds the limit, order entries by creation timestamp,
   oldest first, with UID as a deterministic tie-breaker.
3. Delete the oldest excess entries.

Job and owned-Workload events trigger cleanup, including slice completion and
replacement admission.
Deletion errors or external finalizers can delay reaching the configured limit.
Failures are logged without stopping the running job.
Deleted history is visible as removal of the corresponding Workload objects.

### Baseline Protection

A pending replacement is a slice that is neither finished nor fully admitted;
it may already have reserved quota.
Protect its referenced predecessor and the admitted-capacity baseline selected
under [KEP-14615](../14615-elastic-jobs-provisioning-request-scope/README.md#delta-calculation-and-baseline-tracking).
The baseline can be a finished slice and need not be the immediately preceding
request when an intermediate slice was never admitted.

For example:

```text
w1 admitted for 5 -> w2 reserves 10 -> w1 becomes Finished
w2 waits for provisioning: retain w1 for the delta 10 - 5
w2 becomes admitted: w1 is eligible for history cleanup
```

Protection takes precedence over the count limit, including `0`.
A predecessor becomes ordinary history when no pending replacement needs it.
References on admitted or finished slices do not protect history.
If dependency lookup fails, skip deletion.

### Existing Features and Configuration

This KEP introduces no new feature gate.
`ElasticJobsViaWorkloadSlices` is the existing prerequisite; when disabled,
`finishedSliceLimit` is accepted but has no effect.

`afterFinished` remains independent: either policy can delete an inactive slice.
Count-based protection does **not** prevent TTL deletion of a finished baseline.
When relying on baseline retention for incremental ProvisioningRequests, leave
`afterFinished` unset or `null`; a long finite TTL is not a guarantee.
The final success/failure Workload remains outside the count limit and can
still be deleted by `afterFinished`.

Changing the limit requires restarting kueue-controller-manager.
Unset it or use `null` to disable cleanup, and remove the field before
downgrading to a version that does not recognize it.
Deleted history cannot be restored.

### Risks and Mitigations

- **Loss of debugging history:** only administrators configure this global
  policy; use a positive limit when recent history is needed.
- **Cleanup load:** collecting a large existing backlog has the same API-load
  risk as [time-based retention](../1618-optional-gc-of-workloads/README.md#risks-and-mitigations).
- **Dependent-object cleanup:** deleting a slice may also delete its dependent
  objects. Cleanup must not interrupt the surviving job, including a shared
  remote job in MultiKueue.

### Test Plan

- **Unit:** validate omitted, negative, zero, and positive limits; verify
  oldest-first selection, job isolation, protected predecessors, final
  success/failure exclusion, already-deleting objects, and deletion errors.
- **Integration:** use an elastic batch Job with limit `0`; scale up twice and
  verify deletion of each specific replaced Workload after admission.
  Also cover limit `1`, a pending replacement's baseline protection and release,
  and cleanup triggered by Workload events without another job update.
- **End-to-end:** reuse elastic-job scaling coverage to verify that history
  cleanup does not restart existing Pods.
  ProvisioningRequest and MultiKueue combinations require dependent-object
  lifecycle coverage, not duplicate count-selection tests for every framework.

### Graduation Criteria

- **Alpha:** configuration, cleanup, and baseline protection have the planned
  tests and documentation; cleanup remains opt-in.
- **Beta:** reported Alpha bugs are fixed, supported elastic integrations are
  validated, and backlog cleanup has acceptable reconciliation latency.
- **Stable:** reported Beta bugs are fixed and supported combinations have
  automated regression coverage.

## Implementation History

- 2026-11-27: Issue 19830 and initial implementation PR 19831.
- 2026-12-01: Initial standalone KEP draft.

## Drawbacks

Administrators must distinguish a history-count limit from a retention duration.
Protected slices and deletion delays mean this is not a hard limit on all
Workload objects.

## Alternatives

- **Only use `afterFinished`:** cannot limit history independently of scaling
  frequency and can expire a needed baseline.
- **Change baseline storage or predecessor completion:** discussed in
  [KEP-14615](../14615-elastic-jobs-provisioning-request-scope/README.md#alternatives);
  those changes do not themselves limit accumulated history.
