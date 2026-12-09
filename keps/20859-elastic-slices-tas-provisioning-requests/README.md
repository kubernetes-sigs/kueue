# KEP-20859: Elastic Workload Slices with TAS and ProvisioningRequests

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Background](#background)
  - [Part 1: finish the predecessor at Admitted](#part-1-finish-the-predecessor-at-admitted)
  - [Part 2: a rejected replacement keeps the predecessor](#part-2-a-rejected-replacement-keeps-the-predecessor)
  - [Part 3: quota accounting for a pending replacement](#part-3-quota-accounting-for-a-pending-replacement)
  - [Feature gating](#feature-gating)
  - [Observability](#observability)
  - [Validation](#validation)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Apply the boundary change to every admission check](#apply-the-boundary-change-to-every-admission-check)
  - [A ReplacementPending condition](#a-replacementpending-condition)
  - [Extend the predecessor's topology assignment](#extend-the-predecessors-topology-assignment)
<!-- /toc -->

## Summary

Elastic workloads (KEP-77) scale by creating a replacement WorkloadSlice and
finishing the slice it replaces. With Topology Aware Scheduling (KEP-2724) and
ProvisioningRequest admission checks (KEP-1136, KEP-14615), new pods are held
behind the topology gate until the provisioned nodes are Ready, so a scale-up
never releases pods onto capacity that does not exist yet. That makes TAS the
intended pattern for elastic workloads on autoscaled capacity.

Today the predecessor is finished as soon as the replacement reserves quota.
Under TAS a quota-reserved replacement can still be rejected minutes later,
and when it is the job has no admitted slice left: it is suspended and its
running pods are deleted. This KEP moves the replacement boundary to
`Admitted`, defines what happens to a replacement rejected before admission,
and extends slice-chain quota netting to TAS slices. These are the
prerequisites for graduating `ElasticJobsViaWorkloadSlicesWithTAS` together
with `ElasticJobsViaWorkloadSlicesForProvisioningRequests`.

## Motivation

KEP-14615 scoped TAS out of its Alpha. Reproducing the combination on GKE
(Kueue v0.20.3, `best-effort-atomic-scale-up`, hostname Topology, an elastic
Job scaled 1 -> 3 with the new nodes cordoned to simulate "Provisioned but
unusable", then left until `BookingExpired`) showed:

- **TAS gates correctly.** The replacement stayed at
  `PendingDelayedTopologyRequests` / `SecondPassFailed` and its pods behind
  the `topology` gate. On the happy path the pods were released, pinned by
  hostname, ~12s after the nodes became Ready.
- **A rejection kills the job.** The predecessor had been finished
  (`WorkloadSliceReplaced`) at quota reservation. When the request expired
  the check became `Rejected`, the replacement was deactivated, the job was
  suspended and the running pod from the predecessor was deleted. A 5 -> 10
  scale-up that cannot get capacity takes the whole job down.

### Goals

- A replacement does not retire its predecessor until it is `Admitted`.
- A replacement rejected before admission is finished without stopping the
  job, and is not recreated for the same size until the job asks for a
  different one.
- A pending TAS replacement is netted against ClusterQueue quota.
- Rejections are visible through an event, a `Finished` reason and a metric.

### Non-Goals

- ProvisioningRequest sizing or per-pod provisioning identity (KEP-14615).
- Required or preferred topology modes for elastic workloads
  (kubernetes-sigs/kueue#13743).
- Node loss after admission (`TASFailedNodeReplacement` and related gates).
- MultiKueue.

## Proposal

1. **Finish the predecessor at `Admitted`.** The scheduler finishes the
   replaced slice only when the replacement leaves `admit()` already Admitted;
   while a delayed topology request or an admission check is pending, the job
   reconciler finishes it once `Admitted` flips. The slice-normalisation
   helpers treat a quota-reserved, not-admitted replacement as pending, so
   the predecessor stays the live slice.
2. **A rejected replacement keeps the predecessor.** A replacement
   deactivated before admission is finished with a dedicated reason, the
   predecessor is annotated with the rejected size, and no replacement is
   created for that size until the job asks for another. The job is not
   suspended and its pods are not deleted.
3. **Net TAS chains at the quota layer.** Extend the slice tracker
   (kubernetes-sigs/kueue#18397) to TAS chains for ClusterQueue totals while
   the TAS node snapshot stays conservative until the second pass commits.

### User Stories

**Autoscaled RayCluster.** A RayCluster on a TAS flavor behind a
ProvisioningRequest check is scaled from 5 to 10 workers. The request for 5
more expires. Today the head and 5 running workers are deleted. With this KEP
the replacement is finished, the 5 workers keep working, and the scale-up is
retried after the configured hold or when the autoscaler asks for a different
size.

**Batch Job.** An elastic Indexed Job on a TAS flavor is scaled from 1 to 3
and the request expires. Today the running pod is deleted. With this KEP it
keeps running and the Job stays at 1/3 with the extra pods gated.

### Notes/Constraints/Caveats

- The boundary change lives in shared slice code and is gated on
  `ElasticJobsViaWorkloadSlicesWithTAS`. Without a pending topology request
  or admission check, `QuotaReserved` and `Admitted` are set in the same
  status update, so nothing changes for workloads that admit immediately.
- After a rejection the job's spec (`parallelism: 3`) is intentionally out of
  sync with the admitted slice (`main=1`); the extra pods stay gated. This is
  made visible rather than hidden behind a suspended job.

### Risks and Mitigations

- **Longer window with both slices holding quota**: from "until Provisioned"
  to "until Admitted" (nodes Ready and second pass; on a failed scale-up,
  until the request expires). Part 3 nets ClusterQueue totals; the TAS node
  snapshot stays conservative so nodes cannot be oversubscribed.
- **Stale rejection marker**: keyed on exact PodSet counts and removed on the
  first reconcile that asks for a different size.
- **Pin rigidity**: pods are pinned to hostnames at admission; node loss
  afterwards is handled by the TAS failed-node replacement gates, which are
  Beta and on by default.

## Design Details

### Background

An elastic job has at most one admitted slice and one pending replacement. On
scale-up the job reconciler creates a replacement carrying
`kueue.x-k8s.io/workload-slice-replacement-for`. The scheduler fits it against
a snapshot with the predecessor's usage released, reserves quota and calls
`replaceWorkloadSlice`, finishing the predecessor with `WorkloadSliceReplaced`.
`FinishReplacedWorkloadSlices` and `normalizeActiveSlices` do the same on the
reconcile path, keyed on `HasQuotaReservation` of the replacement. Once the
predecessor is finished, a later eviction of the replacement reaches
`reconcileEvicted`, which stops the job.

Under TAS the replacement's admission is deferred: the ProvisioningRequest
check becomes Ready, but the workload waits with
`PendingDelayedTopologyRequests` until the second pass can place every pod on
Ready nodes in Kueue's topology cache. That is the window this KEP is about.

### Part 1: finish the predecessor at Admitted

Three call sites change from `HasQuotaReservation` to `IsAdmitted`:

- `Scheduler.admit()` calls `replaceWorkloadSlice` only if the replacement is
  Admitted after the admission patch.
- `workloadslicing.replacementTarget` reports a replaced predecessor only
  once the replacement is Admitted, so `FinishReplacedWorkloadSlices` finishes
  it on the first reconcile after `Admitted` becomes true.
- `workloadslicing.normalizeActiveSlices` classifies a quota-reserved,
  not-admitted replacement as the pending replacement, leaving the predecessor
  as the latest reserved slice.

No API change.

### Part 2: a rejected replacement keeps the predecessor

When a check is `Rejected`, the workload controller deactivates the
replacement (`Evicted=True/DeactivatedDueToAdmissionCheck`). With Part 1 the
predecessor is still admitted. In `pkg/workloadslicing`:

1. `EnsureWorkloadSlices` skips its "evicted slice may still own pods" early
   return for a never-admitted replacement whose predecessor is admitted; such
   a slice never owned pods, and the early return is what stops the job.
2. `normalizeActiveSlices` finishes the replacement. When it was deactivated
   by an admission check and its predecessor is the selected slice, it uses
   reason `WorkloadSliceScaleUpRejected` instead of `OutOfSync`, patches the
   predecessor with `kueue.x-k8s.io/workload-slice-scale-up-rejected:
   <podset>=<count>,...`, and emits `ScaleUpRejected` on the job object.
3. The scale-up branches of `EnsureWorkloadSlices` return the admitted slice
   while the job's PodSet counts equal the recorded ones, and otherwise remove
   the annotation and proceed as today.

```golang
const (
    // ScaleUpRejectedAnnotation records, on an admitted slice, the PodSet counts
    // of a replacement that was deactivated before admission.
    ScaleUpRejectedAnnotation = "kueue.x-k8s.io/workload-slice-scale-up-rejected"

    // WorkloadSliceScaleUpRejected is the Finished reason for a replacement
    // slice whose admission check was rejected before it was admitted.
    WorkloadSliceScaleUpRejected = "WorkloadSliceScaleUpRejected"
)
```

The job object's spec is not modified.

Retries happen at two levels. Before `Rejected`, the ProvisioningRequest
`retryStrategy` (`backoffLimitCount`, default 3) re-creates the request with
backoff; with Part 1 a pending replacement no longer threatens the running
pods, so a non-zero retry count is the recommended setting for autoscaled
workloads and a rejection means those retries are exhausted. After
`Rejected`, the behaviour is configurable:

```yaml
# Kueue Configuration
workloadSlicing:
  # How long a rejected scale-up is held before the same size is retried.
  # Zero (default) holds until the job asks for a different size.
  rejectedScaleUpRetryAfter: 0s
```

overridable per job with
`kueue.x-k8s.io/workload-slice-scale-up-retry-after: <duration>`. The marker
carries the rejection time; once it is older than the configured duration the
slice manager removes it and the next reconcile creates a fresh replacement,
with its own quota reservation and ProvisioningRequest. The default is hold,
which suits a batch Job whose owner reacts to the `ScaleUpRejected` event; an
autoscaler that keeps requesting the same size sets a duration of at least one
booking lifetime so it does not re-queue into the same stockout. The
configuration field is placed on `Configuration` rather than
`ProvisioningRequestConfig` because the hold is implemented in the slice
manager and applies to any rejecting admission check.

### Part 3: quota accounting for a pending replacement

Two layers are involved. At the **quota layer** (ClusterQueue totals) the
snapshot already nets the chain for the replacement's own fit, and the slice
tracker charges a chain once in the cache. The tracker excludes TAS slices
because a newer slice may not cover the predecessor's pods on the same nodes.
At the **topology layer** the predecessor's pods are placed and the
replacement's assignment does not exist until the second pass.

Measured with Parts 1 and 2 applied, a 1 -> 3 scale-up at 6 CPU per pod held
`flavorsReservation` of 24 (6 + 18) for the whole pending window, which with
the boundary at `Admitted` spans reservation -> nodes Ready -> second pass,
and on a failed scale-up lasts until the request expires.

Proposed: extend the tracker to TAS chains for the quota layer only.
ClusterQueue totals charge the covering slice once; the TAS flavor snapshot
keeps charging the predecessor's placed pods and, once assigned, the
replacement's domains. The worst case is that quota admits a replacement the
topology layer cannot yet place, which surfaces as `SecondPassFailed` and a
retry; it cannot oversubscribe a node.

### Feature gating

All three parts ship under `ElasticJobsViaWorkloadSlicesWithTAS` (which
requires `ElasticJobsViaWorkloadSlices` and `TopologyAwareScheduling`). The
ProvisioningRequest integration remains under
`ElasticJobsViaWorkloadSlicesForProvisioningRequests`; the two gates are
expected to graduate together.

### Observability

- Event `ScaleUpRejected` on the job object with the rejected counts and the
  check's message.
- `Finished` reason `WorkloadSliceScaleUpRejected` on the replacement.
- Metric `kueue_workload_slice_scale_up_rejected_total{cluster_queue}`.

### Validation

Prototype of Parts 1 and 2 on v0.21.0, GKE, `best-effort-atomic-scale-up`,
hostname Topology, 6 CPU pods on 8 CPU nodes.

| Scenario | v0.20.3 | Prototype |
|---|---|---|
| Job, 1 -> 3, `BookingExpired` | job suspended, running pod deleted | replacement finished, predecessor Admitted with `main=3` marker, pod running; scaling to 2 afterwards cleared the marker and admitted in 11s |
| RayCluster, 1 -> 3, `BookingExpired` | not run (same path) | head and worker running, cluster `ready`, marker `head=1,workers=3`; 3 -> 2 afterwards admitted in ~40s |
| RayCluster, 3 -> 1 | | in-place resize, topology assignment trimmed to the surviving worker, reservation 20 -> 8 |
| Reservation while 1 -> 3 is pending | | 24 (6 + 18) |

### Test Plan

[x] I/we understand the owners of the involved components may require updates
to existing tests to make this code solid enough prior to committing the
changes necessary to implement this enhancement.

#### Prerequisite testing updates

`workloadslicing` fixtures asserting the predecessor is finished when the
replacement is only quota-reserved move to the new boundary
(`TestEnsureWorkloadSlices`, `TestNormalizeActiveSlices`,
`TestFinishReplacedWorkloadSlices`).

#### Unit tests

- `pkg/workloadslicing`: quota-only replacement is pending; admitted
  replacement retires the predecessor; a deactivated never-admitted
  replacement is finished with `WorkloadSliceScaleUpRejected`, stamps the
  marker and is not handed to the job reconciler; marker holds for equal
  counts and clears for different counts.
- `pkg/scheduler`: `admit()` does not finish the predecessor while a delayed
  topology request or admission check is pending.
- `pkg/cache/scheduler`: tracker nets TAS chains for ClusterQueue totals;
  TAS flavor snapshot usage unchanged until assignment.

#### Integration tests

- `tas`: replacement held at `PendingDelayedTopologyRequests` keeps the
  predecessor admitted; rejecting its check finishes the replacement, emits
  `ScaleUpRejected`, leaves the job running; a size change afterwards admits a
  new slice; reservation during the pending window with Part 3.
- `controller/jobs/job`, `controller/jobs/raycluster`: the same with
  ProvisioningRequest `Failed` and `BookingExpired` on a TAS flavor.

#### e2e tests

- Elastic Job and RayCluster TAS suites extended with a scale-up whose
  ProvisioningRequest is failed by the harness, asserting running pods are
  retained.

### Graduation Criteria

**Alpha (v0.22):** Parts 1 to 3 under `ElasticJobsViaWorkloadSlicesWithTAS`,
tests above, event, reason and metric in place.

**Beta:** decision on required/preferred
topology modes for elastic workloads; e2e with a ProvisioningRequest
provider; feedback from an autoscaled Ray deployment;
`ElasticJobsViaWorkloadSlicesWithTAS` and
`ElasticJobsViaWorkloadSlicesForProvisioningRequests` graduate together.

## Implementation History

- 2026-12-09: behaviour reproduced and prototype validated on GKE; KEP drafted.

## Drawbacks

- A rejected scale-up leaves a visible spec/slice mismatch instead of a
  suspended job.
- Both slices hold quota for longer; Part 3 is required to make that
  acceptable on tightly sized queues.

## Alternatives

### Apply the boundary change to every admission check

Parts 1 and 2 could ship under `ElasticJobsViaWorkloadSlices` instead, since
any slow or rejecting admission check produces the same job-killing outcome
and the change is a no-op when admission is immediate. Not proposed here to
keep the scope to the TAS pattern; it is a one-line gate change if reviewers
prefer it.

### A ReplacementPending condition

KEP-14615 lists a `ReplacementPending` condition on the predecessor that
releases quota but defers garbage collection. It solves the quota window but
still leaves no admitted slice when the replacement is rejected, so the
running pods would still be deleted.

### Extend the predecessor's topology assignment

Make the replacement's second pass start from the predecessor's assignment and
place only the delta, so coverage is known at reservation and both layers can
net. The more complete answer, and where KEP-77's "Scale Up" section points,
but a second-pass design change that belongs with the
`ElasticJobsViaWorkloadSlicesWithTAS` graduation rather than this Alpha.
