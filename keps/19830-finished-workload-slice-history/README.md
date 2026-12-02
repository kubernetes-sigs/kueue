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
  ElasticJobsSliceHistoryLimit: true
objectRetentionPolicies:
  workloads:
    finishedSliceLimit: 1
```

With this limit of `1`, admit `w1`, then `w2`, then `w3`.
While `w2` is pending, `w1` remains protected.
After `w2` is admitted, `w1` becomes ordinary history and is retained.
When `w3` replaces `w2`, `w2` becomes finished and remains protected until
`w3` is admitted. Kueue then keeps active `w3` and finished `w2`, and deletes
the older `w1`.
The example assumes a supported job opted into WorkloadSlices through
`kueue.x-k8s.io/elastic-job: "true"` and meets its integration's prerequisites.

### Validation

The field accepts non-negative `int32` values.
Negative values are rejected; values that cannot decode as `int32` are invalid.
A non-null `finishedSliceLimit` requires `ElasticJobsSliceHistoryLimit`.
Enabling `ElasticJobsSliceHistoryLimit` requires `ElasticJobsViaWorkloadSlices`.
Configurations violating either requirement are rejected at startup.

### Handling

| Value | Behavior |
| --- | --- |
| Omitted or `null` | Disable count-based cleanup. |
| `0` | Retain no inactive history. |
| Positive `N` | Retain at most the newest `N` inactive history entries. |

An inactive history entry is an unprotected WorkloadSlice with `Finished=True`
and reason `WorkloadSliceReplaced` or `OutOfSync`.
Repeated replacements are the main source of excess history; obsolete
`OutOfSync` slices are also eligible for cleanup.
Other finished reasons are outside this policy's scope.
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
Lookup and deletion failures are logged without stopping the running job.
If dependency lookup fails, deletion is skipped.
The next job or owned-Workload event triggers reconciliation, which recalculates
the history and retries cleanup. No separate retry timer is introduced.
Logs provide diagnostics for this administrative cleanup; no new events,
conditions, or metrics are added.
If configured, `afterFinished` can independently delete expired slices.
Deleted history is visible as removal of the corresponding Workload objects.

### Baseline Protection

A pending replacement is a slice that is neither finished nor fully admitted;
it may already have reserved quota.
Protect the predecessor named by its
`kueue.x-k8s.io/workload-slice-replacement-for` annotation and the
admitted-capacity baseline selected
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
The `replacement-for` annotation on an admitted or finished successor does not
by itself protect its predecessor.

### Existing Features and Configuration

`ElasticJobsSliceHistoryLimit` is an Alpha feature gate, disabled by default.
Its prerequisite and configuration checks are defined in Validation.

Incremental ProvisioningRequests require the Alpha
`ElasticJobsViaWorkloadSlicesForProvisioningRequests` gate.
Validated integrations and provisioning classes are listed in
[KEP-14615](../14615-elastic-jobs-provisioning-request-scope/README.md#workload-integration-validation-status).
For this combination, leave `afterFinished` unset or `null` to prevent TTL
deletion of a needed baseline. A very long TTL reduces the risk, but cannot
guarantee safety if admission takes longer than that TTL.
`afterFinished` does not check whether a finished slice is still needed;
count-based protection does not override it.
The final success/failure Workload remains outside the count limit and can
still be deleted by `afterFinished`.

Changing the limit or feature gates requires restarting
kueue-controller-manager.
Unset the limit or use `null` to disable cleanup.
Clear the limit before disabling `ElasticJobsSliceHistoryLimit`; also disable
this gate before turning off its prerequisite.
Before downgrading to a version that does not recognize this feature, remove
both `finishedSliceLimit` and the `ElasticJobsSliceHistoryLimit` gate setting.
Otherwise, the unknown field or gate causes startup to fail.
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
  tests and documentation.
  `ElasticJobsSliceHistoryLimit` is disabled by default.
- **Beta:** the gate is enabled by default; reported Alpha bugs are fixed,
  supported elastic integrations are validated, and backlog cleanup has
  acceptable reconciliation latency.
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
