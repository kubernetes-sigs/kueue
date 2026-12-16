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
    - [Scaling again while a replacement is pending](#scaling-again-while-a-replacement-is-pending)
  - [Part 2: an evicted never-admitted replacement keeps the predecessor](#part-2-an-evicted-never-admitted-replacement-keeps-the-predecessor)
    - [Still active: keep the replacement pending](#still-active-keep-the-replacement-pending)
    - [Deactivated: finish the replacement and hold the size](#deactivated-finish-the-replacement-and-hold-the-size)
    - [API](#api)
    - [Handling](#handling)
  - [Part 3: quota accounting for a pending replacement](#part-3-quota-accounting-for-a-pending-replacement)
  - [Preemption of a covered chain](#preemption-of-a-covered-chain)
  - [Interactions](#interactions)
  - [Alignment with related changes](#alignment-with-related-changes)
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
    - [Alpha (v0.22)](#alpha-v022)
    - [Beta](#beta)
    - [GA](#ga)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Gate Parts 1 and 2 under an existing gate](#gate-parts-1-and-2-under-an-existing-gate)
  - [A ReplacementPending condition](#a-replacementpending-condition)
  - [Record the rejection in an annotation on the admitted slice](#record-the-rejection-in-an-annotation-on-the-admitted-slice)
  - [A configurable retry delay for a rejected size](#a-configurable-retry-delay-for-a-rejected-size)
  - [Extend the predecessor's topology assignment](#extend-the-predecessors-topology-assignment)
<!-- /toc -->

## Summary

Elastic workloads (KEP-77) scale by creating a replacement WorkloadSlice and
finishing the slice it replaces. With Topology Aware Scheduling (KEP-2724) and
ProvisioningRequest admission checks (KEP-1136, KEP-14615) the new pods stay
behind the topology gate until the provisioned nodes are Ready, which makes
TAS the intended pattern for elastic workloads on autoscaled capacity.

Today the predecessor is finished as soon as the replacement reserves quota.
A quota-reserved replacement can still be evicted or rejected minutes later,
and then the job has no admitted slice: it is suspended and its running pods
are deleted. This KEP moves the replacement boundary to `Admitted`, defines
what happens to a replacement evicted before admission, and extends
slice-chain quota netting to TAS slices.

## Motivation

KEP-14615 scoped TAS out of its Alpha. Reproduced on GKE (Kueue v0.20.3,
`best-effort-atomic-scale-up`, hostname Topology, an elastic Job scaled
1 -> 3 with the new nodes cordoned until `BookingExpired`): TAS gates
correctly (the replacement waited at `PendingDelayedTopologyRequests`; on the
happy path its pods were released, pinned by hostname, ~12s after the nodes
became Ready), but a `Rejected` check suspended the job and deleted its
running pod, because the predecessor had been finished at quota reservation,
and so did a `Retry` (the default `backoffLimitCount` makes the first failure
a `Retry`, which evicts the replacement, which the slice manager hands to the
job reconciler, which stops the job).

The same loss happens without TAS whenever a ProvisioningRequest is rejected
after the replacement reserved quota (kubernetes-sigs/kueue#18595); TAS only
widens the window from "until Provisioned" to "until the pods are placed".

### Goals

- A replacement does not retire its predecessor until it is `Admitted`.
- A replacement evicted before it was ever admitted does not stop the job:
  if still active it is retried with its retry count and backoff; if
  deactivated it is finished and the same size is not requested again while
  the job asks for it.
- A pending TAS replacement is netted against ClusterQueue quota, and
  preempting any pending replacement frees what the simulation assumed.
- Rejections are visible through an event, a `Finished` reason and a metric.

### Non-Goals

- ProvisioningRequest sizing or per-pod provisioning identity (KEP-14615).
- Required or preferred topology modes for elastic workloads
  (kubernetes-sigs/kueue#13743).
- Node loss after admission (`TASFailedNodeReplacement` and related gates).
- A configurable delay before a rejected size is retried (see Alternatives).
- MultiKueue-specific changes. The boundary applies on the manager as for
  any admission check (see Interactions); dispatch is unchanged.

## Proposal

1. **Finish the predecessor at `Admitted`.** The scheduler finishes the
   replaced slice only when the replacement leaves its admission cycle
   Admitted; otherwise the job reconciler finishes it once `Admitted` becomes
   true. Until then the predecessor is the live slice.
2. **An evicted never-admitted replacement keeps the predecessor.** If still
   active (`Retry`, preemption) it stays the pending replacement and is
   requeued with its retry count and backoff. If deactivated (`Rejected`) it
   is finished with a dedicated reason and event, and the finished slice is
   the record of the rejection: no replacement of the same size is created
   for the same admitted slice while it exists.
3. **Net TAS chains at the quota layer.** Extend the slice tracker
   (kubernetes-sigs/kueue#18397) to TAS chains for ClusterQueue totals while
   the topology snapshot stays conservative until the second pass commits.

### User Stories

Both stories need the gates under [Feature gating](#feature-gating), a
ResourceFlavor with `topologyName` and a ClusterQueue with a
ProvisioningRequest admission check; the RayCluster story also needs
`ray.io/raycluster` in `integrations.frameworks`.

**Autoscaled RayCluster.** A RayCluster on a TAS flavor is scaled from 5 to
10 workers and the request for 5 more expires. Today the head and 5 running
workers are deleted. With this KEP the replacement is finished, the 5 workers
keep working, the owner sees a `ScaleUpRejected` event, and the scale-up is
retried when the autoscaler asks for a different size or the finished slice
is deleted. With the default configuration nothing deletes it
(`objectRetentionPolicies.workloads.afterFinished` is unset), so an
autoscaler that keeps asking for 10 is held until an operator deletes the
slice; for an automatic retry set `afterFinished` (10 min on GKE, one
booking lifetime).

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

**Batch Job.** An elastic Indexed Job (`kueue.x-k8s.io/elastic-job: "true"`,
`completionMode: Indexed`, `completions: 3`) on a TAS flavor is scaled from
`parallelism: 1` to 3 and the request expires. Today the running pod is
deleted. With this KEP it keeps running, the Job stays at 1/3 with the extra
pods gated, and the owner sees a `ScaleUpRejected` event on the Job.

### Notes/Constraints/Caveats

- Parts 1 and 2 live in shared slice code and apply to any admission check.
  Without a pending check or topology request, `QuotaReserved` and
  `Admitted` are set in the same status update, so nothing changes for
  workloads that admit immediately.
- After a rejection the job's spec (`parallelism: 3`) is intentionally out of
  sync with the admitted slice (`main=1`); the extra pods stay gated. This is
  made visible rather than hidden behind a suspended job.
- The hold on a rejected size lasts as long as the finished replacement
  exists: until the job asks for a different size, or until
  `objectRetentionPolicies.workloads.afterFinished` or a user deletes it
  (manual with `afterFinished` unset). `afterDeactivatedByKueue` does not
  apply: it deletes the *job object* of a deactivated Workload the job
  reconciler handles, and the record is never that Workload, so a running
  job cannot be deleted because of its rejection record.

### Risks and Mitigations

- **Longer window with both slices holding quota**, from "until Provisioned"
  to "until Admitted" (and, on a failed scale-up, until the request expires).
  Part 3 nets ClusterQueue totals; the topology snapshot stays conservative
  so nodes cannot be oversubscribed.
- **Retry into the same stockout**: a short retention period under constant
  autoscaler demand re-creates a replacement and a request each time the
  finished slice is removed. Each attempt still goes through the
  ProvisioningRequestConfig `retryStrategy`; recommend a retention period of
  at least one booking lifetime.
- **Pin rigidity**: pods are pinned to hostnames at admission; node loss
  afterwards is handled by the TAS failed-node replacement gates (Beta, on).

## Design Details

### Background

On scale-up the job reconciler creates a replacement carrying
`kueue.x-k8s.io/workload-slice-replacement-for`. The scheduler fits it with
the predecessor's usage released, reserves quota and finishes the predecessor
with `WorkloadSliceReplaced`; if that fails, the job reconciler does it next.
Both key on quota reservation, so a later eviction of the replacement is the
eviction of the job's only slice: the job is suspended and its pods deleted.

Under TAS admission is deferred: the ProvisioningRequest check becomes Ready,
but the workload waits with `PendingDelayedTopologyRequests` until the second
pass can place every pod on Ready nodes. That is the window this KEP is about.

### Part 1: finish the predecessor at Admitted

- The **scheduler** finishes the predecessor only when the replacement leaves
  the admission cycle Admitted (no admission checks, no delayed topology
  request).
- Otherwise the **job reconciler** finishes it on its first reconcile after
  the replacement becomes Admitted.
- While the replacement is only quota-reserved the job reconciler treats it
  as the pending replacement and the predecessor as the live slice.

Only an admitted predecessor, the one with pods to protect, gets the later
boundary. A predecessor that was never admitted is superseded as soon as the
replacement reserves quota, as today, which keeps the KEP-14615 chain
behaviour (the in-flight request is replaced and the next one sized from
admitted capacity).

**Admitted is the takeover.** A replacement that has been Admitted retires
its predecessor even if it is evicted afterwards. `Admitted` stays true on an
evicted slice until its quota is released, which the job reconciler does only
after stopping the job; it finishes the predecessor first, so a failed finish
cannot leave a stale admitted predecessor behind an evicted replacement.

#### Scaling again while a replacement is pending

With the later boundary the job can have an admitted slice and a pending
replacement when it scales again. For an admitted slice of 5 and a pending
replacement of 10:

- **Larger than the pending replacement (12).** A new slice replaces the
  *admitted* slice, the one with pods and a topology assignment to reuse and
  the one request sizing and TAS accounting read. The pending slice is
  finished as `WorkloadSliceReplaced` by the job reconciler when the new
  slice is created, before it is scheduled, so its reservation leaves the
  totals and its request is deleted first (on a queue sized for 12 the new
  slice could not reserve quota otherwise). The new request asks for 7. Of
  two siblings created in the same second, the one whose PodSet counts match
  the job is kept; a slice whose named predecessor is already finished falls
  back to the nearest older admitted slice.
- **Not larger than the pending replacement (8 or 3).** The pending slice
  is resized in place, as a scale-down is today. It keeps its reservation,
  check state and request: the resize lowers the PodSet count in the spec,
  not the count in the admission that the provisioning controller sizes
  from, so the request is neither re-sized nor deleted and may over-provision
  until released. The slice is admitted when that request is `Provisioned`,
  at once if the check is already `Ready`; the predecessor is finished after
  `Admitted` and, at or below the admitted size (3), the extra pods are
  removed. Measured for 3: admitted in the same second with the check
  `Ready`, 7s after the scale-down with it still pending.

No API change.

### Part 2: an evicted never-admitted replacement keeps the predecessor

The rule: **an evicted replacement that was never admitted, whose predecessor
is admitted and not evicted, does not stop the job.** It never owned a pod.
This covers a `Retry` or `Rejected` on its admission check, preemption of
the pending replacement, and a ClusterQueue stop that reaches the replacement
while the predecessor is still admitted.

For a ProvisioningRequest check, `Failed` and pre-admission `BookingExpired`
go through the retry limit and reach the replacement as `Retry` until it is
exhausted; `CapacityRevoked` is `Rejected` immediately. Both evict the
replacement; `Rejected` also deactivates it.

#### Still active: keep the replacement pending

A never-admitted replacement that was evicted but not deactivated:

1. is not handed to the job reconciler as an evicted slice that may own pods,
   so the job is not stopped;
2. is not finished by slice normalisation: finishing it would make the next
   reconcile create a new Workload with `retryCount: 0` and a request suffix
   restarting at 1, discarding the retry budget and backoff;
3. has its reservation released by the slice manager (the job reconciler only
   does so after stopping the job), then follows the existing requeue path,
   re-reserves quota and, for a `Retry`, the provisioning controller creates
   attempt n+1 for the same Workload.

The next attempt again asks for the delta over the admitted predecessor (5
for 5 -> 10), which is still admitted and running. Two open changes touch
this sizing and need one adjustment each, in whichever order they land:
kubernetes-sigs/kueue#19945 (open) requests every pod for a slice evicted
after replacing its predecessor, because today the eviction has stopped the
job; with the gate on it must drop the baseline only when the predecessor is
finished. kubernetes-sigs/kueue#21003 (open) keeps a live grant floor for a
reserved replacement; with the gate on the floor is the admitted counts,
since a new replacement always targets the admitted slice, and its fallback
is needed only with the gate off.

#### Deactivated: finish the replacement and hold the size

A never-admitted replacement that was deactivated (check `Rejected`) is
finished by slice normalisation with reason `WorkloadSliceScaleUpRejected`,
and `ScaleUpRejected` is emitted on the job object. It is not handed to the
job reconciler.

The finished slice is the record of the rejection. The slice manager today
lists only the job's unfinished Workloads (`FindNotFinishedWorkloads`); on
the scale-up path it lists finished ones too, and holds the admitted slice
while a Workload exists that:

- is finished with reason `WorkloadSliceScaleUpRejected`,
- names the current admitted slice as the slice it replaces, and
- has the PodSet counts the job currently asks for.

Otherwise it creates the replacement as today. One status write records the
rejection, so an error or restart cannot leave the hold half-written.

The hold is consistent with slice naming: a replacement for an unchanged job
gets the same Workload name as the finished slice (names key on the job
generation), so without the hold the create would fail with `AlreadyExists`.
A record is therefore honoured until the object is gone, deletion timestamp
included, and the hold removes Kueue's `resource-in-use` finalizer from it
(a finished, never-admitted slice does not need it) so that a
`kubectl delete` completes at once. The job reconciler watches the Workloads
it owns, so the delete event triggers the retry without a timer.

A record is keyed on its predecessor and its size. A **different size** is a
new generation and a new name, so it is attempted; if admitted it is the new
predecessor and earlier records match nothing. If it is also rejected, both
records stand: a job that asks 10, then 8, then 10 again with both rejected
is held for both sizes until a record is deleted. The job object is not
modified.

#### API

No API change. The new identifiers are:

```golang
// pkg/workloadslicing
const (
    // WorkloadSliceScaleUpRejected is the Finished reason of a replacement
    // slice whose admission check was rejected before it was admitted.
    WorkloadSliceScaleUpRejected = "WorkloadSliceScaleUpRejected"

    // ScaleUpRejectedEventReason is the reason of the event recorded on the
    // job object when a scale-up replacement is rejected before admission.
    ScaleUpRejectedEventReason = "ScaleUpRejected"
)
```

#### Handling

- **Gate disabled**: a rejected replacement is evicted and handed to the job
  reconciler, which stops the job, as before this KEP; no record is written
  and existing records are not consulted (see Rollback under
  [Feature gating](#feature-gating)).
- **Recommendation**: a batch Job owner can rely on the `ScaleUpRejected`
  event. For an autoscaler that keeps asking for the same size, set
  `objectRetentionPolicies.workloads.afterFinished` to at least one booking
  lifetime (10 min on GKE): the retry then does not re-queue into the same
  stockout. With Part 1 a pending replacement no longer threatens running
  pods, so the default `backoffLimitCount` is safe.

### Part 3: quota accounting for a pending replacement

At the **quota layer** (ClusterQueue totals) the snapshot already nets the
chain for the replacement's own fit, and the slice tracker charges a chain
once in the cache; it excludes TAS slices because a newer slice may not cover
the predecessor's pods on the same nodes. At the **topology layer** the
predecessor's pods are placed and the replacement's assignment does not exist
until the second pass. Measured with Parts 1 and 2, a 1 -> 3 scale-up at
6 CPU per pod held `flavorsReservation` of 24 (6 + 18) for the whole pending
window, which on a failed scale-up lasts until the request expires.

The tracker cannot simply be extended to TAS chains: a covered slice is
removed from the cache as a whole, which drops its topology usage and the
record the replacement's second pass reads to restore the predecessor's
assignment, so other workloads could be placed on those nodes. Proposed
instead: a **quota-covered** state in the tracker for TAS chains. A covered
TAS slice stays in the cache with its topology usage; only its flavor usage
is subtracted from the ClusterQueue, Cohort and LocalQueue totals. When the
covering slice is admitted the predecessor is finished by Part 1 and removed
as today; when it is rejected, evicted or deleted, the predecessor's quota is
re-charged and nothing changes at the topology layer.

For a size-1 predecessor and a pending size-3 replacement at 6 CPU per pod:

| Window | ClusterQueue reservation | Topology cache |
|---|---|---|
| Predecessor only | 6 | predecessor's pod on its node |
| Replacement pending | 18 | predecessor's pod on its node |
| Replacement admitted | 18 | replacement's 3 pods on their nodes |
| Replacement rejected | 6 | predecessor's pod on its node |

And the second scale-up above (admitted 5, pending 10, new 12) on a queue of
72 CPU:

| Window | ClusterQueue reservation | Topology cache |
|---|---|---|
| Admitted 5 covered by pending 10 | 60 | 5 pods on their nodes |
| New slice created; pending 10 finished | 30 | 5 pods on their nodes |
| New slice reserves quota, covers the admitted 5 | 72 | 5 pods on their nodes |
| New slice admitted; admitted 5 finished | 72 | 12 pods on their nodes |
| New slice rejected | 30 | 5 pods on their nodes |

**Within a scheduling cycle** the same rule applies. `bookUsage` releases the
replaced slice's snapshot usage when the replacement is booked and, with
`ElasticJobsViaWorkloadSlicesWithTAS` on, relies on the replacement's own
topology assignment to re-account the predecessor's pods (the slice-aware
assignment reuses their domains and `ComputeTASNetUsage` counts the full
assignment for a slice with no previous admission). On the delayed-topology
first pass the replacement has no assignment and books no TAS usage, so for
the rest of that cycle the predecessor's nodes look free to later entries.
This exists today, independent of the new gate. Part 3 changes `bookUsage`
to release only the replaced slice's quota and keep its TAS usage in the
snapshot while the booked assignment carries no topology assignment for the
replaced PodSets, generalizing the re-add that exists for the gate-off path.
The worst case is then that quota admits a replacement the topology layer
cannot yet place (`SecondPassFailed`, retried); a node cannot be
oversubscribed because neither the topology cache nor the cycle snapshot
releases a placed pod before its replacement accounts for it.

**Fair sharing.** The snapshot builds ClusterQueue and Cohort usage from
the cache totals, which charge the chain once, so other fits, borrowing and
the fair-sharing weighted share see 18 during the pending window, never 24.
The topology layer is not consulted for preemption or fair sharing.

### Preemption of a covered chain

This rule is not TAS-specific and ships with Parts 1 and 2. For a non-TAS
chain the tracker (`ElasticJobsViaWorkloadSlices`) already covers the
predecessor once its replacement reserves quota: the predecessor leaves
`Workloads`, so the snapshot has no record of it. Today that window closes
at once because the predecessor is finished; with the boundary at `Admitted`
it lasts until the replacement is admitted or rejected. Candidate removal in
the preemption simulation subtracts a candidate's full usage, so removing
the pending replacement is simulated as freeing 18 while the live cache
re-charges the predecessor at 6 and frees 12; the preemptor can stay pending
and a later cycle repeats the eviction. Part 3's quota-covered TAS chains
have the same shape. For any covered chain the simulation must subtract the
chain's actual quota change:

| Candidate removed | Quota freed | Effect |
|---|---|---|
| Covered predecessor | n/a | not a candidate while covered, as today |
| Pending replacement | 18 - 6 = 12 | predecessor re-charged at 6; pre-admission eviction under Part 2, job keeps running |
| Predecessor, once uncovered | 6 | a later cycle; evicted as any admitted slice, job stops |

**Alpha:** the candidate search is unchanged. A covered predecessor is not
in `Workloads`, so it is not a candidate, as today. The snapshot carries the
covered slices of each charged slice and removing a charged slice in the
simulation re-charges them, as the cache does, so a plan that removes the
pending replacement frees 12 in the simulation and 12 live. If no plan frees
enough quota the preemptor stays pending and no running pod is removed; once
the replacement is gone (rejected, evicted, deleted or preempted), the
predecessor is re-charged and an ordinary candidate in the next cycle.

**Later (Beta):** yield the uncovered predecessor as a conditional candidate
after its covering replacement in the same plan, so one plan can free 18.
Classification and ordering happen before the search yields candidates, so
this is a yield-time rule; it is an optimisation, not a correctness fix.

### Interactions

- **Preemption during the pending window**: see
  [Preemption of a covered chain](#preemption-of-a-covered-chain).
  Preempting the pending replacement keeps the job running; the covered
  predecessor is not a candidate on its own, and once uncovered is preempted
  as any admitted slice, which stops the job.
- **WaitForPodsReady**: while a replacement is pending the job reconciler
  keeps updating `PodsReady` on the admitted predecessor (`podsReadyWorkload`),
  so its timeout is evaluated against the running pods. A never-admitted
  replacement cannot time out, so `DeactivatedDueToRequeuingLimitExceeded`
  does not apply to it.
- **Partial scale-up** (KEP-12100): a probe is a replacement like any other;
  the predecessor is finished when the probe is admitted, partially or in
  full, and a probe evicted before admission falls under Part 2.
- **PartialPreemption**: a partial-preemption request on the admitted slice
  while a replacement is pending withdraws the replacement so the admitted
  slice can shrink, as today. The withdrawn replacement is deleted, not
  finished, so it leaves no rejection record.
- **ConcurrentAdmission**: unchanged; the boundary is evaluated per Workload
  after its own admission patch, and variants are excluded from chain lookups
  as today.
- **MultiKueue**: elastic slices are dispatched, and on the manager a
  replacement holds quota while the MultiKueue check is pending. The boundary
  applies there as for any check: the manager's predecessor stays admitted
  until a worker admits the replacement and the check is `Ready`. The worker
  finishes its copy of the predecessor at its own boundary and the manager
  normally mirrors a remote `Finished`; with the gate on it ignores a remote
  finish with reason `WorkloadSliceReplaced` (or `OutOfSync` on an elastic
  slice) while the slice's replacement on the manager is not Admitted, and
  Part 1 finishes the predecessor once it is. A replacement evicted before
  that (`Retry` on a lost remote, manager preemption) keeps the manager's
  predecessor under Part 2, and MultiKueue
  deletes the remote copies of a replacement without quota reservation or
  finished `WorkloadSliceScaleUpRejected`, as it does for any such slice.
  The remote copy carries the replacement annotation, so each worker runs
  its own chain under its own gate setting; the gate should be enabled on
  manager and workers alike. Not validated on a MultiKueue setup; covered
  by the integration tests below.

### Alignment with related changes

KEP-77 already describes replacement at admission ("once a WorkloadSlice is
admitted, it will replace the original"); the implementation uses quota
reservation. This KEP makes the implementation match for an admitted
predecessor, under a gate. Changes built on the current boundary:

None of these is a prerequisite: the implementation reads the
`workload-slice-replacement-for` annotation and each of them is adjusted in
whichever order it lands relative to this KEP.

- **`status.replaces` (kubernetes-sigs/kueue#16778, open)** records the
  predecessor atomically with quota reservation: the chain link this KEP
  would prefer to the annotation, and switches to if it merges first. What
  changes is when the link is acted on:
  with the gate on, the prebuilt and job-reconciler paths finish the
  referenced predecessor once the successor is Admitted (or when the
  predecessor was never admitted), not for a successor evicted before
  admission; a successor Admitted and evicted afterwards still retires it.
- **Deactivation of a slice with a pending replacement
  (kubernetes-sigs/kueue#20249, open)** is unchanged in substance; "pending" widens
  from "not yet quota-reserved" to "not yet Admitted". If the admitted slice
  is deactivated while its replacement is quota-reserved but not admitted,
  the replacement is removed, the deactivated slice releases quota and is not
  finished, and no new replacement is created while it is deactivated. A
  replacement that becomes Admitted after the deactivation takes the
  deactivation of the slice. With the gate off the rule keys on quota
  reservation, as written.
- **Pending probes (kubernetes-sigs/kueue#19219 merged, #20924 open)** start
  a suspended Job on the admitted slice the probe replaces. This KEP extends the same
  reading to a quota-reserved probe: the admitted slice is the live one until
  the probe is Admitted.

### Feature gating

- **Parts 1 and 2** ship under a new gate,
  `ElasticJobsViaWorkloadSlicesReplaceAtAdmission` (requires
  `ElasticJobsViaWorkloadSlices`; Alpha, default false), together with the
  preemption accounting for covered chains, which the longer window makes
  necessary for non-TAS chains too. The behaviour is not TAS-specific: any
  admission check that evicts or rejects a quota-reserved replacement
  produces the loss described in Motivation.
- **Part 3** ships under `ElasticJobsViaWorkloadSlicesWithTAS` (KEP-77),
  whose Beta criteria gain the netting of pending TAS replacements.
- `ElasticJobsViaWorkloadSlicesForProvisioningRequests` (KEP-14615) is not
  changed.
- **Rollback.** Disabling `ElasticJobsViaWorkloadSlicesReplaceAtAdmission`
  restores today's behaviour for new events: a quota-reserved replacement
  retires its predecessor on the next reconcile. A finished
  `WorkloadSliceScaleUpRejected` record is no longer consulted and can be
  deleted at any time (its finalizer was stripped by the first hold; if the
  gate was turned off before that, the retention path or a finalizer patch
  removes it). Until it is deleted, an unchanged job's replacement collides
  with its name and is silently not created (`workload.Create` absorbs
  `AlreadyExists` at V(3), no requeue); a different size is not affected.
  Observed on GKE.

### Relationship to KEP-14615

KEP-14615 leaves TAS with ProvisioningRequests unsupported for two reasons:
the predecessor's admission state is not retained, and provisioning classes
that inject a request-specific node selector place the new slice's pods on
capacity the predecessor's topology assignment does not know about. This KEP
amends the first only; the second needs the second pass to place only the
delta on the request's capacity (see Alternatives) and stays a Beta
requirement of KEP-14615.

| Provisioning class | Selector injected | Status under this KEP |
|---|---|---|
| `best-effort-atomic-scale-up.autoscaling.x-k8s.io` (Cluster Autoscaler, GKE tested) | no | supported; validated below |
| `check-capacity.autoscaling.x-k8s.io` (Cluster Autoscaler) | no | expected to work; not validated |
| `queued-provisioning.gke.io` and other selector-injecting classes | yes | unsupported; retained from KEP-14615 |

### Observability

- Event `ScaleUpRejected` on the job object with the rejected counts and the
  rejected Workload.
- `Finished` reason `WorkloadSliceScaleUpRejected` on the replacement.
- Metric `kueue_workload_slice_scale_up_rejected_total{cluster_queue}`.

### Prototype results

Parts 1 and 2 on a v0.21-based tree, GKE, `best-effort-atomic-scale-up`,
hostname Topology, 6 CPU pods on 8 CPU nodes, under the new gate. Re-run in
full on 2026-12-16 with the current design.

| Scenario | v0.20.3 | Prototype |
|---|---|---|
| Job, 1 -> 3, `BookingExpired` | job suspended, running pod deleted | replacement finished, predecessor Admitted, pod running; 3 -> 2 afterwards admitted in 11s |
| RayCluster, 4 -> 6, `BookingExpired`; restart while pending and during the hold; record deleted; second `BookingExpired`; 6 -> 5 | head and workers deleted | replacement finished `WorkloadSliceScaleUpRejected`, no finalizer, no annotation; head and 4 workers running; hold kept across both restarts; `kubectl delete` completed in 1s, same-named replacement and new request within 1s; second rejection recorded; 6 -> 5 admitted in 7s, predecessor finished 22ms after `Admitted` |
| Indexed Job, 1 -> 2, `BookingExpired`; record deleted; second `BookingExpired`; 2 -> 3 | job suspended, running pod deleted | as the RayCluster row; `ScaleUpRejected` on the Job, running pod untouched |
| Same, gate off: record present, then deleted, then `BookingExpired` | | record present: no replacement created (`AlreadyExists` absorbed); record deleted: predecessor finished at quota reservation, rejection stops the job and deletes its pods, as today |
| RayCluster, 3 -> 5, `backoffLimitCount: 1` | | first expiry `Retry`: replacement kept, re-reserved 0.1s later, attempt 2 sized 2 for the same Workload; second expiry `Rejected`: record written; workers running throughout |
| RayCluster without admission check or topology, 1 -> 2 -> 1 | | unchanged: `QuotaReserved` and `Admitted` in one update, predecessor finished at once, scale-down in place |
| RayCluster, 2 -> 3 -> 4 within 5s; 5 -> 6 -> 7 in the same second | | final slice replaces the admitted slice, intermediate finished `WorkloadSliceReplaced` before the final slice reserved, request sized from admitted capacity, original pods untouched |
| RayCluster, 5 -> 7 (pending, check `Ready`) -> 3; 3 -> 5 (pending, check pending) -> 3; 3 -> 1 | | pending slice resized in place and its request kept; admitted in the same second, and 7s later once the request was `Provisioned`; predecessor finished after `Admitted`; 3 -> 1 in-place resize, topology assignment trimmed, reservation 20 -> 8 |

### Test Plan

[x] I/we understand the owners of the involved components may require updates
to existing tests to make this code solid enough prior to committing the
changes necessary to implement this enhancement.

#### Prerequisite testing updates

`workloadslicing` fixtures asserting the predecessor is finished when the
replacement is only quota-reserved move to the new boundary
(`TestEnsureWorkloadSlices`, `TestNormalizeActiveSlices`,
`TestFinishReplacedWorkloadSlices`), with gate-off cases keeping today's
expectations.

#### Unit tests

- `pkg/workloadslicing`: quota-only replacement is pending; admitted
  replacement retires the predecessor, also when evicted afterwards; a
  never-admitted replacement evicted by `Retry` or preemption is kept
  pending with its reservation released; a deactivated one is finished with
  `WorkloadSliceScaleUpRejected`; the record holds equal counts for the same
  admitted slice only, also while being deleted, and the hold removes its
  finalizer; a second scale-up replaces the admitted slice and finishes the
  pending sibling (also same-second siblings); a scale-down of a pending
  replacement resizes it in place; chains with a finished intermediate; all
  with the gate off too.
- `pkg/controller/jobframework`: the job is requeued and creates the
  replacement when the finished rejected slice is deleted; deactivation of
  the admitted slice while the replacement is quota-reserved removes the
  replacement.
- `pkg/controller/admissionchecks/provisioning`: attempt n+1 of a retried
  never-admitted replacement is sized from the admitted predecessor; a
  pending slice resized to the admitted size keeps its request and is
  admitted once it is `Provisioned`.
- `pkg/scheduler`: the predecessor is not finished while a delayed topology
  request or admission check is pending; `bookUsage` keeps the replaced
  slice's TAS usage in the snapshot while the replacement has a delayed
  topology request, so a second workload in the same cycle is not assigned
  to the predecessor's node.
- `pkg/scheduler/preemption`, `pkg/cache/scheduler` (new gate, non-TAS
  chain): removing a pending replacement in the simulation frees 12, not 18,
  and the live cache frees the same; the covered predecessor is not a
  candidate; after the replacement is gone it is a candidate at 6.
- `pkg/cache/scheduler` (Part 3): a quota-covered TAS slice stays in the
  cache with its topology usage while totals charge the covering slice; both
  tables above through pending, admitted, rejected and preempted; the same
  preemption cases on a TAS chain; fair-sharing usage.

#### Integration tests

- `tas`: a replacement held at `PendingDelayedTopologyRequests` keeps the
  predecessor admitted; `Retry` keeps the job running and the replacement
  re-reserves quota with `retryCount` incremented; `Rejected` finishes the
  replacement, emits `ScaleUpRejected` and leaves the job running; a size
  change afterwards admits a new slice; deleting the finished replacement
  creates a new one; preempting the pending replacement keeps the job
  running; reservation during the pending window with Part 3.
- `controller/jobs/job`, `controller/jobs/raycluster`: the same with
  ProvisioningRequest `Failed` (through the retry limit), `BookingExpired`
  and `CapacityRevoked` on a TAS flavor; 5 -> 10 -> 12 and 5 -> 10 -> 8
  while the first replacement is pending.
- `admissionchecks/provisioning`: an in-flight request is replaced and the
  next one sized from admitted capacity with the gate on.
- `multikueue`: an elastic scale-up whose worker admission is delayed keeps
  the manager's predecessor admitted; a lost remote (`Retry`) before worker
  admission keeps the manager's job running.

#### e2e tests

- Elastic Job and RayCluster TAS suites extended with a scale-up whose
  ProvisioningRequest is failed by the harness, asserting running pods are
  retained.

### Graduation Criteria

#### Alpha (v0.22)

- Parts 1 and 2, and the preemption accounting for covered chains, are behind
  `ElasticJobsViaWorkloadSlicesReplaceAtAdmission`, disabled by default.
- Part 3 is behind `ElasticJobsViaWorkloadSlicesWithTAS`.
- The unit, integration and e2e tests from the Test Plan.
- The `ScaleUpRejected` event, the `WorkloadSliceScaleUpRejected` reason and
  the `kueue_workload_slice_scale_up_rejected_total` metric.
- The sizing rules of kubernetes-sigs/kueue#19945 and
  kubernetes-sigs/kueue#21003 are adjusted for the gate, in whichever order
  they land.

#### Beta

- The feature gate is enabled by default.
- The uncovered predecessor is a conditional preemption candidate in the same
  plan.
- Decision on a configurable retry delay versus Workload retention.
- Selector-injecting provisioning classes are supported, or the limitation is
  documented as final (with KEP-14615).
- e2e with a ProvisioningRequest provider.
- Feedback from an autoscaled Ray deployment.
- Graduates no later than
  `ElasticJobsViaWorkloadSlicesForProvisioningRequests`.

#### GA

- The feature gate is locked and enabled by default.
- All reported Beta bugs are fixed.

Part 3 graduates with `ElasticJobsViaWorkloadSlicesWithTAS` (criterion in
KEP-77).

## Implementation History

- 2026-12-09: behaviour reproduced and prototype validated on GKE; KEP drafted.
- 2026-12-15: review: Parts 1 and 2 moved to their own gate, the rejection
  recorded by the finished replacement, the retry delay dropped from Alpha,
  second-scale-up and interaction sections added.
- 2026-12-16: prototype aligned with the revised design and re-validated on
  GKE (RayCluster and Indexed Job, gate on and off). Review: "Admitted is the
  takeover", alignment with #16778, #20249 and #19219, hold until the record
  is gone with its finalizer removed, default retention and rollback, Part 3
  preemption candidates and cycle-snapshot rule, `PodsReady`,
  `NoRequestNeeded` on scale-down, older sibling finished at creation,
  preemption accounting moved to Parts 1 and 2 for non-TAS chains, Alpha
  keeps the candidate search unchanged; MultiKueue on the manager; open
  PRs marked and none a prerequisite.
- 2026-12-17: review: manager-side handling of a remote slice finish under
  MultiKueue; graduation criteria restructured. Re-validated on GKE on
  current main: a pending replacement scaled down keeps its request
  (corrects the `NoRequestNeeded` description).

## Drawbacks

- A rejected scale-up leaves a visible spec/slice mismatch instead of a
  suspended job.
- Both slices hold quota for longer; Part 3 makes that acceptable on tightly
  sized queues.
- How long a rejected size is held depends on the Workload retention policy
  rather than on a dedicated setting, and is indefinite with the default
  configuration (`afterFinished` unset).

## Alternatives

### Gate Parts 1 and 2 under an existing gate

Under `ElasticJobsViaWorkloadSlicesWithTAS`, as first drafted, or under
`ElasticJobsViaWorkloadSlices` with no new gate, since the change is a no-op
when admission is immediate. A gate of its own was preferred because the
behaviour is not TAS-specific (kubernetes-sigs/kueue#18595) and because it
changes when a running slice is retired, which operators should opt into
separately.

### A ReplacementPending condition

KEP-14615 lists a `ReplacementPending` condition on the predecessor that
releases quota but defers garbage collection (kubernetes-sigs/kueue#14616).
It solves the quota window, but the predecessor cannot simply take its quota
back on a rejection: once released, the quota may have gone to another
workload, so re-taking it is a new admission the predecessor may lose while
its pods keep running; under TAS the released node assignment has the same
problem. Under Part 3 the quota the predecessor's pods use is never
unheld: its flavor usage is subtracted from the totals only while the
covering replacement's larger reservation stands in for it, and it is
re-charged in the same cache update that removes the replacement; its
topology usage stays charged throughout. A rejection is a cache re-charge,
not an admission.

### Record the rejection in an annotation on the admitted slice

An earlier revision wrote `<time>;<podset>=<count>,...` to an annotation on
the admitted slice before finishing the replacement and cleared it on the
next scale-up. It needs two writes in a fixed order, adds an annotation to
review as API, and duplicates what the finished replacement already records.
Deriving the hold from the finished replacement is one write and no new
surface, at the cost of tying the hold's lifetime to Workload retention.

### A configurable retry delay for a rejected size

The first draft added `Configuration.workloadSlicing.rejectedScaleUpRetryAfter`
and a per-job override annotation. Workload retention, where configured,
bounds the hold; the ProvisioningRequestConfig `retryStrategy` already
provides long retries before a rejection; and a retry for an unchanged job
reuses the finished slice's name, so a delay would have to delete that slice
anyway. A dedicated delay, which would also bound the hold under the default
configuration, is deferred to Beta.

### Extend the predecessor's topology assignment

Make the replacement's second pass start from the predecessor's assignment
and place only the delta, so coverage is known at reservation and both layers
can net. The more complete answer, and where KEP-77's "Scale Up" section
points, but a second-pass design change that belongs with the
`ElasticJobsViaWorkloadSlicesWithTAS` graduation rather than this Alpha.
