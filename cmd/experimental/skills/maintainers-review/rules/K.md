# K. Kueue invariants and scope

These are the invariants behind most blocking design feedback. Check them first for
scheduler, cache, controller and KEP changes.

### MR-K1 Charge quota exactly, or refuse the Workload

Pods never run beyond the admitted quota, and no path (scale-down, slice replacement,
re-creation, LocalQueue or ClusterQueue add and delete) counts or subtracts usage twice.
Read admitted usage from `status.admission`, not from the current spec or config. Where
Kueue can't know what a Workload will consume (a DRA selector, alternatives with
different counts, an unmapped device class), reject or hold it in place of approximating.
An admin may opt a resource out on purpose; a silent hole is never fine.

### MR-K2 Write only what Kueue owns, with one writer per field

Don't set conditions on user Jobs (beyond Kueue's own documented Pod conditions), drop
other controllers' finalizers or fields, or delete a remote object without checking it
is yours (the MultiKueue origin). Give every field one writer: users or one dedicated
controller write `spec` (see MR-G4 for what goes into `status`). Patch shared objects in
strict mode, with `resourceVersion`, and let a conflict go back to the reconciler. Strict
is the default: a new loose patch (`WithLooseOnApply()`) needs a comment that says why
the path can't take a conflict, for example a latency-sensitive scheduler path. Don't flag
the existing loose call sites that the diff doesn't change.

### MR-K3 Release what Kueue holds, and give every waiting state an exit

For every finalizer, scheduling gate and quota reservation Kueue adds, show that it is
removed on every path: owner deleted or orphaned (`--cascade=orphan`), owner reference
lost, members in any order, a webhook rejecting Kueue's own update. For every state that
holds quota, parks a Workload or keeps Pods gated, name what gets it out: a watched event
that re-enqueues it, a timeout that starts on every path, or a recovery writer. If there
is none yet, name the gap and its tracking issue, and show the user why it waits.

### MR-K4 Assume no event order and no fresh cache

Kubernetes doesn't order events across types, and the informer cache lags the API. For
new state handling, walk the interleavings that can break it: a child before its parent,
the new slice admitted before the old one shows Finished, two controllers writing one
transition, a follower reconciling, a name reused by a re-created object. Give each
transition one owner, or make the step safe to repeat. A race is acceptable only when no
invariant breaks and the system heals itself.

### MR-K5 Persist the state you rely on

When a reconcile changes a condition or a derived value that later code or users rely
on, write it to the API in that path. Don't clear a condition only on the local copy, and
don't let a full-object update built from a mutated copy write derived values by
accident.

### MR-K6 Keep the scheduling-equivalence hash in step with its inputs

When a change adds an input to a scheduling decision, or changes one without touching
the spec, put it into the scheduling hash, or invalidate the hash on every path. Allow
equivalence skipping only for reasons known to be safe. A stale hash sends a Workload
back to inadmissible and keeps it there.

### MR-K7 Design against eviction and preemption storms

Show that a new trigger for eviction, preemption, requeue or quota change can't loop or
fire for many Workloads at once: under flaky cluster connections, while caches rebuild
(startup, upgrade, config change), or when admission can't succeed (admitted, evicted,
admitted again). Add hysteresis, act only on healthy inputs, or pause until the cache is
consistent.

### MR-K8 Prevent a bad state where it starts

Stop an invalid state at its source (mark the Workload inadmissible, keep it out of the
cache, don't produce the error) in place of admitting and then evicting it, deleting it
later, or silencing the error. Repairs downstream add races and hide the bug. A cheap
repair stays fine where the alternative is cache corruption.

### MR-K9 MultiKueue: design for the manager and the worker

The worker's Kueue acts on its own copy of the Workload (spec and annotations are
copied). Don't enforce worker-specific limits through fields copied onto the Workload,
keep quota-relevant configuration (for example device-class mappings) the same on the
manager and the workers, since both charge quota, and make the manager's admission check
message name the workers' reasons, unreachable workers included.

### MR-K10 Agree with kube-scheduler and Kubernetes semantics

Where Kueue predicts a placement or device decision, use the semantics of kube-scheduler
and the DRA allocator, and say where Kueue can't. Where Kueue mirrors a core mechanism
(Pod phases, taints, garbage collection, metrics), follow how core Kubernetes does it
unless Kueue's model needs something else. Otherwise Kueue admits Workloads that never
schedule, or rejects ones that would.

### MR-K11 Keep Kueue to queueing and quota

Before adding a mechanism, decide whether it belongs in Kueue, upstream, or the
integration's controller. Leave Pod failure handling, node placement, autoscaling and
generic admission policy to the Kubernetes components that own them. Consume upstream
objects in place of creating Kueue copies, track only the current shape of an external
Alpha API, and prefer an extension point (an AdmissionCheck, `AdmissionGatedBy`, a
sub-project under `cmd/experimental/`) when the feature can live outside core. Put it in
core when it can't, and the change stays contained.
