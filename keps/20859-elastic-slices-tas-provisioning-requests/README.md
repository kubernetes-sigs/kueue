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
  - [Part 2: a retried or rejected replacement keeps the predecessor](#part-2-a-retried-or-rejected-replacement-keeps-the-predecessor)
    - [Retry: keep the replacement pending](#retry-keep-the-replacement-pending)
    - [Rejected: finish the replacement and hold the size](#rejected-finish-the-replacement-and-hold-the-size)
    - [API](#api)
    - [Validation](#validation)
    - [Handling](#handling)
  - [Part 3: quota accounting for a pending replacement](#part-3-quota-accounting-for-a-pending-replacement)
  - [Feature gating](#feature-gating)
  - [Relationship to KEP-14615](#relationship-to-kep-14615)
  - [Observability](#observability)
  - [Prototype results](#prototype-results)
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
`Admitted`, defines what happens to a replacement retried or rejected before
admission, and extends slice-chain quota netting to TAS slices. These are the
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
- **A retry kills it too.** The reproduction used `backoffLimitCount: 0` to
  reach `Rejected` directly. With the default of 3 the first failed request
  sets the check to `Retry`, which evicts the replacement; the slice manager
  hands the evicted replacement to the job reconciler, which stops the job.

### Goals

- A replacement does not retire its predecessor until it is `Admitted`.
- A replacement whose admission check is retried before admission keeps the
  predecessor and its retry budget; the job is not stopped.
- A replacement rejected before admission is finished without stopping the
  job. The same size is retried only after a configured non-zero delay; with
  the default of zero the hold lasts until the job asks for a different size.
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
2. **A retried or rejected replacement keeps the predecessor.** A
   replacement evicted by a `Retry` before admission is kept as the pending
   replacement and re-queued with its retry count and backoff; it is not
   handed to the job reconciler. A replacement deactivated by a `Rejected`
   check is finished with a dedicated reason and the predecessor is annotated
   with the rejected size and time. No replacement is created for that size
   until the configured retry delay has passed or the job asks for another
   size. In both cases the job is not suspended and its pods are not deleted.
3. **Net TAS chains at the quota layer.** Extend the slice tracker
   (kubernetes-sigs/kueue#18397) to TAS chains for ClusterQueue totals while
   the TAS node snapshot stays conservative until the second pass commits.

### User Stories

Both stories need the `ElasticJobsViaWorkloadSlicesWithTAS` and
`ElasticJobsViaWorkloadSlicesForProvisioningRequests` feature gates (both
default to false, and the first requires `ElasticJobsViaWorkloadSlices` and
`TopologyAwareScheduling`), a ResourceFlavor with `topologyName`, and a
ClusterQueue with a ProvisioningRequest admission check. The RayCluster story
also needs `ray.io/raycluster` in `integrations.frameworks`.

**Autoscaled RayCluster.** A RayCluster on a TAS flavor behind a
ProvisioningRequest check is scaled from 5 to 10 workers. The request for 5
more expires. Today the head and 5 running workers are deleted. With this KEP
the replacement is finished, the 5 workers keep working, the owner sees a
`ScaleUpRejected` event on the RayCluster, and the scale-up is retried after
the configured hold or when the autoscaler asks for a different size.

```yaml
apiVersion: ray.io/v1
kind: RayCluster
metadata:
  name: trainer
  labels:
    kueue.x-k8s.io/queue-name: tas
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
spec:
  headGroupSpec: {...}
  workerGroupSpecs:
  - groupName: workers
    replicas: 5
    minReplicas: 0
    maxReplicas: 10
    template: {...}
```

**Batch Job.** An elastic Indexed Job on a TAS flavor is scaled from 1 to 3
and the request expires. Today the running pod is deleted. With this KEP it
keeps running, the Job stays at 1/3 with the extra pods gated, and the owner
sees a `ScaleUpRejected` event on the Job.

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: trainer
  labels:
    kueue.x-k8s.io/queue-name: tas
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
spec:
  completionMode: Indexedgo
  parallelism: 1
  completions: 3
  template: {...}
```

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
  first reconcile that asks for a different size or after the configured
  retry delay. Written before the replacement is finished so an interrupted
  rejection cannot drop the hold.
- **Retry thrash**: a short `rejectedScaleUpRetryAfter` under constant
  autoscaler demand re-creates a replacement and a ProvisioningRequest every
  period. Mitigated by the default of zero and the recommendation of at least
  one booking lifetime.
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

### Part 2: a retried or rejected replacement keeps the predecessor

With Part 1 the predecessor is still admitted while the replacement waits on
its check. Two check outcomes reach the replacement before admission:

- **`Retry`.** The provisioning controller sets `Retry` while the attempt is
  within `backoffLimitCount` (`retryOrReject`). The workload controller evicts
  the replacement (`Evicted=True/AdmissionCheck`), and today the slice manager
  hands the evicted slice to the job reconciler, whose `reconcileEvicted` stops
  the job and only then releases the reservation.
- **`Rejected`.** The workload controller deactivates the replacement
  (`Evicted=True/DeactivatedDueToAdmissionCheck`). Today the finished
  predecessor leaves no admitted slice and the job is stopped.

`Failed` and pre-admission `BookingExpired` go through the retry limit;
`CapacityRevoked` is `Rejected` immediately. The rejected-scale-up handling
below applies after either path reaches `Rejected`.

#### Retry: keep the replacement pending

A never-admitted replacement evicted by `Retry`, whose predecessor is admitted
and not evicted, never owned a pod. In `pkg/workloadslicing`:

1. `EnsureWorkloadSlices` does not return it from the "evicted slice may still
   own pods" early return, so the job reconciler keeps the predecessor and the
   job is not stopped.
2. `normalizeActiveSlices` does not finish it: it stays the pending
   replacement and the predecessor stays the selected slice. Finishing it would
   make the next reconcile create a new Workload, whose check state starts
   with `retryCount: 0` and whose ProvisioningRequest name restarts the
   attempt suffix at 1, discarding the retry budget and backoff.
3. The slice manager releases the replacement's reservation itself with
   `ReleaseQuotaAfterEviction`, since the job reconciler only does so after the
   job has stopped. The replacement then follows the existing admission-check
   `requeueState` backoff, re-reserves quota and the provisioning controller
   creates attempt n+1 for the same Workload.

#### Rejected: finish the replacement and hold the size

For a replacement deactivated before admission whose predecessor is the
selected slice, `normalizeActiveSlices`, in this order:

1. Patches the predecessor with the rejection marker (API below). The write
   is idempotent: an equal marker is not re-patched.
2. Finishes the replacement with reason `WorkloadSliceScaleUpRejected` and
   emits `ScaleUpRejected` on the job object.

The marker is written first so that an error or restart between the two
writes cannot lose the hold: on the next reconcile the replacement is still
active and deactivated, so step 1 is a no-op and step 2 is retried. If the
replacement were finished first, the next reconcile would see only the
predecessor, whose counts are smaller than the job's, and create a new
replacement of the rejected size. The early return in `EnsureWorkloadSlices`
skips a deactivated never-admitted replacement for the same reason as the
`Retry` case.

The scale-up branches of `EnsureWorkloadSlices` return the admitted slice
while the marker holds for the job's PodSet counts, and otherwise remove the
marker and proceed as today. The job object's spec is not modified.

#### API

```golang
// pkg/workloadslicing
const (
    // ScaleUpRejectedAnnotation records, on an admitted slice, the PodSet counts
    // of a replacement that was deactivated before admission and when.
    // Value: "<RFC3339 time>;<podset>=<count>[,<podset>=<count>...]", PodSets
    // sorted by name.
    ScaleUpRejectedAnnotation = "kueue.x-k8s.io/workload-slice-scale-up-rejected"

    // ScaleUpRetryAfterAnnotation, on the job object, overrides
    // Configuration.workloadSlicing.rejectedScaleUpRetryAfter for that job.
    // Value: a metav1.Duration string, for example "15m".
    ScaleUpRetryAfterAnnotation = "kueue.x-k8s.io/workload-slice-scale-up-retry-after"

    // WorkloadSliceScaleUpRejected is the Finished reason for a replacement
    // slice whose admission check was rejected before it was admitted.
    WorkloadSliceScaleUpRejected = "WorkloadSliceScaleUpRejected"
)
```

```golang
// apis/config/v1beta2
type Configuration struct {
    // ...
    // WorkloadSlicing configures elastic workload slices.
    // +optional
    WorkloadSlicing *WorkloadSlicing `json:"workloadSlicing,omitempty"`
}

type WorkloadSlicing struct {
    // RejectedScaleUpRetryAfter is how long a scale-up whose replacement
    // slice was rejected before admission is held before the same size is
    // retried. Zero holds until the job asks for a different size.
    // Defaults to 0s.
    // +optional
    RejectedScaleUpRetryAfter *metav1.Duration `json:"rejectedScaleUpRetryAfter,omitempty"`
}
```

The field is on `Configuration` rather than `ProvisioningRequestConfig`
because the hold is implemented in the slice manager and applies to any
rejecting admission check. The per-job annotation is Alpha; promoting it to a
field on the integrations' job specs, or dropping it, is a Beta decision.

#### Validation

- `rejectedScaleUpRetryAfter`: non-negative; values above 24h are rejected.
  Validated by the configuration loader at startup.
- `workload-slice-scale-up-retry-after` annotation: a parseable, non-negative
  `metav1.Duration`. The job webhooks reject other values on create and
  update. Changing the annotation on a running job is allowed and applies to
  the current hold.
- Both are ignored, with a V(2) log, unless
  `ElasticJobsViaWorkloadSlicesWithTAS` is enabled.

#### Handling

- **Precedence**: annotation on the job object, then
  `Configuration.workloadSlicing.rejectedScaleUpRetryAfter`, then `0s`.
- **Hold check**: in the scale-up branches of `EnsureWorkloadSlices`, if the
  marker's PodSet counts equal the job's and either the duration is zero or
  `now < rejectedAt + duration`, return the admitted slice. Otherwise remove
  the marker and create the replacement as today, with a fresh reservation
  and ProvisioningRequest.
- **Wakeup**: while holding with a non-zero duration the job reconciler
  returns `RequeueAfter: rejectedAt + duration - now`. The time is persisted
  in the marker, so after a controller restart the first reconcile either
  retries immediately (expired) or re-arms the requeue. With zero duration
  there is no requeue; only a size change clears the hold.
- **Gate disabled**: existing markers are ignored. A job whose spec is still
  larger than its admitted slice gets a replacement on the next reconcile, as
  before this KEP. The annotation is removed on the next scale-up.
- **Recommendation**: a batch Job owner can leave `0s` and react to the
  `ScaleUpRejected` event. An autoscaler that keeps requesting the same size
  should set at least one booking lifetime (10 min on GKE) so a retry does not
  re-queue into the same stockout. With Part 1 a pending replacement no longer
  threatens running pods, so a non-zero `backoffLimitCount` is also safe for
  these workloads.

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

The tracker cannot simply be extended to TAS chains. When a covering slice is
charged, `unchargeSlicesCoveredBy` removes each covered slice with
`deleteWorkload`, which subtracts its usage from the topology cache as well
as the ClusterQueue totals and drops it from `Workloads`. For a TAS chain that
would stop counting the predecessor's running pods on their nodes, and remove
the record the replacement's second pass reads to restore the predecessor's
topology assignment (`flavorassigner`), so other workloads could be placed on
those nodes.

Proposed: a **quota-covered** state in the tracker for TAS chains. A covered
TAS slice stays in `Workloads` and in the topology cache; only its flavor
usage is subtracted from the ClusterQueue, Cohort and LocalQueue totals
(`updateWorkloadUsage` without `updateWorkloadTASUsage`). When the covering
slice is admitted the covered predecessor is finished by Part 1 and removed as
today; when the covering slice is rejected or deleted, `untrackChargedSlice`
re-charges the predecessor's quota usage and nothing changes at the topology
layer. The snapshot already nets the chain for the replacement's own fit.

Contract, for a size-1 predecessor and a pending size-3 replacement at 6 CPU
per pod:

| Window | ClusterQueue reservation | Topology cache |
|---|---|---|
| Predecessor only | 6 | predecessor's pod on its node |
| Replacement pending | 18 | predecessor's pod on its node |
| Replacement admitted | 18 | replacement's 3 pods on their nodes |
| Replacement rejected | 6 | predecessor's pod on its node |

The worst case is that quota admits a replacement the topology layer cannot
yet place, which surfaces as `SecondPassFailed` and a retry; a node cannot be
oversubscribed because the topology cache never releases a placed pod.

### Feature gating

All three parts ship under `ElasticJobsViaWorkloadSlicesWithTAS` (which
requires `ElasticJobsViaWorkloadSlices` and `TopologyAwareScheduling`). The
ProvisioningRequest integration remains under
`ElasticJobsViaWorkloadSlicesForProvisioningRequests`; the two gates are
expected to graduate together.

### Relationship to KEP-14615

KEP-14615 leaves TAS with ProvisioningRequests unsupported in its Alpha for
two reasons: the predecessor's admission state is not retained, and
provisioning classes that inject a request-specific node selector place the
new slice's pods on capacity the predecessor's topology assignment does not
know about. This KEP **amends** that limitation for the first reason only.
Retaining the predecessor until `Admitted` does not resolve selector
compatibility.

| Provisioning class | Selector injected | Status under this KEP |
|---|---|---|
| `best-effort-atomic-scale-up.autoscaling.x-k8s.io` (Cluster Autoscaler, GKE tested) | no | supported; validated below |
| `check-capacity.autoscaling.x-k8s.io` (Cluster Autoscaler) | no | expected to work; not validated |
| `queued-provisioning.gke.io` and other selector-injecting classes | yes | unsupported; retained from KEP-14615 as an explicit limitation |

Supporting selector-injecting classes needs the second pass to place only the
delta on the request's capacity (see Alternatives). It stays a Beta
graduation requirement of both this KEP and KEP-14615.

### Observability

- Event `ScaleUpRejected` on the job object with the rejected counts and the
  check's message.
- `Finished` reason `WorkloadSliceScaleUpRejected` on the replacement.
- Metric `kueue_workload_slice_scale_up_rejected_total{cluster_queue}`.

### Prototype results

Prototype of Parts 1 and 2 (hold only, `backoffLimitCount: 0`) on v0.21.0, GKE, `best-effort-atomic-scale-up`,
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
  replacement retires the predecessor; a `Retry`-evicted never-admitted
  replacement is kept pending, has its reservation released and is not handed
  to the job reconciler; a deactivated never-admitted replacement gets the
  marker written before it is finished with `WorkloadSliceScaleUpRejected`;
  a marker with no finished replacement (interrupted rejection) still holds;
  marker holds for equal counts and clears for different counts; hold with a
  non-zero duration expires and returns the requeue delay; annotation
  overrides the configuration value.
- `pkg/controller/jobframework`: an unchanged job with a positive hold is
  requeued at expiry and creates the replacement afterwards.
- `apis/config`: `rejectedScaleUpRetryAfter` validation and defaulting.
- `pkg/scheduler`: `admit()` does not finish the predecessor while a delayed
  topology request or admission check is pending.
- `pkg/cache/scheduler`: quota-covered TAS slice stays in `Workloads` and the
  topology cache while ClusterQueue totals charge the covering slice; the
  contract table in Part 3 through pending, admitted and rejected.

#### Integration tests

- `tas`: replacement held at `PendingDelayedTopologyRequests` keeps the
  predecessor admitted; a `Retry` on its check keeps the job running and the
  replacement re-reserves quota with `retryCount` incremented; rejecting its
  check finishes the replacement, emits `ScaleUpRejected`, leaves the job
  running; a size change afterwards admits a new slice; an unchanged job with
  a positive hold gets a new replacement after expiry; reservation during the
  pending window with Part 3.
- `controller/jobs/job`, `controller/jobs/raycluster`: the same with
  ProvisioningRequest `Failed` (through the retry limit), `BookingExpired`
  and `CapacityRevoked` on a TAS flavor.

#### e2e tests

- Elastic Job and RayCluster TAS suites extended with a scale-up whose
  ProvisioningRequest is failed by the harness, asserting running pods are
  retained.

### Graduation Criteria

**Alpha (v0.22):** Parts 1 to 3 under `ElasticJobsViaWorkloadSlicesWithTAS`,
tests above, event, reason and metric in place.

**Beta:** the per-job retry-after annotation is promoted to an API field or
dropped; selector-injecting provisioning classes are supported or the
limitation is documented as final; decision on required/preferred topology
modes for elastic workloads; e2e with a ProvisioningRequest provider;
feedback from an autoscaled Ray deployment;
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
