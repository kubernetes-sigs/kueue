# KEP-10: QueueSort Plugins

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Terminology](#terminology)
  - [User Stories](#user-stories)
    - [Story 1: Workloads with the same priority need a deadline order](#story-1-workloads-with-the-same-priority-need-a-deadline-order)
    - [Story 2: queue order depends on data outside the cluster](#story-2-queue-order-depends-on-data-outside-the-cluster)
    - [Story 3: reordering one team's queue must not raise its Workloads' priority in the cohort](#story-3-reordering-one-teams-queue-must-not-raise-its-workloads-priority-in-the-cohort)
  - [Deploying a policy plugin](#deploying-a-policy-plugin)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [A policy plugin sidecar runs with the permissions of kueue-controller-manager](#a-policy-plugin-sidecar-runs-with-the-permissions-of-kueue-controller-manager)
    - [Users who set Workload labels or annotations can move their Workloads up](#users-who-set-workload-labels-or-annotations-can-move-their-workloads-up)
    - [A slow or failing policy plugin delays admission](#a-slow-or-failing-policy-plugin-delays-admission)
    - [A policy plugin outage puts new Workloads behind all scored Workloads](#a-policy-plugin-outage-puts-new-workloads-behind-all-scored-workloads)
    - [Admins cannot see why a Workload has its position](#admins-cannot-see-why-a-workload-has-its-position)
    - [Restarting kueue-controller-manager re-scores pending Workloads with a QueueSort plugin](#restarting-kueue-controller-manager-re-scores-pending-workloads-with-a-queuesort-plugin)
    - [StrictFIFO blocking follows the QueueSort plugin order](#strictfifo-blocking-follows-the-queuesort-plugin-order)
- [Design Details](#design-details)
  - [Framework](#framework)
  - [Composed order](#composed-order)
  - [API](#api)
  - [Validation](#validation)
  - [Handling](#handling)
    - [Scoring and re-scoring](#scoring-and-re-scoring)
    - [Failures and fallback](#failures-and-fallback)
    - [Configuration errors and the feature gate](#configuration-errors-and-the-feature-gate)
  - [Deployment](#deployment)
  - [Interactions with other features](#interactions-with-other-features)
  - [Test Plan](#test-plan)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [GA](#ga)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [PriorityBoost with mode Base](#priorityboost-with-mode-base)
  - [CEL expressions on the ClusterQueue](#cel-expressions-on-the-clusterqueue)
  - [Compiled-in QueueSort plugins](#compiled-in-queuesort-plugins)
  - [HTTP webhook extenders](#http-webhook-extenders)
  - [New QueueingStrategy values](#new-queueingstrategy-values)
  - [A call per comparison](#a-call-per-comparison)
- [Future Work Ideas](#future-work-ideas)
<!-- /toc -->

## Summary

This KEP lets admins order pending Workloads in a ClusterQueue with an out-of-process QueueSort plugin.
It defines a framework (registration, selection, fallback and observability) that later extension points can reuse.

## Motivation

Kueue orders pending Workloads in a ClusterQueue by effective priority, then by queue-order timestamp.
The timestamp is the creation time, unless the Workload was evicted and requeued.
Some admins need another order, for example by a deadline or by a budget that lives outside the cluster.

Currently the only lever is priority.
Changing effective priority also changes the cohort cycle order and the Fair Sharing tie-break.
The preemption mode `Base` from ConfigurablePreemptions keeps preemption on base priority, but the cohort cycle and the Fair Sharing tie-break still read effective priority.
A team that wants a different order in its own ClusterQueue therefore also changes its outcome in the cohort.

### Goals

- A QueueSort plugin decides the order of pending Workloads inside one ClusterQueue.
- Kueue keeps admitting Workloads when the QueueSort plugin fails: Workloads without a key sort after keyed Workloads, in built-in order.

### Non-Goals

- Order across ClusterQueues or cohorts.
- Changes to preemption, flavor choice, or requeuing.
  Each is a later KEP behind its own feature gate.
- In-process QueueSort plugins.
  See Alternatives.
- A policy plugin call for each comparison.
  Kueue asks for one sort key per Workload.

## Proposal

Kueue asks a QueueSort plugin, over a local gRPC socket, for a sort key for each pending Workload.
Kueue compares the keys inside a ClusterQueue, lower key first.
The QueueSort plugin runs as a sidecar container of kueue-controller-manager, and the socket is shared through a volume.

### Terminology

- **Extension point**: a place where Kueue asks a policy plugin to decide something.
  This KEP defines one extension point, QueueSort.
- **Policy plugin**: a program that Kueue calls at an extension point to make a policy decision.
  This KEP defines only out-of-process policy plugins, called over gRPC.
  It is not a kube-scheduler framework plugin.
- **QueueSort plugin**: a policy plugin for the QueueSort extension point.
  It is not the kube-scheduler QueueSort plugin.
- **Kube-scheduler framework plugin**: a placement plugin of the kube-scheduler framework.
  Kueue runs it in-process through the scheduler library when `SchedulerLibraryIntegration` or `SchedulerLibraryDeepIntegration` is enabled.
- **Built-in order**: the order that Kueue uses without a QueueSort plugin.
  Kueue runs it behind the same internal interface as a QueueSort plugin.
- **Sort key**: a short list of integers that a QueueSort plugin returns for one Workload.
  The built-in order does not use it.
- **Keyed Workload**: a pending Workload that has a sort key.
- **Re-score**: Kueue asks the QueueSort plugin for a new sort key for a Workload.

### User Stories

#### Story 1: Workloads with the same priority need a deadline order

A batch team runs Workloads at the same priority.
Within a tier, the Workload with the earliest deadline should start first.
The admin deploys a QueueSort plugin named `deadline-sort` and selects it in the ClusterQueue:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: batch
spec:
  queueSort:
    plugin: deadline-sort
  # ... other fields are unchanged
```

Users set the tier and the deadline on each Workload:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: Workload
metadata:
  name: report-2026-12
  labels:
    example.com/tier: gold
  annotations:
    example.com/deadline: "2026-12-20T00:00:00Z"
```

The QueueSort plugin returns a key that sorts gold Workloads first and then by deadline.

#### Story 2: queue order depends on data outside the cluster

A cost service knows the remaining budget of each project.
With PriorityBoost, a controller must patch every pending Workload of a project when its budget changes.
With this KEP, the QueueSort plugin reads the budget and asks Kueue to re-score the affected Workloads.
The admin registers the policy plugin in the Kueue Configuration:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
policyPlugins:
  - name: budget-sort
    extensionPoint: QueueSort
    socket: /var/run/kueue-plugins/budget-sort.sock
    timeout: 1s
```

#### Story 3: reordering one team's queue must not raise its Workloads' priority in the cohort

Team A and team B share a cohort.
Team A wants a deadline order in its own queue.
The admin selects the QueueSort plugin only in the ClusterQueue of team A:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: team-a
spec:
  cohortName: shared
  queueSort:
    plugin: deadline-sort
```

The sort key reorders Workloads inside team A's ClusterQueue.
The cohort cycle compares the head of each ClusterQueue by effective priority, as today.
The QueueSort plugin changes which Workload is the head, not how a head is compared.
Unlike PriorityBoost, the QueueSort plugin cannot raise a Workload's priority in the cohort or in preemption.

### Deploying a policy plugin

The admin runs the policy plugin as a sidecar of kueue-controller-manager.
The sidecar and kueue-controller-manager share a socket directory through an `emptyDir` volume.
With the Helm chart, the values look like this:

```yaml
controllerManager:
  extraContainers:
    - name: deadline-sort
      image: example.com/deadline-sort:v1
      volumeMounts:
        - name: plugin-sockets
          mountPath: /var/run/kueue-plugins
  extraVolumes:
    - name: plugin-sockets
      emptyDir: {}
  manager:
    extraVolumeMounts:
      - name: plugin-sockets
        mountPath: /var/run/kueue-plugins
```

### Notes/Constraints/Caveats

- A sort key is compared only with sort keys of Workloads in the same ClusterQueue.
- A sort key replaces priority and the queue-order timestamp as the order inside the ClusterQueue.
  Those two only break ties.
  A QueueSort plugin that wants to respect priority encodes it in the key.
  The Workload in a `ScoreRequest` includes its priority.
- If replicas get different keys for the same Workload, the queue order and the visibility API differ between replicas.
- Every kueue-controller-manager replica keeps the pending queues and calls its own policy plugin sidecar.
  Every replica therefore needs the sidecar.

### Risks and Mitigations

#### A policy plugin sidecar runs with the permissions of kueue-controller-manager

The sidecar runs in the Pod of kueue-controller-manager and can read the service account token that is mounted into the Pod.
Kueue sends the Workload object, including its labels and annotations, to the policy plugin.
Mitigation: the documentation states that a policy plugin is trusted code of the installation, and the admin chooses its image.

#### Users who set Workload labels or annotations can move their Workloads up

A user who can write Workload labels or annotations can change the sort key that the QueueSort plugin returns.
Mitigation: the documentation lists the fields that the QueueSort plugin reads.
Admins can restrict these fields with a ValidatingAdmissionPolicy.

#### A slow or failing policy plugin delays admission

New Workloads in a ClusterQueue with `queueSort` wait for their first key, so a slow policy plugin delays them.
A failing QueueSort plugin also makes kueue-controller-manager retry calls.
A Workload with a cached key keeps it while the re-score is retried with backoff.
Mitigation: a timeout with a default of 1s and a maximum of 10s, a limit on concurrent calls per replica (`maxConcurrentCalls`), retries with backoff, and a fallback to unkeyed Workloads.

#### A policy plugin outage puts new Workloads behind all scored Workloads

While the QueueSort plugin fails, new Workloads in its ClusterQueues have no key and sort after all keyed Workloads, even those with a lower effective priority.
Among unkeyed Workloads the built-in order applies.
When the QueueSort plugin recovers, Kueue re-scores the Workloads and they move to their keyed position.
Mitigation: Kueue emits the `QueueSortPluginFailed` event and the failure metric, retries with backoff, and re-scores on recovery.
The position of unkeyed Workloads is reviewed in Beta, see Graduation Criteria.

#### Admins cannot see why a Workload has its position

The order depends on a key that the admin cannot read from the cluster.
Mitigation: the visibility API shows the position of each Workload, and kueue-controller-manager logs the key at verbosity 4.
Showing the key in the visibility API is future work.

#### Restarting kueue-controller-manager re-scores pending Workloads with a QueueSort plugin

After a restart, the restarted replica asks its own policy plugin sidecar for a key for every pending Workload in a ClusterQueue with `queueSort`.
Each replica scores all such Workloads, so the plugin load grows with the number of replicas.
Mitigation: the limit on concurrent calls (`maxConcurrentCalls`) bounds the load per replica, and Beta requires a performance test with 10,000 pending Workloads.

#### StrictFIFO blocking follows the QueueSort plugin order

With the StrictFIFO queueing strategy, the first Workload in the order blocks the queue.
The QueueSort plugin therefore decides which Workload blocks the queue.
Mitigation: the documentation explains this behavior.

## Design Details

### Framework

The framework has these parts that later extension points reuse: registration in the Configuration, selection per ClusterQueue, the built-in order behind the same internal interface, and fallback and observability.
Each later extension point chooses its own mechanism in its own KEP.

The Kueue Configuration lists each policy plugin with its name and extension point.
The out-of-process form, the only one in this KEP, also has a socket path and a timeout.
A ClusterQueue selects at most one policy plugin for each extension point.
The built-in order implements the same internal interface.
It compares the sticky preemptor, then effective priority, then queue-order timestamp, then UID.

For out-of-process policy plugins, the only kind in this KEP:

- The QueueSort extension point uses one gRPC service in a versioned proto package.
  This KEP defines the package `kueue.queuesort.v1alpha1` for QueueSort.
  The package name follows the proto naming rules, which do not allow hyphens.
- At startup, kueue-controller-manager dials each configured socket.
  It retries with backoff while a policy plugin is not up.
  It asks the policy plugin for its name and API version, and checks the API version.
- Each QueueSort plugin implements the standard gRPC health service (`grpc.health.v1`), which Kueue uses for readiness.

### Composed order

Pending Workloads in a ClusterQueue sort by these rules, in order:

1. Admission Fair Sharing LocalQueue usage, when the feature is enabled.
2. The sticky preemptor (a Workload with pending preemptions), under the BestEffortFIFO queueing strategy.
3. Keyed Workloads before unkeyed Workloads.
4. The sort key, element by element, lower first.
5. The built-in order: effective priority, queue-order timestamp, and UID.

Rule 3 keeps the order transitive when some Workloads have no key.
The visibility API sorts Workloads with the same composed order.

### API

Configuration (`config.kueue.x-k8s.io/v1beta2`) is not a CRD, so it uses only `+optional` and `+required` markers.

```go
// policyPlugins lists the out-of-process policy plugins that Kueue can call.
// Each entry requires the feature gate of its extension point.
// +optional
PolicyPlugins []PolicyPlugin `json:"policyPlugins,omitempty"`

// PolicyPlugin configures an out-of-process policy plugin.
type PolicyPlugin struct {
    // name identifies the policy plugin. A ClusterQueue refers to the plugin by this name.
    // +required
    Name string `json:"name"`
    // extensionPoint is the extension point that the policy plugin serves.
    // The only allowed value is QueueSort.
    // +required
    ExtensionPoint PolicyPluginExtensionPoint `json:"extensionPoint"`
    // socket is the absolute path of the Unix domain socket of the policy plugin.
    // Required for out-of-process policy plugins, the only kind in this KEP.
    // +required
    Socket string `json:"socket"`
    // timeout is the maximum time Kueue waits for one call. Defaults to 1s.
    // +optional
    Timeout *metav1.Duration `json:"timeout,omitempty"`
    // maxConcurrentCalls limits the concurrent calls from one replica to the policy plugin. Defaults to 16.
    // +optional
    MaxConcurrentCalls *int32 `json:"maxConcurrentCalls,omitempty"`
}

// PolicyPluginExtensionPoint is the name of an extension point.
type PolicyPluginExtensionPoint string

const (
    // QueueSort orders pending Workloads inside a ClusterQueue.
    QueueSortExtensionPoint PolicyPluginExtensionPoint = "QueueSort"
)
```

ClusterQueue (`kueue.x-k8s.io/v1beta2`) gets one optional field in `spec`:

```go
// queueSort selects the QueueSort plugin that orders pending Workloads in this ClusterQueue.
// When unset, Kueue uses the built-in order: effective priority, then queue-order timestamp.
// +optional
QueueSort *QueueSort `json:"queueSort,omitempty"`

// QueueSort selects a QueueSort plugin.
type QueueSort struct {
    // plugin is the name of a QueueSort plugin in the Kueue Configuration.
    // +required
    // +kubebuilder:validation:MaxLength=63
    Plugin string `json:"plugin"`
}
```

A struct leaves room for options per ClusterQueue without a new API version.

The QueueSort plugin protocol uses this proto service:

```proto
service QueueSort {
  rpc GetPluginInfo(GetPluginInfoRequest) returns (GetPluginInfoResponse);
  rpc Score(ScoreRequest) returns (ScoreResponse);
  rpc WatchRescore(WatchRescoreRequest) returns (stream RescoreEvent);
}

message GetPluginInfoRequest  {}
message GetPluginInfoResponse { string name = 1; string api_version = 2; }
message ScoreRequest  { string cluster_queue = 1; bytes workload = 2; } // JSON, kueue.x-k8s.io/v1beta2
message ScoreResponse { repeated int64 key = 1; }                       // 1 to 4 elements, lower sorts first
message WatchRescoreRequest {}
message RescoreEvent  { string cluster_queue = 1; repeated string workloads = 2; } // namespace/name
```

`cluster_queue` in `RescoreEvent` is required.
An empty `workloads` list re-scores all Workloads of that ClusterQueue.
`Score` must be idempotent and deterministic: the same input returns the same key.
On reconnect, after the stream or the connection is lost, Kueue re-scores all Workloads of the ClusterQueues that select the plugin, so a missed RescoreEvent is not lost.

The keys use integers only, so that no float rounding can change the order.

### Validation

With the QueueSortPlugins feature gate disabled:

- Configuration validation rejects a `policyPlugins` entry whose extension point's feature gate is disabled (for QueueSort, `QueueSortPlugins`).
- The ClusterQueue webhook rejects a `queueSort` field that is set, unless the old object has the same value.

With the gate enabled, Configuration:

- `name` is a DNS-1123 label and unique among the policy plugins.
- `extensionPoint` is `QueueSort`.
- `socket` is an absolute path of at most 107 bytes.
- `timeout` is greater than 0 and at most 10s.
- `maxConcurrentCalls`, when set, is between 1 and 256.
- The list has at most 8 policy plugins.

With the gate enabled, ClusterQueue:

- `queueSort.plugin` is a DNS-1123 label.
- The `queueSort` field is mutable, like `queueingStrategy`.

### Handling

#### Scoring and re-scoring

- **Pending call**: a Workload that has no cached key is held outside the pending queue and cannot be admitted until its first key arrives, its call fails, or the timeout passes.
  Held Workloads count in the ClusterQueue and LocalQueue pending counts.
  The visibility API lists them after all queued Workloads.
  This does not apply to a Workload that loses its key on a `queueSort` change.
  It enters the pending queue without a key at once and moves when it is re-scored, so a switch does not stall admission.
- **Successful call**: Kueue caches the key on the in-memory state of the Workload and places the Workload in the pending queue in the composed order.
- **Re-score triggers**: Kueue re-scores a Workload when it is created, when its spec, labels, annotations or effective priority change, when its ClusterQueue changes (through a LocalQueue `clusterQueue` or a Workload `queueName` change), or when a RescoreEvent names it.
  Status-only updates and requeues reuse the cached key.
  A re-score keeps the cached key until the new key arrives.
  If the re-score fails or times out, the cached key stays, and Kueue retries the re-score with backoff.
  The cached key is dropped when the Workload leaves a ClusterQueue or the ClusterQueue's `queueSort` changes.
- **ClusterQueue change**: when `queueSort` changes or is unset, Kueue drops all cached keys of the ClusterQueue, re-scores its Workloads with the new QueueSort plugin (none if unset), and rebuilds the pending queue.
  Until a new key arrives, a Workload is treated as having no cached key.
- **Calls run outside queue locks**: Kueue calls the policy plugin outside the locks of the pending queue, and applies the result as a separate update.

#### Failures and fallback

- **Timeout**: when the timeout passes, a Workload without a cached key enters the pending queue without a key.
- **Error or invalid key**: a Workload without a cached key enters the pending queue without a key, without waiting for the timeout.
  Kueue retries with backoff.
  A Workload with a cached key keeps it during the retries.
- **Failure event and metric**: Kueue emits one Warning event `QueueSortPluginFailed` on the Workload for each failure streak.
  Kueue increments `kueue_queue_sort_plugin_requests_total` with the labels `plugin` and `result`, where `result` is `success`, `timeout`, `error` or `invalid`.
  Kueue records each call in `kueue_queue_sort_plugin_request_duration_seconds`, labeled by `plugin`.

#### Configuration errors and the feature gate

- **Unknown policy plugin**: a `queueSort.plugin` name that is not in the Configuration sets the ClusterQueue to `Active=False` with reason `QueueSortPluginNotFound`.
  The configuration error is then visible, not silently ignored.
  The ClusterQueue does not admit new Workloads, as for other Active reasons.
  Workloads of such a ClusterQueue are not held and no call is made.
  They enter the pending queue without a key and sort in built-in order.
  A registered policy plugin that is unreachable does not use this reason; its Workloads fall back to unkeyed, see the bullets above.
  During a rolling upgrade, a ClusterQueue that names a policy plugin added in a new Configuration is `Active=False` until that Configuration is rolled out.
- **Feature gate turned off while the field is set**: the admin removes the QueueSort entries from `policyPlugins` and turns off the gate in the same kueue-controller-manager restart.
  Removing the entries alone, with the gate on, sets `Active=False` on ClusterQueues that use `queueSort`.
  With the gate off, Kueue uses the built-in order for every ClusterQueue, does not dial sockets, and ignores `queueSort` on existing ClusterQueues without setting `Active=False`.

### Deployment

Helm chart values are added for `controllerManager.extraContainers`, `controllerManager.extraVolumes` and `controllerManager.manager.extraVolumeMounts`.
Kustomize users add the sidecar and the volume with a patch of the kueue-controller-manager Deployment.
The example in [Deploying a policy plugin](#deploying-a-policy-plugin) shows the values.
The manager container runs with a read-only root file system, so the socket lives in the shared `emptyDir` volume.

### Interactions with other features

- **QueueingStrategy**: under StrictFIFO, the first Workload in the composed order blocks the queue.
  Under BestEffortFIFO, the sticky preemptor is still ranked before the sort key.
- **Scheduling equivalence hashing**: unchanged.
  Keys are cached per Workload and are not part of the equivalence hash.
- **Admission Fair Sharing**: its LocalQueue usage stays the first rule, and the sort key orders Workloads within each usage level.
- **PriorityBoost and ConfigurablePreemptions**: the boost changes effective priority, which feeds the built-in order, and changes the sort key only if the QueueSort plugin reads the boost.
  The preemption mode `Base` or `Boosted` does not change the queue order.
- **PrioritySortingWithinCohort, the cohort cycle and the Fair Sharing tie-break**: the comparison is unchanged, but the entry is the head Workload that the QueueSort plugin chose.
- **WaitForPodsReady requeuing timestamp**: it applies only to the built-in order.
- **Concurrent Admission**: each Variant is a separate Workload, so Kueue scores each Variant.
- **MultiKueue**: the manager cluster orders its own queues with its own Configuration.
  Worker clusters run their own Configuration, and the policy plugin runs there only if it is configured there.
- **Workload-Aware Scheduling (SchedulerLibraryIntegration and SchedulerLibraryDeepIntegration feature gates)**: unchanged.
  The QueueSort plugin chooses which Workload is the head of the ClusterQueue.
  Placement is still computed by Kueue TAS or, with `SchedulerLibraryDeepIntegration`, the scheduler library.
  Preemption victims are still chosen by Kueue.
- **Visibility on demand**: the API shows the position of each Workload in the composed order.
- **High availability**: see Notes.

### Test Plan

#### Unit tests

- The comparator composes the rules in order: Admission Fair Sharing, sticky preemptor, keyed Workloads, sort key, built-in order.
  The comparator is transitive over mixed keyed and unkeyed Workloads.
- The visibility sort yields the same order as the pending queue.
- Key validation rejects empty keys and keys with more than 4 elements.
- The gRPC client, tested against a fake QueueSort plugin on a temporary socket, covers timeout, error, invalid key, reconnect and the rescore stream.
- Configuration validation covers the rules in Validation, including the feature gate.
- The ClusterQueue validation covers the feature gate on and off.
- Helm chart rendering tests cover the sidecar and volume values.

#### Integration tests

Integration tests run with envtest in the scheduler suite.
`make test-integration` runs all single-cluster integration suites by default, including the scheduler suite.

- Admission follows the sort keys.
- A failing QueueSort plugin emits the event and the metric, and its Workloads enter the queue without a key.
- A RescoreEvent reorders the pending queue.
- With the gate off, `queueSort` is ignored.
  The webhook rejects a new `queueSort` while the gate is off, so the test sets `queueSort` with the gate on, then restarts the manager with the gate off.
- Under StrictFIFO, a Workload with a higher key blocks the queue.

#### e2e tests

Alpha has no e2e tests.
A sample QueueSort plugin image is built with the implementation, and Beta adds an e2e test that uses it.

### Graduation Criteria

#### Alpha

- The `QueueSortPlugins` feature gate is disabled by default.
- Only the QueueSort extension point is available.
- The documentation and a sample QueueSort plugin are published.

#### Beta

- The proto service moves from `v1alpha1` to `v1beta1` after review.
- An e2e test runs with the sample QueueSort plugin image.
- A scheduler performance test covers 10,000 pending Workloads.
- User feedback on the position of unkeyed Workloads and on the rescore stream is addressed.
- The team decides whether the visibility API shows the key.

#### GA

- The proto service is `v1`.
- All reported bugs are fixed.

## Implementation History

- 2026-12-11: KEP drafted.

## Drawbacks

- The Pod of kueue-controller-manager gets a new moving part, and a policy plugin failure affects admission.
- The proto API adds a compatibility burden for policy plugin authors.
- A policy plugin is a new trust boundary inside the Pod.

## Alternatives

### PriorityBoost with mode Base

A controller writes the order into the Workload priority boost and the preemption mode `Base` scopes preemption to base priority.
This does not work, because the cohort cycle and the Fair Sharing tie-break still read effective priority.
It also needs an API write for each change, and a single integer cannot express a deadline and a tier together.

### CEL expressions on the ClusterQueue

A CEL expression sorts Workloads without a policy plugin process.
It cannot read data outside the cluster, and it runs for each comparison.

### Compiled-in QueueSort plugins

When the scheduler library gates are enabled, Kueue runs kube-scheduler framework plugins in-process for placement.
These plugins run inside admission and preemption simulations, many per scheduling cycle, so they must run in-process.
A QueueSort plugin is different.
It encodes one site's own policy and may read data outside the cluster.
It scores each Workload once and caches the key, so it is not on the hot path.
Compiling it in would make each site build and maintain its own Kueue image just to change its queue order, which this KEP avoids.

### HTTP webhook extenders

A design like the kube-scheduler extenders calls a remote HTTP service.
It needs TLS, a network hop, and a call for each scheduling cycle.
A local socket in the same Pod avoids all three.

### New QueueingStrategy values

Each new order would need a new enum value and a KEP.
This does not give admins custom logic.

### A call per comparison

Kueue could call the QueueSort plugin for each comparison.
A sort then needs O(n log n) calls, and a policy plugin that is not transitive can break the heap.

## Future Work Ideas

- FlavorAssign, PreemptionSelect and Requeue extension points.
  Points on the admission and preemption simulation hot path may need an in-process form, for example built on the scheduler library.
- A built-in CEL QueueSort plugin.
- Batch scoring, so that one call returns keys for many Workloads.
- The key in the visibility API.
- An order across ClusterQueues.
