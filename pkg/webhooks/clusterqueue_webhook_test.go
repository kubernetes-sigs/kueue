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

package webhooks

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestValidateClusterQueue(t *testing.T) {
	specPath := field.NewPath("spec")
	resourceGroupsPath := specPath.Child("resourceGroups")
	explicitVariantsPath := specPath.Child("concurrentAdmissionPolicy", "explicitVariants")
	explicitVariantsCQ := func() *utiltestingapi.ClusterQueueWrapper {
		return utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("cpu-flavor").Resource("cpu", "1").Obj(),
				*utiltestingapi.MakeFlavorQuotas("gpu-a").Resource("cpu", "1").Obj(),
				*utiltestingapi.MakeFlavorQuotas("gpu-b").Resource("cpu", "1").Obj(),
			)
	}

	testCases := map[string]struct {
		clusterQueue *kueue.ClusterQueue
		wantErr      field.ErrorList
		wantDetail   string
		wantBadValue string
	}{
		"built-in resources with qualified names": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("cpu").Obj()).
				Obj(),
		},
		"invalid resource name": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("@cpu").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("coveredResources").Index(0), "@cpu", ""),
			},
		},
		"admissionChecks defined": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				AdmissionChecks("ac1").
				Obj(),
		},
		"admissionCheckStrategy defined with a valid flavor": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Obj()).
				AdmissionCheckStrategy(
					*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "flavor1").Obj(),
				).Obj(),
		},
		"admissionCheckStrategy refers to a flavor that is not in quota": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				AdmissionCheckStrategy(
					*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "flavor1").Obj(),
				).Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(specPath.Child("admissionChecksStrategy", "admissionChecks").Index(0).Child("onFlavors").Index(0), kueue.ResourceFlavorReference("flavor1"), []string{}),
			},
			wantBadValue: "flavor1",
		},
		"in cohort": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").Cohort("prod").Obj(),
		},
		"extended resources with qualified names": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu").Obj()).
				Obj(),
		},
		"flavor with qualified names": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("x86").Obj()).
				Obj(),
		},
		"flavor quota with negative value": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "-1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(0).Child("resources").Index(0).Child("nominalQuota"), "-1", ""),
			},
		},
		"flavor quota with zero value": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "0").Obj()).
				Obj(),
		},
		"flavor quota with borrowingLimit 0": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "0").Obj()).
				Cohort("cohort").
				Obj(),
		},
		"flavor quota with negative borrowingLimit": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "-1").Obj()).
				Cohort("cohort").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(0).Child("resources").Index(0).Child("borrowingLimit"), "-1", ""),
			},
		},
		"flavor quota with lendingLimit 0": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "", "0").Obj()).
				Cohort("cohort").
				Obj(),
		},
		"flavor quota with negative lendingLimit": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "", "-1").Obj()).
				Cohort("cohort").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(0).Child("resources").Index(0).Child("lendingLimit"), "-1", ""),
			},
		},
		"flavor quota with lendingLimit and empty cohort": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "", "1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(0).Child("resources").Index(0).Child("lendingLimit"), "1", "must be nil when cohort is empty"),
			},
		},
		"flavor quota with lendingLimit greater than nominalQuota": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "", "2").Obj()).
				Cohort("cohort").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(0).Child("resources").Index(0).Child("lendingLimit"), "2", lendingLimitErrorMsg),
			},
		},
		"empty queueing strategy is supported": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				QueueingStrategy("").
				Obj(),
		},
		"namespaceSelector with invalid labels": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").NamespaceSelector(&metav1.LabelSelector{
				MatchLabels: map[string]string{"nospecialchars^=@": "bar"},
			}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("namespaceSelector", "matchLabels"), "nospecialchars^=@", "").
					WithOrigin("format=k8s-label-key"),
			},
		},
		"namespaceSelector with invalid expressions": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "key",
						Operator: "In",
					},
				},
			}).Obj(),
			wantErr: field.ErrorList{
				field.Required(specPath.Child("namespaceSelector", "matchExpressions").Index(0).Child("values"), ""),
			},
		},
		"multiple resource groups": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("alpha").
						Resource("cpu", "0").
						Resource("memory", "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("beta").
						Resource("cpu", "0").
						Resource("memory", "0").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("gamma").
						Resource("example.com/gpu", "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("omega").
						Resource("example.com/gpu", "0").
						Obj(),
				).
				Obj(),
		},
		"resources in a flavor in different order": {
			clusterQueue: &kueue.ClusterQueue{
				Name: "cluster-queue",
				Spec: kueue.ClusterQueueSpec{
					ResourceGroups: []kueue.ResourceGroup{
						{
							CoveredResources: []corev1.ResourceName{"cpu", "memory"},
							Flavors: []kueue.FlavorQuotas{
								*utiltestingapi.MakeFlavorQuotas("alpha").
									Resource("cpu", "0").
									Resource("memory", "0").
									Obj(),
								*utiltestingapi.MakeFlavorQuotas("beta").
									Resource("memory", "0").
									Resource("cpu", "0").
									Obj(),
							},
						},
					},
				},
			},
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(1).Child("resources").Index(0).Child("name"), nil, ""),
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(1).Child("resources").Index(1).Child("name"), nil, ""),
			},
		},
		"resource in more than one resource group": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("alpha").
						Resource("cpu", "0").
						Resource("memory", "0").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("beta").
						Resource("memory", "0").
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(resourceGroupsPath.Index(1).Child("coveredResources").Index(0), nil),
			},
		},
		"flavor in more than one resource group": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu").Obj(),
					*utiltestingapi.MakeFlavorQuotas("beta").Resource("cpu").Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("beta").Resource("memory").Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(resourceGroupsPath.Index(1).Child("flavors").Index(0).Child("name"), nil),
			},
		},
		"valid preemption with borrowWithinCohort": {
			clusterQueue: &kueue.ClusterQueue{
				Name: "cluster-queue",
				Spec: kueue.ClusterQueueSpec{
					Preemption: &kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
							MaxPriorityThreshold: new(int32(10)),
						},
					},
				},
			},
		},
		"existing cluster queue created with older Kueue version that has a nil borrowWithinCohort field": {
			clusterQueue: &kueue.ClusterQueue{
				Name: "cluster-queue",
				Spec: kueue.ClusterQueueSpec{
					Preemption: &kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyNever,
					},
				},
			},
		},
		"flavorFungibility preference set but whenCanPreempt != TryNextFlavor": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.MayStopSearch,
					Preference:     new(kueue.BorrowingOverPreemption),
				}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("flavorFungibility", "preference"), "", ""),
			},
			wantDetail:   `preference "BorrowingOverPreemption" requires both whenCanBorrow and whenCanPreempt to be TryNextFlavor`,
			wantBadValue: string(kueue.BorrowingOverPreemption),
		},
		"flavorFungibility preference set but whenCanBorrow != TryNextFlavor": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.MayStopSearch,
					WhenCanPreempt: kueue.MayStopSearch,
					Preference:     new(kueue.BorrowingOverPreemption),
				}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("flavorFungibility", "preference"), "", ""),
			},
			wantDetail:   `preference "BorrowingOverPreemption" requires both whenCanBorrow and whenCanPreempt to be TryNextFlavor`,
			wantBadValue: string(kueue.BorrowingOverPreemption),
		},
		"flavorFungibility preference BorrowingOverPreemption with both TryNextFlavor is valid": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.TryNextFlavor,
					Preference:     new(kueue.BorrowingOverPreemption),
				}).Obj(),
		},
		"flavorFungibility preference PreemptionOverBorrowing with both TryNextFlavor is valid": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.TryNextFlavor,
					Preference:     new(kueue.PreemptionOverBorrowing),
				}).Obj(),
		},
		"flavorFungibility preference PreemptionOverBorrowing but whenCanBorrow != TryNextFlavor": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.MayStopSearch,
					WhenCanPreempt: kueue.TryNextFlavor,
					Preference:     new(kueue.PreemptionOverBorrowing),
				}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("flavorFungibility", "preference"), "", ""),
			},
			wantDetail:   `preference "PreemptionOverBorrowing" requires both whenCanBorrow and whenCanPreempt to be TryNextFlavor`,
			wantBadValue: string(kueue.PreemptionOverBorrowing),
		},
		"valid ConcurrentAdmissionPolicy": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				Obj(),
		},
		"ConcurrentAdmissionPolicy with StrictFIFO queueing strategy is invalid": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				QueueingStrategy(kueue.StrictFIFO).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("queueingStrategy"), kueue.StrictFIFO, "StrictFIFO queueing strategy cannot be used when ConcurrentAdmissionPolicy is defined"),
			},
			wantDetail:   "StrictFIFO queueing strategy cannot be used when ConcurrentAdmissionPolicy is defined",
			wantBadValue: string(kueue.StrictFIFO),
		},
		"ConcurrentAdmissionPolicy with more than one ResourceGroup": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor2").Resource("memory", "1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("resourceGroups"), 2, "must have exactly one ResourceGroup when ConcurrentAdmissionPolicy is defined"),
			},
			wantDetail:   "must have exactly one ResourceGroup when ConcurrentAdmissionPolicy is defined",
			wantBadValue: "2",
		},
		"ConcurrentAdmissionPolicy with more than 32 flavors": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroupWithNFlavorsAndResources(33, 1).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					specPath.Child("resourceGroups").Index(0).Child("flavors"),
					33,
					"cannot have more than 32 resource flavors in the ResourceGroup when ConcurrentAdmissionPolicy is defined",
				),
			},
			wantDetail:   "cannot have more than 32 resource flavors in the ResourceGroup when ConcurrentAdmissionPolicy is defined",
			wantBadValue: "33",
		},
		"ConcurrentAdmissionPolicy with empty ResourceGroups": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("resourceGroups"), 0, "must have exactly one ResourceGroup when ConcurrentAdmissionPolicy is defined"),
			},
			wantDetail:   "must have exactly one ResourceGroup when ConcurrentAdmissionPolicy is defined",
			wantBadValue: "0",
		},
		"ConcurrentAdmissionPolicy with valid LastAcceptableFlavorName": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				LastAcceptableFlavorName("flavor1").
				Obj(),
		},
		"ConcurrentAdmissionPolicy constraints with RetainFirstAdmission mode is forbidden": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionRetainFirstAdmission).
				LastAcceptableFlavorName("flavor1").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(specPath.Child("concurrentAdmissionPolicy").Child("migration").Child("constraints"), ""),
			},
			wantDetail: `may only be set when migration.mode is "TryPreferredFlavors" (got "RetainFirstAdmission")`,
		},
		"ConcurrentAdmissionPolicy constraints with empty migration mode is allowed": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				ConcurrentAdmissionPolicy("").
				LastAcceptableFlavorName("flavor1").
				Obj(),
		},
		"ConcurrentAdmissionPolicy constraints with nil migration mode is allowed": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				ConcurrentAdmissionPolicySpec(&kueue.ConcurrentAdmissionPolicy{}).
				LastAcceptableFlavorName("flavor1").
				Obj(),
		},
		"ConcurrentAdmissionPolicy constraints with nil migration mode and invalid LastAcceptableFlavorName": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				ConcurrentAdmissionPolicySpec(&kueue.ConcurrentAdmissionPolicy{}).
				LastAcceptableFlavorName("non-existent-flavor").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					specPath.Child("concurrentAdmissionPolicy").Child("migration").Child("constraints").Child("lastAcceptableFlavorName"),
					kueue.ResourceFlavorReference("non-existent-flavor"),
					"must be one of the flavors defined in the ClusterQueue: [flavor1]"),
			},
			wantDetail:   "must be one of the flavors defined in the ClusterQueue: [flavor1]",
			wantBadValue: "non-existent-flavor",
		},
		"ConcurrentAdmissionPolicy with invalid LastAcceptableFlavorName": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Resource("cpu", "1").Obj()).
				LastAcceptableFlavorName("non-existent-flavor").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					specPath.Child("concurrentAdmissionPolicy").Child("migration").Child("constraints").Child("lastAcceptableFlavorName"),
					kueue.ResourceFlavorReference("non-existent-flavor"),
					"must be one of the flavors defined in the ClusterQueue: [flavor1]"),
			},
			wantDetail:   "must be one of the flavors defined in the ClusterQueue: [flavor1]",
			wantBadValue: "non-existent-flavor",
		},
		"ConcurrentAdmissionPolicy with explicitVariants that put the head on a shared CPU flavor": {
			clusterQueue: explicitVariantsCQ().
				ExplicitVariant("a", "gpu-a", "cpu-flavor").
				ExplicitVariant("b", "gpu-b", "cpu-flavor").
				Obj(),
		},
		"ConcurrentAdmissionPolicy with an explicitVariants flavor that is not in the ResourceGroup": {
			clusterQueue: explicitVariantsCQ().ExplicitVariant("a", "gpu-a", "non-existent-flavor").Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(explicitVariantsPath.Index(0).Child("allowedResourceFlavors").Index(1),
					kueue.ResourceFlavorReference("non-existent-flavor"), []kueue.ResourceFlavorReference{}),
			},
			wantBadValue: "non-existent-flavor",
		},
		"ConcurrentAdmissionPolicy with explicitVariants that start with the same flavor": {
			clusterQueue: explicitVariantsCQ().
				ExplicitVariant("a", "gpu-a", "cpu-flavor").
				ExplicitVariant("a-only", "gpu-a").
				Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(explicitVariantsPath.Index(1).Child("allowedResourceFlavors").Index(0), kueue.ResourceFlavorReference("gpu-a")),
			},
			wantBadValue: "gpu-a",
		},
		"ConcurrentAdmissionPolicy with an explicit Variant that lists a flavor twice": {
			clusterQueue: explicitVariantsCQ().ExplicitVariant("a", "gpu-a", "cpu-flavor", "cpu-flavor").Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(explicitVariantsPath.Index(0).Child("allowedResourceFlavors").Index(2), kueue.ResourceFlavorReference("cpu-flavor")),
			},
			wantBadValue: "cpu-flavor",
		},
		"ConcurrentAdmissionPolicy with explicitVariants and lastAcceptableFlavorName is forbidden": {
			clusterQueue: explicitVariantsCQ().
				LastAcceptableFlavorName("gpu-a").
				ExplicitVariant("a", "gpu-a", "cpu-flavor").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(explicitVariantsPath, ""),
			},
			wantDetail: "may not be set together with migration.constraints.lastAcceptableFlavorName",
		},
		"valid assignment planner: KueueNative": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KueueNative)).
				Obj(),
		},
		"valid assignment planner: KubeSchedulerShallowIntegration": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerShallowIntegration)).
				Obj(),
		},
		"valid assignment planner: KubeSchedulerDeepIntegration": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
				Obj(),
		},
		"invalid assignment planner": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "InvalidPlanner").
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(assignmentPlannerPath, "InvalidPlanner", []string{}),
			},
			wantBadValue: "InvalidPlanner",
		},
		"empty assignment planner": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "").
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(assignmentPlannerPath, "", []string{}),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			gotErr := ValidateClusterQueue(tc.clusterQueue)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateResources() mismatch (-want +got):\n%s", diff)
			}
			if tc.wantDetail != "" || tc.wantBadValue != "" {
				if len(gotErr) == 0 {
					t.Fatalf("expected an error but got none")
				}
				if tc.wantDetail != "" && gotErr[0].Detail != tc.wantDetail {
					t.Fatalf("unexpected error detail, want %q got %q", tc.wantDetail, gotErr[0].Detail)
				}
				if tc.wantBadValue != "" {
					gotBad := fmt.Sprint(gotErr[0].BadValue)
					if gotBad != tc.wantBadValue {
						t.Fatalf("unexpected bad value, want %q got %q", tc.wantBadValue, gotBad)
					}
				}
			}
		})
	}
}

func TestValidateClusterQueueUpdate(t *testing.T) {
	admissionCheckFlavorPath := admissionChecksPath.Index(0).Child("onFlavors").Index(0)
	testCases := map[string]struct {
		oldClusterQueue *kueue.ClusterQueue
		newClusterQueue *kueue.ClusterQueue
		featureGates    map[featuregate.Feature]bool
		wantErr         field.ErrorList
	}{
		"queueingStrategy can be updated": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").QueueingStrategy("StrictFIFO").Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").QueueingStrategy("BestEffortFIFO").Obj(),
			wantErr:         nil,
		},
		"same queueingStrategy": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").QueueingStrategy("BestEffortFIFO").Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").QueueingStrategy("BestEffortFIFO").Obj(),
			wantErr:         nil,
		},
		"legacy cluster queue with invalid onFlavors allows unrelated updates when the feature gate is disabled": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				QueueingStrategy("StrictFIFO").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				QueueingStrategy("BestEffortFIFO").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.RejectUpdatesToCQWithInvalidOnFlavors: false,
			},
			wantErr: nil,
		},
		"legacy cluster queue with invalid onFlavors rejects unrelated updates when the feature gate is enabled": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				QueueingStrategy("StrictFIFO").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				QueueingStrategy("BestEffortFIFO").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(admissionCheckFlavorPath, kueue.ResourceFlavorReference("ghost"), []string{"alpha"}),
			},
		},
		"valid admissionCheckStrategy can be added when the old cluster queue has no strategy": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "alpha").Obj()).
				Obj(),
			wantErr: nil,
		},
		"invalid admissionCheckStrategy is rejected when the old cluster queue has no strategy": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(admissionCheckFlavorPath, kueue.ResourceFlavorReference("ghost"), []string{"alpha"}),
			},
		},
		"resourceGroup flavor change revalidates admissionCheck onFlavors for legacy cluster queue": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("beta").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(admissionCheckFlavorPath, kueue.ResourceFlavorReference("ghost"), []string{"beta"}),
			},
		},
		"changing invalid onFlavors for a legacy cluster queue revalidates the new ref": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "phantom").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(admissionCheckFlavorPath, kueue.ResourceFlavorReference("phantom"), []string{"alpha"}),
			},
		},
		"changing admissionCheck name revalidates onFlavors for the new rule": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "ghost").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule("ac2", "ghost").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(admissionCheckFlavorPath, kueue.ResourceFlavorReference("ghost"), []string{"alpha"}),
			},
		},
		"ConcurrentAdmissionPolicy cannot be added": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "concurrentAdmissionPolicy"),
					&kueue.ConcurrentAdmissionPolicy{
						Migration: kueue.ConcurrentAdmissionMigration{
							Mode: new(kueue.ConcurrentAdmissionTryPreferredFlavors)}},
					"field is immutable"),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"flavor that explicitVariants uses cannot be removed from the ResourceGroup": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("cpu-flavor").Resource("cpu", "1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("gpu-a").Resource("cpu", "1").Obj(),
				).
				ExplicitVariant("a", "gpu-a", "cpu-flavor").
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("gpu-a").Resource("cpu", "1").Obj()).
				ExplicitVariant("a", "gpu-a", "cpu-flavor").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			wantErr: field.ErrorList{
				field.NotSupported(field.NewPath("spec", "concurrentAdmissionPolicy", "explicitVariants").Index(0).Child("allowedResourceFlavors").Index(1),
					kueue.ResourceFlavorReference("cpu-flavor"), []kueue.ResourceFlavorReference{}),
			},
		},
		"ConcurrentAdmissionPolicy cannot be removed": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("alpha").Resource("cpu", "1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "concurrentAdmissionPolicy"), nil, "field is immutable"),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"reject updating to invalid assignment planner": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "InvalidPlanner").
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(assignmentPlannerPath, "InvalidPlanner", []string{}),
			},
		},
		"allow unchanged legacy invalid assignment planner on update": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "LegacyInvalid").
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "LegacyInvalid").
				Obj(),
		},
		"reject changing legacy invalid assignment planner to another invalid value on update": {
			oldClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "LegacyInvalid").
				Obj(),
			newClusterQueue: utiltestingapi.MakeClusterQueue("cluster-queue").
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, "InvalidPlanner").
				Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(assignmentPlannerPath, "InvalidPlanner", []string{}),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.featureGates != nil {
				features.SetFeatureGatesDuringTest(t, tc.featureGates)
			}
			gotErr := ValidateClusterQueueUpdate(tc.oldClusterQueue, tc.newClusterQueue)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateResources() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateTotalFlavors(t *testing.T) {
	testCases := map[string]struct {
		numFlavors int
		wantErr    field.ErrorList
	}{
		"within limit (10 flavors)": {10, nil},
		"At limit (256 flavors)":    {256, nil},
		"over limit (257 flavors)":  {257, field.ErrorList{field.Invalid(field.NewPath("spec", "resourceGroups"), nil, "")}},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cq := utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroupWithNFlavorsAndResources(tc.numFlavors, 1).
				Obj()

			gotErr := ValidateClusterQueue(cq)

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateTotalCoveredResources(t *testing.T) {
	testCases := map[string]struct {
		numCoveredRes int
		wantErr       field.ErrorList
	}{
		"within limit (10 covered resources)": {10, nil},
		"At limit (256 covered resources)":    {256, nil},
		"over limit (257 covered resources)":  {257, field.ErrorList{field.Invalid(field.NewPath("spec", "resourceGroups"), nil, "")}},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cq := utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroupWithNFlavorsAndResources(1, tc.numCoveredRes).
				Obj()

			gotErr := ValidateClusterQueue(cq)

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateFlavorResourceCombinations(t *testing.T) {
	testCases := map[string]struct {
		numFlavors   int
		numResources int
		wantErr      field.ErrorList
	}{
		"within limit (1 flavor × 10 resources = 10)": {1, 10, nil},
		"at limit (8 flavors × 64 resources = 512)":   {8, 64, nil},
		"over limit (9 flavors × 64 resources = 576)": {9, 64, field.ErrorList{field.Invalid(field.NewPath("spec", "resourceGroups").Index(0), nil, "")}},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cq := utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroupWithNFlavorsAndResources(tc.numFlavors, tc.numResources).
				Obj()

			gotErr := ValidateClusterQueue(cq)

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateClusterQueueUpdateAssignmentPlanner(t *testing.T) {
	makeCQ := func(val string) *kueue.ClusterQueue {
		w := utiltestingapi.MakeClusterQueue("cluster-queue")
		if val != "" {
			w = w.Annotation(kueue.PreferredAssignmentPlannerAnnotation, val)
		}
		return w.Obj()
	}

	testCases := map[string]struct {
		from string
		to   string
	}{
		"none_to_KueueNative": {
			from: "",
			to:   string(kueue.KueueNative),
		},
		"none_to_KubeSchedulerShallowIntegration": {
			from: "",
			to:   string(kueue.KubeSchedulerShallowIntegration),
		},
		"none_to_KubeSchedulerDeepIntegration": {
			from: "",
			to:   string(kueue.KubeSchedulerDeepIntegration),
		},
		"KueueNative_to_none": {
			from: string(kueue.KueueNative),
			to:   "",
		},
		"KueueNative_to_KubeSchedulerShallowIntegration": {
			from: string(kueue.KueueNative),
			to:   string(kueue.KubeSchedulerShallowIntegration),
		},
		"KueueNative_to_KubeSchedulerDeepIntegration": {
			from: string(kueue.KueueNative),
			to:   string(kueue.KubeSchedulerDeepIntegration),
		},
		"KubeSchedulerShallowIntegration_to_none": {
			from: string(kueue.KubeSchedulerShallowIntegration),
			to:   "",
		},
		"KubeSchedulerShallowIntegration_to_KueueNative": {
			from: string(kueue.KubeSchedulerShallowIntegration),
			to:   string(kueue.KueueNative),
		},
		"KubeSchedulerShallowIntegration_to_KubeSchedulerDeepIntegration": {
			from: string(kueue.KubeSchedulerShallowIntegration),
			to:   string(kueue.KubeSchedulerDeepIntegration),
		},
		"KubeSchedulerDeepIntegration_to_none": {
			from: string(kueue.KubeSchedulerDeepIntegration),
			to:   "",
		},
		"KubeSchedulerDeepIntegration_to_KueueNative": {
			from: string(kueue.KubeSchedulerDeepIntegration),
			to:   string(kueue.KueueNative),
		},
		"KubeSchedulerDeepIntegration_to_KubeSchedulerShallowIntegration": {
			from: string(kueue.KubeSchedulerDeepIntegration),
			to:   string(kueue.KubeSchedulerShallowIntegration),
		},
		"LegacyInvalid_to_none": {
			from: "LegacyInvalid",
			to:   "",
		},
		"LegacyInvalid_to_KueueNative": {
			from: "LegacyInvalid",
			to:   string(kueue.KueueNative),
		},
		"LegacyInvalid_to_KubeSchedulerShallowIntegration": {
			from: "LegacyInvalid",
			to:   string(kueue.KubeSchedulerShallowIntegration),
		},
		"LegacyInvalid_to_KubeSchedulerDeepIntegration": {
			from: "LegacyInvalid",
			to:   string(kueue.KubeSchedulerDeepIntegration),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotErr := ValidateClusterQueueUpdate(makeCQ(tc.from), makeCQ(tc.to))
			if diff := cmp.Diff(field.ErrorList(nil), gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateClusterQueueUpdate() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
