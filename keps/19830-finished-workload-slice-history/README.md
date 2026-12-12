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
  - [Slice Protection](#slice-protection)
  - [Configuration](#configuration)
  - [Risks and Mitigations](#risks-and-mitigations)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Add `objectRetentionPolicies.workloads.finishedSliceLimit` to limit finished WorkloadSlice history per elastic job while
preserving predecessors needed for admission.

## Motivation

Long-running elastic jobs, such as SparkApplications with dynamic allocation, can accumulate many finished
WorkloadSlices through repeated scale-ups. This increases etcd storage and Kueue's memory usage. The existing
`afterFinished` policy limits retention time, not object count: a short TTL removes useful debugging history, while a
long TTL allows many slices to accumulate during frequent scaling.

[KEP-77](../77-dynamically-sized-jobs/README.md) identifies limiting slice history as future work. This KEP defines that
policy as an extension to the retention configuration from [KEP-1618](../1618-optional-gc-of-workloads/README.md).

### Goals

- Limit the number of finished WorkloadSlices retained per elastic job.

## Proposal

Let administrators configure the number of inactive finished slices to retain. Kueue deletes the oldest excess slices
and excludes protected slices from the count.

## Design Details

### API

Add one optional field to `WorkloadRetentionPolicy` in `config.kueue.x-k8s.io/v1beta2`:

```go
type WorkloadRetentionPolicy struct {
	// Existing fields are omitted.

	// FinishedSliceLimit is the number of inactive finished WorkloadSlices retained for each elastic job.
	// A value of 0 retains no inactive history.
	// A nil value disables count-based WorkloadSlice cleanup.
	// Slices needed by a pending replacement or owning a ProvisioningRequest do not count towards this limit.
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

With this limit of `1`, admit `w1`, then scale up to `w2`, then to `w3`. When `w2` reserves quota, `w1` becomes finished
but remains protected while `w2` waits for admission. After `w2` is admitted, `w1` is retained as history. When `w3`
reserves quota, `w2` becomes finished and remains protected until `w3` is admitted. Kueue then keeps active `w3` and
finished `w2`, and deletes `w1`. This example assumes the slices own no ProvisioningRequests.

### Validation

The field accepts non-negative `int32` values. Negative values are rejected; values that cannot decode as `int32` are
invalid. A non-null `finishedSliceLimit` requires `ElasticJobsSliceHistoryLimit`. Enabling
`ElasticJobsSliceHistoryLimit` requires `ElasticJobsViaWorkloadSlices`. Configurations violating either requirement are
rejected at startup.

### Handling

| Value | Behavior |
| --- | --- |
| Omitted or `null` | Disable count-based cleanup. |
| `0` | Retain no inactive history. |
| Positive `N` | Retain at most the newest `N` inactive history entries. |

An inactive history entry is an unprotected WorkloadSlice with `Finished=True` and reason `WorkloadSliceReplaced` or
`OutOfSync`. Repeated replacements are the main source of excess history; obsolete `OutOfSync` slices are also eligible
for cleanup. Other finished reasons are outside this policy's scope.

One limit applies to all eligible slices owned by the same job, identified by namespace and owner UID. Recreating a job
with the same name starts a separate history.

Cleanup runs in common job reconciliation for every job integration that supports WorkloadSlices; it is not
framework-specific:

1. List the job's slices and their owned ProvisioningRequests, if that API is installed, to identify protected slices.
2. Collect finished slice history, excluding protected slices and objects already marked for deletion.
3. If the count exceeds the limit, order entries by creation timestamp, oldest first, with UID as a deterministic
   tie-breaker.
4. Delete the oldest excess entries.

Job and owned-Workload events trigger cleanup, including slice completion and replacement admission.
Deleting a ProvisioningRequest does not trigger job reconciliation. A slice that becomes eligible after request deletion
is cleaned up on the next Job or owned-Workload event.

If listing Workloads or ProvisioningRequests fails, skip cleanup and return the error. Return deletion errors
so reconciliation retries.

### Slice Protection

A pending replacement is a slice that is neither finished nor fully admitted; it may already have reserved quota.
Protect the predecessor named by its `kueue.x-k8s.io/workload-slice-replacement-for` annotation and the
[KEP-14615][delta-baseline] baseline, which may be a finished slice.

For example:

```text
w1 admitted for 5 -> w2 reserves 10 but is not admitted -> w1 becomes Finished and stays as the delta baseline
w2 is admitted -> w1 is eligible for cleanup if no pending replacement still needs it
```

Before W2 reserves quota, a scale change updates W2 rather than creating another slice. After W2 reserves quota, a
scale-up can create W3 even if W2 is not admitted. Keep W1 while any pending replacement still uses it as the delta
baseline; quota reservation alone does not release this protection.

Do not delete a finished slice while it owns a ProvisioningRequest.

### Configuration

Changing the limit or feature gates requires restarting kueue-controller-manager. Clear the limit before disabling
`ElasticJobsSliceHistoryLimit`; also disable this gate before turning off its prerequisite. Before downgrading to a
version that does not recognize this feature, remove both `finishedSliceLimit` and the `ElasticJobsSliceHistoryLimit`
gate setting. Otherwise, the unknown field or gate causes startup to fail. Deleted history cannot be restored.

### Risks and Mitigations

- **Loss of debugging history:** only administrators configure this global policy; use a positive limit when recent
  history is needed.
- **TTL deletion of protected slices:** `afterFinished` ignores these protections and can delete a slice still needed by
  a pending replacement or owning a ProvisioningRequest. Leave it unset or `null` to avoid the risk; a longer TTL does
  not guarantee protection.
- **MultiKueue may delete a shared remote Job:** deleting a replaced manager slice can trigger remote cleanup even when
  an admitted successor still uses the Job. Before enabling this feature with MultiKueue, the Workload deletion handler
  and periodic worker garbage collector must retain the shared Job and keep the old remote Workload until the Job points
  to a surviving slice.

### Test Plan

#### Unit tests

- Validate the configured limit and verify cleanup preserves the newest history and pending replacement baseline.
- Verify that a slice owning a ProvisioningRequest is retained.
- For MultiKueue, verify deletion handling and worker garbage collection retain the old remote Workload and shared Job
  until the Job points to the successor.

#### Integration tests

- With an elastic batch Job and limit `0`, exercise `w1` to `w2` to `w3`: protect each predecessor while its replacement
  is pending, then verify it is deleted after the replacement is admitted.
- Repeat the overlapping scale-up case with no ProvisioningRequest owned by the baseline slice, and verify the baseline
  remains protected until no pending replacement needs it.

#### e2e tests

No e2e tests are planned; unit and integration tests cover this behavior.

### Graduation Criteria

- **Alpha:** configuration, cleanup, and baseline protection have the planned tests and documentation.
  `ElasticJobsSliceHistoryLimit` is disabled by default.
- **Beta:** the gate is enabled by default, and reported Alpha bugs are fixed.
- **Stable:** reported Beta bugs are fixed and supported combinations have automated regression coverage.

## Implementation History

- 2026-11-27: Issue 19830 and initial implementation PR 19831.
- 2026-12-01: Initial standalone KEP draft.

## Drawbacks

Administrators must distinguish a history-count limit from a retention duration. Protected slices and deletion delays
mean this is not a hard limit on all Workload objects.

## Alternatives

- **Only use `afterFinished`:** does not limit object count independently of scaling frequency.

[delta-baseline]: ../14615-elastic-jobs-provisioning-request-scope/README.md#delta-calculation-and-baseline-tracking
