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
  - [Risks and Mitigations](#risks-and-mitigations)
    - [A QueueSort plugin sidecar runs with the permissions of kueue-controller-manager](#a-queuesort-plugin-sidecar-runs-with-the-permissions-of-kueue-controller-manager)
    - [Users who set Workload labels or annotations can move their Workloads up](#users-who-set-workload-labels-or-annotations-can-move-their-workloads-up)
    - [A slow or failing QueueSort plugin delays admission](#a-slow-or-failing-queuesort-plugin-delays-admission)
    - [A failing sidecar can take the Kueue webhooks offline](#a-failing-sidecar-can-take-the-kueue-webhooks-offline)
    - [A QueueSort plugin outage puts new Workloads behind scored Workloads](#a-queuesort-plugin-outage-puts-new-workloads-behind-scored-workloads)
    - [Admins cannot see why a Workload has its position](#admins-cannot-see-why-a-workload-has-its-position)
    - [Restarting kueue-controller-manager re-scores pending Workloads with a QueueSort plugin](#restarting-kueue-controller-manager-re-scores-pending-workloads-with-a-queuesort-plugin)
    - [StrictFIFO blocking follows the QueueSort plugin order](#strictfifo-blocking-follows-the-queuesort-plugin-order)
    - [A reordered head can change the ClusterQueue's standing in the cohort](#a-reordered-head-can-change-the-clusterqueues-standing-in-the-cohort)
    - [Selecting a QueueSort plugin before the Configuration is rolled out stops admission](#selecting-a-queuesort-plugin-before-the-configuration-is-rolled-out-stops-admission)
- [Design Details](#design-details)
  - [Plugin connection](#plugin-connection)
  - [Composed order](#composed-order)
  - [API](#api)
  - [Validation](#validation)
  - [Handling](#handling)
    - [Scoring and re-scoring](#scoring-and-re-scoring)
    - [Failures and fallback](#failures-and-fallback)
    - [Configuration errors and the feature gate](#configuration-errors-and-the-feature-gate)
  - [Deployment](#deployment)
  - [Upgrade and downgrade](#upgrade-and-downgrade)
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
  - [Built-in order for an unknown QueueSort plugin](#built-in-order-for-an-unknown-queuesort-plugin)
  - [Sort key on the Workload](#sort-key-on-the-workload)
- [Future Work Ideas](#future-work-ideas)
<!-- /toc -->

## Summary

This KEP lets admins order pending Workloads in a ClusterQueue with an out-of-process QueueSort plugin.

## Motivation

Kueue orders pending Workloads in a ClusterQueue by effective priority, then by queue-order timestamp.
The timestamp is the creation time, except after some evictions, for example by an admission check.
Some admins need another order, for example by a deadline or by a budget that lives outside the cluster.

Currently the only lever is priority.
Effective priority is also one of the rules that order the ClusterQueue heads in the cohort cycle, with and without Fair Sharing.
The preemption mode `Base` from ConfigurablePreemptions keeps preemption on base priority, but the cohort cycle still reads effective priority.
A team that wants a different order in its own ClusterQueue can therefore also change its outcome in the cohort.

### Goals

- A QueueSort plugin decides the order of pending Workloads inside one ClusterQueue.
- Kueue keeps admitting Workloads when calls to the QueueSort plugin fail.
  A sidecar failure that makes the Pod NotReady is a separate risk, see [Risks and Mitigations](#risks-and-mitigations).

### Non-Goals

- Order across ClusterQueues or cohorts.
- Changes to preemption, flavor choice, or requeuing.
  Each is a later KEP behind its own feature gate.
- In-process QueueSort plugins.
  See Alternatives.
- A QueueSort plugin call for each comparison.
  Kueue asks for one sort key per Workload.

## Proposal

Kueue asks a QueueSort plugin, over a local gRPC socket, for a sort key for each pending Workload.
Kueue compares the keys inside a ClusterQueue, lower key first.
The QueueSort plugin runs as a sidecar container of kueue-controller-manager, and the socket is shared through a volume.

### Terminology

- **QueueSort plugin**: an out-of-process program that Kueue calls over gRPC to get a sort key for each pending Workload.
  It is not the kube-scheduler QueueSort plugin.
- **Kube-scheduler framework plugin**: a placement plugin of the kube-scheduler framework.
  Kueue runs it in-process through the scheduler library when `SchedulerLibraryIntegration` or `SchedulerLibraryDeepIntegration` is enabled.
- **Built-in order**: the order that Kueue uses without a QueueSort plugin.
- **Sort key**: a short list of integers that a QueueSort plugin returns for one Workload.
  The built-in order does not use it.
- **Keyed Workload**: a pending Workload that has a sort key.
  An unkeyed Workload has none.
- **Held Workload**: a Workload that waits for its first sort key outside the pending queue, so it cannot be admitted yet.
- **Re-score**: Kueue asks the QueueSort plugin for a new sort key for a Workload.

### User Stories

The examples need the `QueueSortPlugins` feature gate, which is disabled by default.
Each QueueSort plugin must also be registered in the Kueue Configuration, as Story 2 shows.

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

The QueueSort plugin reads the tier and the deadline from each Workload:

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

Users who submit Jobs set the label and the annotation on the Job.
By default, Kueue does not copy them to the Workload, so the admin lists the keys in the Kueue Configuration:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
integrations:
  labelKeysToCopy:
    - example.com/tier
  annotationKeysToCopy:
    - example.com/deadline
```

Kueue copies them only when it creates the Workload.
A later change on the Job does not reach the QueueSort plugin; a change on the Workload does.

#### Story 2: queue order depends on data outside the cluster

A cost service knows the remaining budget of each project.
With PriorityBoost, a controller must patch every pending Workload of a project when its budget changes.
With this KEP, the QueueSort plugin reads the budget and asks Kueue to re-score the affected Workloads.
The order follows the budget with the delay described in [Scoring and re-scoring](#scoring-and-re-scoring).
The admin registers the QueueSort plugin in the Kueue Configuration:

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
queueSort:
  plugins:
    - name: budget-sort
      socket: /var/run/kueue-plugins/budget-sort.sock
      timeout: 1s
```

The admin then selects it in the ClusterQueue that the projects share:

```yaml
apiVersion: kueue.x-k8s.io/v1beta2
kind: ClusterQueue
metadata:
  name: projects
spec:
  queueSort:
    plugin: budget-sort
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

The sort key reorders Workloads inside team A's ClusterQueue, as [Composed order](#composed-order) describes.
The QueueSort plugin changes which Workload is the head, not how the cohort cycle compares the heads.
Unlike PriorityBoost, the QueueSort plugin cannot raise a Workload's priority in the cohort or in preemption.

### Risks and Mitigations

#### A QueueSort plugin sidecar runs with the permissions of kueue-controller-manager

The sidecar runs in the Pod of kueue-controller-manager and can read the service account token that is mounted into the Pod.
Kueue sends parts of each Workload to the QueueSort plugin, including labels, annotations, and Pod templates with any environment values in them.
In the Pod, only containers that mount the socket volume can reach or replace the socket.
Mitigation: the documentation states that a QueueSort plugin is trusted code of the installation, and that only kueue-controller-manager and the QueueSort plugin mount the socket volume.
The admin chooses the image of the QueueSort plugin.

#### Users who set Workload labels or annotations can move their Workloads up

A user who can write Workload labels or annotations can change the sort key that the QueueSort plugin returns.
The user can then delay the Workloads of other users in the same ClusterQueue.
Each change also triggers a re-score, so frequent changes make more work for kueue-controller-manager and the QueueSort plugin, and compete with new Workloads for free call slots.
Mitigation: the documentation lists the fields that the QueueSort plugin reads.
Admins can restrict these fields with a ValidatingAdmissionPolicy.
Kueue combines changes that arrive while a re-score waits into one call, gives a free call slot to Workloads without a key first, and limits the concurrent calls with `maxConcurrentCalls`.

#### A slow or failing QueueSort plugin delays admission

A new Workload in a ClusterQueue with `queueSort` is held until its first key arrives, so a slow QueueSort plugin delays it.
Mitigation: `timeout` limits the whole delay, however many Workloads wait for a key.
Re-scores and retries do not hold Workloads, and `maxConcurrentCalls` and backoff limit the extra work.

#### A failing sidecar can take the Kueue webhooks offline

A Pod is Ready only when all its containers are ready, including native sidecars.
When the sidecar crashes or fails a readiness, liveness or startup probe, the Pod of kueue-controller-manager becomes NotReady, and the webhook and visibility Services stop sending traffic to it.
If no other replica is Ready, for example with the default of one replica:

- The API server rejects the requests that the Kueue webhooks cover, including the creation of Jobs without a queue name.
- Admission stops in all ClusterQueues, also in those without `queueSort`, because a webhook also covers updates of the Workload status.
- The visibility API is unavailable.

The fallback in [Failures and fallback](#failures-and-fallback) does not help, because it covers only failed calls and connections.
Mitigation: the documentation tells admins and QueueSort plugin authors to:

- Run at least two replicas, so that the failure of one sidecar leaves a Ready replica.
  This does not help when all sidecars fail together, for example because of a bug in the QueueSort plugin.
- Not set a readiness probe on the sidecar, and not base a liveness or startup probe on the gRPC health status of the QueueSort plugin.
  Kueue already checks the gRPC health service of the QueueSort plugin, and treats a failing check as a failed connection.
- Return an error or report an unhealthy status when a dependency of the QueueSort plugin fails, instead of exiting.
- Remove the sidecar from the Deployment to recover.
  Kueue then treats the QueueSort plugin as unreachable and uses the fallback.

The isolation of the QueueSort plugin is reviewed in Beta, see [Graduation Criteria](#graduation-criteria).

#### A QueueSort plugin outage puts new Workloads behind scored Workloads

While the QueueSort plugin fails, new Workloads in its ClusterQueues have no key.
In [Composed order](#composed-order), they sort after keyed Workloads of the same effective priority.
Among unkeyed Workloads the built-in order applies.
When the QueueSort plugin recovers, Kueue re-scores the Workloads and they move to their keyed position.
Mitigation: Kueue emits the `QueueSortPluginFailed` event and the failure metric, retries with backoff, and re-scores on recovery.
The position of unkeyed Workloads is reviewed in Beta, see Graduation Criteria.

#### Admins cannot see why a Workload has its position

The order depends on a key that the admin cannot read from the cluster.
Mitigation: the visibility API shows the position of each Workload, and kueue-controller-manager logs the key at verbosity 4.
Showing the key in the visibility API is future work.

#### Restarting kueue-controller-manager re-scores pending Workloads with a QueueSort plugin

After a restart, the replica has no keys and scores every pending Workload in the ClusterQueues with `queueSort` again.
Workloads that get no key within `timeout` enter the pending queue without a key.
Until they are scored, Workloads may be admitted in built-in order instead of the QueueSort plugin order.
For example, 16 concurrent calls of 10ms each need about 6 seconds for 10,000 Workloads.
A failover to a replica that already runs does not have this effect, because each replica keeps its own keys.
A restart of the sidecar alone also scores all Workloads again, but keyed Workloads keep their cached keys in the meantime.
Many evictions at the same time have a similar effect, because each evicted Workload needs a new key.
Mitigation: a higher `maxConcurrentCalls` or `timeout` reduces the effect, and Beta requires a test of the time to score all Workloads after a restart.

#### StrictFIFO blocking follows the QueueSort plugin order

With the StrictFIFO queueing strategy, the first Workload in the order blocks the queue.
The QueueSort plugin therefore decides which Workload blocks the queue.
Mitigation: the documentation explains this behavior.

#### A reordered head can change the ClusterQueue's standing in the cohort

The cohort cycle compares only the head that the QueueSort plugin chose.
If that head borrows where the head in built-in order does not, the cycle can consider the ClusterQueue later.
Its Workloads can then lose cohort quota to other ClusterQueues.
If that head borrows less or has an earlier queue-order timestamp, the cycle can consider the ClusterQueue earlier.
Its Workloads can then win cohort quota from other ClusterQueues.
Users who can change the sort key, for example with a label, can cause both effects.
Mitigation: the documentation explains both effects, and admins can restrict the fields that the QueueSort plugin reads.
The sort key ranks after Admission Fair Sharing usage, the sticky preemptor and effective priority.
Among Workloads in the pending queue, the new head therefore has the same effective priority as the built-in head.
Other cohort ordering criteria can still rank it differently: borrowing, the queue-order timestamp, or the ClusterQueue's dominant resource share, which includes the head's usage.

#### Selecting a QueueSort plugin before the Configuration is rolled out stops admission

During a rolling upgrade, the leading replica can still run the old Configuration, without the new QueueSort plugin.
A ClusterQueue that already selects the QueueSort plugin is then `Active=False` and admits no new Workloads.
Mitigation: the documentation tells admins to roll out the Configuration before they select the QueueSort plugin, and to unselect it before they remove it from the Configuration.

## Design Details

### Plugin connection

The Kueue Configuration lists each QueueSort plugin with its name, socket path and timeout.
A ClusterQueue selects at most one QueueSort plugin.

- The QueueSort plugin uses one gRPC service in a versioned proto package.
  This KEP defines the package `kueue.queuesort.v1alpha1`.
  The package name follows the proto naming rules, which do not allow hyphens.
- At startup, kueue-controller-manager dials the configured socket.
  It retries with backoff while the QueueSort plugin is not up.
  It asks the QueueSort plugin for its name and API version, and checks that the name matches the Configuration and that the API version is supported.
- The QueueSort plugin implements the standard gRPC health service (`grpc.health.v1`), which Kueue uses only to decide whether to call the QueueSort plugin.
  Neither the health status nor the connection to the QueueSort plugin gates the startup or readiness of kueue-controller-manager.
  This protocol is stable, and the gRPC libraries for Go, Java, Python and C++ include an implementation.

### Composed order

Pending Workloads in a ClusterQueue sort by these rules, in order:

1. Admission Fair Sharing LocalQueue usage, when Admission Fair Sharing is enabled for the ClusterQueue.
2. The sticky preemptor (a Workload with pending preemptions or a pending migration), under the BestEffortFIFO queueing strategy.
3. Effective priority, higher first.
4. Keyed Workloads before unkeyed Workloads.
5. The sort key, in lexicographic order, lower first.
   A key that is a prefix of another key sorts before it.
6. The queue-order timestamp, then UID.

The keyed-before-unkeyed rule keeps the order transitive when some Workloads have no key.
The visibility API sorts queued Workloads with the same composed order.
The sort key orders only Workloads of the same effective priority, so the QueueSort plugin does not encode priority in the key.
The `ScoreRequest` includes the effective priority and the queue-order timestamp that the built-in order uses.

### API

Configuration (`config.kueue.x-k8s.io/v1beta2`) is not a CRD, so it uses only `+optional` and `+required` markers.

```go
// queueSort configures the QueueSort plugins that Kueue can call.
// Requires the QueueSortPlugins feature gate.
// +optional
QueueSort *QueueSortConfig `json:"queueSort,omitempty"`

// QueueSortConfig configures the QueueSort plugins.
type QueueSortConfig struct {
    // plugins lists the out-of-process QueueSort plugins that Kueue can call.
    // +optional
    Plugins []QueueSortPlugin `json:"plugins,omitempty"`
}

// QueueSortPlugin configures an out-of-process QueueSort plugin.
type QueueSortPlugin struct {
    // name identifies the QueueSort plugin. A ClusterQueue refers to the plugin by this name.
    // +required
    Name string `json:"name"`
    // socket is the absolute path of the Unix domain socket of the QueueSort plugin.
    // +required
    Socket string `json:"socket"`
    // timeout is the maximum time that Kueue holds a new Workload that waits for its first sort key.
    // It includes the wait for a connection and for a free call slot.
    // When it passes, the Workload enters the pending queue without a sort key.
    // It is also the maximum duration of one Score call. Defaults to 1s.
    // +optional
    Timeout *metav1.Duration `json:"timeout,omitempty"`
    // maxConcurrentCalls limits the concurrent Score calls from one replica to the QueueSort plugin. Defaults to 16.
    // The rescore stream does not count.
    // +optional
    MaxConcurrentCalls *int32 `json:"maxConcurrentCalls,omitempty"`
}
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
import "google/protobuf/timestamp.proto";

service QueueSort {
  rpc GetPluginInfo(GetPluginInfoRequest) returns (GetPluginInfoResponse);
  rpc Score(ScoreRequest) returns (ScoreResponse);
  rpc WatchRescore(WatchRescoreRequest) returns (stream RescoreEvent);
}

message GetPluginInfoRequest  {}
message GetPluginInfoResponse { string name = 1; string api_version = 2; }
message ScoreRequest  {
  string cluster_queue = 1;
  bytes workload = 2;            // JSON, kueue.x-k8s.io/v1beta2
  int64 effective_priority = 3;  // includes the boost when PriorityBoost is enabled
  google.protobuf.Timestamp queue_order_timestamp = 4;  // the timestamp that the built-in order uses
}
message ScoreResponse { repeated int64 key = 1; }                       // 1 to 4 elements, lower sorts first
message WatchRescoreRequest {}
message RescoreEvent  { string cluster_queue = 1; repeated string workloads = 2; } // namespace/name
```

`workload` in `ScoreRequest` contains only the name, namespace, UID, creation timestamp, labels, annotations and `spec`.
It has no status, because a status change does not trigger a re-score.
`queue_order_timestamp` carries the queue-order timestamp that the built-in order uses, so a QueueSort plugin can honor eviction-time order.
That timestamp also breaks ties between equal keys.
`cluster_queue` in `RescoreEvent` is required.
An empty `workloads` list re-scores all Workloads of that ClusterQueue.
Kueue ignores an event for a ClusterQueue that does not select the QueueSort plugin, and ignores names of Workloads that are not pending in that ClusterQueue.
`Score` must be idempotent and deterministic: the same request and the same plugin state return the same key.
When a change of the plugin state changes keys, for example a new budget, the QueueSort plugin must first apply the change and then send a RescoreEvent.
If it does not, the cached keys stay stale until the next trigger in [Scoring and re-scoring](#scoring-and-re-scoring).
On each connect, Kueue opens the `WatchRescore` stream before it sends any `Score` call.
The QueueSort plugin sends the response headers of the stream when it is ready to report every later state change.
If the headers do not arrive within `timeout`, the connection attempt fails.
When the headers arrive, Kueue scores all Workloads of the ClusterQueues that select the plugin, so a change during the lost connection is not missed.
A RescoreEvent that arrives during this scan is handled like any other, see [Scoring and re-scoring](#scoring-and-re-scoring).
When the stream is lost, Kueue treats the connection as lost.

The keys use integers only, so that no float rounding can change the order.

### Validation

With the QueueSortPlugins feature gate disabled:

- Configuration validation rejects a `queueSort` section when the `QueueSortPlugins` gate is disabled.
- The ClusterQueue webhook rejects a `queueSort` field that is set, unless the old object has the same value.

With the gate enabled, Configuration:

- `name` is a DNS-1123 label and unique among the QueueSort plugins.
- `socket` is an absolute path of at most 107 bytes.
- `timeout` is greater than 0 and at most 10s.
- `maxConcurrentCalls`, when set, is between 1 and 256.
- The list has at most 8 QueueSort plugins.

With the gate enabled, ClusterQueue:

- `queueSort.plugin` is a DNS-1123 label.
- The `queueSort` field is mutable, like `queueingStrategy`.

### Handling

#### Scoring and re-scoring

- **Held Workload**: in a ClusterQueue with `queueSort`, a Workload that enters without a cached key is held until its first key arrives, its call fails, or `timeout` passes.
  The clock starts when the Workload is held, and includes the wait for a connection and for a free call slot (see `maxConcurrentCalls`).
  Held Workloads count in the ClusterQueue and LocalQueue pending counts.
  A Workload that is requeued after a scheduling attempt is not held again.
  An evicted Workload is held like a new one, because its key was dropped when it got its quota reservation.
  If Kueue delays its requeue, for example until `requeueAt` after a PodsReady timeout, Kueue scores it during the delay, and the clock starts when the delay ends.
- **Successful call**: Kueue caches the key on the in-memory state of the Workload and places the Workload in the pending queue in the composed order.
- **Triggers**: Kueue scores a Workload when it is created and when its ClusterQueue changes (through a LocalQueue `clusterQueue` or a Workload `queueName` change).
  Kueue re-scores a Workload when its spec, labels, annotations or effective priority change, or when a RescoreEvent names it.
  Status-only updates and requeues reuse the cached key.
  Each Workload has at most one running call and one waiting call, and later triggers are combined into the waiting call.
  The cached key is dropped when the Workload gets a quota reservation or leaves a ClusterQueue, or when the ClusterQueue's `queueSort` changes.
- **Re-score**: a keyed Workload is not held, and keeps its cached key until the new key arrives.
  `timeout` then limits only the call itself, not the wait for a free call slot.
  Workloads without a key get a free call slot before re-scores.
  So that re-scores cannot wait forever, Kueue reserves a quarter of `maxConcurrentCalls` for them while re-scores wait, rounded down and at least one.
  When no re-score waits, Workloads without a key can use all call slots.
  With `maxConcurrentCalls: 1`, Kueue alternates between the two when both wait.
- **ClusterQueue change**: when `queueSort` changes or is unset, Kueue drops all cached keys of the ClusterQueue, rebuilds the pending queue, and scores its Workloads with the new QueueSort plugin (none if unset).
  These Workloads are not held, so a switch does not stall admission.
  They stay in the pending queue without a key until their new key arrives.
- **Applying a result**: calls do not block the pending queue, so a result can arrive late.
  Kueue discards a result if, after the call started, the Workload was deleted or one of the events that drop the cached key happened.
  This holds even if a new Workload has the same name, or if the ClusterQueue selects the same QueueSort plugin again.
  If the Workload or the plugin state changed during the call, Kueue still applies the result, and the waiting call then replaces it.
  Frequent changes therefore cannot keep a Workload without a key.
  A new key takes effect atomically: a sort that is already running, in the pending queue or for the visibility API, does not see it.
- **Eventual consistency**: ordering from data outside the cluster is advisory.
  Kueue orders by the cached key, and a re-score takes effect in a later scheduling cycle.

#### Failures and fallback

- **Hold timeout**: when `timeout` passes, a held Workload enters the pending queue without a key.
  Kueue keeps trying to score it, and a call that already runs continues.
- **Failed call**: a call fails when it takes longer than `timeout`, returns an error, or returns an invalid key.
  A Workload that is larger than the gRPC message limit of the QueueSort plugin gets an error.
  After a failed call, a held Workload enters the pending queue without a key at once, and a keyed Workload keeps its cached key.
  Kueue retries with exponential backoff, from 1 second up to 1 minute.
  It does not retry after an invalid key or a size error, because the same request would fail again: the Workload waits for the next trigger or a reconnect.
  Until then, a Workload without a key stays behind keyed Workloads of the same effective priority.
- **Failed connection**: Kueue makes no `Score` calls while it cannot connect to the QueueSort plugin, the rescore stream is not ready, the health check fails, or the name or API version does not match.
  New Workloads are held until `timeout` passes.
  Kueue retries the connection with the same backoff.
- **Failure event and metrics**: when a call or the connection fails, each replica emits a Warning event `QueueSortPluginFailed` on the ClusterQueue.
  Each replica emits it at most once every 5 minutes for each ClusterQueue, so a long outage stays visible without one event for each Workload.
  After an invalid key or a size error, each replica also emits a Warning event `QueueSortPluginFailed` with the error on the Workload, because Kueue does not retry the call.
  Each replica emits it at most once every 5 minutes for each Workload.
  kueue-controller-manager logs the Workload and the error of each failed call.
  Kueue increments `kueue_queue_sort_plugin_requests_total` with the labels `plugin` and `result`, where `result` is `success`, `timeout`, `error` or `invalid`.
  A failed connection attempt counts as `error`.
  Kueue counts each hold that ends by timeout in `kueue_queue_sort_plugin_hold_timeouts_total`, labeled by `cluster_queue`, so that admins can see when Workloads may be admitted without the QueueSort plugin order.
  Kueue records each call in `kueue_queue_sort_plugin_request_duration_seconds`, labeled by `plugin`.
  Like other Kueue metrics, all three also have the `replica_role` label.

#### Configuration errors and the feature gate

- **Unknown QueueSort plugin**: a `queueSort.plugin` name that is not in the Configuration sets the ClusterQueue to `Active=False` with reason `QueueSortPluginNotFound`.
  The ClusterQueue does not admit new Workloads, as for other inactive reasons.
  Workloads of such a ClusterQueue are not held and no call is made.
  They enter the pending queue without a key and sort in built-in order.
  A registered QueueSort plugin that is unreachable does not use this reason, see [Failures and fallback](#failures-and-fallback).
- **Feature gate turned off while the field is set**: the admin removes the `queueSort` section from the Configuration and turns off the gate in the same kueue-controller-manager restart.
  Removing the section alone, with the gate on, sets `Active=False` on ClusterQueues that use `queueSort`.
  With the gate off, Kueue uses the built-in order for every ClusterQueue, does not dial sockets, and ignores `queueSort` on existing ClusterQueues without setting `Active=False`.

The `Active` condition changes like this when the ClusterQueue has no other inactive reason:

```mermaid
stateDiagram-v2
    state "True / Ready" as ready
    state "False / QueueSortPluginNotFound" as notfound
    ready --> notfound: queueSort names a QueueSort plugin that is not in the Configuration
    notfound --> ready: queueSort is unset or names a registered QueueSort plugin
    notfound --> ready: Restart with the QueueSort plugin in the Configuration
    notfound --> ready: Restart with the feature gate off
```

### Deployment

The socket lives in an `emptyDir` volume that the sidecar and the manager container share, because the manager container has a read-only root file system.
The Helm chart gets new values for the sidecar, the volume and the volume mount:

```yaml
controllerManager:
  extraContainers:
    - name: deadline-sort
      image: example.com/deadline-sort:v1
      securityContext:
        runAsUser: 65532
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

The manager container needs write permission on the socket to connect to it.
The example therefore runs the sidecar with the UID of the manager image, 65532.
With another UID, the QueueSort plugin must create the socket with permissions that let the manager container write to it.

Kustomize users add the same parts with a patch of the kueue-controller-manager Deployment.

Every kueue-controller-manager replica keeps its own pending queues and calls the sidecar in its own Pod, so every replica needs the sidecar.
If the sidecars return different keys for the same Workload, the queue order and the visibility API differ between replicas.

### Upgrade and downgrade

An upgrade needs no action, because the feature is opt-in.

An older Kueue does not start when the Configuration has a `queueSort` section or sets the `QueueSortPlugins` feature gate, because it rejects unknown fields and gates.
Before a downgrade to a version without this feature, the admin does these steps in order:

1. Unset `queueSort` on all ClusterQueues.
   They return to the built-in order.
2. Remove the `queueSort` section and the `QueueSortPlugins` feature gate from the Configuration, and remove the sidecar.
3. Downgrade Kueue.

Alpha supports only the proto package `kueue.queuesort.v1alpha1`.
A QueueSort plugin that reports another API version fails the connection, see [Failures and fallback](#failures-and-fallback).
The sidecar runs in the Pod of kueue-controller-manager, so one rollout can change both to a new proto version.
A new Workload API version in `ScoreRequest` needs a new proto version.

### Interactions with other features

The table shows which combinations of queueing strategy and `withinClusterQueue` policy work with a QueueSort plugin.
It does not cover the rules of a `PreemptionConfig`, see PriorityBoost and ConfigurablePreemptions below.

| QueueingStrategy | withinClusterQueue | Result |
|---|---|---|
| BestEffortFIFO | Never | Works as expected. |
| BestEffortFIFO | LowerPriority | Works as expected. Effective priority comes before the sort key. |
| BestEffortFIFO | LowerOrNewerEqualPriority | Known conflict. A newer Workload with an earlier key can be admitted, then preempted by an older Workload of equal priority. Use Never or LowerPriority. |
| StrictFIFO | Never | Works as expected. The first Workload in the composed order blocks the queue. |
| StrictFIFO | LowerPriority | Works as expected. Effective priority comes before the sort key. |
| StrictFIFO | LowerOrNewerEqualPriority | Known conflict, for the same reason as with BestEffortFIFO. Use Never or LowerPriority. |

After an eviction, Kueue drops the cached key and re-scores the Workload.
The queue-order timestamp in the `ScoreRequest` moves to the eviction time only after these evictions:

- By a PodsReady timeout, with the default `Eviction` requeuing timestamp.
- By an admission check.
- By a preemption with the reason `InCohortReclaimWhileBorrowing`, when the `PrioritySortingWithinCohort` feature gate is disabled.

After other evictions it is still the creation time.
A QueueSort plugin that ignores the timestamp overrides the eviction-time order.

- **Scheduling equivalence hashing**: unchanged.
  Keys are cached per Workload and are not part of the equivalence hash.
- **Admission Fair Sharing**: its LocalQueue usage stays the first rule, so the sort key can only affect ordering among Workloads whose LocalQueues have equal usage.
- **PriorityBoost and ConfigurablePreemptions**: the boost changes effective priority, which is ranked by [Composed order](#composed-order), and the `ScoreRequest` carries it.
  The preemption mode `Base` or `Boosted` does not change the queue order.
  The rules of a `PreemptionConfig` apply in addition to `withinClusterQueue`, also when it is `Never`.
  A rule has the same known conflict as `LowerOrNewerEqualPriority` when it can select a Workload of equal effective priority in the same ClusterQueue, for example with `comparison: LessThanOrEqual` or without a `priority` constraint.
  To avoid it, set `mode: Boosted` and `comparison: LessThan` in every candidate selector, because every scope can select Workloads in the same ClusterQueue.
- **Cohort cycle, Fair Sharing and PrioritySortingWithinCohort**: the rules that compare the ClusterQueue heads are unchanged, but the head is the Workload that the QueueSort plugin chose.
  A rule with a feature gate in parentheses applies only when that gate is enabled.
  Without Fair Sharing, these heads go first, in order: with a quota reservation already, waiting for preemption (`PrioritizePreemptorWorkloads`), lower borrowing level, higher effective priority (`PrioritySortingWithinCohort`), earlier queue-order timestamp.
  With Fair Sharing: waiting for preemption (`PrioritizePreemptorWorkloads`), not borrowing (`FairSharingPrioritizeNonBorrowing`), lower dominant resource share, higher effective priority (`PrioritySortingWithinCohort`), earlier queue-order timestamp.
- **Scheduler configuration** (KEP-14190, [PR #16824](https://github.com/kubernetes-sigs/kueue/pull/16824), not merged yet): it proposes to replace the `PrioritySortingWithinCohort` feature gate with the Configuration field `scheduler.crossClusterQueuePriority`.
  `Ignore` has the same effect as the disabled gate: the cohort cycle does not compare effective priority, so the queue-order timestamp of the head decides more often.
  Inside a ClusterQueue, effective priority still comes before the sort key.
  The two KEPs add separate Configuration fields, and this KEP adds nothing to the `scheduler` section.
- **WaitForPodsReady requeuing timestamp**: with the default `Eviction` setting, the queue-order timestamp is the eviction time, and it reaches the QueueSort plugin in `ScoreRequest`.
  See the note under the table.
- **FairSharingRefill** ([KEP-14596](../14596-fair-sharing-refill/README.md)): refill takes the next Workload in queue order right after an admission, and Kueue does not re-score on an admission.
  When the admission changes the data that the key reads, for example a budget, the successor joins the same cycle with its old cached key.
  The same holds for the next cycle until the QueueSort plugin sends a `RescoreEvent` and the new key arrives.
  This is the advisory, eventually consistent ordering described in [Scoring and re-scoring](#scoring-and-re-scoring).
- **Concurrent Admission**: only the Variants are queued, so Kueue scores each Variant and not the parent Workload.
  A Variant gets the labels and annotations of the parent only when it is created, so a later change on the parent does not reach the QueueSort plugin.
- **MultiKueue**: the manager cluster orders its own queues with its own Configuration.
  Worker clusters run their own Configuration, and the QueueSort plugin runs there only if it is configured there.
- **Workload-Aware Scheduling (SchedulerLibraryIntegration and SchedulerLibraryDeepIntegration feature gates)**: unchanged.
  The QueueSort plugin chooses which Workload is the head of the ClusterQueue.
  Placement is still computed by Kueue TAS or, with `SchedulerLibraryDeepIntegration`, the scheduler library.
  Kueue still selects the preemption candidates, and with `SchedulerLibraryDeepIntegration` the scheduler library can choose the victims among them.
- **Visibility on demand**: the API shows the position of each queued Workload in the composed order, and lists held Workloads after them.
- **High availability**: each replica scores with its own sidecar, see [Deployment](#deployment).

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Unit tests

- The comparator composes the rules in order: Admission Fair Sharing, sticky preemptor, effective priority, keyed Workloads, sort key, queue-order timestamp, UID.
  The comparator is transitive over mixed keyed and unkeyed Workloads.
  The sticky rule covers a Workload with pending preemptions and a Workload with a pending migration.
- The visibility sort yields the same order as the pending queue.
- Key validation rejects empty keys and keys with more than 4 elements.
- Keys of different lengths sort in lexicographic order, and a prefix sorts first.
- The gRPC client, tested against a fake QueueSort plugin on a temporary socket, covers timeout, error, invalid key, a Workload over the message limit, name and API version mismatch, reconnect and the rescore stream.
- A held Workload enters the pending queue without a key when `timeout` passes, also when its call has not started.
  The hold timeout metric counts it.
- For an evicted Workload with a delayed requeue, the hold clock starts when the delay ends.
- A late result is discarded after the Workload is deleted, recreated or leaves the ClusterQueue, also when it returns, and after `queueSort` changes, also when it changes back.
- When a Workload changes or a RescoreEvent arrives during a call, Kueue applies the result and then makes one more call.
- After a connect, Kueue sends no `Score` call before the response headers of the rescore stream arrive.
- The `ScoreRequest` has the effective priority with the PriorityBoost feature gate on and off, has the queue-order timestamp, and has no Workload status.
- A key that changes during a visibility sort does not affect that sort.
- Several changes to a Workload that waits for a re-score cause one call.
- Workloads without a key get a free call slot before re-scores, and re-scores still run while new Workloads keep arriving, also with `maxConcurrentCalls: 1`.
- After an invalid key, Kueue does not call the QueueSort plugin for that Workload again until the next trigger or a reconnect.
- Many failed calls within 5 minutes emit one event for each ClusterQueue.
- An invalid key and a size error also emit the event on the Workload, and other failures do not.
- A RescoreEvent for a ClusterQueue that does not select the QueueSort plugin, or for a Workload that is not pending, causes no call.
- Configuration validation covers the rules in Validation, including the feature gate.
- The ClusterQueue validation covers the feature gate on and off.
- Helm chart rendering tests cover the sidecar and volume values.

#### Integration tests

Integration tests run with envtest in the single-cluster scheduler suites, which `make test-integration` runs by default.

- Admission follows the sort keys.
- A failing QueueSort plugin emits the event on the ClusterQueue and the metric, and its Workloads enter the queue without a key.
- A RescoreEvent reorders the pending queue.
- After a manager restart, the pending Workloads are scored again and admission follows the sort keys.
- With Admission Fair Sharing, the LocalQueue usage orders Workloads before the sort key.
- A `queueSort` switch to another QueueSort plugin reorders the pending queue, and unsetting it restores the built-in order.
- An unknown QueueSort plugin sets `Active=False`, and a corrected name sets `Active=True`.
- With the gate off, `queueSort` is ignored.
  The ClusterQueue webhook rejects a new `queueSort` while the gate is off, so the test sets `queueSort` with the gate on, then restarts the manager with the gate off.
- Under StrictFIFO, an inadmissible Workload with a lower key blocks an admissible Workload with a higher key.
- A Workload with an earlier key but lower effective priority stays behind a higher-priority Workload, under LowerPriority preemption.
- An evicted Workload is scored again before it returns to the pending queue, with the new queue-order timestamp in `ScoreRequest`.
- In a cohort of two ClusterQueues, the cohort cycle compares the head that the QueueSort plugin chose, with and without Fair Sharing.

#### e2e tests

Alpha has no e2e tests.
The integration tests run Kueue against a fake QueueSort plugin over a real Unix socket, so they cover the protocol, the order and the fallback.
They do not cover the sidecar container and the shared socket volume in a real Pod.
Beta adds an e2e test for these parts with the sample QueueSort plugin.

### Graduation Criteria

#### Alpha

- The `QueueSortPlugins` feature gate is disabled by default.
- Only QueueSort plugins are configurable.
- The documentation and a sample QueueSort plugin are published.

#### Beta

- The `QueueSortPlugins` feature gate is enabled by default.
- All reported bugs are fixed.
- The proto service moves from `v1alpha1` to `v1beta1` after review.
- The `queueSort` configuration is reviewed against the general plugin list in Future Work Ideas.
- An e2e test runs with the sample QueueSort plugin image.
- A scheduler performance test covers 10,000 pending Workloads, including the time to score all of them after a restart and the time to score 1,000 Workloads that are evicted at the same time.
- The position of unkeyed Workloads is decided, so that a Workload whose calls always fail cannot wait forever.
- User feedback on the rescore stream is addressed.
- The team decides whether the visibility API shows the key.
- Metrics show whether each QueueSort plugin is connected, and how many pending Workloads in each ClusterQueue have no key.
- The team decides how to handle replicas whose sidecars return different keys for the same Workload.
- The team decides whether a QueueSort plugin can run outside the Pod of kueue-controller-manager, so that its failure cannot take the Kueue webhooks offline.
- The conflict with equal-priority preemption, from `LowerOrNewerEqualPriority` or from `PreemptionConfig` rules, is resolved, or rejected by validation or a warning event.

#### GA

- The proto service is `v1`.
- The `QueueSortPlugins` feature gate is locked to enabled.

## Implementation History

- 2026-12-11: KEP drafted.

## Drawbacks

- The Pod of kueue-controller-manager gets a new moving part, and a QueueSort plugin failure affects admission.
- The proto API adds a compatibility burden for QueueSort plugin authors.
- A QueueSort plugin is a new trust boundary inside the Pod.

## Alternatives

### PriorityBoost with mode Base

A controller writes the order into the Workload priority boost and the preemption mode `Base` scopes preemption to base priority.
This does not work, because the cohort cycle and the Fair Sharing tie-break still read effective priority.
It also needs an API write for each change, and a single integer cannot express a deadline and a tier together.

### CEL expressions on the ClusterQueue

A CEL expression sorts Workloads without a QueueSort plugin process.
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
A sort then needs O(n log n) calls, and a QueueSort plugin that is not transitive can break the heap.

### Built-in order for an unknown QueueSort plugin

Kueue could use the built-in order when a ClusterQueue names a QueueSort plugin that is not in the Configuration.
A typo would then change the admission order without a clear signal.
A ClusterQueue already reports other missing references, such as a ResourceFlavor, with `Active=False`.
A QueueSort plugin outage is different: it can end without a change by the admin, so Kueue keeps admitting Workloads.

### Sort key on the Workload

A queue-only sort-key field on the Workload, written by an external controller, similar to `spec.yieldTime` in KEP-11980 ([PR #12653](https://github.com/kubernetes-sigs/kueue/pull/12653)).
It could cover Stories 1 and 3 without a sidecar or held Workloads.
It is not chosen, for three reasons:

- Each change of external data is an API write to each affected Workload.
  In Story 2, a budget change patches every pending Workload of a project.
- Kueue can admit a Workload before the controller sets the key.
- Users who can edit their Workload can also set the field, as they can set the labels that a QueueSort plugin reads.
  It does not remove that risk, and it needs its own authorization.

## Future Work Ideas

- A general plugin list in the Configuration for other extension points, designed with the second extension point.
  It aligns with the scheduler configuration KEPs, KEP-14190 (PR #16824) and KEP-20984 (PR #21127).
- FlavorAssign, PreemptionSelect and Requeue extension points.
  Points on the admission and preemption simulation hot path may need an in-process form, for example built on the scheduler library.
- A built-in CEL QueueSort plugin.
- Batch scoring, so that one call returns keys for many Workloads.
- The key in the visibility API.
- An order across ClusterQueues.
