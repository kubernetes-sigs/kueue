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
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	testWorkloadName      = "test-workload"
	testWorkloadNamespace = "test-ns"
)

// quotaReservedWithoutAdmission builds a Workload with the QuotaReserved
// condition and no status.admission.
func quotaReservedWithoutAdmission(now time.Time) *kueue.Workload {
	wl := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
		PodSets(*utiltestingapi.MakePodSet("driver", 1).Obj()).Obj()
	wl.Status.Conditions = []metav1.Condition{{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionTrue,
		Reason:             "AdmittedByTest",
		Message:            "admitted",
		LastTransitionTime: metav1.NewTime(now),
	}}
	return wl
}

const legacyNegativeGPU corev1.ResourceName = "example.com/gpu"

func TestValidateWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	specPath := field.NewPath("spec")
	podSetsPath := specPath.Child("podSets")
	statusPath := field.NewPath("status")
	firstAdmissionChecksPath := statusPath.Child("admissionChecks").Index(0)
	podSetUpdatePath := firstAdmissionChecksPath.Child("podSetUpdates")
	firstPodSetSpecPath := podSetsPath.Index(0).Child("template", "spec")
	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		workload     *kueue.Workload
		wantErr      error
		wantDetail   string
		wantWarnings admission.Warnings
	}{
		"valid": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("driver", 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 100).Obj(),
			).Obj(),
		},
		"quota reserved without an admission is refused, not a panic": {
			workload: quotaReservedWithoutAdmission(now),
			wantErr: field.ErrorList{
				&field.Error{Type: field.ErrorTypeRequired, Field: "status.admission"},
			}.ToAggregate(),
		},
		"should have a valid podSet name in status assignment": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue", "@invalid").Obj(), now).
				Obj(),
			wantErr: field.ErrorList{
				field.NotFound(statusPath.Child("admission", "podSetAssignments").Index(0).Child("name"), nil),
			}.ToAggregate(),
		},
		"assignment usage should be divisible by count": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "flv", "1").
						Count(3).
						Obj()).
					Obj(), now).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(statusPath.Child("admission", "podSetAssignments").Index(0).Child("resourceUsage").Key(string(corev1.ResourceCPU)), nil, ""),
			}.ToAggregate(),
			wantDetail: "is not a multiple of 3",
		},
		"should not request num-pods resource": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						InitContainers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourcePods: "1",
						})...).
						Containers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourcePods: "1",
						})...).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("initContainers").Index(0).Child("resources", "requests").Key(string(corev1.ResourcePods)), nil, ""),
				field.Invalid(firstPodSetSpecPath.Child("containers").Index(0).Child("resources", "requests").Key(string(corev1.ResourcePods)), nil, ""),
			}.ToAggregate(),
		},
		"should reject reserved pods resource key in limits": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourcePods: resource.MustParse("1"),
								},
							},
						}).
						Containers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourcePods: resource.MustParse("1"),
								},
							},
						}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("initContainers").Index(0).Child("resources", "limits").Key(string(corev1.ResourcePods)), nil, ""),
				field.Invalid(firstPodSetSpecPath.Child("containers").Index(0).Child("resources", "limits").Key(string(corev1.ResourcePods)), nil, ""),
			}.ToAggregate(),
		},
		"should reject negative container resource request": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						Containers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "-1",
						})...).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("containers").Index(0).Child("resources", "requests").Key(string(corev1.ResourceCPU)), nil, ""),
			}.ToAggregate(),
		},
		"should reject negative initContainer resource request": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						InitContainers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "-1",
						})...).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("initContainers").Index(0).Child("resources", "requests").Key(string(corev1.ResourceCPU)), nil, ""),
			}.ToAggregate(),
		},
		"should accept invalid podSet template metadata when WorkloadValidationForPodSetMetadata is disabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadValidationForPodSetMetadata: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					kueue.PodSet{
						Name:  "bad-metadata",
						Count: 1,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"valid": "invalid value with spaces, test-wec1",
								},
								Annotations: map[string]string{
									"invalid/annotation/key/too/long/invalid": "val",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: nil,
		},
		"should reject invalid podSet template label value": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					kueue.PodSet{
						Name:  "bad-metadata",
						Count: 1,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"valid": "invalid value with spaces",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: metav1validation.ValidateLabels(map[string]string{
				"valid": "invalid value with spaces",
			}, podSetsPath.Index(0).Child("template", "metadata", "labels")).ToAggregate(),
		},
		"should reject invalid podSet template annotation key": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					kueue.PodSet{
						Name:  "bad-metadata",
						Count: 1,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									"invalid/annotation/key/too/long/invalid": "val",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: apivalidation.ValidateAnnotations(map[string]string{
				"invalid/annotation/key/too/long/invalid": "val",
			}, podSetsPath.Index(0).Child("template", "metadata", "annotations")).ToAggregate(),
		},
		"should reject negative container resource limit": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						Containers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("-1"),
								},
							},
						}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("containers").Index(0).Child("resources", "limits").Key(string(corev1.ResourceCPU)), nil, ""),
			}.ToAggregate(),
		},
		"should reject negative resource among multiple valid requests and limits": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						Containers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("-1Gi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("-2Gi"),
								},
							},
						}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("containers").Index(0).Child("resources", "requests").Key(string(corev1.ResourceMemory)), nil, ""),
				field.Invalid(firstPodSetSpecPath.Child("containers").Index(0).Child("resources", "limits").Key(string(corev1.ResourceMemory)), nil, ""),
			}.ToAggregate(),
		},
		"should reject negative pod-level resource request": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						PodLevelRequest(corev1.ResourceCPU, "-1").
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("resources", "requests").Key(string(corev1.ResourceCPU)), nil, ""),
			}.ToAggregate(),
		},
		"should reject negative pod-level resource limit": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						PodLevelLimit(corev1.ResourceMemory, "-1Gi").
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("resources", "limits").Key(string(corev1.ResourceMemory)), nil, ""),
			}.ToAggregate(),
		},
		"should reject negative pod overhead": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						Containers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							"example.com/gpu": "1",
						})...).
						PodOverHead(corev1.ResourceList{
							"example.com/gpu": resource.MustParse("-1"),
						}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(firstPodSetSpecPath.Child("overhead").Key("example.com/gpu"), nil, ""),
			}.ToAggregate(),
		},
		"should accept non-negative pod overhead": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ok", 1).
						PodOverHead(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("0"),
							corev1.ResourceMemory: resource.MustParse("100Mi"),
						}).
						Obj(),
				).
				Obj(),
			wantErr: nil,
		},
		"should accept negative pod overhead when WorkloadValidateResourcesAreNonNegative is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadValidateResourcesAreNonNegative: false,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ok", 1).
						PodOverHead(corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("-1"),
						}).
						Obj(),
				).
				Obj(),
			wantErr: nil,
		},
		"should accept negative container resource request when WorkloadValidateResourcesAreNonNegative is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadValidateResourcesAreNonNegative: false,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ok", 1).
						Containers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "-1",
						})...).
						Obj(),
				).
				Obj(),
			wantErr: nil,
		},
		"should accept zero container resource request": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ok", 1).
						Containers(utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "0",
						})...).
						Obj(),
				).
				Obj(),
			wantErr: nil,
		},
		"grouped slicing is accepted when both TAS gates are disabled": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false, features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"grouped multi-layer slicing is accepted when both TAS gates are disabled": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false, features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
		},
		"grouped slicing is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"grouped multi-layer slicing is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"grouped slicing is accepted with the gate enabled": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"grouped multi-layer slicing is accepted with the gate enabled": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
		},
		"grouping without slicing is accepted with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
		},
		"slicing without grouping is accepted with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"multi-layer slicing without grouping is accepted with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
		},
		"should reject non-positive podSetSliceSize": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(0).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("topologyRequest", "podSetSliceSize"), nil, ""),
			}.ToAggregate(),
		},
		"should reject podSetSliceSize without podSetSliceRequiredTopology": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						SliceSizeTopologyRequest(1).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetSliceSize"), ""),
			}.ToAggregate(),
		},
		"should reject non-positive podsetSliceRequiredTopologyConstraints size": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("bad", 1).
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 0}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("topologyRequest", "podsetSliceRequiredTopologyConstraints").Index(0).Child("size"), nil, ""),
			}.ToAggregate(),
		},
		"should reject false unconstrained topology when TASRejectFalseUnconstrainedTopology is enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectFalseUnconstrainedTopology: true,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(kueue.PodSet{
					Name:  "bad",
					Count: 1,
					TopologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(bool),
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("topologyRequest", "unconstrained"), false, ""),
			}.ToAggregate(),
		},
		"should accept false unconstrained topology when TASRejectFalseUnconstrainedTopology is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectFalseUnconstrainedTopology: false,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(kueue.PodSet{
					Name:  "ok",
					Count: 1,
					TopologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(bool),
					},
				}).
				Obj(),
		},
		"empty podSetUpdates": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).AdmissionChecks(kueue.AdmissionCheckState{}).Obj(),
			wantErr:  nil,
		},
		"should accept podSetUpdates for only a subset of podSets": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(
				kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{{Name: "first"}}},
			).Obj(),
			wantErr: nil,
		},
		"mismatched names in podSetUpdates with names in podSets": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(
				kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{{Name: "first"}, {Name: "third"}}},
			).Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(firstAdmissionChecksPath.Child("podSetUpdates").Index(1).Child("name"), nil, []string{}),
			}.ToAggregate(),
		},
		"repeated podSet name in podSetUpdates of one admission check": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).AdmissionChecks(
				kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{
					{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "bar"}},
					{Name: kueue.DefaultPodSetName, Tolerations: []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}}},
				}},
			).Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(podSetUpdatePath.Index(1).Child("name"), nil),
			}.ToAggregate(),
		},
		"repeated podSet name in podSetUpdates is allowed when WorkloadValidateUniquePodSetUpdates is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadValidateUniquePodSetUpdates: false,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).AdmissionChecks(
				kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}}},
			).Obj(),
		},
		"same podSet name in podSetUpdates of two admission checks": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).AdmissionChecks(
				kueue.AdmissionCheckState{Name: "check1", PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}}},
				kueue.AdmissionCheckState{Name: "check2", PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}}},
			).Obj(),
		},
		"preferred topology is accepted": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
		},
		"preferred topology is accepted when WAS deep integration is enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
		},
		"required topology is accepted": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
		},
		"unconstrained topology is accepted": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					UnconstrainedTopologyRequest().Obj()).Obj(),
		},
		"matched names in podSetUpdates with names in podSets": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(
				kueue.AdmissionCheckState{
					PodSetUpdates: []kueue.PodSetUpdate{
						{
							Name:        "first",
							Labels:      map[string]string{"l1": "first"},
							Annotations: map[string]string{"foo": "bar"},
							Tolerations: []corev1.Toleration{
								{
									Key:               "t1",
									Operator:          corev1.TolerationOpEqual,
									Value:             "t1v",
									Effect:            corev1.TaintEffectNoExecute,
									TolerationSeconds: new(int64(5)),
								},
							},
							NodeSelector: map[string]string{"type": "first"},
						},
						{
							Name:        "second",
							Labels:      map[string]string{"l2": "second"},
							Annotations: map[string]string{"foo": "baz"},
							Tolerations: []corev1.Toleration{
								{
									Key:               "t2",
									Operator:          corev1.TolerationOpEqual,
									Value:             "t2v",
									Effect:            corev1.TaintEffectNoExecute,
									TolerationSeconds: new(int64(10)),
								},
							},
							NodeSelector: map[string]string{"type": "second"},
						},
					},
				},
			).Obj(),
		},
		"invalid label name of podSetUpdate": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(
					kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName, Labels: map[string]string{"@abc": "foo"}}}},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetUpdatePath.Index(0).Child("labels"), "@abc", "").
					WithOrigin("format=k8s-label-key"),
			}.ToAggregate(),
		},
		"invalid node selector name of podSetUpdate": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(
					kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName, NodeSelector: map[string]string{"@abc": "foo"}}}},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetUpdatePath.Index(0).Child("nodeSelector"), "@abc", "").
					WithOrigin("format=k8s-label-key"),
			}.ToAggregate(),
		},
		"invalid label value of podSetUpdate": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(
					kueue.AdmissionCheckState{PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "@abc"}}}},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetUpdatePath.Index(0).Child("labels"), "@abc", "").
					WithOrigin("format=k8s-label-value"),
			}.ToAggregate(),
		},
		"invalid reclaimablePods": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
					kueue.ReclaimablePod{Name: "ps2", Count: 1},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(statusPath.Child("reclaimablePods").Key("ps1").Child("count"), nil, ""),
				field.NotSupported(statusPath.Child("reclaimablePods").Key("ps2").Child("name"), nil, []string{}),
			}.ToAggregate(),
		},
		"too many variable count podSets": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).SetMinimumCount(2).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).SetMinimumCount(1).Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath, nil, ""),
			}.ToAggregate(),
		},
		"the priority-boost annotation is not validated": {
			featureGates: map[featuregate.Feature]bool{features.PriorityBoost: true},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Annotation("kueue.x-k8s.io/priority-boost", "invalid").
				Obj(),
			wantErr: nil,
		},
		"valid AdmissionGatedBy annotation with single gate": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"valid AdmissionGatedBy annotation with multiple gates": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/a,not.example.com/b",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - leading space": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: " example.com/gate",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space before comma": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/gate ,example.com/gate2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space after comma": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/gate, example.com/gate2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - trailing space": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/gate ",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"invalid AdmissionGatedBy annotation - not in subdomain/path format": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "this is an invalid value",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), "this is an invalid value", ""),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - duplicate gates": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "duplicates.are/invalid,duplicates.are/invalid",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), "duplicates.are/invalid,duplicates.are/invalid", ""),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in path component": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/gate name",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), "example.com/gate name", ""),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in domain component": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example .com/gate",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), "example .com/gate", ""),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - multiple gates with one containing space": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "valid.com/gate,invalid gate.com/controller",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), "valid.com/gate,invalid gate.com/controller", ""),
			}.ToAggregate(),
		},
		"partial admission and elastic job cannot be used together": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("main", 10).SetMinimumCount(5).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("podSets"), 1, ""),
			}.ToAggregate(),
		},
		"elastic partial scale-up first-create shape (one minCount podSet) is accepted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("main", 10).SetMinimumCount(5).Obj()).
				Obj(),
			wantErr: nil,
		},
		"elastic partial scale-up probe shape (multiple minCount podSets) is accepted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(
					*utiltestingapi.MakePodSet("group-a", 10).SetMinimumCount(5).Obj(),
					*utiltestingapi.MakePodSet("group-b", 10).SetMinimumCount(5).Obj(),
				).
				Obj(),
			wantErr: nil,
		},
		"non-elastic multiple minCount podSets stay rejected with the partial scale-up gate on": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("group-a", 10).SetMinimumCount(5).Obj(),
					*utiltestingapi.MakePodSet("group-b", 10).SetMinimumCount(5).Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(specPath.Child("podSets"), 2, ""),
			}.ToAggregate(),
		},
		"non-negative subGroupCount is accepted without warning": {
			workload: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("main", 1).SubGroupCount(new(int32(0))).Obj(),
			).Obj(),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			gotWarnings, gotErr := (&WorkloadWebhook{}).ValidateCreate(t.Context(), tc.workload)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateCreate() error mismatch (-want +got):\n%s", diff)
			}
			if tc.wantDetail != "" {
				gotErr := ValidateWorkload(tc.workload, nil)
				if len(gotErr) == 0 {
					t.Fatalf("expected an error but got none")
				}
				if diff := cmp.Diff(tc.wantDetail, gotErr[0].Detail); diff != "" {
					t.Errorf("unexpected error detail (-want,+got):\n%s", diff)
				}
			}
			if diff := cmp.Diff(tc.wantWarnings, gotWarnings); diff != "" {
				t.Errorf("ValidateCreate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateWorkloadUpdate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	specPath := field.NewPath("spec")
	podSetsPath := specPath.Child("podSets")

	slicedWorkers := utiltestingapi.MakePodSet("workers", 4).
		RequiredTopologyRequest("cloud.com/block").
		PodSetGroup("group").
		SliceRequiredTopologyRequest("kubernetes.io/hostname").
		SliceSizeTopologyRequest(2)
	multiLayerWorkers := utiltestingapi.MakePodSet("workers", 4).
		RequiredTopologyRequest("cloud.com/block").
		PodSetGroup("group").
		SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2})
	ungroupedLeader := utiltestingapi.MakePodSet("leader", 1).
		RequiredTopologyRequest("cloud.com/block")
	groupedLeader := ungroupedLeader.Clone().
		PodSetGroup("group")
	slicedGroupWorkload := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
		PodSets(
			*ungroupedLeader.Clone().
				Obj(),
			*slicedWorkers.Clone().
				Obj(),
		)
	multiLayerGroupWorkload := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
		PodSets(
			*ungroupedLeader.Clone().
				Obj(),
			*multiLayerWorkers.Clone().
				Obj(),
		)
	groupedWorkload := slicedGroupWorkload.Clone().
		PodSets(
			*groupedLeader.Clone().
				Obj(),
			*slicedWorkers.Clone().
				Obj(),
		)
	// A PodSet written before WorkloadValidateResourcesAreNonNegative still
	// carries the quantity. Each case clones the Workload so updates do not
	// share state.
	legacyNegativePodSet := utiltestingapi.MakePodSet("a", 1).
		Request(corev1.ResourceCPU, "8").
		Request(legacyNegativeGPU, "-3")
	legacyNegativeWorkload := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
		PodSets(*legacyNegativePodSet.Clone().Obj()).
		Finalizers(kueue.ResourceInUseFinalizerName)
	// Create refuses this metadata, but a Workload stored before
	// WorkloadValidationForPodSetMetadata existed, or while it was disabled, can
	// still hold it.
	legacyInvalidMetadataPodSet := utiltestingapi.MakePodSet("a", 1).
		Labels(map[string]string{"team": "invalid value with spaces"}).
		Annotations(map[string]string{"invalid/annotation/key": "val"})
	legacyInvalidMetadataWorkload := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
		PodSets(*legacyInvalidMetadataPodSet.Clone().Obj()).
		Finalizers(kueue.ResourceInUseFinalizerName)
	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool

		before, after *kueue.Workload
		wantErr       error
		wantWarnings  admission.Warnings
	}{
		"adding a leader to an existing sliced group is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: slicedGroupWorkload.Clone().
				Obj(),
			after: groupedWorkload.Clone().
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"adding a leader to an existing multi-layer sliced group is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: multiLayerGroupWorkload.Clone().
				Obj(),
			after: multiLayerGroupWorkload.Clone().
				PodSets(
					*groupedLeader.Clone().
						Obj(),
					*multiLayerWorkers.Clone().
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"adding a new leader PodSet to an existing sliced group is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: slicedGroupWorkload.Clone().
				PodSets(
					*slicedWorkers.Clone().
						Obj(),
				).
				Obj(),
			after: groupedWorkload.Clone().
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"moving a leader from another group into a sliced group is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: slicedGroupWorkload.Clone().
				PodSets(
					*ungroupedLeader.Clone().
						PodSetGroup("other").
						Obj(),
					*slicedWorkers.Clone().
						Obj(),
				).
				Obj(),
			after: groupedWorkload.Clone().
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"renaming a member of an existing sliced group is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: groupedWorkload.Clone().
				Obj(),
			after: groupedWorkload.Clone().
				PodSets(
					*utiltestingapi.MakePodSet("new-leader", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
					*slicedWorkers.Clone().
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"reordering members of an existing sliced group is allowed with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: groupedWorkload.Clone().
				Obj(),
			after: groupedWorkload.Clone().
				PodSets(
					*slicedWorkers.Clone().
						Obj(),
					*groupedLeader.Clone().
						Obj(),
				).
				Obj(),
		},
		"updating status of an existing sliced group is allowed with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: groupedWorkload.Clone().
				Obj(),
			after: groupedWorkload.Clone().
				FinishedAt(now).
				Obj(),
		},
		"removing a finalizer from an existing sliced group is allowed with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: groupedWorkload.Clone().
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: groupedWorkload.Clone().
				Obj(),
		},
		"removing a leader from an existing sliced group is allowed with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: groupedWorkload.Clone().
				Obj(),
			after: slicedGroupWorkload.Clone().
				Obj(),
		},
		"adding a leader to an existing sliced group is allowed with the gate enabled": {
			before: slicedGroupWorkload.Clone().
				Obj(),
			after: groupedWorkload.Clone().
				Obj(),
		},
		"adding a leader to an existing sliced group is allowed when both TAS gates are disabled": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false, features.TASGroupedPodSetSlicing: false},
			before: slicedGroupWorkload.Clone().
				Obj(),
			after: groupedWorkload.Clone().
				Obj(),
		},
		"adding a leader to a group without slicing is allowed with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: slicedGroupWorkload.Clone().
				PodSets(
					*ungroupedLeader.Clone().
						Obj(),
					*utiltestingapi.MakePodSet("workers", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
			after: groupedWorkload.Clone().
				PodSets(
					*groupedLeader.Clone().
						Obj(),
					*utiltestingapi.MakePodSet("workers", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
		},
		"adding grouped slicing is accepted when both TAS gates are disabled": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false, features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"adding grouped slicing is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"adding a group to existing slicing is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"adding grouped multi-layer slicing is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"changing grouped slice topology is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("cloud.com/rack").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"adding grouped slicing is accepted with the gate enabled": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"removing grouping preserves slicing with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"changing grouped slice size is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(1).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"changing grouped multi-layer slicing is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 1}).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"changing group name on sliced podset is rejected with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("other").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(podSetsPath.Index(0).Child("topologyRequest", "podSetGroupName"), "")}.ToAggregate(),
		},
		"reordering podsets preserves unchanged grouped slicing with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
					*utiltestingapi.MakePodSet("other", 1).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("other", 1).
						Obj(),
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"unchanged grouped slicing allows finalizer removal with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
		},
		"unchanged grouped multi-layer slicing allows metadata updates with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2}).
						Obj(),
				).
				Labels(map[string]string{"team": "ml"}).
				Obj(),
		},
		"removing grouped slicing is allowed with the gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASGroupedPodSetSlicing: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						SliceRequiredTopologyRequest("kubernetes.io/hostname").
						SliceSizeTopologyRequest(2).
						Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group").
						Obj(),
				).
				Obj(),
		},
		"unchanged preferred topology allows finalizer removal": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
		},
		"preferred topology can be added on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
		},
		"preferred topology can be added on update when WAS deep integration is enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
		},
		"preferred topology can be changed on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/block").Obj()).Obj(),
		},
		"preferred topology can be changed on update when WAS deep integration is enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/block").Obj()).Obj(),
		},
		"preferred topology can be removed on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PreferredTopologyRequest("topology.example.com/rack").Obj()).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).Obj(),
		},
		"an update may not put a workload in quota reserved with no admission": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("driver", 1).Obj()).Obj(),
			after: quotaReservedWithoutAdmission(now),
			wantErr: field.ErrorList{
				&field.Error{Type: field.ErrorTypeRequired, Field: "status.admission"},
			}.ToAggregate(),
		},
		"a workload already in that state stays updatable so it can be removed": {
			before: quotaReservedWithoutAdmission(now),
			after:  quotaReservedWithoutAdmission(now),
		},
		"reclaimable pod count can change up": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}, kueue.PodSetAssignment{Name: "ps2"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 1},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}, kueue.PodSetAssignment{Name: "ps2"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 2},
					kueue.ReclaimablePod{Name: "ps2", Count: 1},
				).
				Obj(),
			wantErr: nil,
		},
		"should accept invalid podSet template metadata on update when WorkloadValidationForPodSetMetadata is disabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadValidationForPodSetMetadata: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("driver", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					kueue.PodSet{
						Name:  "driver",
						Count: 1,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"valid": "invalid value with spaces, test-wec1",
								},
								Annotations: map[string]string{
									"invalid/annotation/key/too/long/invalid": "val",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: nil,
		},
		"should reject invalid podSet template label value on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("driver", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					kueue.PodSet{
						Name:  "driver",
						Count: 1,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{
									"valid": "invalid value with spaces",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: metav1validation.ValidateLabels(map[string]string{
				"valid": "invalid value with spaces",
			}, podSetsPath.Index(0).Child("template", "metadata", "labels")).ToAggregate(),
		},
		"reclaimable pod count cannot change down": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}, kueue.PodSetAssignment{Name: "ps2"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 2},
					kueue.ReclaimablePod{Name: "ps2", Count: 1},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}, kueue.PodSetAssignment{Name: "ps2"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 1},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status", "reclaimablePods").Key("ps1").Child("count"), nil, ""),
				field.Required(field.NewPath("status", "reclaimablePods").Key("ps2"), ""),
			}.ToAggregate(),
		},
		"elastic workload: unchanged reclaimable pod count is tolerated while its podSet scales down below it": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			wantErr: nil,
		},
		"elastic workload: changed reclaimable pod count above the podSet count is rejected": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 5},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status", "reclaimablePods").Key("ps1").Child("count"), nil, ""),
			}.ToAggregate(),
		},
		"elastic workload: reclaimable pod count can decrease after its podSet scaled down below the admitted count": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(8))}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(8))}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 3},
				).
				Obj(),
			wantErr: nil,
		},
		"elastic workload: reclaimable pod count can decrease when scaled down below the admitted count even if the podSet still exceeds it": {
			// The exact kueue#12958 scenario: admitted at 20, scaled to 10, the
			// reconciler lowers reclaimable from 9 to 0. The podSet (10) still
			// exceeds the reclaimable count, so only the admission count reveals
			// the scale-down.
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 10).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(20))}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 9},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 10).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(20))}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 0},
				).
				Obj(),
			wantErr: nil,
		},
		"elastic workload: reclaimable pod count cannot decrease without a podSet scale-down": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 2},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status", "reclaimablePods").Key("ps1").Child("count"), nil, ""),
			}.ToAggregate(),
		},
		"elastic workload: reclaimable pod entry can be removed after its podSet scaled down below the admitted count": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(8))}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 1).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(8))}).
						Obj(), now,
				).
				Obj(),
			wantErr: nil,
		},
		"elastic workload: reclaimable pod entry cannot be removed without a podSet scale-down": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Required(field.NewPath("status", "reclaimablePods").Key("ps1"), ""),
			}.ToAggregate(),
		},
		"non-elastic workload: stale reclaimable pod count is still rejected when its podSet scales down": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 8).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 4},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status", "reclaimablePods").Key("ps1").Child("count"), nil, ""),
			}.ToAggregate(),
		},
		"reclaimable pod count can go to 0 if the job is suspended": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{Name: "ps1"}, kueue.PodSetAssignment{Name: "ps2"}).
						Obj(), now,
				).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 2},
					kueue.ReclaimablePod{Name: "ps2", Count: 1},
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				AdmissionChecks(kueue.AdmissionCheckState{
					PodSetUpdates: []kueue.PodSetUpdate{{Name: "ps1"}, {Name: "ps2"}},
					State:         kueue.CheckStateReady,
				}).
				ReclaimablePods(
					kueue.ReclaimablePod{Name: "ps1", Count: 0},
					kueue.ReclaimablePod{Name: "ps2", Count: 1},
				).
				Obj(),
			wantErr: nil,
		},
		"podSetUpdates should be immutable when state is ready": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(kueue.AdmissionCheckState{
				PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "bar"}}, {Name: "second"}},
				State:         kueue.CheckStateReady,
			}).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(kueue.AdmissionCheckState{
				PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "baz"}}, {Name: "second"}},
				State:         kueue.CheckStateReady,
			}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status").Child("admissionChecks").Index(0).Child("podSetUpdates"), nil, ""),
			}.ToAggregate(),
		},
		"should change other fields of admissionchecks when podSetUpdates is immutable": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(kueue.AdmissionCheckState{
				Name:          "ac1",
				Message:       "old",
				PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "bar"}}, {Name: "second"}},
				State:         kueue.CheckStateReady,
			}).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).PodSets(
				*utiltestingapi.MakePodSet("first", 1).Obj(),
				*utiltestingapi.MakePodSet("second", 1).Obj(),
			).AdmissionChecks(kueue.AdmissionCheckState{
				Name:               "ac1",
				Message:            "new",
				LastTransitionTime: metav1.NewTime(time.Now()),
				PodSetUpdates:      []kueue.PodSetUpdate{{Name: "first", Labels: map[string]string{"foo": "bar"}}, {Name: "second"}},
				State:              kueue.CheckStateReady,
			}).Obj(),
		},
		"finalizer can be removed from a workload with unchanged repeated podSet names in podSetUpdates": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Finalizers(kueue.ResourceInUseFinalizerName).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:          "check",
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}},
					State:         kueue.CheckStateReady,
				}).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:          "check",
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}},
					State:         kueue.CheckStateReady,
				}).
				Obj(),
		},
		"repeated podSet name added to podSetUpdates is rejected on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:          "check",
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}},
					State:         kueue.CheckStatePending,
				}).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:          "check",
					PodSetUpdates: []kueue.PodSetUpdate{{Name: kueue.DefaultPodSetName}, {Name: kueue.DefaultPodSetName}},
					State:         kueue.CheckStateReady,
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(field.NewPath("status", "admissionChecks").Index(0).Child("podSetUpdates").Index(1).Child("name"), nil),
			}.ToAggregate(),
		},
		"repeated podSet name in a changed podSetUpdates list is rejected on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name: "check",
					PodSetUpdates: []kueue.PodSetUpdate{
						{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "bar"}},
						{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "bar"}},
					},
					State: kueue.CheckStatePending,
				}).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name: "check",
					PodSetUpdates: []kueue.PodSetUpdate{
						{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "bar"}},
						{Name: kueue.DefaultPodSetName, Labels: map[string]string{"foo": "baz"}},
					},
					State: kueue.CheckStatePending,
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Duplicate(field.NewPath("status", "admissionChecks").Index(0).Child("podSetUpdates").Index(1).Child("name"), nil),
			}.ToAggregate(),
		},
		"TopologyAssignment can be mutated": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{
							Name: "ps1",
							TopologyAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
								Levels: []string{"level"},
								Domains: []tas.TopologyDomainAssignment{
									{
										Values: []string{"abc"},
										Count:  2,
									},
								},
							}),
						}).
						Obj(), now,
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{
							Name: "ps1",
							TopologyAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
								Levels: []string{"level"},
								Domains: []tas.TopologyDomainAssignment{
									{
										Values: []string{"abc"},
										Count:  3,
									},
								},
							}),
						}).
						Obj(), now,
				).
				Obj(),
			wantErr: nil,
		},
		"PodSets cannot be removed from admission": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{
							Name: "ps1",
						}).
						PodSets(kueue.PodSetAssignment{
							Name: "ps2",
						}).
						Obj(), now,
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{
							Name: "ps1",
						}).
						Obj(), now,
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status", "admission"), nil, ""),
			}.ToAggregate(),
		},
		"PodSets cannot be added to admission": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{
							Name: "ps1",
						}).
						Obj(), now,
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(kueue.PodSetAssignment{
							Name: "ps1",
						}).
						PodSets(kueue.PodSetAssignment{
							Name: "ps2",
						}).
						Obj(), now,
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("status", "admission"), nil, ""),
			}.ToAggregate(),
		},

		"workload.podSets[].count is immutable": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 4).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(
					kueue.PodSetAssignment{Name: "ps1"},
					kueue.PodSetAssignment{Name: "ps2"}).Obj(), now).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(
					kueue.PodSetAssignment{Name: "ps1"},
					kueue.PodSetAssignment{Name: "ps2"}).Obj(), now).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "podSets", "1"), nil, ""),
			}.ToAggregate(),
		},
		"workload.podSets[].count is mutable with ElasticJobs feature gate": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 4).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(
					kueue.PodSetAssignment{Name: "ps1"},
					kueue.PodSetAssignment{Name: "ps2"}).Obj(), now).Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 3).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(
					kueue.PodSetAssignment{Name: "ps1"},
					kueue.PodSetAssignment{Name: "ps2"}).Obj(), now).Obj(),
		},
		"workload.podSets[].template.spec.tolerations can be added with AllowAddingPodTemplateTolerations": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).
					Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(kueue.PodSetAssignment{Name: "ps1"}).Obj(), now).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).
					Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
					Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(kueue.PodSetAssignment{Name: "ps1"}).Obj(), now).
				Obj(),
		},
		"workload.podSets[].template.spec.tolerations cannot be removed with AllowAddingPodTemplateTolerations": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).
					Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
					Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(kueue.PodSetAssignment{Name: "ps1"}).Obj(), now).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).
					Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(kueue.PodSetAssignment{Name: "ps1"}).Obj(), now).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "podSets", "0"), nil, ""),
			}.ToAggregate(),
		},
		"workload.podSets[].template.spec.tolerations cannot be added without AllowAddingPodTemplateTolerations": {
			featureGates: map[featuregate.Feature]bool{features.AllowAddingPodTemplateTolerations: false},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).
					Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(kueue.PodSetAssignment{Name: "ps1"}).Obj(), now).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("ps1", 3).
					Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
					Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(kueue.PodSetAssignment{Name: "ps1"}).Obj(), now).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "podSets", "0"), nil, ""),
			}.ToAggregate(),
		},
		"ClusterName doesn't have to be one of the nominatedClusterNames with ElasticJobs feature gate": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 4).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Obj(),
					*utiltestingapi.MakePodSet("ps2", 4).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(
					kueue.PodSetAssignment{Name: "ps1"},
					kueue.PodSetAssignment{Name: "ps2"}).Obj(), now).
				ClusterName("worker1").
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.NewReference(testWorkloadNamespace, testWorkloadName))).
				Obj(),
		},
		"reject adding AdmissionGatedBy annotation after workload creation": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), ""),
			}.ToAggregate(),
		},
		"allow removing AdmissionGatedBy annotation with single gate": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller1",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"allow removing AdmissionGatedBy annotation with multiple gates": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller1,example.com/controller2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"allow removing one gate from AdmissionGatedBy annotation": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller1,example.com/controller2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		"reject injecting new gate in AdmissionGatedBy annotation": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller1,example.com/controller2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller3",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(field.NewPath("metadata", "annotations").Key(constants.AdmissionGatedByAnnotation), ""),
			}.ToAggregate(),
		},
		"allow reordering gates in AdmissionGatedBy annotation": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller1,example.com/controller2",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Annotations(map[string]string{
					constants.AdmissionGatedByAnnotation: "example.com/controller2,example.com/controller1",
				}).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			wantErr: nil,
		},
		// A Workload written before WorkloadValidateResourcesAreNonNegative
		// still carries the quantity. Refusing it on every update would
		// strand it: an update is how it writes a condition, deactivates,
		// and drops its finalizer (kueue#14373).
		"a workload with a legacy negative request can write an Evicted condition": {
			before:  legacyNegativeWorkload.Clone().Obj(),
			after:   legacyNegativeWorkload.Clone().EvictedAt(now).Obj(),
			wantErr: nil,
		},
		"a workload with a legacy negative request can be deactivated": {
			before:  legacyNegativeWorkload.Clone().Obj(),
			after:   legacyNegativeWorkload.Clone().Active(false).Obj(),
			wantErr: nil,
		},
		"a reserved workload with a legacy negative request can be deactivated": {
			before: legacyNegativeWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(kueue.PodSetAssignment{Name: "a"}).Obj(), now).
				Obj(),
			after: legacyNegativeWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(kueue.PodSetAssignment{Name: "a"}).Obj(), now).
				Active(false).
				Obj(),
			wantErr: nil,
		},
		"a workload with a legacy negative request can drop its finalizer": {
			before:  legacyNegativeWorkload.Clone().Obj(),
			after:   legacyNegativeWorkload.Clone().Finalizers().Obj(),
			wantErr: nil,
		},
		"an unnamed container with a legacy negative request can drop its finalizer": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Containers(*utiltesting.MakeContainer().Name("").WithResourceReq(legacyNegativeGPU, "-3").Obj()).
					Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Containers(*utiltesting.MakeContainer().Name("").WithResourceReq(legacyNegativeGPU, "-3").Obj()).
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a workload with a legacy negative init-container request can drop its finalizer": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(legacyNegativeGPU, "-3").Obj()).
					Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(legacyNegativeGPU, "-3").Obj()).
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a workload with a legacy negative pod-level request can drop its finalizer": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					PodLevelRequest(legacyNegativeGPU, "-3").
					Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					PodLevelRequest(legacyNegativeGPU, "-3").
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a workload with legacy negative limits can drop its finalizer": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Limit(legacyNegativeGPU, "-3").
					PodLevelLimit(legacyNegativeGPU, "-3").
					Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Limit(legacyNegativeGPU, "-3").
					PodLevelLimit(legacyNegativeGPU, "-3").
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a workload with legacy invalid podSet template metadata can write an Evicted condition": {
			before:  legacyInvalidMetadataWorkload.Clone().Obj(),
			after:   legacyInvalidMetadataWorkload.Clone().EvictedAt(now).Obj(),
			wantErr: nil,
		},
		"a workload with legacy invalid podSet template metadata can be deactivated": {
			before:  legacyInvalidMetadataWorkload.Clone().Obj(),
			after:   legacyInvalidMetadataWorkload.Clone().Active(false).Obj(),
			wantErr: nil,
		},
		"a reserved workload with legacy invalid podSet template metadata can be deactivated": {
			before: legacyInvalidMetadataWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(kueue.PodSetAssignment{Name: "a"}).Obj(), now).
				Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(kueue.PodSetAssignment{Name: "a"}).Obj(), now).
				Active(false).
				Obj(),
			wantErr: nil,
		},
		"a workload with legacy invalid podSet template metadata can drop its finalizer": {
			before:  legacyInvalidMetadataWorkload.Clone().Obj(),
			after:   legacyInvalidMetadataWorkload.Clone().Finalizers().Obj(),
			wantErr: nil,
		},
		"changing legacy invalid podSet template labels is refused": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(*legacyInvalidMetadataPodSet.Clone().
					Labels(map[string]string{"team": "another invalid value"}).
					Obj()).
				Obj(),
			wantErr: metav1validation.ValidateLabels(map[string]string{
				"team": "another invalid value",
			}, podSetsPath.Index(0).Child("template", "metadata", "labels")).ToAggregate(),
		},
		// ValidateAnnotations checks keys and total size, not values, so the new
		// value is valid. The map still differs from the old one, so it is
		// revalidated and the unchanged invalid key is reported.
		"changing legacy invalid podSet template annotations is refused": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(*legacyInvalidMetadataPodSet.Clone().
					Annotations(map[string]string{"invalid/annotation/key": "changed"}).
					Obj()).
				Obj(),
			wantErr: apivalidation.ValidateAnnotations(map[string]string{
				"invalid/annotation/key": "changed",
			}, podSetsPath.Index(0).Child("template", "metadata", "annotations")).ToAggregate(),
		},
		// The labels map changed, so it is revalidated as a whole and the
		// unchanged invalid label is reported.
		"adding a valid label beside a legacy invalid label is refused": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(*legacyInvalidMetadataPodSet.Clone().
					Labels(map[string]string{"team": "invalid value with spaces", "app": "web"}).
					Obj()).
				Obj(),
			wantErr: metav1validation.ValidateLabels(map[string]string{
				"team": "invalid value with spaces",
			}, podSetsPath.Index(0).Child("template", "metadata", "labels")).ToAggregate(),
		},
		"adding a valid annotation beside a legacy invalid annotation is refused": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(*legacyInvalidMetadataPodSet.Clone().
					Annotations(map[string]string{"invalid/annotation/key": "val", "example.com/key": "val"}).
					Obj()).
				Obj(),
			wantErr: apivalidation.ValidateAnnotations(map[string]string{
				"invalid/annotation/key": "val",
			}, podSetsPath.Index(0).Child("template", "metadata", "annotations")).ToAggregate(),
		},
		// The old PodSet is found by name, so a renamed PodSet has no old
		// counterpart and its metadata is validated in full.
		"renaming a podSet with legacy invalid template metadata is refused": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(*utiltestingapi.MakePodSet("b", 1).
					Labels(map[string]string{"team": "invalid value with spaces"}).
					Annotations(map[string]string{"invalid/annotation/key": "val"}).
					Obj()).
				Obj(),
			wantErr: append(
				metav1validation.ValidateLabels(map[string]string{
					"team": "invalid value with spaces",
				}, podSetsPath.Index(0).Child("template", "metadata", "labels")),
				apivalidation.ValidateAnnotations(map[string]string{
					"invalid/annotation/key": "val",
				}, podSetsPath.Index(0).Child("template", "metadata", "annotations"))...,
			).ToAggregate(),
		},
		"reordering podSets with unchanged legacy invalid template metadata is accepted": {
			before: legacyInvalidMetadataWorkload.Clone().
				PodSets(
					*legacyInvalidMetadataPodSet.Clone().Obj(),
					*utiltestingapi.MakePodSet("b", 1).Obj(),
				).
				Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(
					*utiltestingapi.MakePodSet("b", 1).Obj(),
					*legacyInvalidMetadataPodSet.Clone().Obj(),
				).
				Obj(),
			wantErr: nil,
		},
		"fixing legacy invalid podSet template metadata is accepted": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(*legacyInvalidMetadataPodSet.Clone().
					Labels(map[string]string{"team": "a"}).
					Annotations(map[string]string{"example.com/key": "val"}).
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a podSet added with invalid template metadata is refused": {
			before: legacyInvalidMetadataWorkload.Clone().Obj(),
			after: legacyInvalidMetadataWorkload.Clone().
				PodSets(
					*legacyInvalidMetadataPodSet.Clone().Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Labels(map[string]string{"team": "invalid value with spaces"}).
						Obj(),
				).
				Obj(),
			wantErr: metav1validation.ValidateLabels(map[string]string{
				"team": "invalid value with spaces",
			}, podSetsPath.Index(1).Child("template", "metadata", "labels")).ToAggregate(),
		},
		"a workload with an unchanged reserved pods request can drop its finalizer": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Request(corev1.ResourcePods, "1").
					Obj()).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Request(corev1.ResourcePods, "1").
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"introducing a reserved pods request is refused": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourcePods, "1").
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "containers").Index(0).Child("resources", "requests").Key(string(corev1.ResourcePods)), nil, ""),
			}.ToAggregate(),
		},
		"changing a legacy negative request to another negative value is refused": {
			before: legacyNegativeWorkload.Clone().Obj(),
			after:  legacyNegativeWorkload.Clone().Request(legacyNegativeGPU, "-4").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "containers").Index(0).Child("resources", "requests").Key(string(legacyNegativeGPU)), nil, ""),
			}.ToAggregate(),
		},
		"introducing a new negative request beside a legacy one is refused": {
			before: legacyNegativeWorkload.Clone().Obj(),
			after:  legacyNegativeWorkload.Clone().Request(corev1.ResourceMemory, "-1Gi").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "containers").Index(0).Child("resources", "requests").Key(string(corev1.ResourceMemory)), nil, ""),
			}.ToAggregate(),
		},
		"reordering containers keeps a leftover negative request allowed": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Containers(
						*utiltesting.MakeContainer().Name("a").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
					).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Containers(
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
						*utiltesting.MakeContainer().Name("a").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
					).
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a new container name at an old index does not inherit a leftover exemption": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Containers(
						*utiltesting.MakeContainer().Name("a").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
					).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					Containers(
						*utiltesting.MakeContainer().Name("c").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
					).
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "containers").Index(0).Child("resources", "requests").Key(string(legacyNegativeGPU)), nil, ""),
			}.ToAggregate(),
		},
		"reordering init containers keeps a leftover negative request allowed": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					InitContainers(
						*utiltesting.MakeContainer().Name("a").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
					).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					InitContainers(
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
						*utiltesting.MakeContainer().Name("a").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
					).
					Obj()).
				Obj(),
			wantErr: nil,
		},
		"a new init-container name at an old index does not inherit a leftover exemption": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					InitContainers(
						*utiltesting.MakeContainer().Name("a").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
					).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("a", 1).
					InitContainers(
						*utiltesting.MakeContainer().Name("c").WithResourceReq(legacyNegativeGPU, "-3").Obj(),
						*utiltesting.MakeContainer().Name("b").WithResourceReq(legacyNegativeGPU, "1").Obj(),
					).
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "initContainers").Index(0).Child("resources", "requests").Key(string(legacyNegativeGPU)), nil, ""),
			}.ToAggregate(),
		},
		// Refusing this update would leave the object undeletable.
		"a workload whose quota reservation lost its admission can still drop its finalizer": {
			before: func() *kueue.Workload {
				wl := quotaReservedWithoutAdmission(now)
				wl.Finalizers = []string{kueue.ResourceInUseFinalizerName}
				return wl
			}(),
			after:   quotaReservedWithoutAdmission(now),
			wantErr: nil,
		},
		"unchanged negative pod overhead is allowed on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Label("foo", "bar").
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
		},
		"finalizer can be removed from a workload with an unchanged negative pod overhead": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				Finalizers(kueue.ResourceInUseFinalizerName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
		},
		"changed negative pod overhead is rejected on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-2")}).
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "overhead").Key("example.com/gpu"), nil, ""),
			}.ToAggregate(),
		},
		"newly added negative pod overhead is rejected on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "overhead").Key("example.com/gpu"), nil, ""),
			}.ToAggregate(),
		},
		"negative pod overhead is not inherited by a PodSet with a different name": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("old", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("new", 1).
					PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(podSetsPath.Index(0).Child("template", "spec", "overhead").Key("example.com/gpu"), nil, ""),
			}.ToAggregate(),
		},
		"unchanged negative pod overhead is matched by PodSet name after reordering": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).Obj(),
				).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("b", 1).Obj(),
					*utiltestingapi.MakePodSet("a", 1).
						PodOverHead(corev1.ResourceList{"example.com/gpu": resource.MustParse("-1")}).
						Obj(),
				).
				Obj(),
		},
		"new negative pod overhead entry beside an unchanged one is rejected on update": {
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{
						"example.com/gpu": resource.MustParse("-1"),
					}).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{
						"example.com/gpu":  resource.MustParse("-1"),
						"example.com/fpga": resource.MustParse("-1"),
					}).
					Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					podSetsPath.Index(0).Child("template", "spec", "overhead").Key("example.com/fpga"),
					nil,
					"",
				),
			}.ToAggregate(),
		},
		"changed negative pod overhead is allowed on update when WorkloadValidateResourcesAreNonNegative is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadValidateResourcesAreNonNegative: false,
			},
			before: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{
						"example.com/gpu": resource.MustParse("-1"),
					}).
					Obj()).
				Obj(),
			after: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					PodOverHead(corev1.ResourceList{
						"example.com/gpu": resource.MustParse("-2"),
					}).
					Obj()).
				Obj(),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			gotWarnings, gotErr := (&WorkloadWebhook{}).ValidateUpdate(t.Context(), tc.before, tc.after)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantWarnings, gotWarnings); diff != "" {
				t.Errorf("ValidateUpdate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateWorkloadUpdateScaleDownMinCount(t *testing.T) {
	testCases := map[string]struct {
		oldMinCount           *int32
		newCount              int32
		newMinCount           *int32
		disablePartialScaleUp bool
		nonElastic            bool
		quotaReservedOnly     bool
		changeTemplate        bool
		wantImmutable         bool
	}{
		"cap minimum at the new count": {
			oldMinCount: new(int32(4)),
			newCount:    1,
			newMinCount: new(int32(1)),
		},
		"cap minimum at zero": {
			oldMinCount: new(int32(4)),
			newCount:    0,
			newMinCount: new(int32(0)),
		},
		"reject changing the minimum without scaling down": {
			oldMinCount:   new(int32(4)),
			newCount:      4,
			newMinCount:   new(int32(1)),
			wantImmutable: true,
		},
		"reject lowering the minimum below the new count": {
			oldMinCount:   new(int32(4)),
			newCount:      2,
			newMinCount:   new(int32(1)),
			wantImmutable: true,
		},
		"reject increasing the minimum to the new count": {
			oldMinCount:   new(int32(2)),
			newCount:      3,
			newMinCount:   new(int32(3)),
			wantImmutable: true,
		},
		"reject removing the minimum": {
			oldMinCount:   new(int32(4)),
			newCount:      1,
			wantImmutable: true,
		},
		"reject changing the template during scale-down": {
			oldMinCount:    new(int32(4)),
			newCount:       1,
			newMinCount:    new(int32(1)),
			changeTemplate: true,
			wantImmutable:  true,
		},
		"reject capping a stored minimum with partial scale-up disabled": {
			oldMinCount:           new(int32(4)),
			newCount:              1,
			newMinCount:           new(int32(1)),
			disablePartialScaleUp: true,
			wantImmutable:         true,
		},
		"reject capping a non-elastic workload minimum": {
			oldMinCount:   new(int32(4)),
			newCount:      1,
			newMinCount:   new(int32(1)),
			nonElastic:    true,
			wantImmutable: true,
		},
		"reject capping the minimum before admission checks pass": {
			oldMinCount:       new(int32(4)),
			newCount:          1,
			newMinCount:       new(int32(1)),
			quotaReservedOnly: true,
			wantImmutable:     true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:                          true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: !tc.disablePartialScaleUp,
			})
			now := time.Now()
			workloadBuilder := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
				PodSets(*utiltestingapi.MakePodSet("workers", 4).Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").
					PodSets(kueue.PodSetAssignment{Name: "workers", Count: new(int32(4))}).Obj(), now)
			if !tc.nonElastic {
				workloadBuilder.Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)
			}
			if !tc.quotaReservedOnly {
				workloadBuilder.AdmittedAt(true, now)
			}
			before := workloadBuilder.Obj()
			before.Spec.PodSets[0].MinCount = tc.oldMinCount
			after := before.DeepCopy()
			after.Spec.PodSets[0].Count = tc.newCount
			after.Spec.PodSets[0].MinCount = tc.newMinCount
			if tc.changeTemplate {
				after.Spec.PodSets[0].Template.Annotations = map[string]string{"example.com/changed": "true"}
			}

			gotErr := ValidateWorkloadUpdate(after, before)
			if !tc.wantImmutable {
				if len(gotErr) != 0 {
					t.Errorf("ValidateWorkloadUpdate() errors = %v, want none", gotErr)
				}
				return
			}
			if !slices.ContainsFunc(gotErr, func(err *field.Error) bool {
				return err.Type == field.ErrorTypeInvalid && err.Field == "spec.podSets.0" &&
					err.Detail == apivalidation.FieldImmutableErrorMsg
			}) {
				t.Errorf("ValidateWorkloadUpdate() errors = %v, want immutable spec.podSets.0", gotErr)
			}
		})
	}
}

func TestWorkloadWebhookDefault(t *testing.T) {
	elasticWorkload := func() *kueue.Workload {
		return utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			PodSets(*utiltestingapi.MakePodSet("main", 10).SetMinimumCount(5).Obj()).
			Obj()
	}
	plainWorkload := func() *kueue.Workload {
		return utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNamespace).
			PodSets(*utiltestingapi.MakePodSet("main", 10).SetMinimumCount(5).Obj()).
			Obj()
	}

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		workload     *kueue.Workload
		wantCleared  bool
	}{
		"PartialAdmission off, plain workload: minCount cleared": {
			featureGates: map[featuregate.Feature]bool{features.PartialAdmission: false},
			workload:     plainWorkload(),
			wantCleared:  true,
		},
		"PartialAdmission on, plain workload: minCount kept": {
			workload:    plainWorkload(),
			wantCleared: false,
		},
		"PartialAdmission off, partial scale-up on, elastic workload: minCount kept": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workload:    elasticWorkload(),
			wantCleared: false,
		},
		"PartialAdmission off, partial scale-up off, elastic workload: minCount cleared": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
			workload:    elasticWorkload(),
			wantCleared: true,
		},
		"PartialAdmission off, partial scale-up on, plain workload: minCount cleared": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workload:    plainWorkload(),
			wantCleared: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			wl := tc.workload.DeepCopy()
			if err := (&WorkloadWebhook{}).Default(t.Context(), wl); err != nil {
				t.Fatalf("Default() returned error: %v", err)
			}
			for _, ps := range wl.Spec.PodSets {
				if cleared := ps.MinCount == nil; cleared != tc.wantCleared {
					t.Errorf("podSet %q: minCount cleared = %v, want %v", ps.Name, cleared, tc.wantCleared)
				}
			}
		})
	}
}

// admittedWLMinCount returns an admitted Workload with the given spec/admitted/min counts.
func admittedWLMinCount(specCount, admittedCount, minCount, target int32, now time.Time) *kueue.Workload {
	workload := utiltestingapi.MakeWorkload("wl", "ns").
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", int(specCount)).
			Request(corev1.ResourceCPU, "1").
			SetMinimumCount(minCount).
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "default", "1").
				Count(admittedCount).
				Obj()).
			Obj(), now).
		Obj()
	if target > 0 {
		workload.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: &target}
	}
	return workload
}

func TestValidateWorkloadUpdatePartialPreemptionRetainedCount(t *testing.T) {
	admissionPath := field.NewPath("status", "admission")
	partialPreemptionPath := admissionPath.Child("podSetAssignments").Index(0).Child("partialPreemption")
	now := time.Now().Truncate(time.Second)
	cases := map[string]struct {
		gate       bool
		notOptedIn bool
		oldCount   int32
		oldTarget  int32
		newCount   int32
		newTarget  int32
		wantErr    field.ErrorList
	}{
		"setting target count": {
			gate:      true,
			oldCount:  5,
			newCount:  5,
			newTarget: 3,
		},
		"lowering the target": {
			gate:      true,
			oldCount:  5,
			oldTarget: 3,
			newCount:  5,
			newTarget: 2,
		},
		"target cannot be raised": {
			gate:      true,
			oldCount:  5,
			oldTarget: 3,
			newCount:  5,
			newTarget: 4,
			wantErr: field.ErrorList{
				field.Invalid(partialPreemptionPath.Child("retainedCount"), nil, ""),
				field.Invalid(admissionPath, nil, ""),
			},
		},
		"target cannot be cleared": {
			gate:      true,
			oldCount:  5,
			oldTarget: 3,
			newCount:  5,
			wantErr: field.ErrorList{
				field.Forbidden(partialPreemptionPath, ""),
				field.Invalid(admissionPath, nil, ""),
			},
		},
		"target above new count": {
			gate:      true,
			oldCount:  5,
			newCount:  5,
			newTarget: 6,
			wantErr: field.ErrorList{
				field.Invalid(partialPreemptionPath.Child("retainedCount"), nil, ""),
				field.Invalid(admissionPath, nil, ""),
			},
		},
		"count decrease with pending old target": {
			gate:      true,
			oldCount:  5,
			oldTarget: 3,
			newCount:  3,
			newTarget: 3,
		},
		"count decrease without old target": {
			gate:     true,
			oldCount: 5,
			newCount: 3,
			wantErr:  field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"count decrease with old target equal to old count": {
			gate:      true,
			oldCount:  5,
			oldTarget: 5,
			newCount:  3,
			wantErr: field.ErrorList{
				field.Forbidden(partialPreemptionPath, ""),
				field.Invalid(admissionPath, nil, ""),
			},
		},
		"count increase with pending old target": {
			gate:      true,
			oldCount:  5,
			oldTarget: 3,
			newCount:  6,
			newTarget: 3,
			wantErr:   field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"non-opted-in workload cannot add a target": {
			gate:       true,
			notOptedIn: true,
			oldCount:   5,
			newCount:   5,
			newTarget:  3,
			wantErr:    field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"non-opted-in workload cannot use the release exception": {
			gate:       true,
			notOptedIn: true,
			oldCount:   5,
			oldTarget:  3,
			newCount:   3,
			newTarget:  3,
			wantErr:    field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"gate off ignores target update": {
			gate:      false,
			oldCount:  5,
			newCount:  5,
			newTarget: 3,
		},
		"gate off ignores clearing a stale target": {
			gate:      false,
			oldCount:  5,
			oldTarget: 3,
			newCount:  5,
		},
		"gate off rejects count decrease without target": {
			gate:     false,
			oldCount: 5,
			newCount: 3,
			wantErr:  field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"gate off rejects count decrease with stale target": {
			gate:      false,
			oldCount:  5,
			oldTarget: 3,
			newCount:  3,
			newTarget: 3,
			wantErr:   field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, tc.gate)

			before := admittedWLMinCount(10, tc.oldCount, 1, tc.oldTarget, now)
			after := admittedWLMinCount(10, tc.newCount, 1, tc.newTarget, now)
			if tc.notOptedIn {
				delete(before.Annotations, constants.PartialPreemptionAnnotation)
				delete(after.Annotations, constants.PartialPreemptionAnnotation)
			}
			before.Status.Admission.PodSetAssignments[0].ResourceUsage[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(tc.oldCount)*200, resource.DecimalSI)
			if tc.newCount > 0 {
				after.Status.Admission.PodSetAssignments[0].ResourceUsage[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(tc.newCount)*200, resource.DecimalSI)
			}

			errList := ValidateWorkloadUpdate(after, before)
			if diff := cmp.Diff(tc.wantErr, errList, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("unexpected validation errors (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateWorkloadUpdatePartialPreemptionResourceUsage(t *testing.T) {
	admissionPath := field.NewPath("status", "admission")
	now := time.Now().Truncate(time.Second)
	cases := map[string]struct {
		oldCount  int32
		oldTarget int32
		oldMilli  int64
		newCount  int32
		newTarget int32
		newMilli  int64
		wantErr   field.ErrorList
	}{
		"proportional decrease to the target": {
			oldCount:  5,
			oldTarget: 3,
			oldMilli:  1000,
			newCount:  3,
			newTarget: 3,
			newMilli:  600,
		},
		"equal count cannot rewrite usage": {
			oldCount:  5,
			oldTarget: 3,
			oldMilli:  1000,
			newCount:  5,
			newTarget: 3,
			newMilli:  1200,
			wantErr:   field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"non-proportional decrease": {
			oldCount:  5,
			oldTarget: 3,
			oldMilli:  1000,
			newCount:  3,
			newTarget: 3,
			newMilli:  900,
			wantErr:   field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"usage cannot be cleared": {
			oldCount:  5,
			oldTarget: 3,
			oldMilli:  1000,
			newCount:  3,
			newTarget: 3,
			newMilli:  0,
			wantErr:   field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
		"count cannot fall below the old target": {
			oldCount:  5,
			oldTarget: 3,
			oldMilli:  1000,
			newCount:  2,
			newTarget: 2,
			newMilli:  400,
			wantErr:   field.ErrorList{field.Invalid(admissionPath, nil, "")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)

			before := admittedWLMinCount(10, tc.oldCount, 1, tc.oldTarget, now)
			after := admittedWLMinCount(10, tc.newCount, 1, tc.newTarget, now)
			before.Status.Admission.PodSetAssignments[0].ResourceUsage[corev1.ResourceCPU] = *resource.NewMilliQuantity(tc.oldMilli, resource.DecimalSI)
			after.Status.Admission.PodSetAssignments[0].ResourceUsage[corev1.ResourceCPU] = *resource.NewMilliQuantity(tc.newMilli, resource.DecimalSI)

			errList := ValidateWorkloadUpdate(after, before)
			if diff := cmp.Diff(tc.wantErr, errList, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("unexpected validation errors (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateWorkloadUpdatePartialPreemptionFloor(t *testing.T) {
	admissionPath := field.NewPath("status", "admission")
	partialPreemptionPath := admissionPath.Child("podSetAssignments").Index(0).Child("partialPreemption")
	now := time.Now().Truncate(time.Second)
	cases := map[string]struct {
		floor     int32
		newTarget int32
		wantErr   field.ErrorList
	}{
		"target at the floor": {
			floor:     4,
			newTarget: 4,
		},
		"target below the floor": {
			floor:     4,
			newTarget: 2,
			wantErr: field.ErrorList{
				field.Invalid(partialPreemptionPath.Child("retainedCount"), nil, ""),
				field.Invalid(admissionPath, nil, ""),
			},
		},
		"no floor configured": {
			newTarget: 2,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)

			before := admittedWLMinCount(10, 5, 1, 0, now)
			after := admittedWLMinCount(10, 5, 1, tc.newTarget, now)
			if tc.floor > 0 {
				floor := tc.floor
				before.Spec.PodSets[0].PartialPreemption = &kueue.PodSetPartialPreemption{MinRetainedCount: &floor}
				after.Spec.PodSets[0].PartialPreemption = &kueue.PodSetPartialPreemption{MinRetainedCount: &floor}
			}

			errList := ValidateWorkloadUpdate(after, before)
			if diff := cmp.Diff(tc.wantErr, errList, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("unexpected validation errors (-want,+got):\n%s", diff)
			}
		})
	}
}
