# F. Controllers and API calls

### MR-F1 Send fewer API requests

Patch only when the computed object differs, combine independent changes to one part of
an object (`spec` or `status`) in one request, and decide inside loops but patch once after them. Select objects with a
field index or label selector in place of listing a namespace and filtering in Go. Pass
down an object the caller already fetched. Keep separate requests where the order
matters: `Job.Stop` suspends the Job, clears `status.startTime`, and only then restores
the scheduling directives.

### MR-F2 Clean up in-memory state, and copy shared objects only to change them

Clean caches, trackers and metric series on every delete or finish path, from one
helper, with a test that fails on a leak. Report a metric series again when its object
is recreated or resumed, and update it on every return path. Deep-copy an object from
the informer cache or a shared snapshot before you change it; an object you only read
or compare needs no copy.

### MR-F3 Survive restarts and leader changes

After a restart every object arrives as `Create`, so handle `Create` like an update of
existing state, and rebuild caches from status. Know whether a new controller runs only
on the leader, and test restarts with `fwk.StopManager`/`fwk.StartManager`.

### MR-F4 Event handlers filter; Reconcile does the work and retries

Keep `Create`/`Update`/`Delete` handlers to cheap checks and enqueueing. Do API calls
and heavy work in `Reconcile`, and return transient errors so the workqueue backoff
applies, in place of a fixed `RequeueAfter`.

### MR-F5 Webhooks stay fast and handle UPDATE

Send no API requests from webhooks or from functions they call (`PodSets()`); put
writes in the reconciler, where they are retried. Check defaulting and validation on
UPDATE as well as CREATE (running objects, objects from before the upgrade, the default
LocalQueue), and test it.

### MR-F6 Handle pod groups in jobframework changes

A change to `jobframework` or a pod-based integration that reaches pod groups must also
work for a `ComposableJob` (Pod groups, including those created for StatefulSet and
LeaderWorkerSet): check every member with `ForEach`, not `Items[0]`, remember that group
Workloads carry plain owner references on all members (`EnsureWorkloadOwnedByAllMembers`),
not a controller reference, and add a pod-group test case. Don't add a required method
to `ComposableJob`: it breaks out-of-tree implementations.

### MR-F7 Keep queue-manager and cache locks short, and never drop the only trigger

Under the queue manager or cache lock, don't block on a channel, list from the API or a
cache, or read state the scheduler changes concurrently. Collect what you need under the
lock, release it, then send. Never drop an event that is the only trigger for a
reconcile.
