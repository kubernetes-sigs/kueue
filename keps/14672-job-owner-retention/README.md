# KEP-14672: Opt-in deletion of finished Job owners after a retention period

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Interactions with KEP-693](#interactions-with-kep-693)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1 - Retention for finished owners on a MultiKueue manager](#story-1---retention-for-finished-owners-on-a-multikueue-manager)
    - [Story 2 - A uniform ceiling an administrator can enforce](#story-2---a-uniform-ceiling-an-administrator-can-enforce)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [API](#api)
  - [Validation](#validation)
  - [RBAC](#rbac)
    - [Supported integrations](#supported-integrations)
  - [Behavior](#behavior)
  - [Test Plan](#test-plan)
    - [Unit Tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Kueue can already reclaim the objects it creates: `objectRetentionPolicies`
deletes finished Workloads after a configurable period, and deletes a job
owner after Kueue itself deactivates it. It cannot reclaim a job owner that
ran to completion normally, so finished owners accumulate in the clusters
Kueue manages — including cases where the job type's own
`ttlSecondsAfterFinished` cannot act, or acts on the wrapped resources rather
than the owner.

This KEP adds `objectRetentionPolicies.jobs.afterFinished`: an opt-in,
integration-agnostic retention period after which Kueue deletes a job owner
whose Workload finished successfully or with failure. When the job reconciler
observes such a Workload it records the finish time on the owner as the
`kueue.x-k8s.io/workload-finished-at` annotation; the retention clock runs
from that annotation, and the owner is deleted once the period elapses, with a
UID precondition so a recreated object of the same name is not affected.

The feature is gated by the alpha `JobOwnerRetentionPolicy` feature gate and
is disabled unless both the gate is enabled and a duration is configured.
Owners with no annotation — including those whose Workload was deleted before
the finish was observed — are never evaluated.

## Motivation

Kueue already deletes job owners in one case. With
`objectRetentionPolicies.workloads.afterDeactivatedByKueue` set, the job
reconciler's `handleWorkloadAfterDeactivatedPolicy` deletes the owner object
itself once the retention period expires, gated on the Workload having been
evicted due to deactivation by Kueue. The mechanism and its location are
therefore already established; what is missing is a second trigger, for a Job
that ran to completion normally.

For a single cluster that gap is largely filled by the job types themselves.
`batch/Job`, JobSet and RayJob all expose `ttlSecondsAfterFinished`, and their
own controllers act on it: the `batch/v1` TTL controller's `needsCleanup`
checks only whether the field is set and the Job is finished, and JobSet
documents that TTL cleanup becomes eligible once an external controller
records a terminal condition.

The first gap is MultiKueue. When the local Workload finishes, the MultiKueue
workload reconciler deletes the remote Workload *and* the remote controller
object on every worker cluster. The manager-side owner is left behind. It is a
status mirror whose own operator declines to reconcile it, so its TTL field is
inert: KubeRay returns early for any RayJob whose `spec.managedBy` names an
external controller, ahead of every deletion path it has —
`deletionStrategy`, `shutdownAfterJobFinishes`, `ttlSecondsAfterFinished` and
`DeleteSelf` alike. The worker-side object is reclaimed on completion, the
manager-side owner accumulates at the submission rate, and no reclamation path
exists for it.

The second gap is independent of MultiKueue. AppWrapper has a success TTL, but
it reclaims the wrapped components rather than the owner: on success the
controller calls `deleteComponents`, which deletes each entry in
`status.componentStatus` and sets `ResourcesDeployed=False`. The AppWrapper
object itself is never deleted, on a worker cluster or in a single cluster.
AppWrapper also skips externally-managed objects the same way KubeRay does, so
on a MultiKueue manager nothing runs at all.

A single integration-agnostic policy is preferable to an external janitor per
job kind, and it puts the decision with the administrator running the cluster
rather than the user submitting the job. AppWrapper's own
`successTTLCeiling` — operator-configured, with a per-object annotation able
only to lower it — is precedent for that arrangement.

This is distinct from retention of remote worker-cluster mirrors (#13847,
#16237), which keeps worker-side objects longer rather than removing
manager-side ones.

### Interactions with KEP-693

Deleting a manager-side owner cascades to its Workload through the owner
reference, and a deleted local Workload puts the MultiKueue workload reconciler
on its cleanup path, which removes the remote Workload and the remote controller
object on every worker cluster. `jobs.afterFinished` therefore bounds how long
the remote objects survive, and can end a remote-retention window early under
either design proposed in #16237. The objectives are distinct — this KEP removes
manager-side owners, KEP-693's retention keeps worker-side mirrors — but the
lifecycles meet here, and [KEP-693's lifecycle section][kep-693-lifecycle]
already describes the cascade. This KEP neither implements nor depends on
#13847, and no #16237 API decision is required for it.

Mirror owners on a worker cluster are excluded from this policy. MultiKueue
labels the remote controller object it creates with
`kueue.x-k8s.io/multikueue-origin`, and an owner carrying that label is never
stamped, so a worker-side `jobs.afterFinished` cannot remove it. The manager
cluster is the source of truth for the job's lifecycle: deleting a mirror before
its terminal status has synchronized back can cause the completed job to be
dispatched again, which is why
`MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster` already
clears `ttlSecondsAfterFinished` on remote Jobs. Retention of mirror owners is
MultiKueue's concern and is left to #13847.

[kep-693-lifecycle]: https://github.com/kubernetes-sigs/kueue/blob/4d48a900359aff658bfa3e29430229fdd9dc9d25/keps/693-multikueue/README.md#lifecycle

### Goals

- Support opt-in deletion of a Job (or other Kueue-integration-managed owner)
  after its Workload has been finished for a configurable duration.
- Reuse the existing `objectRetentionPolicies` API surface and the two-phase
  evaluate-then-delete-or-requeue behavior established by KEP-1618, rather
  than introducing a parallel mechanism.
- Maintain backward compatibility: the feature must be explicitly enabled and
  configured, matching KEP-1618's own default-off behavior.

### Non-Goals

- Changing or replacing the existing `WorkloadRetentionPolicy` behavior for
  Workload objects themselves.
- Providing per-owner-type (Job vs. JobSet vs. ...) retention configuration in
  the initial version; this KEP proposes a single, integration-agnostic
  retention duration that applies to any Kueue-managed owner.
- Collecting owners whose Workload no longer exists. The retention clock
  starts from the annotation, which `recordFinishedAt` writes on the paths
  that observe a Workload finished with `Succeeded` or `Failed`. An owner
  whose Workload has already been deleted — under `workloads.afterFinished`,
  or by a user — has no path to a stamp and is never evaluated.

  This is narrower than "owners that finished before the feature was enabled."
  A Workload that finished earlier but still exists is reconciled on startup
  like any other, reaches the `IsFinished(wl)` branch in
  `reconcileFinishedWorkload`, and is stamped with its original
  `WorkloadFinished.LastTransitionTime`.

  Backfilling the rest is not proposed. It would require knowing when each
  owner finished, and `GenericJob` exposes only
  `Finished(ctx context.Context) (message string, success, finished bool)` —
  whether, not when. Deriving the timestamp would mean either adding a
  completion-time method to `GenericJob` and implementing it across every
  integration, or reading each job type's own status from generic code. Both
  couple the framework to per-type details it deliberately abstracts.

- Collecting an owner whose prebuilt Workload finished as `OutOfSync` before
  the job itself completed. `ensurePrebuiltWorkloadInSync` marks the Workload
  finished with `WorkloadFinishedReasonOutOfSync` and reports it out of sync,
  so `ensureOneWorkload` returns no Workload; `handleJobWithNoWorkload` then
  stops the job with `StopReasonNoMatchingWorkload` rather than creating a
  replacement. The completion path is reached with no Workload and no finish
  timestamp to stamp. Deriving one would require the per-type completion time
  that `GenericJob` does not expose, as above.

## Proposal

Add a new field, `Jobs`, to `ObjectRetentionPolicies`, sibling to the existing
`Workloads` field, following the same `*metav1.Duration`-based shape already
established for `WorkloadRetentionPolicy.AfterFinished`.

### User Stories

#### Story 1 - Retention for finished owners on a MultiKueue manager

As a Kueue administrator running RayJobs through MultiKueue, finished
RayJobs stay in the manager cluster indefinitely: KubeRay skips objects it
does not manage, so ttlSecondsAfterFinished on the manager copy is inert. 
I want the manager-side owner removed a configurable period after it finishes.

#### Story 2 - A uniform ceiling an administrator can enforce

As a Kueue administrator, I want a single cluster-wide guarantee that finished
job owners are reclaimed, without depending on each submitter setting a TTL
field or on each integration implementing one. AppWrapper is the clearest case —
its success TTL reclaims the wrapped components but never the AppWrapper object
— but the requirement is uniform rather than per-type: one policy, enforced by
the operator, across every integration in scope (see
[Supported integrations](#supported-integrations)).

### Notes/Constraints/Caveats

The central design challenge for this KEP, not present in KEP-1618's
Workload-only scope, is an ordering problem: administrators will typically
want `jobs.afterFinished` to be *longer* than `workloads.afterFinished` —
keeping the user-facing Job around for inspection and history longer than
Kueue's own internal bookkeeping object.

The existing owner-deleting mechanism this KEP extends,
`handleWorkloadAfterDeactivatedPolicy`, keys off the Workload's
`WorkloadEvicted` condition `LastTransitionTime` to decide when the *owner's*
retention timer has elapsed. It can do so because deactivation leaves the
Workload in place. A finished Workload does not: `workloads.afterFinished` is
evaluated by a different controller — the core Workload reconciler — which
deletes the Workload itself. If the Workload is gone by the time the owner's
longer retention window is evaluated, the timestamp the owner's timer depends
on is gone with it.

The proposed mitigation: when the job reconciler observes a finished Workload,
stamp the finish timestamp as an annotation directly on the owner object. The
owner's retention check then reads the annotation rather than depending on the
Workload's continued existence. This is new plumbing — no existing mechanism
in Kueue writes anything to the owner's metadata at Workload-finish time.

The stamp is best effort, and the two controllers are not ordered with respect
to each other. Both react to the same finish: the core reconciler to delete
the Workload once `workloads.afterFinished` elapses, the job reconciler to
stamp the owner. With `workloads.afterFinished` at or near zero, the Workload
may be deleted before the job reconciler observes the finish, in which case no
stamp is written and the owner is never collected by this policy — it is left
in place, exactly as it would be with the feature disabled. The job reconciler
may equally reach it first. The frequency of either outcome is unspecified and
depends on controller wake-up order, so administrators who want owner retention
to be dependable should leave `workloads.afterFinished` unset or give it enough
margin for the finish to be observed.

An alternative considered and rejected: simply require
`jobs.afterFinished <= workloads.afterFinished` as a validated configuration
constraint, avoiding the need for the stamping mechanism entirely. This was
rejected as too restrictive for the common case administrators actually want
(see [Alternatives](#alternatives)).

### Risks and Mitigations

- **R**: In clusters with a large number of annotated finished owners,
  evaluating them against the retention policy during Kueue's initial
  reconciliation pass could be slow. The exposure is smaller than KEP-1618's,
  since only owners annotated since enablement are evaluated rather than every
  finished object in the cluster.
  **M**: Same approach as KEP-1618: no dedicated fix here; administrators can
  limit client QPS/burst while the feature is enabled.
- **R**: Deleting a Job (unlike deleting a Workload, which is an internal
  Kueue bookkeeping object) is a more consequential, user-visible operation
  — it can cascade-delete Pods and other objects the user may still want to
  inspect.
  **M**: The feature is opt-in and defaults to disabled, matching KEP-1618.
  `ObjectRetentionPolicies` is GA and has no feature gate of its own, so a
  dedicated gate (`JobOwnerRetentionPolicy`) is proposed for this higher blast
  radius.
- **R**: Because retention applies retroactively, enabling the feature in a
  cluster with a backlog of finished Jobs makes all of them eligible for
  deletion at once.
  **M**: The feature is opt-in, defaults to disabled, and sits behind its own
  feature gate, so enabling it is a deliberate act on a cluster whose state
  the administrator can inspect beforehand. Deletions are issued from the
  normal reconcile path rather than as a single batch, and the per-kind
  reconcile concurrency is already operator-configurable through the manager's
  `GroupKindConcurrency`; no additional rate limiting is proposed. The same
  retroactivity applies to `workloads.afterFinished` today. Administrators
  should choose `jobs.afterFinished` knowing it is evaluated against each
  owner's original finish time, not against the time the feature was enabled.
- **R**: The finish timestamp is an annotation on the owner, which is a
  user-editable object — `job-editor-role` grants patch on `batch/jobs`. A
  user could set a past timestamp to have a running Job collected, or a future
  one to keep a finished Job past its retention period.
  **M**: While the Workload exists it is the authority on when the work
  finished, so Kueue writes the Workload's finish time over any annotation that
  disagrees with it rather than leaving a tampered value in place. A stamp is
  also ignored at read time while the Workload is present and unfinished, and a
  timestamp in the future is ignored. Once the Workload is gone the stamp can no
  longer be repaired, so from that point a user can delay or hasten collection —
  bounded to their own Jobs, which they can already delete outright.


## Design Details

### API
```go
// ObjectRetentionPolicies holds retention settings for different object types.
type ObjectRetentionPolicies struct {
    // Workloads configures retention for Workloads.
    // A nil value disables automatic deletion of Workloads.
    // +optional
    Workloads *WorkloadRetentionPolicy `json:"workloads,omitempty"`

    // Jobs configures retention for the Job-like objects (e.g. batch/Job,
    // JobSet) that own Kueue-managed Workloads.
    // A nil value disables automatic deletion of Job owners.
    // +optional
    Jobs *JobRetentionPolicy `json:"jobs,omitempty"`
}

// JobRetentionPolicy defines the policy for when a Job owner should be
// deleted after its Workload has finished.
type JobRetentionPolicy struct {
    // AfterFinished is the duration to wait after the owning Workload
    // finishes before deleting the Job.
    // A duration of 0 will delete immediately.
    // A nil value disables automatic deletion.
    // Represented using metav1.Duration (e.g. "10m", "1h30m").
    // +optional
    AfterFinished *metav1.Duration `json:"afterFinished,omitempty"`
}
```
When the `JobOwnerRetentionPolicy` feature gate is disabled, `jobs.afterFinished`
is ignored rather than rejected. Config validation checks only that the duration
is non-negative, mirroring `validateObjectRetentionPolicies`
(`pkg/config/validation.go`), which does not consult its own gate either. This
keeps a config valid across enabling and disabling the gate, and avoids making
the feature gate a breaking change for anyone who sets the field ahead of
enabling it.

### Validation

`jobs.afterFinished` must be non-negative. Validation mirrors
`validateObjectRetentionPolicies`, which performs no gate check, so when
`JobOwnerRetentionPolicy` is disabled the field is accepted and ignored rather
than rejected. That keeps a config valid across enabling and disabling the gate.

While the gate is disabled, owners already carrying the annotation are neither
evaluated nor deleted and their annotations are left untouched, so turning the
gate off is non-destructive and turning it back on resumes from the original
finish times.

The `kueue.x-k8s.io/workload-finished-at` annotation is not validated on write,
since Kueue writes it itself. While the Workload exists it is the authority:
Kueue writes its finish time over any annotation whose value differs, and the
evaluator uses the Workload's own finish time rather than the annotation, so a
tampered value has no effect while the Workload is present. Once the Workload is
gone the annotation is all that remains, and it is used only if the owner itself
reports finished; a value that is empty, unparseable or in the future is ignored
— the evaluator logs at V(2) and the owner is not collected. No condition, event
or metric is exposed for this; it indicates a hand-edited annotation rather than
a Kueue failure.

### RBAC

This feature requires no new RBAC. Stamping needs `patch` and collection needs
`delete` on the owner type, and every integration in scope already declares
`get;list;watch;update;patch;delete` on its own — audited against the
kubebuilder markers in `pkg/controller/jobs/`: `batch/jobs`,
`jobset.x-k8s.io/jobsets`, `ray.io/rayjobs`, `workload.codeflare.dev/appwrappers`,
`kubeflow.org/mpijobs`, `tfjobs`, `pytorchjobs`, `paddlejobs`, `xgboostjobs`,
`jaxjobs`, `sparkoperator.k8s.io/sparkapplications` and
`trainer.kubeflow.org/trainjobs`.

That `batch/jobs` already carries both verbs is unsurprising:
`handleWorkloadAfterDeactivatedPolicy` already deletes owners on the
deactivation path.

`apps/statefulsets` is declared `get;list;watch` only, consistent with
StatefulSet not being suspendable — Kueue gates its pods rather than mutating
the StatefulSet. No expansion is proposed, because StatefulSet is out of scope
(see [Supported integrations](#supported-integrations)).

#### Supported integrations

An owner is eligible for this policy only if it is reconciled through
`ReconcileGenericJob`, its `GenericJob.Finished` can report a terminal state,
and it is the sole controller owner of its Workload. On that basis the initial
scope is `batch/Job`, JobSet, RayJob, AppWrapper, MPIJob, SparkApplication,
TrainJob, and the Kubeflow training types.

Excluded, and why:

- RayCluster and RayService never report a terminal state — both return
  `finished=false` unconditionally, since neither is a batch job — so no
  retention clock is ever started for them.
- StatefulSet and LeaderWorkerSet have their own reconcilers, implement no
  `Finished`, and never reach `ReconcileGenericJob`. The policy cannot act on
  them.
- Plain Pods are out of scope in this version. A Pod reached through the pod
  integration may be standalone, a member of a pod group, a replica whose
  lifecycle a parent controller drives, or a framework-managed executor, and
  the available signals do not separate those cleanly:
  `kueue.x-k8s.io/pod-suspending-parent` is a user-set opt-in carrying a
  free-form value — the Spark plain-Pod guide has executors set it to
  `spark-driver` — and a Deployment replica queued through its own pod template
  carries a queue label with no such annotation. `recordFinishedAt` therefore
  skips Pods outright. Pod groups would be skipped in any case, since the pod
  reconciler attaches an owner reference per member rather than a controller
  reference, so no single object's deletion reclaims the group. Supporting Pods
  would need an eligibility signal the pod integration does not expose today.

Supporting the excluded cases would need a completion signal and a group-level
owner that the jobframework does not have today; that is out of scope here.

### Behavior

1. When a Workload's `WorkloadFinished` condition is set with reason
   `Succeeded` or `Failed`, Kueue stamps the finish timestamp as an annotation
   on the owner object, writing it whenever the annotation is absent or holds a
   different value. The condition's `LastTransitionTime` is stable, so repeated
   reconciles converge on the same value rather than moving the timestamp
   forward. The stamp is written at the two points in the reconcile where a
   finished Workload has just been observed: when the Workload the job already
   owns is found finished, and when the job itself reports finished.

   It is not written inside `finalizeJob`, despite that being reached from
   both. `finalizeJob` has two further callers where stamping would be wrong
   or impossible: `finalize`, the object-deletion cleanup path, which has no
   Workload in scope, and `handleWorkloadAfterDeactivatedPolicy`, which calls
   it after the owner has already been deleted.

   The annotation key is `kueue.x-k8s.io/workload-finished-at`, holding the
   value of `WorkloadFinished.LastTransitionTime` in RFC3339 as serialized by
   `metav1.Time`.

   The stamp is skipped when the owner has a `DeletionTimestamp` — retention
   is moot for an object already being deleted, and patching its metadata may
   fail.

   The reason check is required rather than incidental. The finished-Workload
   branch fires for every finish reason — including several that do not mean the
   job ended:

   - `kueue.WorkloadSliceReplaced` — `normalizeActiveSlices` finishes a
     replaced slice to release quota it still holds, while the job
     continues on the surviving slice.
   - `kueue.WorkloadFinishedReasonOutOfSync` — set by
     `normalizeActiveSlices` and by `ensurePrebuiltWorkloadInSync`.
   - `FailedToStartFinishedReason` — the job never started.
   - `kueue.WorkloadFinishedReasonOwnerNotFound` — the owner is already
     gone.

   That branch is also how the motivating MultiKueue case arrives:
   `pkg/controller/admissionchecks/multikueue/workload.go` finishes the
   manager-side Workload directly, propagating the remote reason verbatim,
   and the job reconciler's `For(...).Owns(&kueue.Workload{})` watch maps
   that status write back to the owning job. No MultiKueue-specific
   handling is needed.

   The stamp is the Workload's own finish time, so repeated reconciles converge
   on the same value rather than moving the timestamp forward.

   On enablement, owners whose Workloads finished earlier are stamped with their
   original finish timestamp, not with the time of enablement. Retention therefore
   applies retroactively: an owner whose `jobs.afterFinished` has already elapsed
   becomes eligible for deletion on the first reconcile after the feature is
   enabled. This matches `workloads.afterFinished`, which behaves the same way.   

   These later-reconcile behaviours — stamping on enablement, retrying after a
   failed write, and the repair described under [Validation](#validation) — all
   depend on a subsequent reconcile observing the finished Workload. For a job
   with workload slicing enabled that does not happen: `ensureOneWorkload` takes
   the slice path, and the slice lookup lists only unfinished Workloads and
   returns none once the final slice has finished, so later reconciles see no
   Workload at all. Such a job is stamped by the reconcile that performs the
   finish and not afterwards. Finding the finished final slice would need a
   lookup the slicing package deliberately does not provide, so this is a stated
   limitation rather than a gap closed here.

2. During Kueue's reconciliation loop, an owner is evaluated against
   `jobs.afterFinished` using the finish time the Workload reports while it
   still exists, and the annotation only once the Workload is gone:

   - Workload present and finished with `Succeeded` or `Failed`: the evaluator
     uses the `WorkloadFinished` condition's `LastTransitionTime` and ignores
     the annotation.
   - Workload present and finished for any other reason, or not finished: the
     owner is not evaluated.
   - Workload absent and the owner itself reports finished: the evaluator uses
     the annotation, ignoring a value that is empty, unparseable or in the
     future.
   - Workload absent and the owner not finished: the owner is not evaluated.

   If the retention period has elapsed, Kueue deletes the owner and, once the
   API accepts the delete, records an event on it (the deletion cascades to its
   dependent objects via normal Kubernetes garbage collection); otherwise it is
   requeued for reconciliation once the remaining duration has passed, mirroring
   the evaluate-then-delete-or-requeue pattern KEP-1618 established for
   Workloads. The event uses the same `ReasonDeleted` reason as the deactivation
   retention path — which emits `Deleted job: deactivation retention period
   expired` — with a message naming this policy instead, so a user can tell from
   `kubectl describe` why the owner disappeared.
3. During Kueue's initial reconciliation loop, owners are evaluated the same
   way. An owner whose Workload is gone and that carries no annotation is
   skipped, including one whose Workload was deleted before it could be
   stamped; see [Non-Goals](#non-goals).
4. `Finish` patches the Workload's status and the stamp is a separate write
   to a different object, so the two cannot be atomic. If the stamp write
   fails, the Workload is Finished and the owner unstamped.

   The stamp is retried whenever a subsequent event on the Workload or its job
   brings the reconciler back to `recordFinishedAt`, but this is not guaranteed:
   a finished Workload is quiet, so a single failed write followed by no further
   events leaves the owner unstamped until the Workload is deleted under
   `workloads.afterFinished`, after which there is no timestamp left to stamp
   from. For slicing-enabled jobs no retry happens at all, as described in
   item 1.

   This is accepted as best-effort rather than mitigated. The consequence is
   that the owner is never collected — the behavior today, not a regression —
   and the alternative, making Workload deletion wait on the stamp, would
   couple the Workload retention controller in `pkg/controller/core` to the
   jobframework reconciler.
5. Owner deletion uses `client.Preconditions{UID: ...}` so that a same-named
   owner recreated between the fetch and the delete is not deleted by
   mistake. Note the existing deactivation path does not do this today:
   `handleWorkloadAfterDeactivatedPolicy` calls `r.client.Delete` with only
   a propagation policy. Applying the precondition to both paths is
   proposed, but can be split into a separate change if preferred.

6. No integration or namespace filtering is applied in the retention path
   itself. `ReconcileGenericJob` enforces `managedJobsNamespaceSelector`
   and returns early for namespaces not opted in before any retention logic
   runs, and the reconciler is only registered for enabled integrations, so
   owner deletion applies only to jobs Kueue already manages. Behavior is
   unchanged when retention is unset: the path returns early when the new
   field is nil, mirroring `shouldHandleDeletionOfDeactivatedWorkload`.

7. An owner is skipped — not stamped, and so never evaluated against
   `jobs.afterFinished` — if it is a Pod, if it carries the
   `kueue.x-k8s.io/multikueue-origin` label, or if it is not the controller
   owner of its Workload. See
   [Supported integrations](#supported-integrations) and
   [Interactions with KEP-693](#interactions-with-kep-693).




### Test Plan

[X] I understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes
necessary to implement this enhancement.


#### Unit Tests

- `recordFinishedAt`: stamps for `Succeeded` and `Failed`, does not stamp for
  `WorkloadSliceReplaced`, rewrites a stamp that disagrees with the Workload
  and leaves an agreeing one unchanged, does not stamp an owner carrying
  `kueue.x-k8s.io/multikueue-origin`, does not stamp an owner that is not the
  controller of its Workload, and does not stamp a Pod.
- `handleOwnerAfterFinishedPolicy`: deletes once the period has elapsed,
  requeues with the remaining duration while it has not, does nothing without
  a stamp or without retention configured, and does nothing when the feature
  gate is disabled.
- Tampering: ignores a stamp while the Workload is unfinished, and ignores a
  timestamp in the future.
- Stamp-write failure and concurrent owner deletion are covered here rather
  than at integration level: both need failure injection or a staged deletion
  race, which a fake client with `WithInterceptorFuncs` can do deterministically
  and a real API server cannot. The concurrent-deletion case also asserts that
  no event is recorded when the delete is rejected.
- Config validation: `jobs.afterFinished` must be non-negative, and validation
  runs even when `workloads` is unset.

#### Integration tests

- the stamp firing at Workload-finish time for `Succeeded`/`Failed`, and not
  firing for `WorkloadSliceReplaced` or `OutOfSync`
- an elastic job with multiple slices: one finishing as `WorkloadSliceReplaced`
  while another remains active, asserting no stamp appears until the surviving
  slice finishes as `Succeeded`
- an elastic job whose final slice has already finished: a later reconcile sees
  no Workload, so the owner is neither stamped nor collected
- the delete-first ordering: the Workload is deleted before the job's finish is
  observed, so the owner is never stamped and is never collected by this
  policy. The Job carries a prebuilt-workload label, so the missing-Workload
  path stops the Job rather than creating a replacement, and the Workload is
  removed explicitly rather than by a short `workloads.afterFinished` — the
  ordering is fixed by the test rather than by controller wake-up order
- a MultiKueue manager-side owner: the manager Workload is finished by remote
  propagation, the test waits until the owner's stamp is readable through the
  API, then deletes the Workload explicitly, and asserts the owner is still
  collected once `jobs.afterFinished` elapses. No `workloads.afterFinished` is
  configured, so the assertion does not depend on controller scheduling
- default-disabled backward-compatible behavior

#### e2e tests

- A Job admitted through a ClusterQueue runs to completion, and once
  `jobs.afterFinished` elapses both the Job and the Pods it created are gone.
  Integration tests cannot cover this: envtest runs no controller-manager, so
  deleting a Job never exercises the garbage collector's cascade to its Pods —
  the user-visible consequence this feature's own gate exists to contain.

### Graduation Criteria

**Alpha (v0.22):**
- Feature gate `JobOwnerRetentionPolicy` disabled by default.
- Unit, integration, and e2e tests as described in the Test Plan, including both
  stamp-first and delete-first orderings.
- An event recorded on the owner when the policy deletes it.
- Documentation of the interaction with `workloads.afterFinished`.

**Beta (TBD):**
- Feature gate enabled by default.
- Address feedback from Alpha usage.
- Decide whether Plain Pods can be supported, which needs an eligibility
  signal the pod integration does not expose today.
- Decide whether documenting the stamp's unreliability under a very short
  `workloads.afterFinished` is sufficient, or whether a stronger ordering
  mechanism is warranted.
- Revisit per-owner-type retention durations if the single integration-agnostic
  duration proves too coarse.

**GA:**
- Feature gate locked to true.

## Implementation History

- Issue filed: [#14672](https://github.com/kubernetes-sigs/kueue/issues/14672)

## Drawbacks

Same drawback noted in KEP-1618 applies here, amplified by the higher blast
radius of deleting user-visible Job objects rather than internal Workload
bookkeeping objects: garbage collection behavior can be surprising to users
not expecting it, even when explicitly opted in.

## Alternatives

- Require `jobs.afterFinished <= workloads.afterFinished` as a validated
  configuration constraint, avoiding the need for the annotation-stamping
  mechanism. Rejected: this forces an artificial floor on how long Workload
  objects must be retained purely to serve the owner's retention window,
  which is backwards from what most administrators actually want (a long Job
  retention with a much shorter, near-immediate Workload cleanup).
- Leave Job-owner cleanup entirely to external tooling / users, as is the
  status quo today. Rejected per the motivating issue and the precedent
  KEP-1618 already set for exactly this class of problem at the Workload
  level.