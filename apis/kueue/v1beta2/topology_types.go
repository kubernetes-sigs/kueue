/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta2

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// PodSetRequiredTopologyAnnotation indicates that a PodSet requires
	// Topology Aware Scheduling, and requires scheduling all pods on nodes
	// within the same topology domain corresponding to the topology level
	// indicated by the annotation value (e.g. within a rack or within a block).
	PodSetRequiredTopologyAnnotation = "kueue.x-k8s.io/podset-required-topology"

	// PodSetPreferredTopologyAnnotation indicates that a PodSet requires
	// Topology Aware Scheduling, but scheduling all pods within pods on nodes
	// within the same topology domain is a preference rather than requirement.
	//
	// The levels are evaluated one-by-one going up from the level indicated by
	// the annotation. If the PodSet cannot fit within a given topology domain
	// then the next topology level up is considered. If the PodSet cannot fit
	// at the highest topology level, then it gets admitted as distributed
	// among multiple topology domains.
	PodSetPreferredTopologyAnnotation = "kueue.x-k8s.io/podset-preferred-topology"

	// PodSetUnconstrainedTopologyAnnotation indicates that a PodSet does not have any topology requirements.
	// Kueue admits the PodSet if there's enough free capacity available.
	// Recommended for PodSets that don't need low-latency or high-throughput pod-to-pod communication,
	// but want to leverage TAS capabilities improve accuracy of admitting jobs
	//
	// +kubebuilder:validation:Type=boolean
	PodSetUnconstrainedTopologyAnnotation = "kueue.x-k8s.io/podset-unconstrained-topology"

	// PodSetSliceRequiredTopologyAnnotation indicates that a PodSet requires
	// Topology Aware Scheduling, and requires scheduling each PodSet slice on nodes
	// within the topology domain corresponding to the topology level
	// indicated by the annotation value (e.g. within a rack or within a block).
	PodSetSliceRequiredTopologyAnnotation = "kueue.x-k8s.io/podset-slice-required-topology"

	// PodSetSliceSizeAnnotation describes the requested size of a podset slice
	// for which Kueue finds a requested topology domain.
	//
	// This annotation is required if `kueue.x-k8s.io/podset-slice-required-topology`
	// is defined.
	PodSetSliceSizeAnnotation = "kueue.x-k8s.io/podset-slice-size"

	// PodSetSliceRequiredTopologyConstraintsAnnotation contains a JSON-encoded
	// array of topology constraints for multi-level slice subdivision.
	// Each entry specifies a topology level and slice size. This annotation
	// is mutually exclusive with PodSetSliceRequiredTopologyAnnotation and
	// PodSetSliceSizeAnnotation.
	//
	// This annotation is beta-level for the TASMultiLayerTopology feature gate.
	PodSetSliceRequiredTopologyConstraintsAnnotation = "kueue.x-k8s.io/podset-slice-required-topology-constraints"

	// TopologySchedulingGate is used to delay scheduling of a Pod until the
	// nodeSelectors corresponding to the assigned topology domain are injected
	// into the Pod. For the Pod-based integrations the gate is added in webhook
	// during the Pod creation.
	TopologySchedulingGate = "kueue.x-k8s.io/topology"

	// WorkloadAnnotation is an annotation set on the Job's PodTemplate to
	// indicate the name of the admitted Workload corresponding to the Job. The
	// annotation is set when starting the Job, and removed on stopping the Job.
	WorkloadAnnotation = "kueue.x-k8s.io/workload"

	// PodIndexOffsetAnnotation is an annotation on the Pod's metadata
	// belonging to a Workload. It indicates an offset which represents starting index number
	// within the same replica.
	PodIndexOffsetAnnotation = "kueue.x-k8s.io/pod-index-offset"

	// PodGroupPodIndexLabel is a label set on the Pod's metadata belonging
	// to a Pod group. It indicates the Pod's index within the group.
	PodGroupPodIndexLabel = "kueue.x-k8s.io/pod-group-pod-index"

	// PodGroupPodIndexLabelAnnotation is an annotation on the Pod's metadata
	// belonging to a Pod group. It indicates a label name used to retrieve
	// the Pod's index within the group.
	PodGroupPodIndexLabelAnnotation = "kueue.x-k8s.io/pod-group-pod-index-label"

	// PodSetGroupName is an annotation indicating the name of the group of PodSets. PodSet Group
	// is a unit flavor assignment and topology domain fitting.
	PodSetGroupName = "kueue.x-k8s.io/podset-group-name"

	// PodSetTopologySpreadingAnnotation contains a JSON-encoded object
	// describing how Workloads matching a label selector should be spread
	// across topology domains. The value carries a list of workload label
	// selector requirements identifying which Workloads are spread against
	// each other, and a list of rules, each naming a topology level key and
	// the maximum share of matching Workloads a domain at that level may hold
	// for the next PodSet group to still be placed there.
	//
	// This annotation must be set alongside PodSetRequiredTopologyAnnotation:
	// spreading counts a PodSet group as occupying a single domain per rule
	// level, which only holds for required topology.
	//
	// This annotation is alpha-level for the TASTopologySpreading feature gate.
	PodSetTopologySpreadingAnnotation = "kueue.x-k8s.io/podset-topology-spreading"

	// PodSetFailedNodeWithSucceededPodsAnnotation tells the TAS node controller
	// what to do with a failed node on which every Pod of the PodSet that the
	// Workload's TopologyAssignment places there has succeeded.
	// Possible values are:
	// - Replace (default, also when the annotation is absent): replace the node,
	//   because the job may run another Pod in the place of a succeeded one.
	// - Keep: keep the node, because the job never runs another Pod in the place
	//   of a succeeded one.
	// Kueue reads the annotation from the Pods. When it starts a batch/v1 Job that
	// is not elastic, or a JobSet or TrainJob that never restarts, it sets Keep on
	// the Pod templates of Jobs whose completions don't exceed their parallelism,
	// unless the user already set the annotation there.
	// This annotation is alpha-level for the TASKeepNodeWithSucceededPods feature gate.
	PodSetFailedNodeWithSucceededPodsAnnotation = "kueue.x-k8s.io/podset-failed-node-with-succeeded-pods"

	// PodSetFailedNodeWithSucceededPodsReplace is the default value of
	// PodSetFailedNodeWithSucceededPodsAnnotation.
	PodSetFailedNodeWithSucceededPodsReplace = "Replace"

	// PodSetFailedNodeWithSucceededPodsKeep is the value of
	// PodSetFailedNodeWithSucceededPodsAnnotation for a PodSet whose succeeded
	// Pods are never replaced.
	PodSetFailedNodeWithSucceededPodsKeep = "Keep"

	// WorkloadSliceNameAnnotation identifies the original workload name in a slice chain.
	// It is set on every Workload created in the chain of the workloads, as well as on the Pods
	// associated with that Workload.
	// This annotation is alpha-level for the ElasticJobsViaWorkloadSlices feature gate.
	WorkloadSliceNameAnnotation = "kueue.x-k8s.io/workload-slice-name"
)

// TopologySpec defines the desired state of Topology
type TopologySpec struct {
	// levels define the levels of topology.
	//
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self == oldSelf || (self[size(self) - 1].nodeLabel == 'kubernetes.io/hostname' && oldSelf[size(oldSelf) - 1].nodeLabel == 'kubernetes.io/hostname')",message="levels are mutable only when kubernetes.io/hostname is the lowest level both before and after the change"
	// +kubebuilder:validation:XValidation:rule="size(self.filter(i, size(self.filter(j, j == i)) > 1)) == 0",message="must be unique"
	// +kubebuilder:validation:XValidation:rule="size(self.filter(i, i.nodeLabel == 'kubernetes.io/hostname')) == 0 || self[size(self) - 1].nodeLabel == 'kubernetes.io/hostname'",message="the kubernetes.io/hostname label can only be used at the lowest level of topology"
	Levels []TopologyLevel `json:"levels,omitempty"`
}

// TopologyLevel defines the desired state of TopologyLevel
type TopologyLevel struct {
	// nodeLabel indicates the name of the node label for a specific topology
	// level.
	//
	// Examples:
	// - cloud.provider.com/topology-block
	// - cloud.provider.com/topology-rack
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=316
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$`
	NodeLabel string `json:"nodeLabel,omitempty"`
}

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Cluster,shortName={topo}

// Topology is the Schema for the topology API
type Topology struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the metadata of the Topology.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the specification of the Topology.
	// +optional
	Spec TopologySpec `json:"spec"`
}

// +kubebuilder:object:root=true

// TopologyList contains a list of Topology
type TopologyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Topology `json:"items"`
}
