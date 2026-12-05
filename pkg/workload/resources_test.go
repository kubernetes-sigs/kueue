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

package workload

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/limitrange"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func defaultResourceQuantity(name corev1.ResourceName, value int64) resource.Quantity {
	return resources.NewResourceFormatter().ResourceQuantity(name, value)
}

func TestEffectiveResourceDefaults(t *testing.T) {
	cases := map[string]struct {
		runtimeClasses []nodev1.RuntimeClass
		limitranges    []corev1.LimitRange
		wl             *kueue.Workload
		wantWl         *kueue.Workload
	}{
		"Handle runtimeClass with podOverHead": {
			runtimeClasses: []nodev1.RuntimeClass{
				utiltesting.MakeRuntimeClass("runtime-a", "handler-a").
					PodOverhead(corev1.ResourceList{
						corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 1),
						corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 1024),
					}).
					RuntimeClass,
			},
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						RuntimeClass("runtime-a").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						RuntimeClass("runtime-a").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 2),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 2048),
							}).
						Obj(),
					*utiltestingapi.MakePodSet("d", 1).
						RuntimeClass("runtime-d").
						Obj(),
					*utiltestingapi.MakePodSet("e", 1).
						RuntimeClass("runtime-e").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 2),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 2048),
							}).
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						RuntimeClass("runtime-a").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 1),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 1024),
							}).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						RuntimeClass("runtime-a").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 2),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 2048),
							}).
						Obj(),
					*utiltestingapi.MakePodSet("d", 1).
						RuntimeClass("runtime-d").
						Obj(),
					*utiltestingapi.MakePodSet("e", 1).
						RuntimeClass("runtime-e").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 2),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 2048),
							}).
						Obj(),
				).
				Obj(),
		},
		"Handle runtimeClass without podOverHead": {
			runtimeClasses: []nodev1.RuntimeClass{
				utiltesting.MakeRuntimeClass("runtime-a", "handler-a").
					RuntimeClass,
			},
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						RuntimeClass("runtime-a").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						RuntimeClass("runtime-a").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 1),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 1024),
							}).
						Obj(),
					*utiltestingapi.MakePodSet("d", 1).
						RuntimeClass("runtime-d").
						Obj(),
					*utiltestingapi.MakePodSet("e", 1).
						RuntimeClass("runtime-e").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 1),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 1024),
							}).
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						RuntimeClass("runtime-a").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						RuntimeClass("runtime-a").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 1),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 1024),
							}).
						Obj(),
					*utiltestingapi.MakePodSet("d", 1).
						RuntimeClass("runtime-d").
						Obj(),
					*utiltestingapi.MakePodSet("e", 1).
						RuntimeClass("runtime-e").
						PodOverHead(
							corev1.ResourceList{
								corev1.ResourceCPU:    defaultResourceQuantity(corev1.ResourceCPU, 1),
								corev1.ResourceMemory: defaultResourceQuantity(corev1.ResourceMemory, 1024),
							}).
						Obj(),
				).
				Obj(),
		},
		"Handle container limit range": {
			limitranges: []corev1.LimitRange{
				utiltesting.MakeLimitRange("foo", "").
					WithType(corev1.LimitTypeContainer).
					WithValue(
						"Default", corev1.ResourceCPU, "4",
					).
					WithValue(
						"DefaultRequest", corev1.ResourceCPU, "3",
					).
					WithValue(
						"Max", corev1.ResourceCPU, "5",
					).
					WithValue(
						"Min", corev1.ResourceCPU, "2",
					).
					LimitRange,
			},
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						InitContainers(corev1.Container{}).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						InitContainers(corev1.Container{}).
						Limit(corev1.ResourceCPU, "6").
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						InitContainers(corev1.Container{}).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Limit(corev1.ResourceCPU, "4").
						Request(corev1.ResourceCPU, "3").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(4, resource.DecimalSI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(3, resource.DecimalSI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Limit(corev1.ResourceCPU, "6").
						// The limits are copied into the missing requests before
						// the LimitRange defaultRequest applies, mirroring the
						// requests the created Pods will carry.
						Request(corev1.ResourceCPU, "6").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(4, resource.DecimalSI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(3, resource.DecimalSI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						Limit(corev1.ResourceCPU, "4").
						Request(corev1.ResourceCPU, "1").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(4, resource.DecimalSI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(3, resource.DecimalSI),
								},
							},
						}).
						Obj(),
				).
				Obj(),
		},
		"Handle pod limit range": {
			limitranges: []corev1.LimitRange{
				utiltesting.MakeLimitRange("foo", "").
					WithType(corev1.LimitTypePod).
					WithValue(
						"Default", corev1.ResourceCPU, "4",
					).
					WithValue(
						"DefaultRequest", corev1.ResourceCPU, "3",
					).
					WithValue(
						"Max", corev1.ResourceCPU, "5",
					).
					WithValue(
						"Min", corev1.ResourceCPU, "2",
					).
					LimitRange,
			},
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Limit(corev1.ResourceCPU, "6").
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Limit(corev1.ResourceCPU, "6").
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj(),
		},
		"Handle pod-level resources with pod limit range": {
			limitranges: []corev1.LimitRange{
				utiltesting.MakeLimitRange("foo", "").
					WithType(corev1.LimitTypePod).
					WithValue(
						"Default", corev1.ResourceCPU, "4",
					).
					WithValue(
						"Default", corev1.ResourceMemory, "1Gi",
					).
					WithValue(
						"DefaultRequest", corev1.ResourceCPU, "3",
					).
					WithValue(
						"DefaultRequest", corev1.ResourceMemory, "512Mi",
					).
					LimitRange,
			},
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						PodLevelLimit(corev1.ResourceMemory, "2Gi").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						PodLevelLimit(corev1.ResourceCPU, "6").
						PodLevelRequest(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						PodLevelLimit(corev1.ResourceCPU, "4").
						PodLevelLimit(corev1.ResourceMemory, "2Gi").
						PodLevelRequest(corev1.ResourceCPU, "3").
						// The user-set memory limit is copied into the missing
						// request before the LimitRange defaultRequest applies.
						PodLevelRequest(corev1.ResourceMemory, "2Gi").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						PodLevelLimit(corev1.ResourceCPU, "6").
						PodLevelLimit(corev1.ResourceMemory, "1Gi").
						PodLevelRequest(corev1.ResourceCPU, "1").
						PodLevelRequest(corev1.ResourceMemory, "512Mi").
						Obj(),
				).
				Obj(),
		},
		"Handle empty container limit range": {
			limitranges: []corev1.LimitRange{
				utiltesting.MakeLimitRange("foo", "").
					WithType(corev1.LimitTypeContainer).
					LimitRange,
			},
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Limit(corev1.ResourceCPU, "6").
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Limit(corev1.ResourceCPU, "6").
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj(),
		},
		"Apply pod-level limits to requests": {
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						PodLevelLimit(corev1.ResourceCPU, "1").
						PodLevelLimit(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "3").
						PodLevelLimit(corev1.ResourceMemory, "1Gi").
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						PodLevelLimit(corev1.ResourceCPU, "1").
						PodLevelLimit(corev1.ResourceMemory, "1Gi").
						PodLevelRequest(corev1.ResourceCPU, "1").
						PodLevelRequest(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "3").
						PodLevelLimit(corev1.ResourceMemory, "1Gi").
						PodLevelRequest(corev1.ResourceMemory, "1Gi").
						Obj(),
				).
				Obj(),
		},
		"Apply limits to requests": {
			wl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Limit(corev1.ResourceCPU, "1").
						Limit(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(1, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Request(corev1.ResourceCPU, "2").
						Limit(corev1.ResourceCPU, "3").
						Limit(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(3, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(2, resource.DecimalSI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						Request(corev1.ResourceMemory, "1Gi").
						Limit(corev1.ResourceCPU, "1").
						Limit(corev1.ResourceMemory, "3Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(1, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(3, resource.BinarySI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("d", 1).
						Limit(corev1.ResourceCPU, "1").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(1, resource.DecimalSI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("e", 1).
						Request(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
				).
				Obj(),
			wantWl: utiltestingapi.MakeWorkload("foo", "").
				PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						Limit(corev1.ResourceCPU, "1").
						Limit(corev1.ResourceMemory, "1Gi").
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(1, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(1, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						Limit(corev1.ResourceCPU, "3").
						Limit(corev1.ResourceMemory, "1Gi").
						Request(corev1.ResourceCPU, "2").
						Request(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(3, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(2, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("c", 1).
						Limit(corev1.ResourceCPU, "1").
						Limit(corev1.ResourceMemory, "3Gi").
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(1, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(3, resource.BinarySI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    *resource.NewQuantity(1, resource.DecimalSI),
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("d", 1).
						Limit(corev1.ResourceCPU, "1").
						Request(corev1.ResourceCPU, "1").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(1, resource.DecimalSI),
								},
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: *resource.NewQuantity(1, resource.DecimalSI),
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("e", 1).
						Request(corev1.ResourceMemory, "1Gi").
						InitContainers(corev1.Container{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: *resource.NewQuantity(1, resource.BinarySI),
								},
							},
						}).
						Obj(),
				).
				Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cl := utiltesting.NewClientBuilder().WithLists(
				&nodev1.RuntimeClassList{Items: tc.runtimeClasses},
				&corev1.LimitRangeList{Items: tc.limitranges},
			).WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			ctx, _ := utiltesting.ContextWithLog(t)
			original := tc.wl.DeepCopy()
			info := NewInfoFromClient(ctx, cl, tc.wl)
			if diff := cmp.Diff(original, tc.wl); diff != "" {
				t.Errorf("Effective resource calculation mutated the raw Workload: %s", diff)
			}
			effective := tc.wl.DeepCopy()
			for i := range effective.Spec.PodSets {
				effective.Spec.PodSets[i].Template.Spec = *info.PodSpec(i)
			}
			if diff := cmp.Diff(tc.wantWl, effective); diff != "" {
				t.Errorf("Unexpected effective resources (-want,+got): %s", diff)
			}
		})
	}
}

func TestDefaultPodLevelRequests(t *testing.T) {
	hugePages2Mi := corev1.ResourceName(corev1.ResourceHugePagesPrefix + "2Mi")
	cases := map[string]struct {
		pod  corev1.PodSpec
		want *corev1.ResourceRequirements
	}{
		"requests default from the aggregate container requests": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		},
		"the aggregate sums the container requests": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "a",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				}, {
					Name: "b",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
			},
		},
		"the aggregate takes the max of init and regular containers": {
			pod: corev1.PodSpec{
				InitContainers: []corev1.Container{{
					Name: "init",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					},
				}},
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			},
		},
		"an explicit pod-level request is kept": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			},
		},
		"missing requests fall back to the pod-level limits": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main"}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
		"hugepages are not copied from the aggregate": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{hugePages2Mi: resource.MustParse("1Gi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Gi")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{hugePages2Mi: resource.MustParse("2Gi")},
				Requests: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Gi")},
			},
		},
		"unsupported resources are not copied": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		},
		"extended resources are not copied": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
						},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		},
		"pod-level requests only, the aggregate fills the other resources": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("8Gi"),
						},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
				},
			},
			want: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
		"no pod-level resources": {
			pod:  corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
			want: nil,
		},
		"empty pod-level resources": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main"}},
				Resources:  &corev1.ResourceRequirements{},
			},
			want: &corev1.ResourceRequirements{},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tc.pod.DeepCopy()
			DefaultPodLevelRequests(got)
			if diff := cmp.Diff(tc.want, got.Resources); diff != "" {
				t.Errorf("Unexpected pod-level resources (-want,+got): %s", diff)
			}
		})
	}
}

func TestDefaultHugePagePodLevelLimits(t *testing.T) {
	hugePages2Mi := corev1.ResourceName(corev1.ResourceHugePagesPrefix + "2Mi")
	cases := map[string]struct {
		pod  corev1.PodSpec
		want *corev1.ResourceRequirements
	}{
		"defaults the pod-level limit from the aggregated container limits": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
					hugePages2Mi:       resource.MustParse("2Mi"),
				},
			},
		},
		"aggregates the hugepage limits across the containers": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "a",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("1Mi")},
					},
				}, {
					Name: "b",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
					hugePages2Mi:       resource.MustParse("3Mi"),
				},
			},
		},
		"keeps an existing pod-level hugepage limit": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("4Mi")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("4Mi")},
			},
		},
		"skips when the pod-level requests carry the resource": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
					Requests: corev1.ResourceList{hugePages2Mi: resource.MustParse("1Mi")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				Requests: corev1.ResourceList{hugePages2Mi: resource.MustParse("1Mi")},
			},
		},
		"ignores overcommittable container limits": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
			},
		},
		"requests-only pod-level resources gain the hugepage limit": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
					},
				}},
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				},
			},
			want: &corev1.ResourceRequirements{
				Limits:   corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			},
		},
		"no pod-level resources": {
			pod: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{hugePages2Mi: resource.MustParse("2Mi")},
					},
				}},
			},
			want: nil,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tc.pod.DeepCopy()
			DefaultHugePagePodLevelLimits(got)
			if diff := cmp.Diff(tc.want, got.Resources); diff != "" {
				t.Errorf("Unexpected pod-level resources (-want,+got): %s", diff)
			}
		})
	}
}

func TestValidateResources(t *testing.T) {
	cases := map[string]struct {
		workloadInfo *Info
		wantError    field.ErrorList
	}{
		"valid workload": {
			workloadInfo: &Info{
				Obj: utiltestingapi.MakeWorkload("alpha", metav1.NamespaceDefault).
					PodSets(
						*utiltestingapi.MakePodSet("a", 1).
							Containers(
								*utiltesting.MakeContainer().
									WithResourceReq(corev1.ResourceCPU, "100m").
									WithResourceLimit(corev1.ResourceCPU, "200m").
									WithResourceReq(corev1.ResourceMemory, "100Mi").
									WithResourceLimit(corev1.ResourceMemory, "200Mi").
									Obj()).
							Obj(),
						*utiltestingapi.MakePodSet("b", 1).
							InitContainers(
								*utiltesting.MakeContainer().
									WithResourceReq(corev1.ResourceCPU, "100m").
									WithResourceLimit(corev1.ResourceCPU, "200m").
									Obj()).
							Obj(),
					).Obj(),
			},
		},
		"valid workload with pod-level resources": {
			workloadInfo: &Info{
				Obj: utiltestingapi.MakeWorkload("alpha", metav1.NamespaceDefault).
					PodSets(
						*utiltestingapi.MakePodSet("a", 1).
							PodLevelRequest(corev1.ResourceCPU, "100m").
							PodLevelLimit(corev1.ResourceCPU, "200m").
							Obj(),
					).Obj(),
			},
		},
		"invalid workload; pod-level requests exceed limits": {
			workloadInfo: &Info{
				Obj: utiltestingapi.MakeWorkload("alpha", metav1.NamespaceDefault).
					PodSets(
						*utiltestingapi.MakePodSet("a", 1).
							PodLevelRequest(corev1.ResourceCPU, "300m").
							PodLevelLimit(corev1.ResourceCPU, "200m").
							Obj(),
					).Obj(),
			},
			wantError: field.ErrorList{
				field.Invalid(PodSetsPath.Index(0).Child("template").Child("spec").Child("resources"),
					[]corev1.ResourceName{corev1.ResourceCPU}, RequestsMustNotExceedLimitMessage),
			},
		},
		"invalid workload; multiple PodSet has invalid initContainers and containers": {
			workloadInfo: &Info{
				Obj: utiltestingapi.MakeWorkload("alpha", metav1.NamespaceDefault).PodSets(
					*utiltestingapi.MakePodSet("a", 1).
						InitContainers(
							*utiltesting.MakeContainer().
								WithResourceReq(corev1.ResourceMemory, "200Mi").
								WithResourceLimit(corev1.ResourceMemory, "100Mi").
								WithResourceReq(corev1.ResourceCPU, "100m").
								WithResourceLimit(corev1.ResourceCPU, "200m").
								Obj()).
						Containers(
							*utiltesting.MakeContainer().
								WithResourceReq(corev1.ResourceCPU, "300m").
								WithResourceLimit(corev1.ResourceCPU, "200m").
								Obj()).
						Obj(),
					*utiltestingapi.MakePodSet("b", 1).
						InitContainers(
							*utiltesting.MakeContainer().
								WithResourceReq(corev1.ResourceCPU, "300m").
								WithResourceLimit(corev1.ResourceCPU, "200m").
								Obj()).
						Containers(
							*utiltesting.MakeContainer().
								WithResourceReq(corev1.ResourceCPU, "100m").
								WithResourceLimit(corev1.ResourceCPU, "200m").
								Obj()).
						Obj(),
				).Obj(),
			},
			wantError: field.ErrorList{
				field.Invalid(PodSetsPath.Index(0).Child("template").Child("spec").Child("initContainers").Index(0),
					[]corev1.ResourceName{corev1.ResourceMemory}, RequestsMustNotExceedLimitMessage),
				field.Invalid(PodSetsPath.Index(0).Child("template").Child("spec").Child("containers").Index(0),
					[]corev1.ResourceName{corev1.ResourceCPU}, RequestsMustNotExceedLimitMessage),
				field.Invalid(PodSetsPath.Index(1).Child("template").Child("spec").Child("initContainers").Index(0),
					[]corev1.ResourceName{corev1.ResourceCPU}, RequestsMustNotExceedLimitMessage),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := ValidateResources(tc.workloadInfo)
			if diff := cmp.Diff(tc.wantError, got); len(diff) != 0 {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateLimitRange(t *testing.T) {
	cases := map[string]struct {
		limitRange *corev1.LimitRange
		workload   *kueue.Workload
		wantError  field.ErrorList
	}{
		"valid case with LimitRange": {
			limitRange: utiltesting.MakeLimitRange("test", metav1.NamespaceDefault).
				WithType(corev1.LimitTypePod).
				WithValue("Max", corev1.ResourceCPU, "1000m").
				Obj(),
			workload: utiltestingapi.MakeWorkload("", metav1.NamespaceDefault).
				PodSets(
					*utiltestingapi.MakePodSet("alpha", 1).
						Request(corev1.ResourceCPU, "300m").
						Obj(),
					*utiltestingapi.MakePodSet("beta", 1).
						Request(corev1.ResourceCPU, "200m").
						Obj(),
				).
				Obj(),
		},
		"valid case without LimitRange": {
			workload: utiltestingapi.MakeWorkload("test", metav1.NamespaceDefault).
				PodSets(
					*utiltestingapi.MakePodSet("alpha", 1).
						Request(corev1.ResourceCPU, "300m").
						Obj(),
					*utiltestingapi.MakePodSet("beta", 1).
						Request(corev1.ResourceCPU, "200m").
						Obj(),
				).
				Obj(),
		},
		"pod doesn't satisfy LimitRange constraints": {
			limitRange: utiltesting.MakeLimitRange("test", metav1.NamespaceDefault).
				WithType(corev1.LimitTypePod).
				WithValue("Max", corev1.ResourceCPU, "500m").
				Obj(),
			workload: utiltestingapi.MakeWorkload("test", metav1.NamespaceDefault).
				PodSets(
					*utiltestingapi.MakePodSet("alpha", 1).
						Request(corev1.ResourceCPU, "300m").
						InitContainers(
							*utiltesting.MakeContainer().
								AsSidecar().
								WithResourceReq(corev1.ResourceCPU, "300m").
								Obj(),
						).
						Obj(),
				).
				Obj(),
			wantError: field.ErrorList{
				field.Invalid(
					PodSetsPath.Index(0).Child("template").Child("spec"),
					[]corev1.ResourceName{corev1.ResourceCPU},
					limitrange.RequestsMustNotBeAboveLimitRangeMaxMessage,
				),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cliBuilder := utiltesting.NewClientBuilder()
			if tc.limitRange != nil {
				cliBuilder.WithObjects(tc.limitRange)
			}
			got := ValidateLimitRange(ctx, cliBuilder.Build(), &Info{Obj: tc.workload})
			if diff := cmp.Diff(tc.wantError, got); len(diff) != 0 {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestEffectiveRequestsChanges(t *testing.T) {
	limitRanges := limitrange.Summarize(*utiltesting.MakeLimitRange("limits", "ns").
		WithValue("DefaultRequest", corev1.ResourceCPU, "2").
		Obj())
	main := utiltesting.MakeContainer().Name("main").WithResourceReq(corev1.ResourceCPU, "1")
	init := utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "2")
	initWithoutRequests := utiltesting.MakeContainer().Name("init")

	cases := map[string]struct {
		oldPodSpec  corev1.PodSpec
		newPodSpec  corev1.PodSpec
		in          AdjustmentInputs
		wantChanges []string
	}{
		"unchanged requests": {
			oldPodSpec: corev1.PodSpec{Containers: []corev1.Container{*main.Obj()}},
			newPodSpec: corev1.PodSpec{Containers: []corev1.Container{*main.Obj()}},
		},
		"adding a zero request": {
			oldPodSpec: corev1.PodSpec{Containers: []corev1.Container{*main.Obj()}},
			newPodSpec: corev1.PodSpec{Containers: []corev1.Container{
				*main.Clone().WithResourceReq(corev1.ResourceMemory, "0").Obj(),
			}},
		},
		"adding a limit without a request": {
			oldPodSpec: corev1.PodSpec{Containers: []corev1.Container{*main.Obj()}},
			newPodSpec: corev1.PodSpec{Containers: []corev1.Container{
				*main.Clone().WithResourceLimit(corev1.ResourceMemory, "1Gi").Obj(),
			}},
			wantChanges: []string{"memory: 0 -> 1Gi"},
		},
		"removing a limit without a request": {
			oldPodSpec: corev1.PodSpec{Containers: []corev1.Container{
				*main.Clone().WithResourceLimit(corev1.ResourceMemory, "1Gi").Obj(),
			}},
			newPodSpec:  corev1.PodSpec{Containers: []corev1.Container{*main.Obj()}},
			wantChanges: []string{"memory: 1Gi -> 0"},
		},
		"raising a pod-level limit without a pod-level request": {
			// The containers request cpu, so the pod-level request defaults
			// from the container aggregate and the limit does not move it.
			oldPodSpec: corev1.PodSpec{
				Containers: []corev1.Container{*main.Obj()},
				Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
				}},
			},
			newPodSpec: corev1.PodSpec{
				Containers: []corev1.Container{*main.Obj()},
				Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("6"),
				}},
			},
		},
		"raising a pod-level limit without a pod-level request or container requests": {
			// Without container requests the pod-level request falls back to
			// the pod-level limits, so the change is visible.
			oldPodSpec: corev1.PodSpec{
				Containers: []corev1.Container{*utiltesting.MakeContainer().Name("main").Obj()},
				Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
				}},
			},
			newPodSpec: corev1.PodSpec{
				Containers: []corev1.Container{*utiltesting.MakeContainer().Name("main").Obj()},
				Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("6"),
				}},
			},
			wantChanges: []string{"cpu: 4 -> 6"},
		},
		"turning an init container into a sidecar": {
			oldPodSpec: corev1.PodSpec{
				InitContainers: []corev1.Container{*init.Obj()},
				Containers:     []corev1.Container{*main.Obj()},
			},
			newPodSpec: corev1.PodSpec{
				InitContainers: []corev1.Container{*init.Clone().AsSidecar().Obj()},
				Containers:     []corev1.Container{*main.Obj()},
			},
			wantChanges: []string{"cpu: 2 -> 3"},
		},
		"turning an init container without requests into a sidecar with a LimitRange default request": {
			oldPodSpec: corev1.PodSpec{
				InitContainers: []corev1.Container{*initWithoutRequests.Obj()},
				Containers:     []corev1.Container{*main.Obj()},
			},
			newPodSpec: corev1.PodSpec{
				InitContainers: []corev1.Container{*initWithoutRequests.Clone().AsSidecar().Obj()},
				Containers:     []corev1.Container{*main.Obj()},
			},
			in:          AdjustmentInputs{LimitRangeSummary: limitRanges},
			wantChanges: []string{"cpu: 2 -> 3"},
		},
		"changing several resources lists them by resource name": {
			oldPodSpec: corev1.PodSpec{Containers: []corev1.Container{*main.Obj()}},
			newPodSpec: corev1.PodSpec{Containers: []corev1.Container{
				*utiltesting.MakeContainer().Name("main").
					WithResourceReq(corev1.ResourceMemory, "1Gi").
					WithResourceReq(corev1.ResourceCPU, "2").
					Obj(),
			}},
			wantChanges: []string{"cpu: 1 -> 2", "memory: 0 -> 1Gi"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := EffectiveRequestsChanges(&tc.newPodSpec, &tc.oldPodSpec, tc.in)
			if diff := cmp.Diff(tc.wantChanges, got); diff != "" {
				t.Errorf("Unexpected changes (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestUseLimitsAsMissingRequestsInPod verifies the helper the provisioning
// controller relies on still copies the pod-level limits into the missing
// pod-level requests, while the container-only variant leaves them alone.
func TestUseLimitsAsMissingRequestsInPod(t *testing.T) {
	newPod := func() *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "c",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
				},
			}},
			Resources: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
			},
		}
	}

	cases := map[string]struct {
		apply      func(*corev1.PodSpec)
		wantPodReq *resource.Quantity
	}{
		"in pod": {
			apply:      UseLimitsAsMissingRequestsInPod,
			wantPodReq: new(resource.MustParse("4")),
		},
		"in containers": {
			apply: UseLimitsAsMissingRequestsInContainers,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pod := newPod()
			tc.apply(pod)
			if got := pod.Containers[0].Resources.Requests[corev1.ResourceCPU]; got.Cmp(resource.MustParse("2")) != 0 {
				t.Errorf("container request = %s, want 2", got.String())
			}
			got, found := pod.Resources.Requests[corev1.ResourceCPU]
			if tc.wantPodReq == nil {
				if found {
					t.Errorf("pod-level request = %s, want none", got.String())
				}
				return
			}
			if !found || got.Cmp(*tc.wantPodReq) != 0 {
				t.Errorf("pod-level request = %s, want %s", got.String(), tc.wantPodReq.String())
			}
		})
	}
}
