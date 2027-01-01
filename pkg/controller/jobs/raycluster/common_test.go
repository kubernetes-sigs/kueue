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

package raycluster

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingrayutil "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjobutil "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	testingrayserviceutil "sigs.k8s.io/kueue/pkg/util/testingjobs/rayservice"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestBuildPodSets(t *testing.T) {
	collectorImage := "quay.io/kuberay/collector:v1.7.0"

	testCases := map[string]struct {
		rayClusterSpec              *rayv1.RayClusterSpec
		annotations                 map[string]string
		enablePartialScaleUpFeature bool
		wantPodSets                 []kueue.PodSet
		// wantTopologyRequests is checked per PodSet name when set.
		wantTopologyRequests map[kueue.PodSetReference]*kueue.PodSetTopologyRequest
		wantErr              error
	}{
		"basic spec with head and single worker group": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 3).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"spec with multiple worker groups": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group1",
						Replicas:  new(int32(2)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker1"}},
							},
						},
					},
					{
						GroupName: "group2",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker2"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("group1", 2).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker1"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("group2", 5).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker2"}},
					}).
					Obj(),
			},
		},
		"spec with worker group without replicas specified": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"spec with NumOfHosts > 1": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName:  "workers",
						Replicas:   new(int32(3)),
						NumOfHosts: 2,
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 6). // 3 replicas * 2 hosts = 6
										PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"spec with gcs fault tolerance": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				GcsFaultToleranceOptions: &rayv1.GcsFaultToleranceOptions{
					RedisAddress: "redis:6379",
				},
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"ray.io/cluster": "raycluster"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Name:  "head",
								Image: "rayproject/ray:2.0.0",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("1"),
									},
								},
							}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					Labels(map[string]string{"ray.io/cluster": "raycluster"}).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "head",
							Image: "rayproject/ray:2.0.0",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"spec with gcs fault tolerance annotation": {
			annotations: map[string]string{rayutils.RayFTEnabledAnnotationKey: "true"},
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"ray.io/cluster": "raycluster"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Name:  "head",
								Image: "rayproject/ray:2.0.0",
							}},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					Labels(map[string]string{"ray.io/cluster": "raycluster"}).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "head",
							Image: "rayproject/ray:2.0.0",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("200m"),
									corev1.ResourceMemory: resource.MustParse("256Mi"),
								},
							},
						}},
					}).
					Obj(),
			},
		},
		"spec with gcs fault tolerance and missing head container": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				GcsFaultToleranceOptions: &rayv1.GcsFaultToleranceOptions{
					RedisAddress: "redis:6379",
				},
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{},
				},
			},
			wantErr: errRedisCleanupMissingRayContainer,
		},
		"autoscaler sidecar added to head podSet with default resources when in-tree autoscaling is enabled": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "head"},
							{
								Name: "autoscaler",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("500m"),
										corev1.ResourceMemory: resource.MustParse("512Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("500m"),
										corev1.ResourceMemory: resource.MustParse("512Mi"),
									},
								},
							},
						},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"autoscaler sidecar uses AutoscalerOptions.Resources override when set": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
				AutoscalerOptions: &rayv1.AutoscalerOptions{
					Resources: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("250m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "head"},
							{
								Name: "autoscaler",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("250m"),
										corev1.ResourceMemory: resource.MustParse("256Mi"),
									},
								},
							},
						},
					}).
					Obj(),
			},
		},
		"partial scale up enabled with feature gate and annotation sets minCount to the worker group's own count": {
			enablePartialScaleUpFeature: true,
			annotations: map[string]string{
				constants.ElasticJobScaleUpStrategyAnnotationKey: constants.ElasticJobScaleUpStrategyPartial,
			},
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						// An absent MinReplicas does not constrain the count.
						Replicas: new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 3).
					SetMinimumCount(3).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"partial scale up disabled when feature gate is disabled": {
			enablePartialScaleUpFeature: false,
			annotations: map[string]string{
				constants.ElasticJobScaleUpStrategyAnnotationKey: constants.ElasticJobScaleUpStrategyPartial,
			},
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName:   "workers",
						Replicas:    new(int32(3)),
						MinReplicas: new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 3).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"partial scale up disabled when annotation is not present": {
			enablePartialScaleUpFeature: true,
			annotations:                 nil,
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName:   "workers",
						Replicas:    new(int32(3)),
						MinReplicas: new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "head"}},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 3).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker"}},
					}).
					Obj(),
			},
		},
		"history server collector added to all podSets with default resources": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HistoryServerOptions: &rayv1.HistoryServerOptions{
					CollectorOptions: &rayv1.CollectorOptions{
						Image: &collectorImage,
					},
				},
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "head"},
							historyServerCollectorContainer(&rayv1.CollectorOptions{Image: &collectorImage}),
						},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 3).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "worker"},
							historyServerCollectorContainer(&rayv1.CollectorOptions{Image: &collectorImage}),
						},
					}).
					Obj(),
			},
		},
		"history server collector uses CollectorOptions.Resources override on all podSets": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HistoryServerOptions: &rayv1.HistoryServerOptions{
					CollectorOptions: &rayv1.CollectorOptions{
						Image: &collectorImage,
						Resources: &corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("400m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
						},
					},
				},
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "head"},
							historyServerCollectorContainer(&rayv1.CollectorOptions{
								Image: &collectorImage,
								Resources: &corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("128Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("400m"),
										corev1.ResourceMemory: resource.MustParse("512Mi"),
									},
								},
							}),
						},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("workers", 1).
					PodSpec(corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "worker"},
							historyServerCollectorContainer(&rayv1.CollectorOptions{
								Image: &collectorImage,
								Resources: &corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("128Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("400m"),
										corev1.ResourceMemory: resource.MustParse("512Mi"),
									},
								},
							}),
						},
					}).
					Obj(),
			},
		},
		"allocation timeout lowers replicas below minimum": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", Replicas: new(int32(1)), MinReplicas: new(int32(2)), MaxReplicas: new(int32(2))},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 2).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers": {
					PodIndexLabel: new(rayutils.RayWorkerReplicaIndexKey),
					SubGroupCount: new(int32(2)),
				},
			},
		},
		"replicas above maximum": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", Replicas: new(int32(4)), MinReplicas: new(int32(1)), MaxReplicas: new(int32(2))},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 2).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers": {
					PodIndexLabel: new(rayutils.RayWorkerReplicaIndexKey),
					SubGroupCount: new(int32(2)),
				},
			},
		},
		"replicas within bounds": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", Replicas: new(int32(3)), MinReplicas: new(int32(2)), MaxReplicas: new(int32(4))},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers": {
					PodIndexLabel: new(rayutils.RayWorkerReplicaIndexKey),
					SubGroupCount: new(int32(3)),
				},
			},
		},
		"multi-host replicas below minimum": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", Replicas: new(int32(1)), MinReplicas: new(int32(2)), MaxReplicas: new(int32(3)), NumOfHosts: 4},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 8).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers": {
					PodIndexLabel:      new(rayutils.RayHostIndexKey),
					SubGroupIndexLabel: new(rayutils.RayWorkerReplicaIndexKey),
					SubGroupCount:      new(int32(2)),
				},
			},
		},
		"multi-host replicas above maximum": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", Replicas: new(int32(4)), MinReplicas: new(int32(1)), MaxReplicas: new(int32(2)), NumOfHosts: 4},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 8).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers": {
					PodIndexLabel:      new(rayutils.RayHostIndexKey),
					SubGroupIndexLabel: new(rayutils.RayWorkerReplicaIndexKey),
					SubGroupCount:      new(int32(2)),
				},
			},
		},
		"absent replicas with minimum": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", MinReplicas: new(int32(2))},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 2).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers": {
					PodIndexLabel: new(rayutils.RayWorkerReplicaIndexKey),
					SubGroupCount: new(int32(2)),
				},
			},
		},
		"zero replicas and zero minimum": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers", Replicas: new(int32(0)), MinReplicas: new(int32(0)), MaxReplicas: new(int32(2))},
				},
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).PodSpec(corev1.PodSpec{}).Obj(),
				*utiltestingapi.MakePodSet("workers", 0).PodSpec(corev1.PodSpec{}).Obj(),
			},
			wantTopologyRequests: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				headGroupPodSetName: nil,
				"workers":           {SubGroupCount: new(int32(0))},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, tc.enablePartialScaleUpFeature)
			before := tc.rayClusterSpec.DeepCopy()
			gotPodSets, err := BuildPodSets(tc.rayClusterSpec, tc.annotations)

			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantPodSets, gotPodSets, cmpopts.IgnoreFields(kueue.PodSet{}, "TopologyRequest")); diff != "" {
				t.Errorf("Unexpected podSets (-want +got):\n%s", diff)
			}

			if tc.wantTopologyRequests != nil {
				gotTopologyRequests := make(map[kueue.PodSetReference]*kueue.PodSetTopologyRequest, len(gotPodSets))
				for _, ps := range gotPodSets {
					gotTopologyRequests[ps.Name] = ps.TopologyRequest
				}
				if diff := cmp.Diff(tc.wantTopologyRequests, gotTopologyRequests); diff != "" {
					t.Errorf("Unexpected topology requests (-want +got):\n%s", diff)
				}
			}

			if err == nil {
				wantCounts := make(map[kueue.PodSetReference]int32)
				for _, podSet := range tc.wantPodSets {
					if podSet.Name != headGroupPodSetName {
						wantCounts[podSet.Name] = podSet.Count
					}
				}
				if diff := cmp.Diff(wantCounts, WorkerGroupPodCounts(tc.rayClusterSpec)); diff != "" {
					t.Errorf("WorkerGroupPodCounts mismatch (-want +got):\n%s", diff)
				}
			}
			if diff := cmp.Diff(before, tc.rayClusterSpec); diff != "" {
				t.Errorf("count derivation mutated the RayCluster spec (-before +after):\n%s", diff)
			}
		})
	}
}

func TestUpdatePodSets(t *testing.T) {
	errGetRayCluster := errors.New("simulated get error")

	testCases := map[string]struct {
		podSets                              []kueue.PodSet
		object                               client.Object
		enableInTreeAutoscaling              *bool
		enableMultiKueueRayInTreeAutoscaling bool
		rayClusterName                       string
		rayClusterInClient                   *rayv1.RayCluster
		rayClusterGetErr                     error
		wantPodSets                          []kueue.PodSet
		wantErr                              error
	}{
		"get raycluster error": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterGetErr:        errGetRayCluster,
			wantErr:                 errGetRayCluster,
		},
		"workload slicing disabled - no update": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "raycluster",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
		},
		"autoscaling disabled - no update": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(false)).
				Obj(),
			enableInTreeAutoscaling: new(false),
			rayClusterName:          "raycluster",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
		},
		// On a MultiKueue manager the child RayCluster only exists on the worker
		// cluster; its counts are reflected as an annotation by the MultiKueue
		// workload controller and used as the fallback source.
		"child raycluster absent - counts fall back to the MultiKueue runtime annotation": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).
					RequiredTopologyRequest("cloud.com/block").
					PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(3))).
					Obj(),
			},
			object: testingrayjobutil.MakeJob("rayjob-owner", "ns").
				ManagedBy(kueue.MultiKueueControllerName).
				Annotation("kueue.x-k8s.io/elastic-job", "true").
				Annotation(RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers","count":5}]`).
				Obj(),
			enableInTreeAutoscaling:              new(true),
			enableMultiKueueRayInTreeAutoscaling: true,
			rayClusterName:                       "nonexistent-child",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 5).
					RequiredTopologyRequest("cloud.com/block").
					PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(5))).
					Obj(),
			},
		},
		"child raycluster absent with NumOfHosts - counts and topology fall back to the MultiKueue runtime annotation": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-group-0", 2).
					RequiredTopologyRequest("cloud.com/block").
					PodIndexLabel(new(rayutils.RayHostIndexKey)).
					SubGroupCount(new(int32(1))).
					Obj(),
			},
			object: testingrayjobutil.MakeJob("rayjob-owner", "ns").
				ManagedBy(kueue.MultiKueueControllerName).
				Annotation("kueue.x-k8s.io/elastic-job", "true").
				Annotation(RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":8}]`).
				WithWorkerGroups(rayv1.WorkerGroupSpec{
					GroupName:  "workers-group-0",
					Replicas:   new(int32(1)),
					NumOfHosts: 2,
				}).
				Obj(),
			enableInTreeAutoscaling:              new(true),
			enableMultiKueueRayInTreeAutoscaling: true,
			rayClusterName:                       "nonexistent-child",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-group-0", 8).
					RequiredTopologyRequest("cloud.com/block").
					PodIndexLabel(new(rayutils.RayHostIndexKey)).
					SubGroupIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(4))).
					Obj(),
			},
		},
		"child raycluster absent - runtime annotation is ignored when MultiKueue Ray autoscaling is disabled": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayjobutil.MakeJob("rayjob-owner", "ns").
				ManagedBy(kueue.MultiKueueControllerName).
				Annotation("kueue.x-k8s.io/elastic-job", "true").
				Annotation(RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers","count":5}]`).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "nonexistent-child",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
		},
		"RayService child RayCluster absent on the manager - counts fall back to the MultiKueue runtime annotation": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayserviceutil.MakeService("rayservice-owner", "ns").
				ManagedBy(kueue.MultiKueueControllerName).
				Annotation("kueue.x-k8s.io/elastic-job", "true").
				Annotation(RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers","count":5}]`).
				Obj(),
			enableInTreeAutoscaling:              new(true),
			enableMultiKueueRayInTreeAutoscaling: true,
			rayClusterName:                       "nonexistent-child",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 5).
					PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(5))).Obj(),
			},
		},
		"empty rayClusterName - no update": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "",
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
		},
		"RayCluster not found - no update": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "nonexistent-raycluster",
			rayClusterInClient:      nil,
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 3).Obj(),
			},
		},
		"successful update from RayCluster": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-group-0", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterInClient: testingrayutil.MakeCluster("target-raycluster", "ns").
				ScaleFirstWorkerGroup(5).
				Obj(),
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-group-0", 5).
					PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(5))).
					Obj(), // Updated from 3 to 5
			},
		},
		"autoscaling update respects minimum worker replicas": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 1).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterInClient: testingrayutil.MakeCluster("target-raycluster", "ns").
				WithWorkerGroups(rayv1.WorkerGroupSpec{
					GroupName: "workers", Replicas: new(int32(1)), MinReplicas: new(int32(2)), MaxReplicas: new(int32(2)),
				}).Obj(),
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 2).
					PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(2))).
					Obj(),
			},
		},
		"successful update with NumOfHosts": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-group-0", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterInClient: testingrayutil.MakeCluster("target-raycluster", "ns").
				ScaleFirstWorkerGroup(4).
				WithNumOfHosts("workers-group-0", 2).
				Obj(),
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-group-0", 8).
					PodIndexLabel(new(rayutils.RayHostIndexKey)).
					SubGroupIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(4))).
					Obj(), // 4 replicas * 2 hosts = 8
			},
		},
		"worker group without replicas keeps the spec count": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-a", 3).Obj(),
				*utiltestingapi.MakePodSet("workers-b", 1).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterInClient: testingrayutil.MakeCluster("target-raycluster", "ns").
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{GroupName: "workers-a"},
					rayv1.WorkerGroupSpec{GroupName: "workers-b", Replicas: new(int32(4))},
				).Obj(),
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers-a", 3).Obj(),
				*utiltestingapi.MakePodSet("workers-b", 4).
					PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
					SubGroupCount(new(int32(4))).
					Obj(),
			},
		},
		"invalid topology annotation on a scaled worker group": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("workers", 1).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterInClient: testingrayutil.MakeCluster("target-raycluster", "ns").
				WithWorkerGroups(rayv1.WorkerGroupSpec{
					GroupName: "workers",
					Replicas:  new(int32(2)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "not-a-bool"},
						},
					},
				}).Obj(),
			wantErr: strconv.ErrSyntax,
		},
		"podset name mismatch": {
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
				*utiltestingapi.MakePodSet("different-group-name", 3).Obj(),
			},
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			enableInTreeAutoscaling: new(true),
			rayClusterName:          "target-raycluster",
			rayClusterInClient: testingrayutil.MakeCluster("target-raycluster", "ns").
				ScaleFirstWorkerGroup(5).
				Obj(),
			wantErr: errPodSetNameMismatch,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueRayInTreeAutoscaling, tc.enableMultiKueueRayInTreeAutoscaling)

			scheme := runtime.NewScheme()
			_ = rayv1.AddToScheme(scheme)

			var objs []client.Object
			if tc.rayClusterInClient != nil {
				objs = append(objs, tc.rayClusterInClient)
			}

			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*rayv1.RayCluster); ok && tc.rayClusterGetErr != nil {
							return tc.rayClusterGetErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()

			gotPodSets, err := UpdatePodSets(t.Context(), tc.podSets, c, tc.object, tc.enableInTreeAutoscaling, tc.rayClusterName)

			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantPodSets, gotPodSets, cmpopts.IgnoreFields(kueue.PodSet{}, "Template")); diff != "" {
				t.Errorf("Unexpected podSets (-want +got):\n%s", diff)
			}
		})
	}
}

func TestUpdateRayClusterSpecToRunWithPodSetsInfo(t *testing.T) {
	testCases := map[string]struct {
		rayClusterSpec *rayv1.RayClusterSpec
		podSetsInfo    []podset.PodSetInfo
		wantSpec       *rayv1.RayClusterSpec
		wantErr        error
	}{
		"basic update with node selector": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{"node-type": "head"},
				},
				{
					NodeSelector: map[string]string{"node-type": "worker"},
				},
			},
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers:   []corev1.Container{{Name: "head"}},
							NodeSelector: map[string]string{"node-type": "head"},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers:   []corev1.Container{{Name: "worker"}},
								NodeSelector: map[string]string{"node-type": "worker"},
							},
						},
					},
				},
			},
		},
		"update with tolerations and labels": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{
					Labels: map[string]string{"head-label": "value1"},
					Tolerations: []corev1.Toleration{
						{
							Key:      "key1",
							Operator: corev1.TolerationOpEqual,
							Value:    "value1",
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
				},
				{
					Labels: map[string]string{"worker-label": "value2"},
					Tolerations: []corev1.Toleration{
						{
							Key:      "key2",
							Operator: corev1.TolerationOpEqual,
							Value:    "value2",
							Effect:   corev1.TaintEffectNoExecute,
						},
					},
				},
			},
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"head-label": "value1"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
							Tolerations: []corev1.Toleration{
								{
									Key:      "key1",
									Operator: corev1.TolerationOpEqual,
									Value:    "value1",
									Effect:   corev1.TaintEffectNoSchedule,
								},
							},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Labels: map[string]string{"worker-label": "value2"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
								Tolerations: []corev1.Toleration{
									{
										Key:      "key2",
										Operator: corev1.TolerationOpEqual,
										Value:    "value2",
										Effect:   corev1.TaintEffectNoExecute,
									},
								},
							},
						},
					},
				},
			},
		},
		"update multiple worker groups": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers1",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker1"}},
							},
						},
					},
					{
						GroupName: "workers2",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker2"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{"node-type": "head"},
				},
				{
					NodeSelector: map[string]string{"node-type": "worker1"},
				},
				{
					NodeSelector: map[string]string{"node-type": "worker2"},
				},
			},
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers:   []corev1.Container{{Name: "head"}},
							NodeSelector: map[string]string{"node-type": "head"},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers1",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers:   []corev1.Container{{Name: "worker1"}},
								NodeSelector: map[string]string{"node-type": "worker1"},
							},
						},
					},
					{
						GroupName: "workers2",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers:   []corev1.Container{{Name: "worker2"}},
								NodeSelector: map[string]string{"node-type": "worker2"},
							},
						},
					},
				},
			},
		},
		"pod-index-offset 0 is set on Pod templates in a PodSet group": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{kueue.PodSetGroupName: "group"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers1",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{kueue.PodSetGroupName: "group"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker1"}},
							},
						},
					},
					{
						GroupName: "workers2",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker2"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{{}, {}, {}},
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:          "group",
								kueue.PodIndexOffsetAnnotation: "0",
							},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers1",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:          "group",
									kueue.PodIndexOffsetAnnotation: "0",
								},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker1"}},
							},
						},
					},
					{
						GroupName: "workers2",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker2"}},
							},
						},
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			err := UpdateRayClusterSpecToRunWithPodSetsInfo(utiltesting.NewLogger(t), tc.rayClusterSpec, tc.podSetsInfo)

			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("UpdateRayClusterSpecToRunWithPodSetsInfo() error mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantSpec, tc.rayClusterSpec); diff != "" {
				t.Errorf("Unexpected spec (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRestorePodSetsInfo(t *testing.T) {
	testCases := map[string]struct {
		rayClusterSpec *rayv1.RayClusterSpec
		podSetsInfo    []podset.PodSetInfo
		wantChanged    bool
		wantSpec       *rayv1.RayClusterSpec
	}{
		"restore with different node selector": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers:   []corev1.Container{{Name: "head"}},
							NodeSelector: map[string]string{"node-type": "head"},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers:   []corev1.Container{{Name: "worker"}},
								NodeSelector: map[string]string{"node-type": "worker"},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{
					Name:         headGroupPodSetName,
					NodeSelector: map[string]string{},
				},
				{
					Name:         "workers",
					NodeSelector: map[string]string{},
				},
			},
			wantChanged: true,
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers:   []corev1.Container{{Name: "head"}},
							NodeSelector: map[string]string{},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers:   []corev1.Container{{Name: "worker"}},
								NodeSelector: map[string]string{},
							},
						},
					},
				},
			},
		},
		"no changes when no restoration needed": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{Name: headGroupPodSetName},
				{Name: "workers"},
			},
			wantChanged: false,
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "workers",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker"}},
							},
						},
					},
				},
			},
		},
		"no restore when podSetsInfo is shorter than the pod set count": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group1",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker1"}},
							},
						},
					},
					{
						GroupName: "group2",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker2"}},
							},
						},
					},
				},
			},
			// Expected 3 pod sets (head + 2 worker groups) but only 2 are provided, as
			// happens when a running RayCluster's spec drifts from its admitted Workload.
			podSetsInfo: []podset.PodSetInfo{{}, {}},
			wantChanged: false,
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group1",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker1"}},
							},
						},
					},
					{
						GroupName: "group2",
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker2"}},
							},
						},
					},
				},
			},
		},
		"reordered worker groups restore each group by name": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{"example.com/group": "head", "kueue.x-k8s.io/workload": "wl"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group-b",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "b", "kueue.x-k8s.io/workload": "wl"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-b"}},
							},
						},
					},
					{
						GroupName: "group-a",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "a", "kueue.x-k8s.io/workload": "wl"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-a"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{
					Name:        headGroupPodSetName,
					Annotations: map[string]string{"example.com/group": "head"},
				},
				{
					Name:        "group-a",
					Annotations: map[string]string{"example.com/group": "a"},
				},
				{
					Name:        "group-b",
					Annotations: map[string]string{"example.com/group": "b"},
				},
			},
			wantChanged: true,
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{"example.com/group": "head"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group-b",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "b"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-b"}},
							},
						},
					},
					{
						GroupName: "group-a",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "a"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-a"}},
							},
						},
					},
				},
			},
		},
		"renamed worker group is restored by position": {
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{"example.com/group": "head", "kueue.x-k8s.io/workload": "wl"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group-a",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "a", "kueue.x-k8s.io/workload": "wl"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-a"}},
							},
						},
					},
					{
						GroupName: "group-b",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "b", "kueue.x-k8s.io/workload": "wl"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-b"}},
							},
						},
					},
				},
			},
			podSetsInfo: []podset.PodSetInfo{
				{
					Name:        headGroupPodSetName,
					Annotations: map[string]string{"example.com/group": "head"},
				},
				{
					Name:        "group-a",
					Annotations: map[string]string{"example.com/group": "a"},
				},
				{
					Name:        "group-c",
					Annotations: map[string]string{"example.com/group": "c"},
				},
			},
			wantChanged: true,
			wantSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{"example.com/group": "head"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "head"}},
						},
					},
				},
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{
						GroupName: "group-a",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "a"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-a"}},
							},
						},
					},
					{
						GroupName: "group-b",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{"example.com/group": "c"},
							},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "worker-b"}},
							},
						},
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotChanged := RestorePodSetsInfo(t.Context(), tc.rayClusterSpec, tc.podSetsInfo)

			if gotChanged != tc.wantChanged {
				t.Errorf("Expected changed=%v, got changed=%v", tc.wantChanged, gotChanged)
			}

			if diff := cmp.Diff(tc.wantSpec, tc.rayClusterSpec); diff != "" {
				t.Errorf("Unexpected spec (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreateRayClusterSpec(t *testing.T) {
	tooManyWorkerGroups := testingrayutil.MakeWorkerGroups(jobframework.MaxPodSets)
	tooManyWorkerGroupsWithHead := testingrayutil.MakeWorkerGroups(jobframework.MaxPodSets)
	tooManyWorkerGroupsWithHead[0] = rayv1.WorkerGroupSpec{GroupName: "head"}
	validHeadGroupSpec := rayv1.HeadGroupSpec{
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head"}}},
		},
	}

	testCases := map[string]struct {
		object         client.Object
		rayClusterSpec *rayv1.RayClusterSpec
		wantErrors     field.ErrorList
	}{
		"valid spec": {
			object: testingrayutil.MakeCluster("raycluster", "ns").Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: validHeadGroupSpec,
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers"},
				},
			},
			wantErrors: nil,
		},
		"head pod has no containers": {
			object: testingrayutil.MakeCluster("raycluster", "ns").Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{{GroupName: "workers"}},
			},
			wantErrors: field.ErrorList{
				field.Required(field.NewPath("spec", "headGroupSpec", "template", "spec", "containers"), "must have at least one container"),
			},
		},
		"autoscaling enabled without workload slicing": {
			object: testingrayutil.MakeCluster("raycluster", "ns").
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
				HeadGroupSpec:           validHeadGroupSpec,
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers"},
				},
			},
			wantErrors: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "enableInTreeAutoscaling"),
					new(true),
					fmt.Sprintf("a kueue-managed job can use autoscaling only as an elastic job: "+
						"enable the ElasticJobsViaWorkloadSlices feature gate and set the %q: %q annotation",
						workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue),
				),
			},
		},
		"autoscaling enabled with workload slicing": {
			object: testingrayutil.MakeCluster("raycluster", "ns").
				SetAnnotation("kueue.x-k8s.io/elastic-job", "true").
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
				HeadGroupSpec:           validHeadGroupSpec,
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "workers"},
				},
			},
			wantErrors: nil,
		},
		"too many worker groups": {
			object: testingrayutil.MakeCluster("raycluster", "ns").Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec:    validHeadGroupSpec,
				WorkerGroupSpecs: tooManyWorkerGroups,
			},
			wantErrors: field.ErrorList{
				field.TooMany(field.NewPath("spec", "workerGroupSpecs"), jobframework.MaxPodSets+1, jobframework.MaxPodSets),
			},
		},
		"worker group named 'head'": {
			object: testingrayutil.MakeCluster("raycluster", "ns").Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				HeadGroupSpec: validHeadGroupSpec,
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "head"},
				},
			},
			wantErrors: field.ErrorList{
				field.Forbidden(field.NewPath("spec", "workerGroupSpecs").Index(0).Child("groupName"), fmt.Sprintf("%q is reserved for the head group", headGroupPodSetName)),
			},
		},
		"multiple errors": {
			object: testingrayutil.MakeCluster("raycluster", "ns").
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
				HeadGroupSpec:           validHeadGroupSpec,
				WorkerGroupSpecs:        tooManyWorkerGroupsWithHead,
			},
			wantErrors: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "enableInTreeAutoscaling"),
					new(true),
					fmt.Sprintf("a kueue-managed job can use autoscaling only as an elastic job: "+
						"enable the ElasticJobsViaWorkloadSlices feature gate and set the %q: %q annotation",
						workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue),
				),
				field.TooMany(field.NewPath("spec", "workerGroupSpecs"), jobframework.MaxPodSets+1, jobframework.MaxPodSets),
				field.Forbidden(field.NewPath("spec", "workerGroupSpecs").Index(0).Child("groupName"), fmt.Sprintf("%q is reserved for the head group", headGroupPodSetName)),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotErrors := ValidateCreate(tc.object, tc.rayClusterSpec, field.NewPath("spec"))

			if diff := cmp.Diff(tc.wantErrors, gotErrors, cmpopts.IgnoreFields(field.Error{}, "BadValue")); diff != "" {
				t.Errorf("Unexpected errors (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParsePodSetReplicaSizes(t *testing.T) {
	testCases := map[string]struct {
		annotation string
		wantCounts map[kueue.PodSetReference]int32
		wantErr    error
	}{
		"empty annotation": {
			annotation: "",
			wantCounts: map[kueue.PodSetReference]int32{},
		},
		"valid annotation": {
			annotation: `[{"name":"head","count":1},{"name":"worker","count":3}]`,
			wantCounts: map[kueue.PodSetReference]int32{
				"head":   1,
				"worker": 3,
			},
		},
		"single podset": {
			annotation: `[{"name":"head","count":1}]`,
			wantCounts: map[kueue.PodSetReference]int32{
				"head": 1,
			},
		},
		"invalid json": {
			annotation: `invalid`,
			wantErr:    errUnmarshalPodSetReplicaSizes,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, err := parsePodSetReplicaSizes(tc.annotation)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("parsePodSetReplicaSizes() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCounts, got); diff != "" {
				t.Errorf("parsePodSetReplicaSizes() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetWorkloadslicingCustomAnnotations(t *testing.T) {
	rayClusterGetErr := errors.New("failed to get RayCluster")

	testCases := map[string]struct {
		annotations      map[string]string
		podSets          []kueue.PodSet
		rayClusterName   string
		registerRayType  bool
		createRayCluster bool
		standalone       bool
		wantAnnotation   map[string]string
		wantErr          error
	}{
		"workload slicing disabled returns nil": {
			annotations: map[string]string{},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
			},
			rayClusterName:   "test-raycluster",
			registerRayType:  true,
			createRayCluster: true,
			wantAnnotation:   nil,
		},
		"first call sets annotation": {
			annotations: map[string]string{
				workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
				{Name: "worker", Count: 3},
			},
			rayClusterName:   "test-raycluster",
			registerRayType:  true,
			createRayCluster: true,
			wantAnnotation: map[string]string{
				RayClusterGenerationAnnotation: "0",
			},
		},
		"standalone raycluster does not track its own generation": {
			annotations: map[string]string{
				workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
				{Name: "worker", Count: 3},
			},
			rayClusterName:   "test-raycluster",
			registerRayType:  true,
			createRayCluster: true,
			standalone:       true,
			wantAnnotation:   nil,
		},
		"returns annotations even when counts match existing annotation": {
			annotations: map[string]string{
				workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
				{Name: "worker", Count: 3},
			},
			rayClusterName:   "test-raycluster",
			registerRayType:  true,
			createRayCluster: true,
			wantAnnotation: map[string]string{
				RayClusterGenerationAnnotation: "0",
			},
		},
		"updated when counts differ": {
			annotations: map[string]string{
				workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
				{Name: "worker", Count: 5},
			},
			rayClusterName:   "test-raycluster",
			registerRayType:  true,
			createRayCluster: true,
			wantAnnotation: map[string]string{
				RayClusterGenerationAnnotation: "0",
			},
		},
		// On a MultiKueue manager the child RayCluster only exists on the worker
		// cluster; the generation annotation is maintained by the MultiKueue
		// workload controller there and must not be clobbered with an empty value.
		"raycluster not found preserves the generation annotation": {
			annotations: map[string]string{
				workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
				{Name: "worker", Count: 3},
			},
			rayClusterName:  "nonexistent-raycluster",
			registerRayType: true,
			wantAnnotation:  nil,
		},
		"other get error returns error": {
			annotations: map[string]string{
				workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			},
			podSets: []kueue.PodSet{
				{Name: "head", Count: 1},
			},
			rayClusterName: "test-raycluster",
			wantErr:        rayClusterGetErr,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)

			if tc.registerRayType {
				_ = rayv1.AddToScheme(scheme)
			}

			builder := fake.NewClientBuilder().
				WithScheme(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*rayv1.RayCluster); ok && errors.Is(tc.wantErr, rayClusterGetErr) {
							return rayClusterGetErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})

			var jobObject client.Object
			if tc.createRayCluster {
				rayCluster := testingrayutil.MakeCluster("test-raycluster", "default").Obj()
				if tc.standalone {
					rayCluster.SetAnnotations(tc.annotations)
					jobObject = rayCluster
				}
				builder = builder.WithObjects(rayCluster)
			}

			c := builder.Build()

			if jobObject == nil {
				obj := &metav1.ObjectMeta{
					Name:        "test-object",
					Namespace:   "default",
					Annotations: tc.annotations,
				}
				// Use a corev1.ConfigMap as a simple client.Object wrapper.
				jobObject = &corev1.ConfigMap{ObjectMeta: *obj}
			}

			got, err := GetWorkloadslicingRayClusterCustomAnnotations(t.Context(), c, jobObject, tc.rayClusterName)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("GetWorkloadslicingCustomAnnotations() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantAnnotation, got); diff != "" {
				t.Errorf("GetWorkloadslicingCustomAnnotations() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
