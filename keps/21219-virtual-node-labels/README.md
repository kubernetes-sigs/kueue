# KEP-21219: Virtual Node Labels for Topology-Aware Scheduling

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [Terminology](#terminology)
  - [User Stories](#user-stories)
    - [Story 1: Partition data comes from a custom resource instead of Node labels](#story-1-partition-data-comes-from-a-custom-resource-instead-of-node-labels)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Writers of the watched objects control TAS placement for all tenants](#writers-of-the-watched-objects-control-tas-placement-for-all-tenants)
    - [A Node object can have a label with a managed key](#a-node-object-can-have-a-label-with-a-managed-key)
    - [A source that cannot sync stops all admission](#a-source-that-cannot-sync-stops-all-admission)
    - [A Pod can keep a managed key, or lose it without a check](#a-pod-can-keep-a-managed-key-or-lose-it-without-a-check)
    - [Evaluations and requeues increase the load of kueue-controller-manager](#evaluations-and-requeues-increase-the-load-of-kueue-controller-manager)
- [Design Details](#design-details)
  - [API](#api)
    - [Configuration API](#configuration-api)
    - [Annotations](#annotations)
    - [Feature gate](#feature-gate)
  - [Configuration validation](#configuration-validation)
  - [Computation of virtual node labels](#computation-of-virtual-node-labels)
  - [Effective node labels](#effective-node-labels)
  - [Flavor eligibility](#flavor-eligibility)
  - [Removal of managed keys from Pods](#removal-of-managed-keys-from-pods)
  - [Workloads that Kueue builds from Pods](#workloads-that-kueue-builds-from-pods)
  - [Change of the sources](#change-of-the-sources)
  - [Observability](#observability)
  - [Interactions](#interactions)
    - [Features that work without changes](#features-that-work-without-changes)
    - [Features that need extra code](#features-that-need-extra-code)
    - [Combinations that are not supported](#combinations-that-are-not-supported)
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
  - [A sync policy for each source](#a-sync-policy-for-each-source)
  - [State the constraint in a Kueue annotation instead of the node selector](#state-the-constraint-in-a-kueue-annotation-instead-of-the-node-selector)
  - [Remove the managed keys from the Pod template of the job](#remove-the-managed-keys-from-the-pod-template-of-the-job)
  - [Support a Topology without a hostname level](#support-a-topology-without-a-hostname-level)
  - [Describe the data with DRA](#describe-the-data-with-dra)
<!-- /toc -->

## Summary

This KEP adds virtual node labels to Topology-Aware Scheduling (TAS).
`kueue-controller-manager` computes labels for each node from custom resources, using CEL expressions from the Kueue Configuration, and keeps them in memory.
TAS uses these labels together with the labels of the Node object to make scheduling decisions and pins each Pod to its chosen node.
Before `kube-scheduler` sees a Pod, Kueue removes the virtual label keys from the Pod's node selector and node affinity so `kube-scheduler` does not reject the Pod.
Admins can then use topology and health data that changes often in TAS without writing it to Node objects.

## Motivation

TAS ([KEP-2724](../2724-topology-aware-scheduling/README.md)) reads all node labels from Node objects.
It uses them for the `Topology` levels, for the node labels of a `ResourceFlavor`, and for the node selector and node affinity of a PodSet.

Clusters with accelerators describe each node with data that changes often, such as the partitions that the node belongs to and the health of each partition.
Some platforms keep this data in custom resources.
The main example is the `PartitionTree` kind of the [partition-tree](https://github.com/ai-on-gke/partition-tree) project, which describes the hierarchy and the health of TPU partitions.
Other examples are the NFD `NodeFeature` objects that Topograph's `nfd` engine writes, and tier-1 Volcano `HyperNode` objects.
Each project defines its own schema, so Kueue cannot read these custom resources directly.

To use such data in TAS today, the platform or the admin must copy it to Node labels.
One change of a partition then updates every Node of the partition, and the API server sends each full Node update to every cluster-wide Node watcher.

A control-plane benchmark with 1,024 nodes, 64 partitions of 16 nodes and 20 partition updates per second shows the cost:

| Location of the partition data | Writes | Watch events | Control-plane CPU above idle |
| --- | --- | --- | --- |
| Node labels, with 20 cluster-wide Node watchers | 314.5 Node patches/s | 6,289/s (76.59 MiB/s) | 1.32 cores |
| 64 custom resources of one kind, with 4 watchers | 19.7 status patches/s | 78.6/s (0.34 MiB/s) | 0.09 cores (93% lower) |

The CPU is the total of `kube-apiserver`, `etcd`, `kube-controller-manager` and `kube-scheduler`.
One evaluation of the CEL expression for a 16-node partition takes about 0.56 ms.

### Goals

- Compute labels for each node from custom resources of any kind, with a CEL expression from the Kueue Configuration.
- Use these labels in TAS wherever TAS reads node labels.
- Follow the changes of the custom resources, without a change of Node objects and without a restart.
- Remove these labels from the node selector and node affinity of a Pod before `kube-scheduler` sees the Pod.
- Limit the cost of the CEL expressions and the label keys that they can set.

### Non-Goals

- Write the computed labels to Node objects, or make them visible to `kube-scheduler`.
  Virtual node labels have an effect only when TAS chooses the node.
- Support a `ResourceFlavor` without TAS, or a `Topology` whose lowest level is not `kubernetes.io/hostname`.
- Support Pods that Kueue does not manage, such as the Pods of a DaemonSet.
- Support managed keys in `topologySpreadConstraints`, `podAffinity` or `podAntiAffinity`.
- Evict a running workload when a virtual node label changes.
- Combine data from several objects in one CEL expression.
  Each evaluation reads one object.

## Proposal

Add a `virtualNodeLabels` section to the Kueue Configuration.
Each entry of `virtualNodeLabels.sources` names a kind of custom resource and the label keys that the entry manages.
A CEL expression in the entry maps one object of the kind to labels for nodes.

This KEP amends KEP-2724, which assumes that every node label is on the Node object.

### Terminology

- **virtual node label**: A label that Kueue computes for a node from a watched object.
  It exists only in the memory of `kueue-controller-manager`, never on the Node object.
- **source**: One entry of `virtualNodeLabels.sources`.
- **managed key**: A label key that is an entry of `managedKeys` of a source, or that starts with an entry of its `managedKeyPrefixes`.
  A source can set only its managed keys.
- **effective node labels**: The labels of the Node object whose key is not a managed key, combined with the virtual node labels of the node.
- **uses a managed key**: A PodSet uses a managed key when the key is in its node selector or in an expression of its required node affinity.
- **eligible flavor**: A `ResourceFlavor` with TAS whose `Topology` declares `kubernetes.io/hostname` as its lowest level.
- **Pod-based integrations**: `pod`, `deployment`, `statefulset`, `leaderworkerset.x-k8s.io/leaderworkerset` and `disaggregatedset.x-k8s.io/disaggregatedset`.
  Kueue's Pod mutating webhook gates their Pods before admission.

### User Stories

#### Story 1: Partition data comes from a custom resource instead of Node labels

An admin runs a cluster of accelerator nodes.
A hardware controller describes the partitions of the nodes and their health in custom resources, such as the `PartitionTree` objects of the [partition-tree](https://github.com/ai-on-gke/partition-tree) project.
The admin wants TAS to use this data without a copy in Node labels, because each change of a copy updates many Nodes.

The example uses a simplified schema with one partition per object.
A real `PartitionTree` holds a tree of partitions in its status.
CEL has no recursion, so the expression for it handles a fixed number of tree levels and is longer.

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
```

A user runs a Job that must fit in one rack and run only on healthy partitions.
The Pod template of the Job has these fields:

```yaml
metadata:
  annotations:
    kueue.x-k8s.io/podset-required-topology: topology.example.com/partition-rack
spec:
  nodeSelector:
    topology.example.com/partition-state: Healthy
```

While no healthy rack has room, the Workload stays pending, as for any TAS workload that does not fit.
When the hardware controller sets a `Partition` to `Healthy`, Kueue admits the Workload on that rack.
The Pods are created without the `partition-state` node selector, and TAS pins each Pod to its node.

If the label keys depend on the data, for example `topology.example.com/partition-<shape>-id`, the admin lists the prefix `topology.example.com/partition-` in `managedKeyPrefixes`.

### Notes/Constraints/Caveats

- Kueue checks virtual node labels only when it admits a Workload.
  If a label changes after that, `kube-scheduler` still binds the Pod to the assigned node.
  With a label of the Node object, `kube-scheduler` leaves the Pod pending.
- The feature needs the `pod` integration, also in a cluster that runs only Jobs (see [Configuration validation](#configuration-validation)).
  The Configuration in the Kueue manifests enables it.
- `kueue-controller-manager` needs the `get`, `list` and `watch` permissions for each watched kind.
  The Kueue manifests do not grant them, so the admin adds them.

### Risks and Mitigations

#### Writers of the watched objects control TAS placement for all tenants

A user who can create or update objects of a watched kind sets the virtual node labels.
That user can delay the workloads of other users, or move nodes between `ResourceFlavor`s and topology domains.
Admins must grant write access to a watched kind as carefully as the permission to change Node labels.
A source can set only its managed keys, and a managed key cannot be a key of Kubernetes itself.

#### A Node object can have a label with a managed key

The virtual node label wins.
For a managed key, Kueue never reads the label of the Node object, also when no source sets a value for the node.
Otherwise, a node falls back to a stale Node label when an object is deleted or an evaluation fails.
A broad entry of `managedKeyPrefixes`, such as `topology.example.com/`, therefore hides every Node label with that prefix from TAS.

In Alpha, Kueue does not report such a label, or a value that differs from the virtual node label.
The Beta criteria add this report.

#### A source that cannot sync stops all admission

Kueue admits no Workload until every source is synced (see [Computation of virtual node labels](#computation-of-virtual-node-labels)).
A missing custom resource definition, a missing permission to list the objects, or a `namespace` for a cluster-scoped kind prevents the sync.
This blocks every ClusterQueue, also one without TAS.
`kueue-controller-manager` keeps running, logs the error, and reports `kueue_virtual_node_labels_source_synced` as `0`.
It retries for a missing definition or permission, so a definition that is installed later unblocks admission.
An admin must install the custom resource definition and grant the permissions before adding the source.

#### A Pod can keep a managed key, or lose it without a check

Kueue removes managed keys only in its Pod mutating webhook.
The webhook handles a Pod only in a namespace that matches `managedJobsNamespaceSelector` and that the webhook configuration does not exclude.
Any other Pod keeps its managed keys and stays unschedulable, because no Node object has them.
The same applies when another webhook adds a managed key to a Pod after Kueue's webhook.
Such a Pod has a `FailedScheduling` event and no `kueue.x-k8s.io/dropped-virtual-node-labels` annotation.

When another admission plugin adds a managed key before Kueue's webhook, Kueue removes the key.
For a job, TAS does not check that key, because the Pod template of the job does not have it.
Admins must not add managed keys to Pods with other admission plugins.

#### Evaluations and requeues increase the load of kueue-controller-manager

Kueue evaluates an expression for each change of a watched object.
A change of the effective node labels also requeues the inadmissible workloads of the affected ClusterQueues.

- Kueue compiles each expression at startup, limits its size and the size of its result, and stops an evaluation that exceeds `costLimit`.
- Kueue ignores an update that does not change the effective node labels, and it batches the requeues (see [Interactions](#interactions)).
- `namespace` and `labelSelector` limit the watch, and the memory for it, to the objects that a source needs.

## Design Details

The feature has four parts, and each part has a subsection below:

1. A controller computes the virtual node labels from the watched objects.
2. TAS reads the effective node labels instead of the labels of the Node object.
3. Flavor assignment rejects a flavor that cannot enforce a managed key.
4. Kueue's Pod mutating webhook removes the managed keys from Pods.
   For the Pod-based integrations, it also records the removed constraints, which Kueue uses when it builds a Workload from Pods.

### API

#### Configuration API

```go
type Configuration struct {
	// ...

	// VirtualNodeLabels configures node labels that Kueue computes from
	// custom resources and uses in Topology-Aware Scheduling.
	// The labels exist only in memory and are never written to Node objects.
	// When unset, Kueue watches no custom resources and does not change Pods.
	// This field is alpha-level, guarded by the TASVirtualNodeLabels feature gate.
	// +optional
	VirtualNodeLabels *VirtualNodeLabels `json:"virtualNodeLabels,omitempty"`
}

// VirtualNodeLabels defines the sources of virtual node labels.
type VirtualNodeLabels struct {
	// Sources lists the kinds of custom resources that Kueue watches.
	// Kueue admits no Workload until it has listed and evaluated the objects
	// of every source for the first time.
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
	// Keys in the kubernetes.io, k8s.io and kueue.x-k8s.io domains, and in
	// their subdomains, are not allowed.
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
	// Prefixes in the kubernetes.io, k8s.io and kueue.x-k8s.io domains, and in
	// their subdomains, are not allowed.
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

#### Annotations

```go
const (
	// DroppedVirtualNodeLabelsAnnotation is an annotation that Kueue sets on a
	// Pod from which it removes managed keys.
	// The value lists the removed label keys, sorted and separated by commas.
	// It also lists the managed keys of the flavor that Kueue does not copy
	// to the Pod.
	// The annotation is for users and admins who inspect the Pod.
	// Kueue does not read it.
	DroppedVirtualNodeLabelsAnnotation = "kueue.x-k8s.io/dropped-virtual-node-labels"

	// VirtualNodeLabelConstraintsAnnotation is an annotation in which Kueue
	// records the node constraints that it removes from a Pod of a Pod-based
	// integration. Kueue sets it in the Pod mutating webhook.
	//
	// The value is a JSON object with two optional fields:
	// - nodeSelector: the removed entries of the node selector of the Pod.
	// - nodeAffinity: the full node affinity of the Pod before the removal.
	//   Kueue records it also when it removes only a node selector entry.
	// For example:
	// {"nodeSelector":{"topology.example.com/partition-state":"Healthy"}}
	//
	// Kueue uses the recorded constraints when it builds the Workload from
	// the Pod, so that Topology-Aware Scheduling checks them.
	// If Kueue removed a node selector entry or a required node affinity
	// expression from any Pod of a PodSet, it also copies the annotation to
	// the Pod template of the PodSet in the Workload.
	// Such a PodSet needs an eligible flavor.
	VirtualNodeLabelConstraintsAnnotation = "kueue.x-k8s.io/virtual-node-label-constraints"
)
```

#### Feature gate

The feature gate is `TASVirtualNodeLabels`.
It is Alpha and disabled by default, and it requires `TopologyAwareScheduling`.
When it is disabled, Kueue ignores `virtualNodeLabels` and both annotations.
An admin who disables it follows the order in [Change of the sources](#change-of-the-sources).

### Configuration validation

If `TASVirtualNodeLabels` is enabled, `kueue-controller-manager` validates `virtualNodeLabels` at startup and does not start when the section is invalid.
If the feature gate is disabled, Kueue does not validate the section.

Validation enforces the rules in the comments of the [Configuration API](#configuration-api), except the scope of `namespace`, which Kueue checks when it starts the watch.
It also rejects:

- A non-empty `sources` list when the `pod` integration is not enabled.
  The feature needs this integration for every type of job, because Kueue removes managed keys in its Pod mutating webhook.
  That webhook does nothing when the integration is disabled.
  `integrations.frameworks` enables the integration when it lists `pod`, or an integration that enables `pod` implicitly, such as `deployment`.
  The implicit form is enough to remove the managed keys, but Kueue manages plain Pods only when the list has `pod`, as today.
- An `expression` that is longer than 65536 bytes or does not compile.
  An expression can use the CEL standard library and the CEL extensions for optional types, bindings, strings, lists and two-variable comprehensions.
- A managed key that is not a valid label key, or a prefix that is not the beginning of one.

### Computation of virtual node labels

A new controller in `kueue-controller-manager` watches the objects of each source.
For each created or updated object, it evaluates the expression and stores the labels in the TAS cache.
When an object is deleted or stops matching `labelSelector`, the controller removes the labels of that object.

- **First sync**: A source is synced after it lists its objects for the first time and evaluates each of them, also when an evaluation fails.
  Kueue admits no Workload until every source is synced.
  Otherwise, a flavor that uses managed keys has no matching node at startup, and Kueue assigns the next flavor of the ClusterQueue.
- **Limits**: Kueue rejects a result with more than 4096 nodes, or with more than 64 labels for one node.
  The limits apply to the result of one object, not to a source or to the cluster.
- **Failed evaluation**: When an evaluation fails, exceeds `costLimit`, or gives a rejected result, Kueue removes the labels that the object set before, as for a deleted object.
  Kueue does not keep the last successful labels, because a replica that starts later does not have them.
  If no other object sets the key for the node, the node then matches a `NotIn` or `DoesNotExist` expression on that key.
- **Several objects**: When several objects of one source set the same key on a node, the object that is last in the order of namespace and name wins.
  When Kueue removes the labels of that object, for example after a failed evaluation, the value of the next object applies.
  A node selector such as `partition-state: Healthy` can then match the node again.
  The Beta criteria review this precedence.

### Effective node labels

TAS reads the effective node labels wherever it reads node labels today:

- to match nodes to a `ResourceFlavor`,
- to build the `Topology` levels, and
- to check the node selector and node affinity of a PodSet.

Capacity, taints and readiness still come from the Node object.

A change of the effective node labels has the same effect as a label change of the Node object.
TAS reads the new labels in the next scheduling cycle, and Kueue requeues the inadmissible workloads.

### Flavor eligibility

Only an eligible flavor can enforce a managed key.
Its `TopologyAssignment` names nodes, so Kueue pins each Pod to a node that TAS checked against the effective node labels.
Any other flavor leaves the choice of the node to `kube-scheduler`, which does not know the virtual node labels.

When Kueue assigns flavors to a PodSet, a flavor that is not eligible does not fit if one of these is true:

- The PodSet uses a managed key.
- The Pod template of the PodSet has the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
- `spec.nodeLabels` of the flavor has a managed key.
- A level of the `Topology` of the flavor is a managed key.

The `QuotaReserved` condition of the Workload then has the message `Flavor "<name>" does not support virtual node labels`.
A managed key in a preferred node affinity term does not make a flavor unfit, because a preference needs no enforcement.

A flavor without TAS can give quota for resources that the Pods do not request, such as the output of a resource transformation.
For a PodSet with a TAS annotation, the first two conditions do not apply to such a flavor, because the TAS flavor chooses the nodes.

Ungating does not change.
The `TopologyAssignment` of an eligible flavor has only the `kubernetes.io/hostname` level, so Kueue adds only that node selector to the Pod.

### Removal of managed keys from Pods

Kubernetes rejects an update that removes a node selector entry or a required node affinity expression from a Pod, also while the Pod has scheduling gates.
Kueue therefore removes the managed keys when the Pod is created, in its Pod mutating webhook.

The webhook changes a Pod that has the `kueue.x-k8s.io/topology` scheduling gate.
The Pods of a job that Kueue admitted with TAS have the gate, and the webhook adds it to the Pods of the Pod-based integrations.
The webhook:

1. Removes the managed keys from the node selector.
2. Removes the expressions with a managed key from each term of the required and the preferred node affinity.
   If a required term has no expression or field left, the webhook removes the whole required node affinity.
   The terms are alternatives, so the node that TAS chose can match only this term and fail the others.
3. Lists the removed keys in the `kueue.x-k8s.io/dropped-virtual-node-labels` annotation.

The removal is safe because of [flavor eligibility](#flavor-eligibility): TAS checks the original constraints and pins the Pod to one node.

The Pod template of a job keeps its managed keys, so the PodSet of the Workload has them.
Kueue copies `spec.nodeLabels` of the flavor to the Pod template of a job as today, and the webhook removes the managed keys from its Pods.
A Pod of a Pod-based integration exists before Kueue assigns a flavor, so Kueue does not copy the managed keys of the flavor to that Pod.

### Workloads that Kueue builds from Pods

For the `pod` and `deployment` integrations, Kueue builds the Workload from the Pods, after the webhook removed the managed keys.
The webhook therefore records the removed constraints of each Pod of a Pod-based integration in the `kueue.x-k8s.io/virtual-node-label-constraints` annotation (see [Annotations](#annotations)).
Kueue uses the recorded constraints in the PodSet, and TAS checks them like the constraints of a job.

- The webhook computes the role hash of a Pod before it removes the managed keys.
  Pods that differ only in managed keys then stay in different PodSets.
- Kueue's Pod validating webhook checks the annotation.
  It rejects an invalid value and a node selector key that is not a managed key.
  It also rejects a recorded node affinity that, without its managed keys, differs from the node affinity of the Pod.
  After the creation of the Pod, the annotation is immutable.
  A value that passes has the same effect as the same constraints in the Pod spec, so a user gains nothing by setting the annotation.

The other Pod-based integrations build the Workload from the Pod template of the parent object, which keeps its managed keys, so they do not read the annotation.

### Change of the sources

Kueue reads `virtualNodeLabels` only at startup, so a change of the sources needs a restart of every replica.
During the restart, one replica can remove a managed key from a Pod while another replica admits the Workload and does not check that key.
The admin therefore holds admission on the ClusterQueues that use the changed managed keys.
Two more rules keep the constraints of the Pods:

- **First source**: The admin enables the feature gate on all replicas before adding the first source.
  A replica without the source then still needs an eligible flavor for a PodSet with the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
- **Removal of a source**: The admin copies the data to Node labels again, removes the source, and then deletes the pending Pods from which Kueue removed managed keys.
  These Pods are then created again with their constraints.
  The admin disables the feature gate only after these steps, because Kueue then ignores the recorded constraints.

Kueue ignores a managed key on Node objects, so an admin can add a source before removing the Node labels.
A Pod that was created before the source keeps its managed keys and needs the Node labels.

The user documentation gives the steps for a rollout and a rollback.

### Observability

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `kueue_virtual_node_labels_evaluations_total` | Counter | `source`, `result`, `replica_role` | Evaluations of the expression of a source. `result` is `success` or `error`. |
| `kueue_virtual_node_labels_evaluation_duration_seconds` | Histogram | `source`, `replica_role` | Duration of one evaluation. |
| `kueue_virtual_node_labels_nodes_enriched` | Gauge | `source`, `replica_role` | Distinct node names for which the source sets a label, including names without a Node object. |
| `kueue_virtual_node_labels_source_synced` | Gauge | `source`, `replica_role` | `1` when the source is synced, otherwise `0`. |

The `source` label holds the kind and group of the source, for example `Partition.topology.example.com`.

### Interactions

#### Features that work without changes

The TAS features in this list read node labels through the TAS cache, so they use the effective node labels.

- TAS preemption, and the feature gates `TASRespectNodeAffinityPreferred`, `TASTopologySpreading`, `TASMultiLayerTopology` and `TASResidualPodAccounting`.
- `ElasticJobsViaWorkloadSlicesWithTAS` and `TASFailedNodeReplacement`.
  A change of a virtual node label does not evict a workload slice and does not start a node replacement.
- `SchedulerLibraryIntegration`: the scheduler library runs inside Kueue, and Kueue still pins each Pod to its node.
- All job integrations that support TAS, except the Pod-based integrations (see the next list).
- MultiKueue: each worker cluster has its own `virtualNodeLabels` section.
  The manager cluster must not list the managed keys of a worker cluster.
  Otherwise, it removes these keys from the Pods that it copies to the worker.

#### Features that need extra code

- **Pod-based integrations**: Kueue does not copy the managed keys of the flavor to their Pods.
  For `pod` and `deployment`, Kueue also uses the recorded constraints of the Pods in the Workload (see [Workloads that Kueue builds from Pods](#workloads-that-kueue-builds-from-pods)).
- **Inadmissible workload requeue** ([KEP-16450](../16450-configurable-inadmissible-workload-requeuer/README.md)): a change of the effective node labels is a new requeue trigger.
  If the watched objects change often, a longer `inadmissibleWorkloadRequeuer.batchPeriod` reduces the number of requeues.
- **`SchedulerLibraryDeepIntegration`**: the simulation must restrict Pods to the nodes of the topology snapshot of the flavor, so that it cannot select a node without a virtual topology level.
  This work is an Alpha prerequisite (see [Alpha](#alpha)).

#### Combinations that are not supported

The Beta criteria review only `ProvisioningRequest`, `CapacityBufferACC`, `DQOLocalCapacityProvider` and a `Topology` without a hostname level.

- **A flavor without TAS, or a `Topology` without a hostname level**, also with `TASNodeFeasibilityForAllLevels`: see [Flavor eligibility](#flavor-eligibility).
- **Placement by `kube-scheduler`**: `kube-scheduler` reads only Node objects, so virtual node labels work only when Kueue TAS chooses the node.
  A topology constraint of Kubernetes Workload-Aware Scheduling on a managed key is not supported.
  Delegation to `kube-scheduler` without a hostname pin, for example with native Kubernetes `PodGroup` objects, is also not supported.
- **`topologySpreadConstraints`, `podAffinity` and `podAntiAffinity`** with a managed key: Kueue does not remove managed keys from these fields, and `kube-scheduler` checks them against the Node objects.
- **`ProvisioningRequest` and `CapacityBufferACC`**, for a PodSet that uses a managed key or a flavor with a managed key in `spec.nodeLabels`: the autoscaler finds no node group with these labels.
- **`DQOLocalCapacityProvider`**, for a flavor with a managed key in `spec.nodeLabels` or in its `Topology` levels: the provider reads only Node objects.
- **DRA**: a node selector of a `ResourceSlice` with a managed key, because `kube-scheduler` checks it against the Node object.

### Test Plan

[x] I/we understand the owners of the involved components may require updates to
existing tests to make this code solid enough prior to committing the changes necessary
to implement this enhancement.

#### Prerequisite testing updates

None.

#### Unit tests

- Configuration validation: each rule in [Configuration validation](#configuration-validation).
- The disabled feature gate: no validation, and Kueue ignores `virtualNodeLabels` and both annotations.
- Evaluation: the accepted form and each rejected form of the result, both kinds of managed keys, and the cost limit.
- Effective node labels: a Node label with a managed key, a deleted object, and a failed evaluation after a successful one.
- Several objects that set the same key on a node, also after a failed evaluation of the winning object.
- Flavor eligibility: each of the four conditions, for an eligible flavor, for each type of ineligible flavor, and for a flavor that gives only quota.
- Removal of managed keys from Pods: each field, a repeated call of the webhook that changes nothing, and the role hash.
- Pod validation, and a Workload built from Pods with recorded constraints, also on only some Pods of a PodSet.
- Requeue of inadmissible workloads after a change of a virtual node label.
- `SchedulerLibraryIntegration` and `SchedulerLibraryDeepIntegration`: placement and preemption with virtual node labels.

#### Integration tests

- Kueue admits Workloads only after each source is synced, also when the custom resource definition is installed after Kueue starts.
- A source with `labelSelector` ignores non-matching objects, and removes the labels of an object that stops matching.
- A Job and a plain Pod that use managed keys are admitted on nodes whose Node objects do not have the labels, and their Pods have no managed key.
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

- The feature gate is enabled by default, and reported bugs are fixed.
- A scale test shows the CPU and memory use of `kueue-controller-manager` and the admission latency with thousands of nodes and frequent updates of the watched objects.
- The behavior with `ProvisioningRequest`, `CapacityBufferACC` and `DQOLocalCapacityProvider` is defined.
- Kueue reports a Node object that has a label with a managed key, and a value that differs from the virtual node label.
- These choices are reviewed again with user feedback:
  - The sources in an API object instead of the Configuration, so that a change needs no restart.
  - Support for a `Topology` without a hostname level.
  - An API field instead of the `kueue.x-k8s.io/virtual-node-label-constraints` annotation.
  - A source that is not synced blocks only the flavors that use its managed keys.
  - The policy for a failed evaluation (remove or keep the labels of the object), and the precedence between objects that set the same key on a node.
  - Overlapping managed keys between sources, with a precedence rule, and more than one source for a group and kind.
    Alpha rejects both, and a later release can relax these rules.

#### Stable

- Reported bugs and user feedback are addressed.

## Implementation History

- 2026-12-14: Initial KEP.

## Drawbacks

- `kueue-controller-manager` runs CEL expressions from the Configuration and watches kinds that Kueue does not define.
- Only Kueue knows the virtual node labels.
  `kube-scheduler`, autoscalers and other components that read Node objects do not see them, and `kubectl` does not show them.
- Every Pod that TAS places must pass through Kueue's Pod mutating webhook, so the `pod` integration must be enabled.
  The Pod then differs from the Pod template of its job.
- A change of the sources needs a restart of `kueue-controller-manager`.

## Alternatives

### Copy the data to Node labels

This is what admins and external controllers do today.
For example, the `k8s` engine of [Topograph](https://github.com/dsx-ai-factory/topograph) writes the network and accelerator topology to Node labels for schedulers such as Kueue TAS.
Node labels work well for static physical topology that changes rarely.
However, the watch cost in [Motivation](#motivation) applies to every writer of Node labels, not only to manual copies, when the labels change often.
Topograph also does not publish the health of nodes or partitions, so data such as partition health is the main case for virtual node labels.

### A Kueue API object that holds the labels of each node

A hardware controller, or an adapter for it, writes the labels of each node to an object of a new Kueue kind.
Kueue then needs no CEL expressions and watches only its own kind.
This KEP does not choose it.
Each vendor needs an adapter that keeps a second copy of the data, and each change of the data becomes one more write to the API server.

### Sources in an API object instead of the Configuration

An API object can change without a restart and can report errors in its status.
This KEP does not choose it for Alpha.
A user who can create such an object makes `kueue-controller-manager` watch any kind that it can read and run any expression.
The Configuration limits this to the admin who deploys Kueue, and it already holds CEL expressions, in the device selectors of the DRA integration.

### A sync policy for each source

A `syncPolicy` field of a source lets Kueue admit Workloads before the source is synced, for example for a kind that is installed after Kueue.
This KEP does not add it, because the need is not proven.
If users need it, a general option for all the kinds that Kueue watches is better than an option for virtual node labels only.

### State the constraint in a Kueue annotation instead of the node selector

A user states a constraint on a virtual node label in an annotation of the Pod template, next to the TAS annotations.
Then `kube-scheduler` never sees a managed key, and Kueue removes nothing from Pods.
This KEP does not choose it.
Existing workloads and controllers that set `nodeSelector` and `nodeAffinity` need changes, and users need a second syntax for node constraints.

### Remove the managed keys from the Pod template of the job

Kueue removes the managed keys from the Pod template when it starts a job, and restores them when it stops the job.
This does not work for node affinity, because some job controllers, such as JobSet, reject a change of the node affinity of an existing job.
It also does not cover the Pod-based integrations.

### Support a Topology without a hostname level

Kueue pins each Pod to the nodes of its assigned domain with a node affinity that lists their hostnames.
The list grows with the domain, and Kueue must find, when it ungates the Pod, the nodes of the domain that match the removed constraints.

### Describe the data with DRA

DRA ([KEP-2941](../2941-DRA/README.md)) describes the devices of a node and their attributes outside the Node object.
It fits the health of a device.
It does not give TAS the levels of a `Topology` or the node labels of a `ResourceFlavor`.
A workload must also request devices with ResourceClaims instead of node selectors.
