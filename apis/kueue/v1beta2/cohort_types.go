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

// CohortSpec defines the desired state of Cohort
//
// +kubebuilder:validation:XValidation:rule="!has(self.fairSharing) || !has(self.fairSharing.mode) || !has(self.parentName) || size(self.parentName) == 0",message="fairSharing.mode may only be set on a root Cohort"
type CohortSpec struct {
	// parentName references the name of the Cohort's parent, if
	// any. It satisfies one of three cases:
	// 1) Unset. This Cohort is the root of its Cohort tree.
	// 2) References a non-existent Cohort. We use default Cohort (no borrowing/lending limits).
	// 3) References an existent Cohort.
	//
	// If a cycle is created, we disable all members of the
	// Cohort, including ClusterQueues, until the cycle is
	// removed.  We prevent further admission while the cycle
	// exists.
	// +optional
	ParentName CohortReference `json:"parentName,omitempty"`

	// resourceGroups describes groupings of Resources and
	// Flavors.  Each ResourceGroup defines a list of Resources
	// and a list of Flavors which provide quotas for these
	// Resources. Each Resource and each Flavor may only form part
	// of one ResourceGroup.  There may be up to 16 ResourceGroups
	// within a Cohort.
	//
	// Please note that nominalQuota defined at the Cohort level
	// represents additional resources on top of those defined by
	// ClusterQueues within the Cohort. The Cohort's nominalQuota
	// may be thought of as a shared pool for the ClusterQueues
	// within it. Additionally, this quota may also be lent out to
	// parent Cohort(s), subject to LendingLimit.
	//
	// BorrowingLimit limits how much members of this Cohort
	// subtree can borrow from the parent subtree.
	//
	// LendingLimit limits how much members of this Cohort subtree
	// can lend to the parent subtree.
	//
	// Borrowing and Lending limits must only be set when the
	// Cohort has a parent.  Otherwise, the Cohort create/update
	// will be rejected by the webhook.
	//
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ResourceGroups []ResourceGroup `json:"resourceGroups,omitempty"`

	// fairSharing defines the Cohort's weight and, for a root Cohort,
	// an optional override of the global FairSharing configuration.
	// +optional
	FairSharing *CohortFairSharing `json:"fairSharing,omitempty"`
}

// CohortFairSharing configures fair sharing for a Cohort.
type CohortFairSharing struct {
	// FairSharing contains the weight used by this Cohort.
	FairSharing `json:",inline"`

	// mode overrides the global FairSharing configuration for this root Cohort
	// and all its descendants. When omitted, the global configuration is used.
	// Possible values are Enabled (fair ordering and preemption for the whole
	// tree) and Disabled (classical ordering and preemption for the whole tree).
	// This field may only be set on a root Cohort. It is alpha-level and requires
	// the RootCohortFairSharing feature gate. When the gate is disabled, existing
	// values are ignored.
	// +optional
	Mode *CohortFairSharingMode `json:"mode,omitempty"`
}

// CohortFairSharingMode selects the fair sharing policy for a root Cohort.
// +kubebuilder:validation:Enum=Enabled;Disabled
type CohortFairSharingMode string

const (
	// CohortFairSharingEnabled uses fair ordering and preemption for the whole tree.
	CohortFairSharingEnabled CohortFairSharingMode = "Enabled"
	// CohortFairSharingDisabled uses classical ordering and preemption for the whole tree.
	CohortFairSharingDisabled CohortFairSharingMode = "Disabled"
)

// CohortStatus defines the observed state of Cohort.
type CohortStatus struct {
	// conditions hold the latest available observations of the Cohort
	// current state.
	// conditions are limited to 16 elements.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +kubebuilder:validation:MaxItems=16
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// fairSharing contains the current state for this Cohort
	// when participating in Fair Sharing.
	// This is recorded only when Fair Sharing is enabled for this Cohort tree.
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

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:storageversion
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName={co}
// +kubebuilder:subresource:status

// Cohort defines the Cohorts API.
type Cohort struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the metadata of the Cohort.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the specification of the Cohort.
	// +optional
	Spec CohortSpec `json:"spec"`
	// status is the status of the Cohort.
	// +optional
	Status CohortStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// CohortList contains a list of Cohort
type CohortList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Cohort `json:"items"`
}

func (src *Cohort) Hub() {}
