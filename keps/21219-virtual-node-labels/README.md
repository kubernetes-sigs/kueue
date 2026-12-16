# KEP-21219: Virtual Node Labels for Topology-Aware Scheduling

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Terminology](#terminology)
  - [User Stories](#user-stories)
    - [Story 1: Copying partition data to Node labels updates many Nodes on each change](#story-1-copying-partition-data-to-node-labels-updates-many-nodes-on-each-change)
    - [Story 2: A job must wait for a healthy rack and start when one recovers](#story-2-a-job-must-wait-for-a-healthy-rack-and-start-when-one-recovers)
    - [Story 3: A plain Pod combines a managed key with a label of the Node object](#story-3-a-plain-pod-combines-a-managed-key-with-a-label-of-the-node-object)
    - [Story 4: Dynamic key names and a higher cost limit](#story-4-dynamic-key-names-and-a-higher-cost-limit)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Writers of the watched objects control TAS placement for all tenants](#writers-of-the-watched-objects-control-tas-placement-for-all-tenants)
    - [A CEL expression can use too much CPU or memory](#a-cel-expression-can-use-too-much-cpu-or-memory)
    - [A Pod keeps a managed key when Kueue's Pod mutating webhook does not handle it](#a-pod-keeps-a-managed-key-when-kueues-pod-mutating-webhook-does-not-handle-it)
    - [A managed key added to a Pod before Kueue's webhook is not enforced](#a-managed-key-added-to-a-pod-before-kueues-webhook-is-not-enforced)
    - [A required source that cannot sync stops all admission](#a-required-source-that-cannot-sync-stops-all-admission)
    - [Frequent changes of the watched objects increase the work of Kueue's scheduler](#frequent-changes-of-the-watched-objects-increase-the-work-of-kueues-scheduler)
    - [Users cannot see virtual node labels on Nodes or the removed constraints on Pods](#users-cannot-see-virtual-node-labels-on-nodes-or-the-removed-constraints-on-pods)
- [Design Details](#design-details)
  - [API](#api)
    - [Configuration API](#configuration-api)
    - [Pod annotations](#pod-annotations)
    - [Feature gate](#feature-gate)
  - [Validation](#validation)
    - [Configuration validation](#configuration-validation)
    - [Pod validation](#pod-validation)
  - [Handling](#handling)
    - [Watched objects](#watched-objects)
    - [Evaluation of the expression](#evaluation-of-the-expression)
    - [Effective node labels](#effective-node-labels)
    - [Flavor eligibility](#flavor-eligibility)
    - [Removal of managed keys from Pods](#removal-of-managed-keys-from-pods)
    - [Rollout and rollback](#rollout-and-rollback)
  - [Observability](#observability)
  - [Interactions](#interactions)
  - [Test Plan](#test-plan)
    - [Prerequisite testing updates](#prerequisite-testing-updates)
    - [Unit tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [e2e tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
    - [Alpha](#alpha)
    - [Beta](#beta)
    - [Stable](#stable)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
  - [Copy the data to Node labels](#copy-the-data-to-node-labels)
  - [A Kueue API object that holds the labels of each node](#a-kueue-api-object-that-holds-the-labels-of-each-node)
  - [Sources in an API object instead of the Configuration](#sources-in-an-api-object-instead-of-the-configuration)
  - [Allow multiple sources to manage the same key](#allow-multiple-sources-to-manage-the-same-key)
  - [State the constraint in a Kueue annotation instead of the node selector](#state-the-constraint-in-a-kueue-annotation-instead-of-the-node-selector)
  - [Remove the managed keys when Kueue ungates the Pod](#remove-the-managed-keys-when-kueue-ungates-the-pod)
  - [Remove the managed keys from the Pod template of the job](#remove-the-managed-keys-from-the-pod-template-of-the-job)
  - [Support a Topology without a hostname level](#support-a-topology-without-a-hostname-level)
  - [Validate the Topology in a webhook](#validate-the-topology-in-a-webhook)
  - [Describe the data with DRA](#describe-the-data-with-dra)
<!-- /toc -->

## Summary

This KEP adds virtual node labels to Topology-Aware Scheduling (TAS).
`kueue-controller-manager` computes labels for each node from custom resources, using CEL expressions from the Kueue Configuration, and keeps them in memory.
TAS uses these labels together with the labels of the Node object to make scheduling decisions and pins each Pod to its chosen node.
Before `kube-scheduler` sees a Pod, Kueue removes the virtual label keys from the Pod's node selector and node affinity so `kube-scheduler` does not reject the Pod.
Admins can then use topology and health data that changes often in TAS without writing it to Node objects.

## Motivation

Currently, TAS ([KEP-2724](../2724-topology-aware-scheduling/README.md)) reads all node labels from Node objects.
It uses them for the `Topology` levels, for the node labels of a `ResourceFlavor`, and for the node selector and node affinity of a PodSet.

Clusters with accelerators describe each node with data that changes often, such as the partitions that the node belongs to and the health of each partition.
In some platforms and ecosystem projects, a platform or hardware controller keeps topology or partition data in custom resources instead of Node labels.
Examples include TPU dynamic-slicing partition data, Topograph's `nfd` engine writing NFD `NodeFeature` and `NodeFeatureGroup` objects (group membership requires NFD's `NodeFeatureGroupAPI` feature gate, which is Alpha and disabled by default), and tier-1 Volcano `HyperNode` objects that list `Node` members directly.
To use such data in TAS today, the platform or admin must copy it to Node labels, so one change of a partition updates every Node of the partition.
The API server sends each full Node update to every cluster-wide Node watcher, such as `kube-scheduler`, `kube-controller-manager`, and monitoring agents.
In a 1,024-node control-plane benchmark with 20 cluster-wide Node watchers and 64 16-node partitions, 20 partition updates per second caused 314.5 Node patches/s, 6,289 watch events/s (76.59 MiB/s), and 1.32 CPU cores above idle across `kube-apiserver`, `etcd`, `kube-controller-manager`, and `kube-scheduler`.
Replacing those Node updates with 19.7 status patches/s across the 64 custom resources of one kind watched by 4 active watchers (3 client watchers) reduced watch traffic to 78.6 events/s (0.34 MiB/s) and net control-plane CPU to 0.09 cores (93% lower), while evaluating a 16-node partition CEL expression takes about 0.56 ms per evaluation.

Kueue cannot read these custom resources directly, because each platform or project defines its own schema.

### Goals

- Compute labels for each node in `kueue-controller-manager` from custom resources of any kind, with a CEL expression from the Kueue Configuration.
- Use these labels in TAS wherever TAS reads node labels.
- Follow the changes of the custom resources.
  For example, when a partition becomes healthy, Kueue admits the workloads that wait for it, without a change of Node objects and without a restart.
- Remove these labels from the node selector and node affinity of a Pod before `kube-scheduler` sees the Pod.
- Limit the cost of the CEL expressions and the label keys that they can set.

### Non-Goals

- Write the computed labels to Node objects.
- Support a `ResourceFlavor` without TAS, or a `Topology` that does not declare `kubernetes.io/hostname` as its lowest level.
  The [flavor eligibility](#flavor-eligibility) rule rejects such a flavor for a PodSet that uses a managed key.
- Support Pods that Kueue does not manage, such as the Pods of a DaemonSet.
- Support managed keys in `topologySpreadConstraints`, `podAffinity` or `podAntiAffinity`.
- Evict a running workload when a virtual node label changes.
- Read a CEL expression from a file.
- Join or combine data across multiple objects in one CEL expression (each expression evaluates a single object).

## Proposal

Add a `virtualNodeLabels` section to the Kueue Configuration.
Each entry of `virtualNodeLabels.sources` names a kind of custom resource, a CEL expression that maps one object of the kind to labels for nodes, and the label keys that the entry manages.

`kueue-controller-manager` watches the objects and evaluates the expression when an object changes.
TAS reads the labels of the Node object together with the computed labels.

`kube-scheduler` knows only the labels of the Node object.
Kueue therefore removes the managed keys from the node selector and the node affinity of a Pod when the Pod is created.
TAS checks these constraints when it admits the Workload, and it pins each Pod to the node that it chose.

This KEP amends KEP-2724, which assumes that every node label is on the Node object.

### Terminology

- **virtual node label**: A label that Kueue computes for a node from a watched object.
  It exists only in the memory of `kueue-controller-manager`, never on the Node object.
- **source**: One entry of `virtualNodeLabels.sources`.
- **managed key**: A label key that is an entry of `managedKeys` of a source, or that starts with an entry of its `managedKeyPrefixes`.
  A source can set only its managed keys.
  Kueue removes managed keys from Pods and ignores labels with these keys on Node objects.
- **effective node labels**: The labels of the Node object whose key is not a managed key, combined with the virtual node labels of the node.
- **uses a managed key**: A PodSet uses a managed key when the key is in its node selector or in an expression of its required node affinity.
- **eligible flavor**: A `ResourceFlavor` with TAS whose `Topology` declares `kubernetes.io/hostname` as its lowest level.
- **Pod-based integrations**: The integrations whose Pods Kueue gates and strips in its Pod mutating webhook before admission: `pod`, `deployment`, `statefulset`, `leaderworkerset.x-k8s.io/leaderworkerset`, and `disaggregatedset.x-k8s.io/disaggregatedset`.
  Among these, only `pod` and `deployment` build the Workload from the Pods; `statefulset`, `leaderworkerset.x-k8s.io/leaderworkerset`, and `disaggregatedset.x-k8s.io/disaggregatedset` build a prebuilt Workload from the Pod template of the parent object.

### User Stories

#### Story 1: Copying partition data to Node labels updates many Nodes on each change

An admin runs a cluster where a hardware controller describes each rack of accelerator nodes in a `Partition` object.

```yaml
apiVersion: topology.example.com/v1beta1
kind: Partition
metadata:
  name: block-a-rack-1
spec:
  block: block-a
  rack: rack-1
  nodeNames: [node-1, node-2]
status:
  state: Healthy
```

The admin adds a source that turns each `Partition` into labels for its nodes, and uses the label keys as `Topology` levels.
The hardware controller no longer copies the data to Node labels.

```yaml
apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
featureGates:
  TASVirtualNodeLabels: true
integrations:
  frameworks:
    - batch/job
    - pod
virtualNodeLabels:
  sources:
    - name: partitions
      apiVersion: topology.example.com/v1beta1
      kind: Partition
      managedKeys:
        - topology.example.com/partition-block
        - topology.example.com/partition-rack
        - topology.example.com/partition-state
      expression: |
        object.spec.nodeNames.transformMapEntry(i, name, {name: {
          "topology.example.com/partition-block": object.spec.block,
          "topology.example.com/partition-rack": object.spec.rack,
          "topology.example.com/partition-state": object.?status.?state.orValue("Unknown")
        }})
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: Topology
metadata:
  name: accelerators
spec:
  levels:
    - nodeLabel: topology.example.com/partition-block
    - nodeLabel: topology.example.com/partition-rack
    - nodeLabel: kubernetes.io/hostname
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: ResourceFlavor
metadata:
  name: accelerators
spec:
  nodeLabels:
    cloud.provider.com/node-group: accelerators
  topologyName: accelerators
```

#### Story 2: A job must wait for a healthy rack and start when one recovers

A user runs a Job that must fit in one rack and run only on healthy partitions.
While no healthy rack has room, the Workload stays pending, and its `QuotaReserved` condition gives the reason, as for any TAS workload that does not fit.
When the hardware controller sets a `Partition` to `Healthy`, Kueue admits the Workload on that rack.
The Pods are created without the `partition-state` node selector, and TAS pins each Pod to its node.

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: training
  labels:
    kueue.x-k8s.io/queue-name: user-queue
spec:
  parallelism: 2
  completions: 2
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-required-topology: topology.example.com/partition-rack
    spec:
      nodeSelector:
        topology.example.com/partition-state: Healthy
      containers:
        - name: trainer
          image: registry.example.com/trainer:latest
      restartPolicy: Never
```

#### Story 3: A plain Pod combines a managed key with a label of the Node object

A user creates a plain Pod that needs an `amd64` node on a healthy partition.
TAS checks both expressions when it chooses the node.
Kueue removes the `partition-state` expression when the Pod is created and keeps the `kubernetes.io/arch` expression, which `kube-scheduler` checks.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: worker
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/podset-required-topology: topology.example.com/partition-rack
spec:
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
          - matchExpressions:
              - key: kubernetes.io/arch
                operator: In
                values: ["amd64"]
              - key: topology.example.com/partition-state
                operator: In
                values: ["Healthy"]
  containers:
    - name: worker
      image: registry.example.com/worker:latest
```

#### Story 4: Dynamic key names and a higher cost limit

An admin configures a source whose `PartitionTree` objects encode partition shapes dynamically, emitting `topology.example.com/partition-<shape>-id` and `topology.example.com/partition-<shape>-state` alongside a fixed accelerator label.
Because the set of shapes is not fixed in advance, the admin puts the fixed key in `managedKeys` and `topology.example.com/partition-` in `managedKeyPrefixes`, and raises `costLimit` above the 1,000,000 default when a complex expression or large object (up to 4096 nodes) exceeds the default CEL budget.

```yaml
virtualNodeLabels:
  sources:
    - name: partition-trees
      apiVersion: topology.example.com/v1beta1
      kind: PartitionTree
      managedKeys:
        - topology.example.com/accelerator
      managedKeyPrefixes:
        - topology.example.com/partition-
      costLimit: 2000000
      expression: |
        object.spec.nodes.transformMapEntry(i, name, {name: {
          "topology.example.com/accelerator": object.spec.accelerator,
          "topology.example.com/partition-" + object.spec.shape + "-id": object.metadata.name,
          "topology.example.com/partition-" + object.spec.shape + "-state": object.status.state
        }})
```

### Notes/Constraints/Caveats

- A managed key is virtual in the whole cluster.
  Kueue ignores labels with that key on Node objects (so a broad entry in `managedKeyPrefixes`, such as `topology.example.com/`, hides every Node label with that prefix from TAS).
  Kueue also removes it from every Pod that has the `kueue.x-k8s.io/topology` scheduling gate, also when some Node objects still have a label with that key.
  For a Pod-based integration, Kueue adds that gate before admission, so it also removes a managed key in a preferred node affinity term of a Pod that is later admitted to a flavor without TAS.
- Kueue checks virtual node labels only when it admits a Workload.
  If a label changes after that, `kube-scheduler` still binds the Pod to the assigned node.
  With a label of the Node object, `kube-scheduler` would leave the Pod pending.
- `kueue-controller-manager` needs the `get`, `list` and `watch` permissions for each watched kind.
  The Kueue manifests do not grant them.

### Risks and Mitigations

#### Writers of the watched objects control TAS placement for all tenants

A user who can create or update objects of a watched kind sets the virtual node labels.
That user can delay the workloads of other users, for example with a health value that their node selectors exclude.
That user can also move nodes between `ResourceFlavor`s and topology domains that use managed keys.
Each update makes `kueue-controller-manager` evaluate one expression and can requeue inadmissible workloads.

Admins must grant write access to a watched kind as carefully as the permission to change Node labels.
A source can set only its managed keys, and a managed key cannot be a key of Kubernetes itself.
The limits on an expression and its result, and the batching of requeues, bound the work for one update.

#### A CEL expression can use too much CPU or memory

Kueue evaluates an expression for each change of a watched object.
Kueue compiles each expression at startup, limits its size, and stops an evaluation that exceeds `costLimit`.
`costLimit` is a runtime CEL cost budget, not a wall-clock timeout or strict memory cap.
Kueue also limits the result of each watched object to 4096 nodes and 64 labels per node.
These limits do not apply across all objects of a source or across the cluster.
`kueue-controller-manager` keeps the watched objects in memory, so a kind with many large objects increases its memory use.
Use `namespace` and `labelSelector` when only a subset of objects belongs to a source, so other objects are not cached.
When an evaluation fails or exceeds `costLimit`, Kueue removes the virtual labels that the object previously set, as for a deleted object (see [Evaluation of the expression](#evaluation-of-the-expression)).
That avoids stale labels (such as `Healthy`) and keeps all replicas consistent regardless of restart timing.
However, a failing evaluation removes the object's topology levels, still admits `NotIn` or `DoesNotExist` selectors, and can expose another object's value when several objects of one source set the same key on a node.
Monitor `kueue_virtual_node_labels_evaluations_total` with `result="error"` and controller logs, and raise `costLimit` if needed.

#### A Pod keeps a managed key when Kueue's Pod mutating webhook does not handle it

Kueue removes managed keys only in its Pod mutating webhook, which handles a Pod only in a namespace that matches `managedJobsNamespaceSelector` and is not excluded by the webhook configuration itself.
A Pod in another namespace keeps the managed keys and stays unschedulable, because no Node object has them.
This also affects a `Job` in a managed namespace (which Kueue admits with TAS) when its child Pods are excluded by the Pod mutating webhook configuration itself, because the webhook skips the child Pods.
The same happens when another mutating webhook adds a managed key to the Pod after Kueue's webhook.

By default, both `managedJobsNamespaceSelector` and the webhook configuration exclude `kube-system` and the namespace of Kueue.
Such a Pod has a `FailedScheduling` event and no `kueue.x-k8s.io/dropped-virtual-node-labels` annotation.

#### A managed key added to a Pod before Kueue's webhook is not enforced

A mutating admission plugin, policy, or webhook that runs before Kueue's Pod mutating webhook, such as `PodNodeSelector`, can add a managed key to a Pod.
Kueue removes it like any other managed key when the Pod carries `kueue.x-k8s.io/topology`.
TAS checks the key only for `pod` and `deployment`, where Kueue builds the Workload from the Pod.
For all other integrations, Kueue builds the Workload from a Pod template of the parent object that does not have the key, so nothing enforces it and the Pod runs without the constraint.
With a label on the Node object, `kube-scheduler` would enforce it.
Admins must not inject managed keys through Pod-level admission steps that run before Kueue's Pod mutating webhook.

#### A required source that cannot sync stops all admission

With `syncPolicy: Required`, Kueue admits no Workload until the source has listed its objects.
If the custom resource definition of the kind is not installed, if `namespace` is set on a cluster-scoped kind, or if `kueue-controller-manager` lacks the `list` or `watch` permission for it, this blocks every ClusterQueue, also one without TAS.
`kueue-controller-manager` keeps running and serves its webhooks.
It logs the error (such as the missing kind or invalid `namespace` scope) and reports `kueue_virtual_node_labels_source_synced` as `0`.
For a kind that is installed after Kueue, the admin can set `syncPolicy: Optional`.

#### Frequent changes of the watched objects increase the work of Kueue's scheduler

A change of a virtual node label is a change of the node labels that TAS reads.
Kueue then builds its view of the topology again and requeues the inadmissible workloads of the affected ClusterQueues.
Kueue ignores an update that does not change the effective node labels, and it batches the requeues (see [Interactions](#interactions)).

#### Users cannot see virtual node labels on Nodes or the removed constraints on Pods

`kubectl` shows neither the virtual node labels of a Node nor the constraints that Kueue removed from a Pod.
A user can think that Kueue or `kube-scheduler` ignored a node selector.
The `kueue.x-k8s.io/dropped-virtual-node-labels` annotation of the Pod lists the removed keys, and the Pod template of the job keeps the original constraints.

## Design Details

### API

#### Configuration API

```go
type Configuration struct {
	// ...

	// VirtualNodeLabels configures node labels that Kueue computes from
	// custom resources and uses in Topology-Aware Scheduling.
	// The labels exist only in memory and are never written to Node objects.
	// When unset, Kueue watches no custom resources and does not change Pods.
	// Requires the TASVirtualNodeLabels feature gate.
	// +optional
	VirtualNodeLabels *VirtualNodeLabels `json:"virtualNodeLabels,omitempty"`
}

// VirtualNodeLabels defines the sources of virtual node labels.
type VirtualNodeLabels struct {
	// Sources lists the kinds of custom resources that Kueue watches.
	// ManagedKeys and ManagedKeyPrefixes must not overlap across sources.
	// At most 16 sources are allowed.
	// +optional
	Sources []VirtualNodeLabelSource `json:"sources,omitempty"`
}

// VirtualNodeLabelSource defines how Kueue computes virtual node labels
// from the objects of one kind.
// At least one of ManagedKeys and ManagedKeyPrefixes must have an entry.
type VirtualNodeLabelSource struct {
	// Name identifies the source in logs and metrics.
	// It must be a DNS label and unique among the sources.
	// +required
	Name string `json:"name"`

	// APIVersion is the group and version of the watched kind,
	// for example "topology.example.com/v1beta1".
	// Kinds of the core group are not allowed.
	// +required
	APIVersion string `json:"apiVersion"`

	// Kind is the watched kind, for example "Partition".
	// +required
	Kind string `json:"kind"`

	// Namespace limits the watch to one namespace.
	// It must be unset for a cluster-scoped kind.
	// When unset, Kueue watches a cluster-scoped kind, or all namespaces of
	// a namespaced kind.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// LabelSelector limits the watch to objects whose labels match the selector.
	// Kueue passes the selector to the API server on list and watch requests, so
	// non-matching objects stay out of memory.
	// When unset or empty, Kueue watches all objects of the kind (within Namespace,
	// if set).
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Expression is a CEL expression that Kueue evaluates for each object of
	// the kind. The variable "object" holds the object.
	// The result must be a map from node name to a map of label keys and
	// values. Every label key must be an entry of ManagedKeys or start with
	// an entry of ManagedKeyPrefixes.
	// +required
	Expression string `json:"expression"`

	// ManagedKeys lists label keys that the source can set.
	// Kueue removes these keys from the node selector and node affinity of
	// the Pods that it places with Topology-Aware Scheduling, and it ignores
	// labels with these keys on Node objects.
	// Keys in the kubernetes.io, k8s.io and kueue.x-k8s.io domains are not allowed.
	// At most 64 entries are allowed.
	// +optional
	ManagedKeys []string `json:"managedKeys,omitempty"`

	// ManagedKeyPrefixes lists prefixes of label keys that the source can set.
	// Kueue handles a label key that starts with one of the prefixes like an
	// entry of ManagedKeys.
	// Use a prefix when the expression builds label keys from the data of
	// an object.
	// A prefix must start with a domain and "/", for example
	// "topology.example.com/" or "topology.example.com/partition-".
	// Prefixes in the kubernetes.io, k8s.io and kueue.x-k8s.io domains are not allowed.
	// At most 16 entries are allowed.
	// +optional
	ManagedKeyPrefixes []string `json:"managedKeyPrefixes,omitempty"`

	// SyncPolicy defines whether Kueue waits for the source at startup.
	// Defaults to Required.
	// +optional
	SyncPolicy *VirtualNodeLabelSyncPolicy `json:"syncPolicy,omitempty"`

	// CostLimit is the highest CEL cost of one evaluation of Expression.
	// Kueue stops an evaluation that exceeds it and removes the virtual
	// labels that the object previously set, as for a deleted object.
	// It must be between 1 and 10000000.
	// Defaults to 1000000.
	// +optional
	CostLimit *int64 `json:"costLimit,omitempty"`
}

// VirtualNodeLabelSyncPolicy defines whether Kueue waits for a source at startup.
type VirtualNodeLabelSyncPolicy string

const (
	// VirtualNodeLabelSyncRequired means that Kueue admits no Workload until
	// it has listed the objects of the source for the first time.
	VirtualNodeLabelSyncRequired VirtualNodeLabelSyncPolicy = "Required"

	// VirtualNodeLabelSyncOptional means that Kueue admits Workloads before
	// it has listed the objects of the source. Until then, the nodes have no
	// virtual node labels from the source.
	VirtualNodeLabelSyncOptional VirtualNodeLabelSyncPolicy = "Optional"
)
```

#### Pod annotations

Kueue sets two annotations on the Pods from which it removes managed keys.

- `kueue.x-k8s.io/dropped-virtual-node-labels` lists the removed keys, sorted and separated by commas.
  For a Pod of a Pod-based integration, it also lists the managed keys of the flavor that Kueue does not copy to the Pod.
  It is only for users and admins who inspect the Pod.
- `kueue.x-k8s.io/virtual-node-label-constraints` is set only on Pods of the Pod-based integrations.
  Its value is a JSON object with two optional fields: `nodeSelector` holds the removed node selector entries (omitted when none were removed), and `nodeAffinity` holds the Pod's full original `spec.affinity.nodeAffinity` before the removal.
  Whenever Kueue creates this annotation, it sets `nodeAffinity` to the full original `spec.affinity.nodeAffinity` even if only a node selector entry was removed, and omits `nodeAffinity` only when the Pod had no (or an empty) node affinity.
  For `pod` and `deployment`, Kueue reads it when it builds the Workload from the Pod, and copies it to the Pod template of the PodSet when it records a removed node selector entry or a changed required node affinity.

#### Feature gate

The feature gate is `TASVirtualNodeLabels`.
It is Alpha and disabled by default, and it requires `TopologyAwareScheduling`.

### Validation

#### Configuration validation

`kueue-controller-manager` validates the Configuration at startup and does not start when the Configuration is invalid.
It reads the section only at startup, so a change needs a restart.

| `TASVirtualNodeLabels` | `virtualNodeLabels.sources` | Result |
| --- | --- | --- |
| false | Unset or empty | Accepted, no virtual node labels |
| false | Not empty | Forbidden, "requires the TASVirtualNodeLabels feature gate" |
| true | Unset or empty | Accepted, no virtual node labels |
| true | Not empty, and `integrations.frameworks` does not list `pod` explicitly | Forbidden, "requires the pod integration" |
| true | More than 16 entries | Invalid, "must have at most 16 items" |
| true | 1 to 16 valid entries, and `integrations.frameworks` has `pod` | Accepted |

The `pod` integration is required because Kueue removes managed keys in its Pod mutating webhook, and that webhook does nothing when the integration is disabled.
The default Configuration in the Kueue manifests enables the integration.
When `integrations.frameworks` is unset, Kueue defaults to only `batch/job`, and listing another Pod-based integration without `pod` is also rejected.

For each source, validation rejects:

- A `name` that is empty, is not a DNS label, or is the name of another source.
- An `apiVersion` that does not have the form `<group>/<version>`.
  This excludes the core group.
- An empty `kind`.
- A `namespace` that is not a DNS label.
- A `labelSelector` that is not a valid Kubernetes label selector.
- An `expression` that is empty, is longer than 65536 bytes, or does not compile.
  An expression can use the CEL standard library and the CEL extensions for optional types, bindings, strings, lists and two-variable comprehensions.
  Validation also rejects an expression whose result type is known before evaluation and is not a map from node name to a map of label keys and values, for example `["node-1"]`.
- `managedKeys` and `managedKeyPrefixes` that are both empty.
- `managedKeys` with more than 64 entries, or `managedKeyPrefixes` with more than 16 entries.
- An entry of `managedKeys` that is not a valid label key.
- An entry of `managedKeyPrefixes` that has no `/`, or that is not the beginning of a valid label key.
  For example, `topology.example.com/partition-` is valid and `partition-` is not.
  Without its domain, a prefix such as `node-` would match `node-role.kubernetes.io/control-plane`.
- An entry of `managedKeys` or `managedKeyPrefixes` whose part before `/` is `kubernetes.io`, `k8s.io`, `kueue.x-k8s.io`, or a subdomain of one of them such as `topology.kubernetes.io`.
  This protects labels such as `kubernetes.io/hostname` and `topology.kubernetes.io/zone`.
- A `syncPolicy` other than `Required` or `Optional`.
- A `costLimit` below 1 or above 10000000.

Validation also rejects a Configuration where two sources have overlapping managed keys or prefixes:

- the same entry in `managedKeys`,
- an entry of `managedKeys` in one source that starts with an entry of `managedKeyPrefixes` in another source, or
- an entry of `managedKeyPrefixes` in one source that starts with an entry of `managedKeyPrefixes` in another source (including equal prefixes).

#### Pod validation

When `TASVirtualNodeLabels` is enabled, Kueue's Pod validating webhook checks the `kueue.x-k8s.io/virtual-node-label-constraints` annotation on every created Pod in namespaces that the webhook handles, also when the Pod has no queue or `virtualNodeLabels.sources` is empty.
It rejects the Pod when the value:

- is not a JSON object of the form in [Pod annotations](#pod-annotations),
- has a node selector key that is not a managed key,
- has a node selector entry that is not a valid label key and value,
- has an invalid `nodeAffinity` (checked against Kubernetes node affinity rules, including operators, label keys and values, `matchFields` selectors, and preferred term weights in 1..100, so invalid expressions removed by the mutating webhook are rejected at Pod creation), or
- has a recorded `nodeAffinity` (treating an omitted one as empty) that, after applying the [removal of managed keys](#removal-of-managed-keys-from-pods) to its required and preferred terms, differs from the node affinity of the Pod.

A value that passes has the same effect as the same constraints in the Pod spec, so a user gains nothing by setting the annotation.
The last check also rejects a Pod whose node affinity another mutating webhook changed after Kueue's webhook.
After creation, the annotation is immutable.

### Handling

#### Watched objects

- `kueue-controller-manager` watches the objects of each source on every replica.
  A replica that becomes the leader already has the virtual node labels.
  When `labelSelector` is set, Kueue passes it to the API server in the list and watch options so non-matching objects are neither delivered nor cached.
- With `syncPolicy: Required`, Kueue admits no Workload until the source has listed its objects for the first time.
  If the kind is not served, Kueue retries with a delay that grows from 1s to 30s and keeps waiting.
  The same happens when `kueue-controller-manager` lacks the `list` or `watch` permission for the kind.
  Static configuration validation runs before discovery, so it cannot check whether a kind is cluster-scoped.
  When discovery returns a cluster-scoped kind for a source that sets `namespace`, Kueue logs an error, does not start a watch, and keeps `kueue_virtual_node_labels_source_synced` at `0` (so `syncPolicy: Required` blocks admission until the configuration is fixed).
- With `syncPolicy: Optional`, Kueue admits Workloads without waiting.
  If the kind is not served, Kueue retries with a delay that grows from 1s to 30s, and starts the watch when the kind appears.
- `Required` is the default.
  Without the virtual node labels, a flavor that uses managed keys has no matching node, and Kueue can assign the next flavor of the ClusterQueue instead.
- When an object is deleted, or when its labels change so it no longer matches `labelSelector` (causing the API server to emit a delete watch event), Kueue removes the labels that the object set.
- If the custom resource definition is deleted after the first listing, Kueue does not return to discovery or reset `kueue_virtual_node_labels_source_synced` to `0`.
  A restart is required to discover a recreated definition with a different resource name.

#### Evaluation of the expression

Kueue evaluates the expression of the source for each created or updated object.
The variable `object` holds the object.

The result must be a map from node name to a map of label keys and values.
Kueue rejects a result that:

- does not have this form,
- has more than 4096 nodes for the object, or more than 64 labels for one node,
- has an empty node name,
- has a label key that is not a valid label key,
- has a label key that is not a managed key of the source, or
- has a label value that is not a valid label value.

The 4096-node and 64-label limits apply only to the result of one watched object, not across a source or across the cluster.
They bound the memory and work of one evaluation alongside `costLimit`.
Kueue enforces no global limit on the total number of nodes or virtual labels.
A cluster with more than 4096 nodes works when each watched object covers at most 4096 nodes, such as one object per rack or partition.

When an evaluation fails, exceeds `costLimit`, or gives a rejected result, Kueue removes the virtual labels that the object previously set, as for a deleted object, until a later evaluation succeeds.
Kueue logs the error with the name of the object and counts it in `kueue_virtual_node_labels_evaluations_total` with `result="error"`.
Clearing instead of retaining avoids admitting workloads on stale labels (such as `Healthy`) and ensures every replica derives the same effective node labels from current cluster state regardless of restart timing.
When several objects of one source set the same key on a node, clearing a failing winning object also exposes another object's value.
Because clearing also drops topology levels on transient errors and still admits `NotIn` or `DoesNotExist` selectors, a configurable failure policy, handling of overlapping objects within one source, and a gauge for objects currently failing evaluation are reviewed for Beta.

#### Effective node labels

- The effective node labels of a node are the labels of the Node object whose key is not a managed key, together with the virtual node labels from the configured `sources`.
  Kueue ignores any label of the Node object whose key is a managed key, so a node never falls back to a stale Node label when an object is deleted, a node is removed from an object, or an evaluation fails.
  Because configuration validation forbids overlapping `managedKeys` and `managedKeyPrefixes` across sources, two sources cannot set the same key.
- When several objects of one source set the same key on a node, the object that is last in the order of namespace and name wins.
- The result is the same whether Kueue sees the Node object or the watched object first.
- TAS reads the effective node labels wherever it reads node labels: to match nodes to a `ResourceFlavor`, to build the `Topology` levels, and to check the node selector and node affinity of a PodSet.
  Capacity, taints and readiness still come from the Node object.
- A change of the effective node labels has the same effect as a label change of the Node object.
  TAS reads the new labels in the next scheduling cycle, and Kueue uses the effective node labels when matching nodes to TAS flavors to requeue inadmissible workloads on virtual-label changes, Node updates (such as readiness, taints, unschedulable state, or allocatable changes), and freed non-TAS or residual TAS Pod capacity.

#### Flavor eligibility

Only an eligible flavor can enforce a managed key.
Its `TopologyAssignment` names nodes, so Kueue pins each Pod to a node that TAS checked against the effective node labels.
Any other flavor leaves the choice of the node to `kube-scheduler`, which does not know the virtual node labels.

When Kueue assigns flavors to a PodSet, a flavor that is not eligible does not fit if one of these is true:

- The PodSet uses a managed key.
- The Pod template of the PodSet carries the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
- `spec.nodeLabels` of the flavor has a managed key.
- A level of the `Topology` of the flavor is a managed key.

Kueue checks the second condition whenever `TASVirtualNodeLabels` is enabled, even when the replica has no matching source configured or `virtualNodeLabels.sources` is empty.

The `QuotaReserved` condition of the Workload then has the message `Flavor "<name>" does not support virtual node labels`, next to the other reasons why flavors do not fit.
If the flavor is a TAS flavor whose topology information is not yet in the TAS cache, the message is instead `Flavor "<name>" information missing in TAS cache`.

In a ClusterQueue that has flavors with and without TAS, a PodSet gets a TAS flavor only when it has a TAS annotation.
There, a PodSet that uses a managed key needs such an annotation, for example `kueue.x-k8s.io/podset-unconstrained-topology: "true"`.

A managed key in a preferred node affinity term does not make a flavor unfit, because a preference does not need to be enforced.

A flavor without TAS can give only quota for a resource that the Pods do not request, such as the output of a resource transformation.
Such a flavor does not choose nodes, so the first two conditions do not apply to it when the PodSet has a TAS annotation.
The `spec.nodeLabels` condition still applies to it.

Ungating does not change.
The `TopologyAssignment` of an eligible flavor has only the `kubernetes.io/hostname` level, so Kueue adds only that node selector to the Pod.

#### Removal of managed keys from Pods

Kueue's Pod mutating webhook changes a Pod at creation when the Pod has the `kueue.x-k8s.io/topology` scheduling gate.
The Pods of a job that Kueue admitted with TAS have the gate, and the webhook adds it to the Pods of the Pod-based integrations.
The Pod template of a job object keeps its managed keys.

The webhook:

1. Removes the managed keys from the node selector.
2. Removes the expressions with a managed key from each term of the required node affinity.
   If a term has no expression or field left, the webhook removes the whole required node affinity.
   The terms are alternatives, and TAS can choose a node that matches only this term.
3. Removes the expressions with a managed key from each term of the preferred node affinity, and removes a term that has no expression or field left.
4. Lists the removed keys in `kueue.x-k8s.io/dropped-virtual-node-labels`.

Step 2 is safe because of [flavor eligibility](#flavor-eligibility): TAS checks the original terms and pins the Pod to one node.

For a Pod of a Pod-based integration, the webhook also:

- Computes the role hash of the Pod before it removes the keys.
  The role hash also covers the constraints that the annotation already records.
  Pods that differ only in managed keys then stay in different PodSets.
- Records the removed `nodeSelector` entries and, when the Pod had a non-empty `spec.affinity.nodeAffinity`, the full original `nodeAffinity` in `kueue.x-k8s.io/virtual-node-label-constraints` (omitting `nodeAffinity` only when the Pod had none).

When Kueue builds the Workload from such a Pod (for `pod` and `deployment`), it adds the recorded node selector entries to the node selector of the Pod, and, when `nodeAffinity` is present in the annotation, uses the recorded original node affinity in place of the node affinity of the Pod.
A recorded entry does not replace an entry of the Pod with the same key.
If any Pod of a PodSet carries `kueue.x-k8s.io/virtual-node-label-constraints` with a non-empty `nodeSelector` or with a required node affinity that differs from the Pod spec, Kueue also copies that annotation to the Pod template of the PodSet in the Workload.
When only preferred node affinity terms changed (or the annotation is empty), Kueue does not copy it, so a flavor without TAS remains eligible.
When Kueue starts a Pod of a Pod-based integration, it does not copy managed keys from `spec.nodeLabels` of the flavor to the Pod, and it adds these keys to `kueue.x-k8s.io/dropped-virtual-node-labels`.
For a job object, Kueue copies them to the Pod template as today, and the webhook removes them from the Pods.

The API server can call the webhook more than once for one request, and a user can set the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
A call on a Pod without managed keys changes nothing.
When the annotation exists and the webhook removes managed keys, the webhook adds the removed node selector entries to the annotation.
An entry from the Pod replaces a recorded entry with the same key.
The webhook records the node affinity only if the annotation has none.
If the annotation has a node affinity and Kueue's Pod mutating webhook removes a managed key from the node affinity of the Pod, it rejects the Pod, because it cannot merge the two.

#### Rollout and rollback

- To add or change `sources` safely (especially with more than one replica of `kueue-controller-manager`):
  1. When first enabling the feature, enable `TASVirtualNodeLabels` with empty `virtualNodeLabels.sources` and wait for all replicas to restart.
     Without this step, a new replica can remove managed keys from a `pod` or `deployment` Pod before an old leader can read `kueue.x-k8s.io/virtual-node-label-constraints`.
  2. Hold admission (for example with `stopPolicy: Hold`) on ClusterQueues whose Workloads use the managed keys or whose flavors list the managed keys in `spec.nodeLabels` or `Topology` levels, when any of the following applies: the ClusterQueue has an ineligible flavor (a flavor without TAS or a TAS flavor without a hostname level), uses prebuilt-Workload Pod-based integrations (`statefulset`, `leaderworkerset.x-k8s.io/leaderworkerset`, `disaggregatedset.x-k8s.io/disaggregatedset`), or uses `NotIn` or `DoesNotExist` node affinity on keys absent from Node objects.
     Because Kueue checks flavor eligibility only when it assigns flavors, wait for or evict (for example with `stopPolicy: HoldAndDrain`) already-admitted Workloads assigned to an ineligible flavor before continuing when the Workload uses the new managed keys or when that flavor lists them in `spec.nodeLabels` or `Topology` levels.
     Otherwise Kueue removes or skips those managed keys when creating or starting their gated Pods without enforcing them.
  3. Roll out the updated `sources` and wait for all replicas to restart.
     During a rollout where replicas have different `sources`, a leader without a source still rejects ineligible flavors for a stripped `pod` or `deployment` Pod because Kueue copies `kueue.x-k8s.io/virtual-node-label-constraints` to the Pod template of the PodSet when required constraints were removed; on an eligible TAS flavor, the leader checks the restored constraints and keeps the Workload pending if no node matches until a replica with the source becomes the leader.
     Creation of a Pod with managed keys can also fail if the mutating and validating webhooks hit different replicas, and the caller must retry.
  4. Resume admission if paused in step 2.
- Kueue removes a managed key from Pods and ignores it on Node objects whether or not Node objects still carry a label with that key.
  An admin can therefore enable a source while the Node labels are still present, compare the placement, and remove the Node labels later.
  Keep the Node labels current until step 3 completes, because a replica without the source still reads them.
- A Pod created before the source was enabled keeps the managed keys in its spec (even if it already carries `kueue.x-k8s.io/topology`, because the webhook modifies a Pod only at creation).
  A new Pod without `kueue.x-k8s.io/topology`, such as a Pod of a job admitted earlier to a flavor without TAS, also keeps the managed keys in its spec.
  The admin must keep the Node labels until these Workloads finish.
- To roll back safely:
  1. Restore continuous syncing of the source data to Node labels, wait until all Node objects are current, and keep that syncing active during and after the rollback.
     Pause admission (for example with `stopPolicy: Hold`) until after step 3 on any ClusterQueue whose Workloads use the removed managed keys or whose flavors list them in `spec.nodeLabels` or `Topology` levels, if it runs prebuilt-Workload Pod-based integrations (`statefulset`, `leaderworkerset.x-k8s.io/leaderworkerset`, `disaggregatedset.x-k8s.io/disaggregatedset`) or has an ineligible flavor.
     Without this pause, a new leader with empty `sources` can admit a Workload to an ineligible flavor while an old replica still removes or skips the managed keys on newly created or started Pods without a hostname pin, because prebuilt Workloads do not carry `kueue.x-k8s.io/virtual-node-label-constraints` and flavor eligibility no longer checks the removed keys.
  2. Remove `virtualNodeLabels.sources` and roll out `kueue-controller-manager`, waiting for all replicas to restart so no replica strips new Pods.
     Disabling `TASVirtualNodeLabels` while `sources` is still non-empty prevents startup (see [Configuration validation](#configuration-validation)).
  3. Delete any pending Pods of Pod-based integrations that still carry `kueue.x-k8s.io/virtual-node-label-constraints` so their controllers or users can recreate them with intact specs, then resume admission if paused in step 1.
     For standalone plain Pods without a controller, save the original manifest (or record the Pod spec together with `kueue.x-k8s.io/virtual-node-label-constraints`) before deleting, because deletion removes the recorded annotation.
     If you disable the feature gate first, Kueue ignores the annotation and skips flavor eligibility, so a pending stripped Pod can be admitted without its removed constraints (including to a flavor without TAS or onto a node whose restored Node label does not match).
  4. Disable `TASVirtualNodeLabels` in a second rollout.
  Other Pods are not affected: a Pod that TAS already pinned stays on its node, and a new Pod of a job gets the constraints of the Pod template.

### Observability

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kueue_virtual_node_labels_evaluations_total` | Counter | `source`, `result`, `replica_role` | Evaluations of the expression of a source. `result` is `success` or `error`. |
| `kueue_virtual_node_labels_evaluation_duration_seconds` | Histogram | `source`, `replica_role` | Duration of one evaluation. |
| `kueue_virtual_node_labels_nodes_enriched` | Gauge | `source`, `replica_role` | Distinct node names for which the source sets a label, including names without a Node object. |
| `kueue_virtual_node_labels_source_synced` | Gauge | `source`, `replica_role` | `1` when the source has listed its objects, otherwise `0`. |

`kueue-controller-manager` logs when a source starts and finishes its first listing, when its kind is not served, when `namespace` is set for a cluster-scoped kind, and when an evaluation fails.

### Interactions

- **Other TAS feature gates**, such as `TASRespectNodeAffinityPreferred`, `TASTopologySpreading` and `TASMultiLayerTopology`: they read the effective node labels.
- **`TASResidualPodAccounting`, TAS preemption and `ElasticJobsViaWorkloadSlicesWithTAS`**: `TASResidualPodAccounting` and TAS preemption read the effective node labels from the same scheduler snapshot, and the Pod-usage requeue path also matches freed nodes using the effective node labels.
  `ElasticJobsViaWorkloadSlicesWithTAS` does not evict an existing workload slice when a virtual node label changes, and checks new slices against the effective node labels.
- **`TASFailedNodeReplacement`**: Kueue still detects a failed node from the conditions and taints of the Node object.
  A change of a virtual node label does not start a replacement, and Kueue checks a replacement node against the effective node labels.
- **`TASNodeFeasibilityForAllLevels`**: with this feature gate TAS checks each node also when the `Topology` has no hostname level.
  The `TopologyAssignment` still names domains with several nodes, so such a flavor is not eligible.
- **`SchedulerLibraryIntegration` and `SchedulerLibraryDeepIntegration`**: `SchedulerLibraryIntegration` works because the scheduler library runs in-process inside Kueue against effective node labels, and Kueue still pins Pods to `kubernetes.io/hostname` before `kube-scheduler` runs.
  `SchedulerLibraryDeepIntegration` uses the same in-process effective node labels, but combining it with this feature requires restricting simulated Pods to the nodes of the flavor's topology snapshot so a node missing a virtual topology level cannot be selected.
  That work is tracked in [#20265](https://github.com/kubernetes-sigs/kueue/issues/20265) (fix in [#20798](https://github.com/kubernetes-sigs/kueue/pull/20798)) and is an Alpha prerequisite (see [Alpha](#alpha)).
  Out-of-process delegation to `kube-scheduler` (for example via native Kubernetes `PodGroup` objects without hostname pinning) is not supported, because `kube-scheduler` reads only `Node` objects.
  If the simulator profiles later enable `InterPodAffinity` or `PodTopologySpread`, simulation can accept a managed key as a `topologyKey` while `kube-scheduler` still evaluates it against the bare `Node` objects.
- **Inadmissible workload requeue** ([KEP-16450](../16450-configurable-inadmissible-workload-requeuer/README.md)): a change of the effective node labels is a requeue trigger.
  Frequent changes of the watched objects cause an inadmissible workload requeue in every batch period.
  A longer `inadmissibleWorkloadRequeuer.batchPeriod` reduces their number.
- **`ProvisioningRequest` and `CapacityBufferACC`**: not supported in Alpha for a PodSet that uses a managed key, or for a flavor with a managed key in `spec.nodeLabels`.
  Kueue copies these node selectors to the Pod templates that it creates for those admission checks.
  The autoscaler finds no node group with these labels, so the admission check does not become `Ready`.
- **`DQOLocalCapacityProvider`**: not supported in Alpha for a flavor whose `spec.nodeLabels` or `Topology` levels use a managed key.
  The local capacity provider reads only the labels of the Node object, so it counts no matching node for such a flavor.
- **MultiKueue**: virtual node labels belong to a worker cluster.
  Each worker cluster needs its own `virtualNodeLabels` section, and the manager cluster must not list worker-only managed keys in `virtualNodeLabels`.
  Otherwise, on the manager, flavor eligibility rejects a non-TAS flavor and Kueue's Pod mutating webhook strips managed keys from a Pod before copying it and its annotations to the worker.
  A worker without `TASVirtualNodeLabels` then ignores the recorded annotation, and a worker with different managed keys rejects the Pod.
- **DRA**: a node selector of a `ResourceSlice` must not have a managed key, because `kube-scheduler` checks it against the Node object.
- **Job integrations**: the feature covers every integration that supports TAS.
- **`topologySpreadConstraints`, `podAffinity` and `podAntiAffinity`**: Kueue does not remove managed keys from these fields.
  `kube-scheduler` checks them against the Node objects, which do not have the labels.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- Configuration validation: one case for each row of the table and for each rejected value in [Configuration validation](#configuration-validation), including overlapping `managedKeys` and `managedKeyPrefixes` across sources.
- Discovery scope check: a source with `namespace` set for a cluster-scoped kind logs an error, starts no watch, and leaves `kueue_virtual_node_labels_source_synced` at `0`.
- Evaluation: the accepted form and each rejected form of the result, label keys that match `managedKeys` and `managedKeyPrefixes`, and an evaluation that exceeds `costLimit`.
- Effective node labels: both orders of arrival, ignoring a Node-object label whose key is a managed key (both when a virtual label is present and when none is set), the order of objects within a source, a deleted object, and a failed evaluation after a successful one (verifying the object's virtual labels are removed).
- Requeue paths: matching nodes with effective node labels on virtual-label updates, bare Node updates (such as readiness, taints, or allocatable changes), and freed non-TAS or residual TAS Pod capacity.
- Flavor eligibility: each of the four conditions with an eligible flavor, a TAS flavor without a hostname level, a flavor without TAS, and a flavor without TAS that gives only quota, including a PodSet carrying `kueue.x-k8s.io/virtual-node-label-constraints` when `virtualNodeLabels.sources` is empty or lacks the matching source.
- Removal of managed keys: the node selector, the required and the preferred node affinity, a term with no expression left, a second call of the webhook, an annotation that exists before the call, and the role hash of Pods that differ only in managed keys.
- Pod validation: each rejected value of the annotation, and a change of the annotation after creation.
- A Workload built from a Pod (and a mixed Pod group) with recorded constraints, verifying the annotation is copied to the PodSet template only when a node selector entry or required node affinity was removed.
- Scheduler library integration (`SchedulerLibraryIntegration` and `SchedulerLibraryDeepIntegration`): placement and preemption using virtual node labels in `Topology` levels, `ResourceFlavor.spec.nodeLabels`, `nodeSelector` and `nodeAffinity`, rejection of flavors without a hostname level, and admission after a virtual node label update.

#### Integration tests

- A source whose custom resource definition is installed before Kueue starts, and one whose definition is installed later, with both values of `syncPolicy`.
- A source with `labelSelector` ignores non-matching objects and removes labels when an object's labels stop matching.
- A Job and a plain Pod that use managed keys are admitted on nodes whose Node objects do not have the labels, and their Pods have no managed key.
- A Pod group of a Pod-based integration and a plain Pod admitted to a flavor whose `spec.nodeLabels` has a managed key keep no managed key on their Pods and record the removed keys in `kueue.x-k8s.io/dropped-virtual-node-labels`.
- A Workload that waits for a label value is admitted after an update of the watched object.
- A Workload that uses a managed key stays pending, with the message, in a ClusterQueue without an eligible flavor.

#### e2e tests

One test in the sequential e2e suite, because it changes the Kueue Configuration.
A Job that uses managed keys runs on nodes whose Node objects do not have the labels, and `kube-scheduler` binds its Pods.
The test also checks that the metrics are exposed.

### Graduation Criteria

#### Alpha

- The feature is behind the `TASVirtualNodeLabels` feature gate, which is disabled by default.
- The documentation describes virtual node labels and has an example of a source.
- [#20265](https://github.com/kubernetes-sigs/kueue/issues/20265) is resolved before shipping `TASVirtualNodeLabels` in Alpha so `SchedulerLibraryDeepIntegration` restricts simulated Pods to the nodes of the flavor's topology snapshot (fix in [#20798](https://github.com/kubernetes-sigs/kueue/pull/20798)).

#### Beta

- The feature gate is enabled by default.
- Reported bugs are fixed.
- A scale test shows the CPU and memory use of `kueue-controller-manager` and the admission latency with thousands of nodes and frequent updates of the watched objects.
- The behavior with `ProvisioningRequest`, `CapacityBufferACC` and `DQOLocalCapacityProvider` is defined.
- These choices are reviewed again with user feedback:
  - Support for a `Topology` without a hostname level (see [Alternatives](#alternatives)).
  - The sources in an API object instead of the Configuration (see [Alternatives](#alternatives)).
  - An API field instead of the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
  - A required source that blocks only the flavors that use its managed keys.
  - A rejection, at admission, of a Workload whose Pods Kueue's Pod mutating webhook does not handle.
  - A rejection or check of a Pod that has a managed key absent from its Workload.
  - Allowing multiple sources to manage overlapping keys with a precedence rule (see [Alternatives](#alternatives)).
  - A configurable evaluation-failure policy (for example, clearing versus retaining an object's virtual labels on error), handling of overlapping objects within one source, and a gauge for objects currently failing evaluation.
  - A change of `sources` that needs no pause or drain of admission.

#### Stable

- Reported bugs and user feedback are addressed.

## Implementation History

- 2026-12-14: Initial KEP.

## Drawbacks

- `kueue-controller-manager` runs CEL expressions from the Configuration and watches kinds that Kueue does not define.
- Every Pod that TAS places must pass through Kueue's Pod mutating webhook, and the `pod` integration must be enabled.
- A change of the sources needs a restart of `kueue-controller-manager`.

## Alternatives

### Copy the data to Node labels

This is what admins and external controllers do today.
For example, [Topograph](https://github.com/dsx-ai-factory/topograph) discovers cluster network and accelerator topology and writes Node labels (`fabric.topograph.run/tier-N`, `accelerator.topograph.run/domain`, and `accelerator.topograph.run/sub-domain`) in its `k8s` engine, targeting schedulers including Kueue TAS.
Node labels work well for static physical topology that changes rarely.
However, the watch-amplification cost in [Motivation](#motivation) applies to any writer of Node labels, not only manual copying, whenever labels change often.
Topograph also does not publish node or partition health, so fast-changing state such as partition health is the main case that benefits from avoiding Node label updates.
(Topograph's separate `nfd` engine writes NFD `NodeFeature` and `NodeFeatureGroup` custom resources instead of Node labels, which virtual node labels can complement rather than replace.)

### A Kueue API object that holds the labels of each node

A hardware controller, or an adapter for it, writes the labels of each node to an object of a new Kueue kind.
Kueue then needs no CEL expressions and watches only its own kind.
This KEP does not choose it because each vendor needs an adapter that keeps a second copy of the data in a Kueue format, and each change of the data becomes one more write to the API server.

### Sources in an API object instead of the Configuration

An API object can change without a restart and can report errors in its status.
This KEP does not choose it for Alpha.
A user who can create such an object makes `kueue-controller-manager` watch any kind that it can read and run any expression.
The Configuration limits this to the admin who deploys Kueue, and it already holds CEL expressions, in the device selectors of the DRA integration.
The Beta criteria review this choice again.

### Allow multiple sources to manage the same key

Kueue could allow two sources to declare overlapping `managedKeys` or `managedKeyPrefixes` and resolve conflicts by list order (for example, later source wins).
This can help when migrating from one custom resource kind to another or layering override sources.
In Alpha, validation rejects overlapping keys and prefixes across sources to keep ownership unambiguous.
Relaxing this check later is backwards-compatible, and the Beta criteria review it again.

### State the constraint in a Kueue annotation instead of the node selector

A user could state a constraint on a virtual node label in an annotation of the Pod template, next to the TAS annotations, and Kueue would skip copying managed keys from `spec.nodeLabels` of a flavor when starting a workload or Pod.
Then `kube-scheduler` never sees a managed key, and Kueue removes nothing from Pods.
This KEP does not choose it because existing workloads and external controllers that already set `nodeSelector` and `nodeAffinity` for those labels would require manifest or code changes, and users would need a second syntax for node constraints alongside standard Kubernetes `nodeSelector` and `nodeAffinity`.

### Remove the managed keys when Kueue ungates the Pod

Kubernetes rejects an update that removes a node selector entry or an expression of the required node affinity from a Pod, also while the Pod has scheduling gates.

### Remove the managed keys from the Pod template of the job

Kueue could remove the managed keys when it starts a job and restore them when it stops the job.
This does not work for node affinity.
Some job controllers, such as JobSet, reject a change of the node affinity of an existing job, and Kueue restores only labels, annotations, node selectors, tolerations and scheduling gates when it stops a job.
It also does not cover the Pod-based integrations.

### Support a Topology without a hostname level

Kueue could pin each Pod to the nodes of its assigned domain with a node affinity that lists their hostnames, and record the domain in a Pod annotation.
The list grows with the domain, and Kueue has to find, when it ungates the Pod, the nodes of the domain that match the removed constraints.
The Beta criteria review this again.

### Validate the Topology in a webhook

A webhook could reject a `Topology` that has a managed key as a level and no hostname level.
This KEP does not choose it.
That webhook cannot check the PodSets and flavors that the [flavor eligibility](#flavor-eligibility) rule covers, and the rule is still needed for a `Topology` that exists before the admin adds a source.

### Describe the data with DRA

DRA ([KEP-2941](../2941-DRA/README.md)) describes the devices of a node and their attributes outside the Node object.
It fits the health of a device.
It does not give TAS the levels of a `Topology` or the node labels of a `ResourceFlavor`, and a workload must then request devices with ResourceClaims instead of node selectors.
