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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ClusterQueue status condition types.
const (
	// ClusterQueueActive indicates that the ClusterQueue can admit new workloads and its quota
	// can be borrowed by other ClusterQueues in the same cohort.
	ClusterQueueActive string = "Active"
	// EffectiveQuotaActive indicates whether status.effectiveQuotas is in effect.
	// When False, Kueue ignores status.effectiveQuotas and uses
	// spec.resourceGroups. It is set on ClusterQueues and Cohorts while
	// status.effectiveQuotas is set and the DynamicQuotaOrchestration feature
	// gate is enabled.
	EffectiveQuotaActive string = "EffectiveQuotaActive"
)

// EffectiveQuotaActive condition reasons.
const (
	// EffectiveQuotaActiveReasonIssued means status.effectiveQuotas was set and
	// is in effect. The condition is True. It is set when the condition is
	// added, and when status.effectiveQuotas.expirationTime is removed after it
	// expired.
	EffectiveQuotaActiveReasonIssued = "Issued"
	// EffectiveQuotaActiveReasonRenewed means status.effectiveQuotas.expirationTime
	// was moved to the future after it expired. The condition is True.
	EffectiveQuotaActiveReasonRenewed = "Renewed"
	// EffectiveQuotaActiveReasonExpired means status.effectiveQuotas.expirationTime
	// has passed. The condition is False.
	EffectiveQuotaActiveReasonExpired = "Expired"
)

// ClusterQueue Active condition reasons.
const (
	ClusterQueueActiveReasonTerminating                              = "Terminating"
	ClusterQueueActiveReasonStopped                                  = "Stopped"
	ClusterQueueActiveReasonFlavorNotFound                           = "FlavorNotFound"
	ClusterQueueActiveReasonAdmissionCheckNotFound                   = "AdmissionCheckNotFound"
	ClusterQueueActiveReasonAdmissionCheckInactive                   = "AdmissionCheckInactive"
	ClusterQueueActiveReasonMultipleMultiKueueAdmissionChecks        = "MultipleMultiKueueAdmissionChecks"
	ClusterQueueActiveReasonMultiKueueAdmissionCheckAppliedPerFlavor = "MultiKueueAdmissionCheckAppliedPerFlavor"
	ClusterQueueActiveReasonMultiKueueWithProvisioningRequest        = "MultiKueueWithProvisioningRequest"
	ClusterQueueActiveReasonTopologyNotFound                         = "TopologyNotFound"
	ClusterQueueActiveReasonCohortCycleDetected                      = "CohortCycleDetected"
	ClusterQueueActiveReasonUnknown                                  = "Unknown"
	ClusterQueueActiveReasonReady                                    = "Ready"
)

// ClusterQueueReference is the name of the ClusterQueue.
// It must be a DNS (RFC 1123) and has the maximum length of 253 characters.
//
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type ClusterQueueReference string

// CohortReference is the name of the Cohort.
//
// Validation of a cohort name is equivalent to that of object names:
// subdomain in DNS (RFC 1123).
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type CohortReference string

// ClusterQueueSpec defines the desired state of ClusterQueue
// +kubebuilder:validation:XValidation:rule="!has(self.cohortName) && has(self.resourceGroups) ? self.resourceGroups.all(rg, rg.flavors.all(f, f.resources.all(r, !has(r.borrowingLimit)))) : true", message="borrowingLimit must be nil when cohort is empty"
type ClusterQueueSpec struct {
	// resourceGroups describes groups of resources.
	// Each resource group defines the list of resources and a list of flavors
	// that provide quotas for these resources.
	// Each resource and each flavor can only form part of one resource group.
	// resourceGroups can be up to 16, with a max of 256 total flavors across all groups.
	//
	// Many flavors can increase admission latency, especially with many
	// ClusterQueues or frequent workload submissions. Depending on
	// flavorFungibility, the scheduler may try every flavor and simulate
	// preemption for each. Configure only necessary flavors and evaluate
	// performance under representative peak load.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ResourceGroups []ResourceGroup `json:"resourceGroups,omitempty"`

	// cohortName that this ClusterQueue belongs to. CQs that belong to the
	// same cohort can borrow unused resources from each other.
	//
	// A CQ can be a member of a single borrowing cohort. A workload submitted
	// to a queue referencing this CQ can borrow quota from any CQ in the cohort.
	// Only quota for the [resource, flavor] pairs listed in the CQ can be
	// borrowed.
	// If empty, this ClusterQueue cannot borrow from any other ClusterQueue and
	// vice versa.
	//
	// A cohort is a name that links CQs together, but it doesn't reference any
	// object.
	// +optional
	CohortName CohortReference `json:"cohortName,omitempty"`

	// queueingStrategy indicates the queueing strategy of the workloads
	// across the queues in this ClusterQueue.
	// Current Supported Strategies:
	//
	// - StrictFIFO: workloads are ordered strictly by creation time.
	// Older workloads that can't be admitted will block admitting newer
	// workloads even if they fit available quota.
	// - BestEffortFIFO: workloads are ordered by creation time,
	// however older workloads that can't be admitted will not block
	// admitting newer workloads that fit existing quota.
	//
	// +optional
	// +kubebuilder:default=BestEffortFIFO
	// +kubebuilder:validation:Enum=StrictFIFO;BestEffortFIFO
	QueueingStrategy QueueingStrategy `json:"queueingStrategy,omitempty"`

	// namespaceSelector defines which namespaces are allowed to submit workloads to
	// this clusterQueue. Beyond this basic support for policy, a policy agent like
	// Gatekeeper should be used to enforce more advanced policies.
	// Defaults to null which is a nothing selector (no namespaces eligible).
	// If set to an empty selector `{}`, then all namespaces are eligible.
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`

	// flavorFungibility defines whether a workload should try the next flavor
	// before borrowing or preempting in the flavor being evaluated.
	// +optional
	// +kubebuilder:default={}
	FlavorFungibility *FlavorFungibility `json:"flavorFungibility,omitempty"`

	// preemption defines the preemption policies.
	// +kubebuilder:default={}
	// +optional
	Preemption *ClusterQueuePreemption `json:"preemption,omitempty"`

	// admissionChecksStrategy defines a list of strategies to determine which ResourceFlavors require AdmissionChecks.
	// +optional
	AdmissionChecksStrategy *AdmissionChecksStrategy `json:"admissionChecksStrategy,omitempty"`

	// stopPolicy - if set to a value different from None, the ClusterQueue is considered Inactive, no new reservation being
	// made.
	//
	// Depending on its value, its associated workloads will:
	//
	// - None - Workloads are admitted
	// - HoldAndDrain - Admitted workloads are evicted and Reserving workloads will cancel the reservation.
	// - Hold - Admitted workloads will run to completion and Reserving workloads will cancel the reservation.
	//
	// +kubebuilder:validation:Enum=None;Hold;HoldAndDrain
	// +kubebuilder:default="None"
	// +optional
	StopPolicy *StopPolicy `json:"stopPolicy,omitempty"`

	// fairSharing defines the properties of the ClusterQueue when
	// participating in FairSharing.  The values are only relevant
	// if FairSharing is enabled in the Kueue configuration.
	// +optional
	FairSharing *FairSharing `json:"fairSharing,omitempty"`

	// admissionScope indicates whether ClusterQueue uses the Admission Fair Sharing
	// +optional
	AdmissionScope *AdmissionScope `json:"admissionScope,omitempty"`

	// concurrentAdmissionPolicy defines the configuration for ConcurrentAdmission feature.
	// Its main capability is to allow Workloads pursuing multiple flavors at the same time, and starting on the first flavor that led to admission.
	// Additionally after the admission, Workloads can still try to pursue capacity on the more preferable flavors while running.
	// It enables them to migrate to more preferable, whenever capacity appears.
	//
	// When set, resourceGroups must contain exactly one group with at most
	// 32 flavors, and queueingStrategy must be BestEffortFIFO. Kueue creates
	// a Variant Workload for each flavor (or for each entry of
	// explicitVariants), even if unsuitable, multiplying the number of
	// Workloads that the scheduler and controllers process.
	// This field is immutable.
	//
	// +optional
	ConcurrentAdmissionPolicy *ConcurrentAdmissionPolicy `json:"concurrentAdmissionPolicy,omitempty"`
}

// AdmissionChecksStrategy defines a strategy for a AdmissionCheck.
type AdmissionChecksStrategy struct {
	// admissionChecks is a list of strategies for AdmissionChecks
	// +listType=map
	// +listMapKey=name
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	AdmissionChecks []AdmissionCheckStrategyRule `json:"admissionChecks,omitempty"`
}

// AdmissionCheckStrategyRule defines rules for a single AdmissionCheck
type AdmissionCheckStrategyRule struct {
	// name is an AdmissionCheck's name.
	// +required
	Name AdmissionCheckReference `json:"name,omitempty"`

	// onFlavors is a list of ResourceFlavors' names that this AdmissionCheck should run for.
	// If empty, the AdmissionCheck will run for all workloads submitted to the ClusterQueue.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	OnFlavors []ResourceFlavorReference `json:"onFlavors,omitempty"`
}

type QueueingStrategy string

const (
	// StrictFIFO means that workloads of the same priority are ordered strictly by creation time.
	// Older workloads that can't be admitted will block admitting newer
	// workloads even if they fit available quota.
	StrictFIFO QueueingStrategy = "StrictFIFO"

	// BestEffortFIFO means that workloads of the same priority are ordered by creation time,
	// however older workloads that can't be admitted will not block
	// admitting newer workloads that fit existing quota.
	BestEffortFIFO QueueingStrategy = "BestEffortFIFO"
)

type ConcurrentAdmissionPolicy struct {
	// migration defines the constraints on Workload's migration.
	// The mechanism itself creates "Variants" of the same Workload, each pursuing a different flavor.
	// All Variants belong to the same "Parent" Workload, and are picked up by Kueue scheduler independently.
	// Once one of the Variants is admitted, the Parent Workload gets also admitted. The Variants that pursue more
	// favorable flavors keep trying to get admitted and if they succeed, the Workload migrates to the new flavor.
	// The Variants that pursue less favorable flavors are deactivated.
	// Flavor preferences are expressed through the order of flavors in the ClusterQueue,
	// or through the order of explicitVariants when it is set.
	//
	// +required
	Migration ConcurrentAdmissionMigration `json:"migration"`

	// explicitVariants defines the Variants that Kueue creates for each Workload.
	// Use it when PodSets need different flavors, for example a CPU head and GPU workers.
	// If not set, Kueue creates one Variant for each flavor of the ResourceGroup, and
	// that Variant can use only its flavor.
	// If set, Kueue creates only the listed Variants. The list order sets the
	// preference: the first Variant is the most preferred.
	// It cannot be set together with migration.constraints.lastAcceptableFlavorName.
	// The policy is immutable, so the ResourceGroup must keep each flavor that
	// explicitVariants uses. To remove such a flavor, re-create the ClusterQueue.
	// Shared quota counts as free only after Kueue admits a Variant: a more preferred
	// Variant then counts the quota of the admitted Variant as free, because the
	// migration evicts it. Before that, each Variant charges the shared quota.
	//
	// This field is alpha and requires the ConcurrentAdmission feature gate.
	//
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	ExplicitVariants []ConcurrentAdmissionExplicitVariant `json:"explicitVariants,omitempty"`
}

// ConcurrentAdmissionExplicitVariant defines one Variant of a Workload.
type ConcurrentAdmissionExplicitVariant struct {
	// name identifies the Variant and must be unique in the ClusterQueue.
	// Kueue uses it in the name of the Variant Workload.
	//
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	Name string `json:"name,omitempty"`

	// allowedResourceFlavors lists the flavors of the ResourceGroup that the PodSets
	// of the Variant can use. Kueue tries them for each PodSet in the ResourceGroup
	// order, as for other Workloads.
	// The first flavor identifies the Variant and must be unique among the Variants.
	// Put the flavor that the Variants race for first, then the shared flavors.
	// allowedResourceFlavors can be up to 32.
	//
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	AllowedResourceFlavors []ResourceFlavorReference `json:"allowedResourceFlavors,omitempty"`

	// createDelaySeconds is the time to wait after the parent Workload is created
	// before this Variant can reserve quota or start admission checks. Preemption
	// by another Workload restarts the delay; flavor migration does not.
	// If omitted or zero, the Variant is eligible immediately.
	//
	// +optional
	// +kubebuilder:validation:Minimum=0
	CreateDelaySeconds *int32 `json:"createDelaySeconds,omitempty"`
}

type ConcurrentAdmissionMigration struct {
	// mode defines the mode of Workload's migration.
	// The possible values are:
	// - `TryPreferredFlavors` (default): a Workload will try to migrate to the preferred flavor after it's admitted and running.
	// - `RetainFirstAdmission`: a Workload, once admitted to a flavor, will stick to a flavor and will not be migrated.
	//
	// +optional
	// +kubebuilder:default=TryPreferredFlavors
	Mode *ConcurrentAdmissionMigrationMode `json:"mode,omitempty"`

	// constraints defines the constraints of Workload's migration.
	//
	// +optional
	Constraints *ConcurrentAdmissionConstraints `json:"constraints,omitempty"`
}

type ConcurrentAdmissionConstraints struct {
	// lastAcceptableFlavorName defines the last acceptable flavor a Workload can migrate to.
	// The order is based on the order of flavors in ClusterQueue.
	// It can only be used if the Mode is `TryPreferredFlavors`.
	// If the Mode is `TryPreferredFlavors` and LastAcceptableFlavorName is not specified, then
	// Workload can migrate to any flavor that is more preferable than the one it was admitted to.
	// It cannot be set together with explicitVariants.
	//
	// +optional
	LastAcceptableFlavorName *ResourceFlavorReference `json:"lastAcceptableFlavorName,omitempty"`
}

// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Enum=TryPreferredFlavors;RetainFirstAdmission
type ConcurrentAdmissionMigrationMode string

const (
	// TryPreferredFlavors means that a Workload will try to migrate to the preferred flavor after it's admitted and running.
	ConcurrentAdmissionTryPreferredFlavors ConcurrentAdmissionMigrationMode = "TryPreferredFlavors"
	// RetainFirstAdmission means that a Workload, once admitted to a flavor, will not try to migrate to another flavor.
	ConcurrentAdmissionRetainFirstAdmission ConcurrentAdmissionMigrationMode = "RetainFirstAdmission"
)

// +kubebuilder:validation:XValidation:rule="self.flavors.all(x, size(x.resources) == size(self.coveredResources))", message="flavors must have the same number of resources as the coveredResources"
type ResourceGroup struct {
	// coveredResources is the list of resources covered by the flavors in this
	// group.
	// Examples: cpu, memory, vendor.com/gpu.
	// The list cannot be empty and it can contain up to 64 resources. With a total
	// of up to 256 covered resources across all resource groups in the ClusterQueue.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +required
	CoveredResources []corev1.ResourceName `json:"coveredResources,omitempty"`

	// flavors is the list of flavors that provide the resources of this group.
	// Typically, different flavors represent different hardware models
	// (e.g., gpu models, cpu architectures) or pricing models (on-demand vs spot
	// cpus).
	// Each flavor MUST list all the resources listed for this group in the same
	// order as the .resources field.
	// The list cannot be empty and it can contain up to 64 flavors, with a max of
	// 256 total flavors across all resource groups in the ClusterQueue.
	// +listType=map
	// +required
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Flavors []FlavorQuotas `json:"flavors,omitempty"`
}

type FlavorQuotas struct {
	// name of this flavor. The name should match the .metadata.name of a
	// ResourceFlavor. If a matching ResourceFlavor does not exist, the
	// ClusterQueue will have an Active condition set to False.
	// +required
	Name ResourceFlavorReference `json:"name"`

	// resources is the list of quotas for this flavor per resource.
	// There could be up to 64 resources.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +required
	Resources []ResourceQuota `json:"resources,omitempty"`
}

type ResourceQuota struct {
	// name of this resource.
	// +required
	Name corev1.ResourceName `json:"name,omitempty"`

	// nominalQuota is the quantity of this resource that is available for
	// Workloads admitted by this ClusterQueue at a point in time.
	// The nominalQuota must be non-negative.
	// nominalQuota should represent the resources in the cluster available for
	// running jobs (after discounting resources consumed by system components
	// and pods not managed by kueue). In an autoscaled cluster, nominalQuota
	// should account for resources that can be provided by a component such as
	// Kubernetes cluster-autoscaler.
	//
	// If the ClusterQueue belongs to a cohort, the sum of the quotas for each
	// (flavor, resource) combination defines the maximum quantity that can be
	// allocated by a ClusterQueue in the cohort.
	// +required
	NominalQuota resource.Quantity `json:"nominalQuota,omitempty"`

	// borrowingLimit is the maximum amount of quota for the [flavor, resource]
	// combination that this ClusterQueue is allowed to borrow from the unused
	// quota of other ClusterQueues in the same cohort.
	// In total, at a given time, Workloads in a ClusterQueue can consume a
	// quantity of quota equal to nominalQuota+borrowingLimit, assuming the other
	// ClusterQueues in the cohort have enough unused quota.
	// If null, it means that there is no borrowing limit.
	// If not null, it must be non-negative.
	// borrowingLimit must be null if spec.cohortName is empty.
	// +optional
	BorrowingLimit *resource.Quantity `json:"borrowingLimit,omitempty"`

	// lendingLimit is the maximum amount of unused quota for the [flavor, resource]
	// combination that this ClusterQueue can lend to other ClusterQueues in the same cohort.
	// In total, at a given time, ClusterQueue reserves for its exclusive use
	// a quantity of quota equals to nominalQuota - lendingLimit.
	// If null, it means that there is no lending limit, meaning that
	// all the nominalQuota can be borrowed by other clusterQueues in the cohort.
	// If not null, it must be non-negative.
	// lendingLimit must be null if spec.cohortName is empty.
	// This field is in beta stage and is enabled by default.
	// +optional
	LendingLimit *resource.Quantity `json:"lendingLimit,omitempty"`
}

// ResourceFlavorReference is the name of the ResourceFlavor.
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type ResourceFlavorReference string

// EffectiveQuotaStatus represents the active effective quota structure computed by
// Dynamic Quota Orchestration (DQO).
type EffectiveQuotaStatus struct {
	// orchestratorRef identifies the component managing this value.
	// +required
	OrchestratorRef EffectiveQuotaStatusOrchestratorRef `json:"orchestratorRef,omitzero"`

	// resourceGroups contains the quotas used by the scheduler.
	// DQO starts with spec.resourceGroups.
	// For each flavor in the DQO's status.effectiveCapacity, it replaces each
	// resource's nominalQuota with its share of the effective capacity.
	// If a resource is missing from that flavor's effective capacity, its
	// nominalQuota is set to zero.
	// For these resources, DQO limits any configured ClusterQueue lendingLimit
	// to the new nominalQuota.
	// An empty list is valid. The scheduler uses it without falling back to
	// spec.resourceGroups.
	//
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	ResourceGroups []ResourceGroup `json:"resourceGroups"`

	// expirationTime is the time after which the effective quota expires. Kueue
	// then ignores resourceGroups and uses spec.resourceGroups. The component
	// managing the effective quota extends it while it keeps managing it.
	// When omitted, the effective quota does not expire.
	//
	// +optional
	ExpirationTime *metav1.Time `json:"expirationTime,omitempty"`
}

// EffectiveQuotaStatusOrchestratorRef identifies the component managing the effective quota.
type EffectiveQuotaStatusOrchestratorRef struct {
	// apiGroup is the group for the resource representing the manager.
	// +required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	APIGroup string `json:"apiGroup,omitempty"`

	// kind is the type of the manager setting the effective quota.
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^(?i)[a-z]([-a-z0-9]*[a-z0-9])?$"
	Kind string `json:"kind,omitempty"`

	// name is the name of the manager setting the effective quota.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name,omitempty"`
}

// ClusterQueueStatus defines the observed state of ClusterQueue
type ClusterQueueStatus struct {
	// conditions hold the latest available observations of the ClusterQueue
	// current state.
	// conditions are limited to 16 elements.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +kubebuilder:validation:MaxItems=16
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
	// flavorsReservation are the reserved quotas, by flavor, currently in use by the
	// workloads assigned to this ClusterQueue.
	// flavorsReservation are limited to 64 elements.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	// +optional
	FlavorsReservation []FlavorUsage `json:"flavorsReservation,omitempty"`

	// flavorsUsage are the used quotas, by flavor, currently in use by the
	// workloads admitted in this ClusterQueue.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	// +optional
	FlavorsUsage []FlavorUsage `json:"flavorsUsage,omitempty"`

	// pendingWorkloads is the number of workloads currently waiting to be
	// admitted to this clusterQueue.
	// +optional
	PendingWorkloads int32 `json:"pendingWorkloads"`

	// reservingWorkloads is the number of workloads currently reserving quota in this
	// clusterQueue.
	// +optional
	ReservingWorkloads int32 `json:"reservingWorkloads"`

	// admittedWorkloads is the number of workloads currently admitted to this
	// clusterQueue and haven't finished yet.
	// +optional
	AdmittedWorkloads int32 `json:"admittedWorkloads"`

	// fairSharing contains the current state for this ClusterQueue
	// when participating in Fair Sharing.
	// This is recorded only when Fair Sharing is enabled in the Kueue configuration.
	// +optional
	FairSharing *FairSharingStatus `json:"fairSharing,omitempty"`

	// effectiveQuotas is used for scheduling instead of spec.resourceGroups when
	// present, unless the EffectiveQuotaActive condition is False. It is set by
	// Dynamic Quota Orchestration (DQO), which overrides the quotas of whole flavors.
	//
	// This field is alpha-level, and is ignored by Kueue when the DynamicQuotaOrchestration
	// feature gate is disabled.
	// +optional
	EffectiveQuotas *EffectiveQuotaStatus `json:"effectiveQuotas,omitempty"`
}

type FlavorUsage struct {
	// name of the flavor.
	// +required
	Name ResourceFlavorReference `json:"name,omitempty"`

	// resources lists the quota usage for the resources in this flavor.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	// +required
	Resources []ResourceUsage `json:"resources,omitempty"`
}

type ResourceUsage struct {
	// name of the resource
	// +required
	Name corev1.ResourceName `json:"name,omitempty"`

	// total is the total quantity of used quota, including the amount borrowed
	// from the cohort.
	// +optional
	Total resource.Quantity `json:"total,omitempty"`

	// borrowed is quantity of quota that is borrowed from the cohort. In other
	// words, it's the used quota that is over the nominalQuota.
	// +optional
	Borrowed resource.Quantity `json:"borrowed,omitempty"`
}

type PreemptionPolicy string

const (
	PreemptionPolicyNever                     PreemptionPolicy = "Never"
	PreemptionPolicyAny                       PreemptionPolicy = "Any"
	PreemptionPolicyLowerPriority             PreemptionPolicy = "LowerPriority"
	PreemptionPolicyLowerOrNewerEqualPriority PreemptionPolicy = "LowerOrNewerEqualPriority"
)

type FlavorFungibilityPolicy string

const (
	MayStopSearch FlavorFungibilityPolicy = "MayStopSearch"
	TryNextFlavor FlavorFungibilityPolicy = "TryNextFlavor"
)

type FlavorFungibilityPreference string

const (
	BorrowingOverPreemption FlavorFungibilityPreference = "BorrowingOverPreemption"
	PreemptionOverBorrowing FlavorFungibilityPreference = "PreemptionOverBorrowing"
)

// FlavorFungibility determines whether a workload should try the next flavor
// before borrowing or preempting in current flavor.
// +kubebuilder:validation:XValidation:rule="!has(self.preference) || (self.whenCanBorrow == 'TryNextFlavor' && self.whenCanPreempt == 'TryNextFlavor')",message="preference can only be set when both whenCanBorrow and whenCanPreempt are TryNextFlavor"
type FlavorFungibility struct {
	// whenCanBorrow determines whether a workload should try the next flavor
	// before borrowing in current flavor. The possible values are:
	//
	// - `MayStopSearch` (default): stop the search for candidate flavors if workload
	//   fits or requires borrowing to fit.
	// - `TryNextFlavor`: try next flavor if workload requires borrowing to fit.
	//
	// +kubebuilder:validation:Enum={MayStopSearch,TryNextFlavor}
	// +kubebuilder:default="MayStopSearch"
	// +optional
	WhenCanBorrow FlavorFungibilityPolicy `json:"whenCanBorrow,omitempty"`
	// whenCanPreempt determines whether a workload should try the next flavor
	// before preempting in current flavor. The possible values are:
	//
	// - `MayStopSearch`: stop the search for candidate flavors if workload fits or requires
	//   preemption to fit.
	// - `TryNextFlavor` (default): try next flavor if workload requires preemption
	//   to fit in current flavor.
	//
	// +kubebuilder:validation:Enum={MayStopSearch,TryNextFlavor}
	// +kubebuilder:default="TryNextFlavor"
	// +optional
	WhenCanPreempt FlavorFungibilityPolicy `json:"whenCanPreempt,omitempty"`
	// preference guides the choosing of the flavor for admission in case all candidate flavors
	// require either preemption, borrowing, or both. The possible values are:
	// - `BorrowingOverPreemption` (default): prefer to use borrowing rather than preemption
	// when such a choice is possible. More technically it minimizes the borrowing distance
	// in the cohort tree, and solves tie-breaks by preferring better preemption mode
	// (reclaim over preemption within ClusterQueue).
	// - `PreemptionOverBorrowing`: prefer to use preemption rather than borrowing
	// when such a choice is possible.  More technically it optimizes the preemption mode
	// (reclaim over preemption within ClusterQueue), and solves tie-breaks by minimizing
	// the borrowing distance in the cohort tree.
	//
	// +kubebuilder:validation:Enum={BorrowingOverPreemption,PreemptionOverBorrowing}
	// +optional
	Preference *FlavorFungibilityPreference `json:"preference,omitempty"`
}

// ClusterQueuePreemption contains policies to preempt Workloads from this
// ClusterQueue or the ClusterQueue's cohort.
//
// Preemption may be configured to work in the following scenarios:
//
//   - When a Workload fits within the nominal quota of the ClusterQueue, but
//     the quota is currently borrowed by other ClusterQueues in the cohort.
//     We preempt workloads in other ClusterQueues to allow this ClusterQueue to
//     reclaim its nominal quota. Configured using reclaimWithinCohort.
//   - When a Workload doesn't fit within the nominal quota of the ClusterQueue
//     and there are admitted Workloads in the ClusterQueue with lower priority.
//     Configured using withinClusterQueue.
//   - When a Workload may fit while both borrowing and preempting
//     low priority workloads in the Cohort. Configured using borrowWithinCohort.
//   - When FairSharing is enabled, to maintain fair distribution of
//     unused resources. See FairSharing documentation.
//
// The preemption algorithm tries to find a minimal set of Workloads to
// preempt to accomomdate the pending Workload, preempting Workloads with
// lower priority first.
// +kubebuilder:validation:XValidation:rule="!(self.reclaimWithinCohort == 'Never' && has(self.borrowWithinCohort) &&  self.borrowWithinCohort.policy != 'Never')", message="reclaimWithinCohort=Never and borrowWithinCohort.Policy!=Never"
type ClusterQueuePreemption struct {
	// reclaimWithinCohort determines whether a pending Workload can preempt
	// Workloads from other ClusterQueues in the cohort that are using more than
	// their nominal quota. The possible values are:
	//
	// - `Never` (default): do not preempt Workloads in the cohort.
	// - `LowerPriority`: **Classic Preemption** if the pending Workload
	//   fits within the nominal quota of its ClusterQueue, only preempt
	//   Workloads in the cohort that have lower priority than the pending
	//   Workload. **Fair Sharing** only preempt Workloads in the cohort that
	//   have lower priority than the pending Workload and that satisfy the
	//   Fair Sharing preemptionStategies.
	// - `Any`: **Classic Preemption** if the pending Workload fits within
	//    the nominal quota of its ClusterQueue, preempt any Workload in the
	//    cohort, irrespective of priority. **Fair Sharing** preempt Workloads
	//    in the cohort that satisfy the Fair Sharing preemptionStrategies.
	//
	// +optional
	// +kubebuilder:default=Never
	// +kubebuilder:validation:Enum=Never;LowerPriority;Any
	ReclaimWithinCohort PreemptionPolicy `json:"reclaimWithinCohort,omitempty"`

	// borrowWithinCohort determines whether a pending Workload can preempt
	// Workloads from other ClusterQueues in the cohort if the workload requires borrowing.
	// May only be configured with Classical Preemption, and __not__ with Fair Sharing.
	// +kubebuilder:default={}
	// +optional
	BorrowWithinCohort *BorrowWithinCohort `json:"borrowWithinCohort,omitempty"`

	// withinClusterQueue determines whether a pending Workload that doesn't fit
	// within the nominal quota for its ClusterQueue, can preempt active Workloads in
	// the ClusterQueue. The possible values are:
	//
	// - `Never` (default): do not preempt Workloads in the ClusterQueue.
	// - `LowerPriority`: only preempt Workloads in the ClusterQueue that have
	//   lower priority than the pending Workload.
	// - `LowerOrNewerEqualPriority`: only preempt Workloads in the ClusterQueue that
	//   either have a lower priority than the pending workload or equal priority
	//   and are newer than the pending workload.
	//
	// +kubebuilder:default=Never
	// +kubebuilder:validation:Enum=Never;LowerPriority;LowerOrNewerEqualPriority
	// +optional
	WithinClusterQueue PreemptionPolicy `json:"withinClusterQueue,omitempty"`
}

type BorrowWithinCohortPolicy string

const (
	BorrowWithinCohortPolicyNever         BorrowWithinCohortPolicy = "Never"
	BorrowWithinCohortPolicyLowerPriority BorrowWithinCohortPolicy = "LowerPriority"
)

// BorrowWithinCohort contains configuration which allows to preempt workloads
// within cohort while borrowing. It only works with Classical Preemption,
// __not__ with Fair Sharing.
type BorrowWithinCohort struct {
	// policy determines the policy for preemption to reclaim quota within cohort while borrowing.
	// Possible values are:
	// - `Never` (default): do not allow for preemption, in other
	//    ClusterQueues within the cohort, for a borrowing workload.
	// - `LowerPriority`: allow preemption, in other ClusterQueues
	//    within the cohort, for a borrowing workload, but only if
	//    the preempted workloads are of lower priority.
	//
	// +kubebuilder:default=Never
	// +kubebuilder:validation:Enum=Never;LowerPriority
	// +optional
	Policy BorrowWithinCohortPolicy `json:"policy,omitempty"`
	// maxPriorityThreshold allows to restrict the set of workloads which
	// might be preempted by a borrowing workload, to only workloads with
	// priority less than or equal to the specified threshold priority.
	// When the threshold is not specified, then any workload satisfying the
	// policy can be preempted by the borrowing workload.
	//
	// +optional
	MaxPriorityThreshold *int32 `json:"maxPriorityThreshold,omitempty"`
}

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Cluster,shortName={cq}
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Cohort",JSONPath=".spec.cohortName",type=string,description="Cohort that this ClusterQueue belongs to"
// +kubebuilder:printcolumn:name="Strategy",JSONPath=".spec.queueingStrategy",type=string,description="The queueing strategy used to prioritize workloads",priority=1
// +kubebuilder:printcolumn:name="Pending Workloads",JSONPath=".status.pendingWorkloads",type=integer,description="Number of pending workloads"
// +kubebuilder:printcolumn:name="Admitted Workloads",JSONPath=".status.admittedWorkloads",type=integer,description="Number of admitted workloads that haven't finished yet",priority=1
// +kubebuilder:printcolumn:name="Active",JSONPath=".status.conditions[?(@.type=='Active')].status",type=string,description="Status of the ClusterQueue's Active condition",priority=1
// +kubebuilder:printcolumn:name="Reason",JSONPath=".status.conditions[?(@.type=='Active')].reason",type=string,description="Reason for the Active condition",priority=1

// ClusterQueue is the Schema for the clusterQueue API.
type ClusterQueue struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the metadata of the ClusterQueue.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the specification of the ClusterQueue.
	// +optional
	Spec ClusterQueueSpec `json:"spec,omitempty"`
	// status is the status of the ClusterQueue.
	// +optional
	Status ClusterQueueStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterQueueList contains a list of ClusterQueue
type ClusterQueueList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterQueue `json:"items"`
}

func (*ClusterQueue) Hub() {}
