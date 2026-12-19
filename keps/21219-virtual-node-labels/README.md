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
    - [A Node object can have a label with a managed key](#a-node-object-can-have-a-label-with-a-managed-key)
    - [A CEL expression can use too much CPU or memory](#a-cel-expression-can-use-too-much-cpu-or-memory)
    - [A Pod keeps a managed key when Kueue's Pod mutating webhook does not handle it](#a-pod-keeps-a-managed-key-when-kueues-pod-mutating-webhook-does-not-handle-it)
    - [A managed key added to a Pod before Kueue's webhook is not enforced](#a-managed-key-added-to-a-pod-before-kueues-webhook-is-not-enforced)
    - [A source that cannot sync stops all admission](#a-source-that-cannot-sync-stops-all-admission)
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
  - [A sync policy for each source](#a-sync-policy-for-each-source)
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
  Any other flavor is ineligible.
- **Pod-based integrations**: The integrations whose Pods Kueue gates and strips in its Pod mutating webhook before admission: `pod`, `deployment`, `statefulset`, `leaderworkerset.x-k8s.io/leaderworkerset`, and `disaggregatedset.x-k8s.io/disaggregatedset`.
  For `pod` and `deployment`, Kueue builds the Workload from the Pods.
  For the others, Kueue builds a prebuilt Workload from the Pod template of the parent object.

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
    - apiVersion: topology.example.com/v1beta1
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

An admin configures a source for `PartitionTree` objects, as in the [partition-tree](https://github.com/ai-on-gke/partition-tree) project.
The label keys contain the shape of a partition (`topology.example.com/partition-<shape>-id` and `topology.example.com/partition-<shape>-state`), and the set of shapes is not fixed in advance.
The admin therefore puts the fixed accelerator key in `managedKeys` and `topology.example.com/partition-` in `managedKeyPrefixes`.
The admin also raises `costLimit` above the default of 1,000,000 for a complex expression or a large object (up to 4096 nodes).

The example uses a simplified schema with one partition per object.
A real `PartitionTree` holds a tree of partitions in its status, and CEL has no recursion, so its expression handles a fixed number of tree levels and is longer.

```yaml
virtualNodeLabels:
  sources:
    - apiVersion: topology.example.com/v1beta1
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
  Kueue ignores a label with that key on Node objects, and removes the key from every Pod that has the `kueue.x-k8s.io/topology` scheduling gate.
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

#### A Node object can have a label with a managed key

The virtual node label wins.
For a managed key, Kueue never reads the label of the Node object, also when no source sets a value for the node.
If Kueue read that label, a node would fall back to a stale Node label when an object is deleted, a node is removed from an object, or an evaluation fails.
A broad entry of `managedKeyPrefixes`, such as `topology.example.com/`, therefore hides every Node label with that prefix from TAS.

In Alpha, Kueue does not report such a label, or a value that differs from the virtual node label.
The Beta criteria add this report.

#### A CEL expression can use too much CPU or memory

Kueue evaluates an expression for each change of a watched object.
Kueue compiles each expression at startup, limits its size, and stops an evaluation that exceeds `costLimit`.
`costLimit` is a runtime CEL cost budget, not a wall-clock timeout or strict memory cap.
Kueue also limits the result of each watched object to 4096 nodes and 64 labels per node.
`kueue-controller-manager` keeps the watched objects in memory, so a kind with many large objects increases its memory use.
Use `namespace` and `labelSelector` when only a subset of objects belongs to a source, so other objects are not cached.
When an evaluation fails or exceeds `costLimit`, Kueue removes the virtual labels that the object previously set, as for a deleted object.
[Evaluation of the expression](#evaluation-of-the-expression) gives the reasons and the consequences.
Monitor `kueue_virtual_node_labels_evaluations_total` with `result="error"` and controller logs, and raise `costLimit` if needed.

#### A Pod keeps a managed key when Kueue's Pod mutating webhook does not handle it

Kueue removes managed keys only in its Pod mutating webhook.
The webhook handles a Pod only in a namespace that matches `managedJobsNamespaceSelector` and that the webhook configuration does not exclude.
By default, both exclude `kube-system` and the namespace of Kueue.
Any other Pod keeps its managed keys and stays unschedulable, because no Node object has them.
This includes the Pods of a `Job` that Kueue admits with TAS in a managed namespace, when the webhook configuration excludes the Pods.
The same happens when another mutating webhook adds a managed key to a Pod after Kueue's webhook.
Such a Pod has a `FailedScheduling` event and no `kueue.x-k8s.io/dropped-virtual-node-labels` annotation.

#### A managed key added to a Pod before Kueue's webhook is not enforced

A mutating admission plugin, policy, or webhook that runs before Kueue's Pod mutating webhook, such as `PodNodeSelector`, can add a managed key to a Pod.
Kueue removes it like any other managed key when the Pod carries `kueue.x-k8s.io/topology`.
TAS checks the key only for `pod` and `deployment`, where Kueue builds the Workload from the Pod.
For all other integrations, Kueue builds the Workload from a Pod template of the parent object that does not have the key, so nothing enforces it and the Pod runs without the constraint.
With a label on the Node object, `kube-scheduler` would enforce it.
Admins must not inject managed keys through Pod-level admission steps that run before Kueue's Pod mutating webhook.

#### A source that cannot sync stops all admission

Kueue admits no Workload until every source has listed its objects.
If the custom resource definition of the kind is not installed, if `namespace` is set on a cluster-scoped kind, or if `kueue-controller-manager` lacks the `list` or `watch` permission for it, this blocks every ClusterQueue, also one without TAS.
`kueue-controller-manager` keeps running and serves its webhooks.
It logs the error (such as the missing kind or invalid `namespace` scope) and reports `kueue_virtual_node_labels_source_synced` as `0`.
An admin must install the custom resource definition and grant the permissions before adding the source.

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
	// Kueue admits no Workload until it has listed the objects of every
	// source for the first time.
	// Two sources must not have the same group and kind, and their
	// ManagedKeys and ManagedKeyPrefixes must not overlap.
	// At most 16 sources are allowed.
	// +optional
	Sources []VirtualNodeLabelSource `json:"sources,omitempty"`
}

// VirtualNodeLabelSource defines how Kueue computes virtual node labels
// from the objects of one kind.
// A source watches every object of the kind that Namespace and
// LabelSelector do not exclude.
// Kueue identifies a source in logs and metrics by its kind and group.
// At least one of ManagedKeys and ManagedKeyPrefixes must have an entry.
type VirtualNodeLabelSource struct {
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

	// CostLimit is the highest CEL cost of one evaluation of Expression.
	// Kueue stops an evaluation that exceeds it and removes the virtual
	// labels that the object previously set, as for a deleted object.
	// It must be between 1 and 10000000.
	// Defaults to 1000000.
	// +optional
	CostLimit *int64 `json:"costLimit,omitempty"`
}
```

#### Pod annotations

Kueue sets two annotations on the Pods from which it removes managed keys.

- `kueue.x-k8s.io/dropped-virtual-node-labels` lists the removed keys, sorted and separated by commas.
  For a Pod of a Pod-based integration, it also lists the managed keys of the flavor that Kueue does not copy to the Pod.
  It is only for users and admins who inspect the Pod.
- `kueue.x-k8s.io/virtual-node-label-constraints` is set only on Pods of the Pod-based integrations.
  Its value is a JSON object with two optional fields.
  `nodeSelector` holds the removed node selector entries, and Kueue omits it when it removed none.
  `nodeAffinity` holds the full original `spec.affinity.nodeAffinity` of the Pod, also when Kueue removed only a node selector entry.
  Kueue omits it only when the Pod had no node affinity or an empty one.
  For `pod` and `deployment`, Kueue reads the annotation when it builds the Workload from the Pod (see [Removal of managed keys from Pods](#removal-of-managed-keys-from-pods)).

#### Feature gate

The feature gate is `TASVirtualNodeLabels`.
It is Alpha and disabled by default, and it requires `TopologyAwareScheduling`.

### Validation

#### Configuration validation

`kueue-controller-manager` validates the Configuration at startup and does not start when the Configuration is invalid.
It reads the section only at startup, so a change needs a restart.

Validation enforces the rules in the comments of the [Configuration API](#configuration-api), except the scope of `namespace`, which Kueue checks at discovery (see [Watched objects](#watched-objects)).
It also rejects:

- `sources` that are not empty when `TASVirtualNodeLabels` is disabled.
- `sources` that are not empty when `integrations.frameworks` does not list `pod`, also when it is unset or lists another Pod-based integration.
  Kueue removes managed keys in its Pod mutating webhook, and that webhook does nothing when the `pod` integration is disabled.
  The default Configuration in the Kueue manifests enables the integration.
- A `namespace` or a `labelSelector` that Kubernetes does not accept.
- An `expression` that is longer than 65536 bytes or does not compile.
  An expression can use the CEL standard library and the CEL extensions for optional types, bindings, strings, lists and two-variable comprehensions.
  Validation also rejects an expression whose result type is known before evaluation and is not a map from node name to a map of label keys and values, for example `["node-1"]`.
- An entry of `managedKeys` that is not a valid label key, or an entry of `managedKeyPrefixes` that is not the beginning of a valid label key.
  A prefix needs its domain, because a prefix such as `node-` would match `node-role.kubernetes.io/control-plane`.
- A managed key or prefix in a subdomain of `kubernetes.io`, `k8s.io` or `kueue.x-k8s.io`, such as `topology.kubernetes.io`.
  This protects labels such as `kubernetes.io/hostname` and `topology.kubernetes.io/zone`.
- Two sources with overlapping managed keys: the same entry in `managedKeys`, or an entry of `managedKeys` or `managedKeyPrefixes` of one source that starts with an entry of `managedKeyPrefixes` of the other.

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
- Kueue admits no Workload until every source has listed its objects for the first time.
  Before that, a flavor that uses managed keys has no matching node, and Kueue would assign the next flavor of the ClusterQueue instead.
- If the kind is not served, or if `kueue-controller-manager` lacks the `list` or `watch` permission for it, Kueue retries with a delay that grows from 1s to 30s and keeps waiting.
- Static configuration validation runs before discovery, so it cannot check whether a kind is cluster-scoped.
  When discovery returns a cluster-scoped kind for a source that sets `namespace`, Kueue logs an error, does not start a watch, and keeps `kueue_virtual_node_labels_source_synced` at `0`.
  Admission then stays blocked until the admin corrects the Configuration.
- When an object is deleted, or when its labels change so that it no longer matches `labelSelector`, Kueue removes the labels that the object set.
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

The 4096-node and 64-label limits apply only to the result of one watched object.
Kueue enforces no limit on the total number of nodes or virtual labels of a source or of the cluster.
Together with `costLimit`, the two limits bound the memory and work of one evaluation.
A cluster with more than 4096 nodes works when each watched object covers at most 4096 nodes, such as one object per rack or partition.

When an evaluation fails, exceeds `costLimit`, or gives a rejected result, Kueue removes the virtual labels that the object previously set, as for a deleted object, until a later evaluation succeeds.
Kueue logs the error with the name of the object and counts it in `kueue_virtual_node_labels_evaluations_total` with `result="error"`.
Clearing instead of retaining avoids admitting workloads on stale labels (such as `Healthy`) and ensures every replica derives the same effective node labels from current cluster state regardless of restart timing.
When several objects of one source set the same key on a node, clearing a failing winning object also exposes another object's value.
Because clearing also drops topology levels on transient errors and still admits `NotIn` or `DoesNotExist` selectors, a configurable failure policy, handling of overlapping objects within one source, and a gauge for objects currently failing evaluation are reviewed for Beta.

#### Effective node labels

- The effective node labels of a node are the labels of the Node object whose key is not a managed key, together with the virtual node labels of the node.
  Kueue ignores a label of the Node object whose key is a managed key (see [A Node object can have a label with a managed key](#a-node-object-can-have-a-label-with-a-managed-key)).
  Two sources cannot set the same key, because configuration validation rejects overlapping managed keys.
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
- Records the removed constraints in `kueue.x-k8s.io/virtual-node-label-constraints` (see [Pod annotations](#pod-annotations)).

When Kueue builds the Workload from such a Pod (for `pod` and `deployment`), it adds the recorded node selector entries to the node selector of the Pod.
A recorded entry does not replace an entry of the Pod with the same key.
When the annotation has a `nodeAffinity`, Kueue uses it in place of the node affinity of the Pod.
If any Pod of a PodSet carries the annotation with a non-empty `nodeSelector` or with a required node affinity that differs from the Pod spec, Kueue also copies the annotation to the Pod template of the PodSet in the Workload.
When only preferred node affinity terms changed (or the annotation is empty), Kueue does not copy it, so a flavor without TAS still fits.
When Kueue starts a Pod of a Pod-based integration, it does not copy managed keys from `spec.nodeLabels` of the flavor to the Pod, and it adds these keys to `kueue.x-k8s.io/dropped-virtual-node-labels`.
For a job object, Kueue copies them to the Pod template as today, and the webhook removes them from the Pods.

The API server can call the webhook more than once for one request, and a user can set the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
A call on a Pod without managed keys changes nothing.
When the annotation exists and the webhook removes managed keys, the webhook adds the removed node selector entries to the annotation.
An entry from the Pod replaces a recorded entry with the same key.
The webhook records the node affinity only if the annotation has none.
If the annotation has a node affinity and Kueue's Pod mutating webhook removes a managed key from the node affinity of the Pod, it rejects the Pod, because it cannot merge the two.

#### Rollout and rollback

Kueue reads `virtualNodeLabels` only at startup, so a change of `sources` restarts every replica.
During the restart, one replica can remove a managed key from a Pod while another replica admits the Workload and does not check that key.

- If `TASVirtualNodeLabels` is enabled, a replica without the source still needs an eligible flavor for a PodSet that carries `kueue.x-k8s.io/virtual-node-label-constraints`.
  An admin therefore enables the feature gate on all replicas before adding the first source, and disables it only after removing all sources and the pending Pods that carry the annotation.
- Kueue removes a managed key from Pods and ignores it on Node objects, whether or not Node objects have a label with that key.
  An admin can therefore add a source while the Node labels are still present, compare the placement, and remove the Node labels later.
  Pods that were created before the source keep their managed keys and need the Node labels until they finish.
  A rollback needs the Node labels again.
- Other Workloads are not protected during the restart.
  The admin must hold admission on a ClusterQueue that uses the changed managed keys and has an ineligible flavor, a Pod-based integration other than `pod` and `deployment`, or a `NotIn` or `DoesNotExist` node affinity on these keys.

The user documentation gives the steps for a rollout and a rollback.

### Observability

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kueue_virtual_node_labels_evaluations_total` | Counter | `source`, `result`, `replica_role` | Evaluations of the expression of a source. `result` is `success` or `error`. |
| `kueue_virtual_node_labels_evaluation_duration_seconds` | Histogram | `source`, `replica_role` | Duration of one evaluation. |
| `kueue_virtual_node_labels_nodes_enriched` | Gauge | `source`, `replica_role` | Distinct node names for which the source sets a label, including names without a Node object. |
| `kueue_virtual_node_labels_source_synced` | Gauge | `source`, `replica_role` | `1` when the source has listed its objects, otherwise `0`. |

The `source` label holds the kind and group of the source, for example `Partition.topology.example.com`.
`kueue-controller-manager` logs when a source starts and finishes its first listing, when its kind is not served, when `namespace` is set for a cluster-scoped kind, and when an evaluation fails.

### Interactions

- **TAS preemption and other TAS feature gates**, such as `TASRespectNodeAffinityPreferred`, `TASTopologySpreading`, `TASMultiLayerTopology` and `TASResidualPodAccounting`: they read the effective node labels.
- **`ElasticJobsViaWorkloadSlicesWithTAS`**: Kueue checks a new workload slice against the effective node labels, and does not evict an existing slice when a virtual node label changes.
- **`TASFailedNodeReplacement`**: Kueue still detects a failed node from the conditions and taints of the Node object.
  A change of a virtual node label does not start a replacement, and Kueue checks a replacement node against the effective node labels.
- **`TASNodeFeasibilityForAllLevels`**: with this feature gate TAS checks each node also when the `Topology` has no hostname level.
  The `TopologyAssignment` still names domains with several nodes, so such a flavor is not eligible.
- **`SchedulerLibraryIntegration` and `SchedulerLibraryDeepIntegration`**: the scheduler library runs inside Kueue and reads the effective node labels, and Kueue still pins each Pod to `kubernetes.io/hostname` before `kube-scheduler` runs.
  `SchedulerLibraryDeepIntegration` must also restrict simulated Pods to the nodes of the topology snapshot of the flavor, so that it cannot select a node without a virtual topology level.
  This work is an Alpha prerequisite (see [Alpha](#alpha)).
  Delegation to `kube-scheduler` without a hostname pin (for example with native Kubernetes `PodGroup` objects) is not supported, because `kube-scheduler` reads only Node objects.
  If the simulator profiles later enable `InterPodAffinity` or `PodTopologySpread`, the simulation accepts a managed key as a `topologyKey`, but `kube-scheduler` checks it against the Node objects.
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

- Configuration validation: each rule in [Configuration validation](#configuration-validation), and the scope check of `namespace` at discovery.
- Evaluation: the accepted form and each rejected form of the result, both kinds of managed keys, and the cost limit.
- Effective node labels: both orders of arrival, a Node label with a managed key, several objects of one source, a deleted object, and a failed evaluation after a successful one.
- Requeue of inadmissible workloads after a change of a virtual node label, of a Node object, or of the Pod usage.
- Flavor eligibility: each of the four conditions, for an eligible flavor and for each type of ineligible flavor.
- Removal of managed keys from Pods: each field, a second call of the webhook, an existing annotation, and the role hash.
- Pod validation, and a Workload built from Pods with recorded constraints.
- `SchedulerLibraryIntegration` and `SchedulerLibraryDeepIntegration`: placement and preemption with virtual node labels.

#### Integration tests

- A source whose custom resource definition is installed before or after Kueue starts: Kueue admits Workloads only after the source has listed its objects.
- A source with `labelSelector` ignores non-matching objects, and removes the labels of an object that stops matching.
- A Job and a plain Pod that use managed keys are admitted on nodes whose Node objects do not have the labels, and their Pods have no managed key.
- A Pod group and a plain Pod on a flavor with a managed key in `spec.nodeLabels` have no managed key, and `kueue.x-k8s.io/dropped-virtual-node-labels` lists the removed keys.
- A Workload that waits for a label value is admitted after an update of the watched object.
- A Workload that uses a managed key stays pending, with the message, in a ClusterQueue without an eligible flavor.

#### e2e tests

One test in the sequential e2e suite, because it changes the Kueue Configuration.
A Job that uses managed keys runs on nodes whose Node objects do not have the labels, and `kube-scheduler` binds its Pods.
The test also checks that the metrics are exposed.

### Graduation Criteria

#### Alpha

- The feature is behind the `TASVirtualNodeLabels` feature gate, which is disabled by default.
- The documentation describes virtual node labels, has an example of a source, and gives the steps of a rollout and a rollback.
- [#20265](https://github.com/kubernetes-sigs/kueue/issues/20265) is resolved before shipping `TASVirtualNodeLabels` in Alpha so `SchedulerLibraryDeepIntegration` restricts simulated Pods to the nodes of the flavor's topology snapshot (fix in [#20798](https://github.com/kubernetes-sigs/kueue/pull/20798)).

#### Beta

- The feature gate is enabled by default.
- Reported bugs are fixed.
- A scale test shows the CPU and memory use of `kueue-controller-manager` and the admission latency with thousands of nodes and frequent updates of the watched objects.
- The behavior with `ProvisioningRequest`, `CapacityBufferACC` and `DQOLocalCapacityProvider` is defined.
- Kueue reports a Node object that has a label with a managed key, and a value that differs from the virtual node label.
- These choices are reviewed again with user feedback:
  - Support for a `Topology` without a hostname level (see [Alternatives](#alternatives)).
  - The sources in an API object instead of the Configuration (see [Alternatives](#alternatives)).
  - An API field instead of the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
  - A source that is not synced blocks only the flavors that use its managed keys.
  - A rejection, at admission, of a Workload whose Pods Kueue's Pod mutating webhook does not handle.
  - A rejection or check of a Pod that has a managed key absent from its Workload.
  - Allowing multiple sources to manage overlapping keys with a precedence rule (see [Alternatives](#alternatives)).
  - More than one source for a group and kind.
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

### A sync policy for each source

A `syncPolicy` field of a source could let Kueue admit Workloads before the source has listed its objects, for example for a kind that is installed after Kueue.
This KEP does not add it, because the need is not proven.
If users need it, a general option for all the kinds that Kueue watches is better than an option for virtual node labels only.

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
