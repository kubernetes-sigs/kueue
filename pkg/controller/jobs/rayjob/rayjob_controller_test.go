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

package rayjob

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayutil "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestPodSets(t *testing.T) {
	testCases := map[string]struct {
		rayJob       *RayJob
		wantPodSets  func(rayJob *RayJob) []kueue.PodSet
		featureGates map[featuregate.Feature]bool
	}{
		"no annotations": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "group2",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("group1", 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("group2", 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with gcs fault tolerance": {
			rayJob: func() *RayJob {
				job := testingrayutil.MakeJob("rayjob", "ns").
					WithHeadGroupSpec(
						rayv1.HeadGroupSpec{
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
							},
						},
					).
					WithWorkerGroups(
						rayv1.WorkerGroupSpec{
							GroupName: "group1",
							Replicas:  new(int32(1)),
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
							},
						},
					).
					Obj()
				job.Spec.RayClusterSpec.GcsFaultToleranceOptions = &rayv1.GcsFaultToleranceOptions{RedisAddress: "redis:6379"}
				return (*RayJob)(job)
			}(),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(corev1.PodSpec{
							Containers: []corev1.Container{{
								Name: "head_c",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("200m"),
										corev1.ResourceMemory: resource.MustParse("256Mi"),
									},
								},
							}},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("group1", 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with required topology annotation": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "group2",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations).
						RequiredTopologyRequest("cloud.com/block").
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations).
						RequiredTopologyRequest("cloud.com/block").
						SubGroupCount(new(int32(1))).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].GroupName), 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
						SubGroupCount(new(int32(3))).
						Obj(),
				}
			},
		},
		"with preferred topology annotation": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "group2",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations).
						PreferredTopologyRequest("cloud.com/block").
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						SubGroupCount(new(int32(1))).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].GroupName), 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Annotations).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
						SubGroupCount(new(int32(3))).
						Obj(),
				}
			},
		},
		"with multi-host and multi-replica worker group": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName:  "group1",
						Replicas:   new(int32(2)),
						NumOfHosts: 4,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations).
						RequiredTopologyRequest("cloud.com/block").
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 8).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations).
						RequiredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(rayutils.RayHostIndexKey)).
						SubGroupIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
						SubGroupCount(new(int32(2))).
						Obj(),
				}
			},
		},
		"with multi-host and single-replica worker group": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName:  "group1",
						Replicas:   new(int32(1)),
						NumOfHosts: 4,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 4).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations).
						RequiredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(rayutils.RayHostIndexKey)).
						SubGroupCount(new(int32(1))).
						Obj(),
				}
			},
		},
		"without required and preferred topology annotation if TAS is disabled": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "group2",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].GroupName), 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Annotations).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with submitter topology annotation not specified": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/rack",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations).
						RequiredTopologyRequest("cloud.com/rack").
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
						SubGroupCount(new(int32(3))).
						Obj(),
					*utiltestingapi.MakePodSet("submitter", 1).
						PodSpec(*getSubmitterTemplate(rayJob).Spec.DeepCopy()).
						Obj(),
				}
			},
		},
		"with submitter topology annotation specified": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/rack",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								},
							},
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
				).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "submitter_c",
							},
						},
						RestartPolicy: corev1.RestartPolicyNever,
					},
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					},
				}).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations).
						RequiredTopologyRequest("cloud.com/rack").
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Annotations(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(rayutils.RayWorkerReplicaIndexKey)).
						SubGroupCount(new(int32(3))).
						Obj(),
					*utiltestingapi.MakePodSet("submitter", 1).
						PodSpec(*rayJob.Spec.SubmitterPodTemplate.Spec.DeepCopy()).
						Annotations(rayJob.Spec.SubmitterPodTemplate.Annotations).
						RequiredTopologyRequest("cloud.com/block").
						Obj(),
				}
			},
		},
		"with NumOfHosts > 1": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName:  "group1",
						Replicas:   new(int32(1)),
						NumOfHosts: 4,
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName:  "group2",
						Replicas:   new(int32(3)),
						NumOfHosts: 4,
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].GroupName), 4).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].GroupName), 12).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with default job submitter": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "group2",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("group1", 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("group2", 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("submitter", 1).
						PodSpec(getSubmitterTemplate(rayJob).Spec).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with submitter job pod template override": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "group2",
						Replicas:  new(int32(3)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group2_c"}}},
						},
					},
				).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "ray-job-submitter",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("50m"),
										corev1.ResourceMemory: resource.MustParse("100Mi"),
									},
								},
							},
						},
						RestartPolicy: corev1.RestartPolicyNever,
					},
				}).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("group1", 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("group2", 3).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[1].Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet("submitter", 1).
						PodSpec(corev1.PodSpec{
							RestartPolicy: corev1.RestartPolicyNever,
							Containers: []corev1.Container{
								*utiltesting.MakeContainer().
									Name("ray-job-submitter").
									WithResourceReq(corev1.ResourceCPU, "50m").
									WithResourceReq(corev1.ResourceMemory, "100Mi").
									Obj(),
							},
						}).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with sidecar submission mode accounts for the injected submitter on the head podSet": {
			rayJob: (*RayJob)(testingrayutil.MakeJob("rayjob", "ns").
				WithSubmissionMode(rayv1.SidecarMode).
				WithHeadGroupSpec(
					rayv1.HeadGroupSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
						},
					},
				).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "group1",
						Replicas:  new(int32(1)),
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "group1_c"}}},
						},
					},
				).
				Obj()),
			wantPodSets: func(rayJob *RayJob) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(headGroupPodSetName, 1).
						PodSpec(corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "head_c"},
								{
									Name: "ray-job-submitter",
									Resources: corev1.ResourceRequirements{
										Limits: corev1.ResourceList{
											corev1.ResourceCPU:    resource.MustParse("1"),
											corev1.ResourceMemory: resource.MustParse("1Gi"),
										},
										Requests: corev1.ResourceList{
											corev1.ResourceCPU:    resource.MustParse("500m"),
											corev1.ResourceMemory: resource.MustParse("200Mi"),
										},
									},
								},
							},
						}).
						Obj(),
					*utiltestingapi.MakePodSet("group1", 1).
						PodSpec(*rayJob.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			gotPodSets, err := tc.rayJob.PodSets(ctx, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantPodSets(tc.rayJob), gotPodSets); diff != "" {
				t.Errorf("pod sets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNodeSelectors(t *testing.T) {
	baseJob := testingrayutil.MakeJob("job", "ns").
		WithHeadGroupSpec(rayv1.HeadGroupSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{},
				},
			},
		}).
		WithWorkerGroups(rayv1.WorkerGroupSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{
						"key-wg1": "value-wg1",
					},
				},
			},
		}, rayv1.WorkerGroupSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{
						"key-wg2": "value-wg2",
					},
				},
			},
		}).
		Obj()

	cases := map[string]struct {
		job          *rayv1.RayJob
		runInfo      []podset.PodSetInfo
		restoreInfo  []podset.PodSetInfo
		wantRunError error
		wantAfterRun *rayv1.RayJob
		wantFinal    *rayv1.RayJob
	}{
		"valid configuration": {
			job: baseJob.DeepCopy(),
			runInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{
						"newKey": "newValue",
					},
				},
				{
					NodeSelector: map[string]string{
						"key-wg1": "value-wg1",
					},
				},
				{
					NodeSelector: map[string]string{
						// don't add anything
					},
				},
			},
			restoreInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{
						// clean it all
					},
				},
				{
					NodeSelector: map[string]string{
						"key-wg1": "value-wg1",
					},
				},
				{
					NodeSelector: map[string]string{
						"key-wg2": "value-wg2",
					},
				},
			},
			wantAfterRun: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							NodeSelector: map[string]string{
								"newKey": "newValue",
							},
						},
					},
				}).
				WithWorkerGroups(rayv1.WorkerGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							NodeSelector: map[string]string{
								"key-wg1": "value-wg1",
							},
						},
					},
				}, rayv1.WorkerGroupSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							NodeSelector: map[string]string{
								"key-wg2": "value-wg2",
							},
						},
					},
				}).
				Obj(),

			wantFinal: baseJob.DeepCopy(),
		},
		"K8sJobMode with nil SubmitterPodTemplate persists admission constraints": {
			job: func() *rayv1.RayJob {
				j := testingrayutil.MakeJob("job", "ns").
					WithSubmissionMode(rayv1.K8sJobMode).
					Obj()
				j.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.NodeSelector = map[string]string{}
				j.Spec.RayClusterSpec.WorkerGroupSpecs = baseJob.Spec.RayClusterSpec.WorkerGroupSpecs
				return j
			}(),
			runInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{
						"newKey": "newValue",
					},
				},
				{
					NodeSelector: map[string]string{
						"key-wg1": "value-wg1",
					},
				},
				{
					NodeSelector: map[string]string{},
				},
				{
					NodeSelector: map[string]string{
						"submitter-key": "submitter-value",
					},
				},
			},
			restoreInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{},
				},
				{
					NodeSelector: map[string]string{
						"key-wg1": "value-wg1",
					},
				},
				{
					NodeSelector: map[string]string{
						"key-wg2": "value-wg2",
					},
				},
				{
					NodeSelector: map[string]string{},
				},
			},
			wantAfterRun: func() *rayv1.RayJob {
				j := testingrayutil.MakeJob("job", "ns").
					Suspend(false).
					WithSubmissionMode(rayv1.K8sJobMode).
					Obj()
				headImage := j.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.Containers[0].Image
				j.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.NodeSelector = map[string]string{
					"newKey": "newValue",
				}
				j.Spec.RayClusterSpec.WorkerGroupSpecs = []rayv1.WorkerGroupSpec{
					{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								NodeSelector: map[string]string{
									"key-wg1": "value-wg1",
								},
							},
						},
					},
					{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								NodeSelector: map[string]string{
									"key-wg2": "value-wg2",
								},
							},
						},
					},
				}
				j.Spec.SubmitterPodTemplate = &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "ray-job-submitter",
								Image: headImage,
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("1"),
										corev1.ResourceMemory: resource.MustParse("1Gi"),
									},
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("500m"),
										corev1.ResourceMemory: resource.MustParse("200Mi"),
									},
								},
							},
						},
						RestartPolicy: corev1.RestartPolicyNever,
						NodeSelector: map[string]string{
							"submitter-key": "submitter-value",
						},
					},
				}
				return j
			}(),
			wantFinal: func() *rayv1.RayJob {
				j := testingrayutil.MakeJob("job", "ns").
					WithSubmissionMode(rayv1.K8sJobMode).
					Obj()
				headImage := j.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.Containers[0].Image
				j.Spec.RayClusterSpec.HeadGroupSpec.Template.Spec.NodeSelector = map[string]string{}
				j.Spec.RayClusterSpec.WorkerGroupSpecs = baseJob.Spec.RayClusterSpec.WorkerGroupSpecs
				j.Spec.SubmitterPodTemplate = &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "ray-job-submitter",
								Image: headImage,
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("1"),
										corev1.ResourceMemory: resource.MustParse("1Gi"),
									},
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("500m"),
										corev1.ResourceMemory: resource.MustParse("200Mi"),
									},
								},
							},
						},
						RestartPolicy: corev1.RestartPolicyNever,
						NodeSelector:  map[string]string{},
					},
				}
				return j
			}(),
		},
		"invalid runInfo": {
			job: baseJob.DeepCopy(),
			runInfo: []podset.PodSetInfo{
				{
					NodeSelector: map[string]string{
						"newKey": "newValue",
					},
				},
				{
					NodeSelector: map[string]string{
						"key-wg1": "updated-value-wg1",
					},
				},
			},
			wantRunError: podset.ErrInvalidPodsetInfo,
			wantAfterRun: baseJob.DeepCopy(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			genJob := (*RayJob)(tc.job)
			gotRunError := genJob.RunWithPodSetsInfo(ctx, nil, tc.runInfo)

			if diff := cmp.Diff(tc.wantRunError, gotRunError, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected run error (-want/+got): %s", diff)
			}
			if diff := cmp.Diff(tc.wantAfterRun, tc.job); diff != "" {
				t.Errorf("Unexpected job after run (-want/+got): %s", diff)
			}

			if tc.wantRunError == nil {
				genJob.Suspend()
				genJob.RestorePodSetsInfo(t.Context(), tc.restoreInfo)
				if diff := cmp.Diff(tc.wantFinal, tc.job); diff != "" {
					t.Errorf("Unexpected job after restore (-want/+got): %s", diff)
				}
			}
		})
	}
}

func TestRestorePodSetsInfo(t *testing.T) {
	// head + 2 worker groups => ExpectedPodSetsCount is 3; with K8sJobMode a
	// submitter pod set is appended, so the expected length becomes 4.
	baseJob := testingrayutil.MakeJob("rayjob", "ns").
		WithHeadGroupSpec(rayv1.HeadGroupSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head", Image: "ray:latest"}}},
		}}).
		WithWorkerGroups(
			rayv1.WorkerGroupSpec{GroupName: "group1", Template: corev1.PodTemplateSpec{}},
			rayv1.WorkerGroupSpec{GroupName: "group2", Template: corev1.PodTemplateSpec{}},
		)

	testCases := map[string]struct {
		job         *rayv1.RayJob
		podSetsInfo []podset.PodSetInfo
		wantChanged bool
	}{
		"fewer podSetsInfo than expected skips restore but clears runtime annotations": {
			job: baseJob.Clone().
				Annotation(raycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"group1","count":2}]`).
				Annotation(raycluster.RayClusterGenerationAnnotation, "worker-2").
				Obj(),
			podSetsInfo: []podset.PodSetInfo{{}, {}},
			wantChanged: true,
		},
		"more podSetsInfo than expected is a no-op": {
			job:         baseJob.Clone().Obj(),
			podSetsInfo: []podset.PodSetInfo{{}, {}, {}, {}},
			wantChanged: false,
		},
		"matching length without submitter restores pod sets": {
			job: baseJob.Clone().Obj(),
			podSetsInfo: []podset.PodSetInfo{
				{NodeSelector: map[string]string{"restored": "true"}},
				{NodeSelector: map[string]string{"restored": "true"}},
				{NodeSelector: map[string]string{"restored": "true"}},
			},
			wantChanged: true,
		},
		"K8sJobMode with a missing submitter pod set is a no-op": {
			job:         baseJob.Clone().WithSubmissionMode(rayv1.K8sJobMode).Obj(),
			podSetsInfo: []podset.PodSetInfo{{}, {}, {}},
			wantChanged: false,
		},
		"K8sJobMode with matching length restores pod sets including the submitter": {
			job: baseJob.Clone().WithSubmissionMode(rayv1.K8sJobMode).Obj(),
			podSetsInfo: []podset.PodSetInfo{
				{NodeSelector: map[string]string{"restored": "true"}},
				{NodeSelector: map[string]string{"restored": "true"}},
				{NodeSelector: map[string]string{"restored": "true"}},
				{NodeSelector: map[string]string{"restored": "true"}},
			},
			wantChanged: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			genJob := (*RayJob)(tc.job)
			if gotChanged := genJob.RestorePodSetsInfo(t.Context(), tc.podSetsInfo); gotChanged != tc.wantChanged {
				t.Errorf("RestorePodSetsInfo() = %v, want %v", gotChanged, tc.wantChanged)
			}
			for _, key := range []string{raycluster.RayClusterPodsetReplicaSizesAnnotation, raycluster.RayClusterGenerationAnnotation} {
				if _, found := tc.job.Annotations[key]; found {
					t.Errorf("RestorePodSetsInfo() did not clear annotation %q", key)
				}
			}
		})
	}
}

func Test_RayJobFinished(t *testing.T) {
	now := time.Now()
	testCases := map[string]struct {
		status                  rayv1.RayJobStatus
		ttlSecondsAfterFinished int32
		enableRetainQuota       bool
		expectedSuccess         bool
		expectedFinished        bool
	}{
		"jobStatus=Running, jobDeploymentStatus=Running": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusRunning,
				JobDeploymentStatus: rayv1.JobDeploymentStatusRunning,
			},
			expectedSuccess:  false,
			expectedFinished: false,
		},
		"jobStatus=Succeeded, jobDeploymentStatus=Complete": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusSucceeded,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
			},
			expectedSuccess:  true,
			expectedFinished: true,
		},
		"jobStatus=Failed, jobDeploymentStatus=Complete": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusFailed,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
			},
			expectedSuccess:  false,
			expectedFinished: true,
		},
		"jobStatus=Failed, jobDeploymentStatus=Failed": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusFailed,
				JobDeploymentStatus: rayv1.JobDeploymentStatusFailed,
			},
			expectedSuccess:  false,
			expectedFinished: true,
		},
		"jobStatus=Running, jobDeploymentStatus=Failed (when activeDeadlineSeconds is exceeded)": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusRunning,
				JobDeploymentStatus: rayv1.JobDeploymentStatusFailed,
			},
			expectedSuccess:  false,
			expectedFinished: true,
		},
		"completed job whose RayCluster is retained by the TTL": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusSucceeded,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
				EndTime:             new(metav1.NewTime(now.Add(-time.Minute))),
			},
			ttlSecondsAfterFinished: 600,
			enableRetainQuota:       true,
			expectedSuccess:         true,
			expectedFinished:        false,
		},
		"failed job whose RayCluster is retained by the TTL": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusFailed,
				JobDeploymentStatus: rayv1.JobDeploymentStatusFailed,
				EndTime:             new(metav1.NewTime(now.Add(-time.Minute))),
			},
			ttlSecondsAfterFinished: 600,
			enableRetainQuota:       true,
			expectedSuccess:         false,
			expectedFinished:        false,
		},
		"completed job past the clock skew cutoff, before the shutdown deadline": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusSucceeded,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
				EndTime:             new(metav1.NewTime(now.Add(-590 * time.Second))),
			},
			ttlSecondsAfterFinished: 600,
			enableRetainQuota:       true,
			expectedSuccess:         true,
			expectedFinished:        true,
		},
		"completed job past the shutdown deadline": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusSucceeded,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
				EndTime:             new(metav1.NewTime(now.Add(-time.Hour))),
			},
			ttlSecondsAfterFinished: 600,
			enableRetainQuota:       true,
			expectedSuccess:         true,
			expectedFinished:        true,
		},
		"completed job without TTL": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusSucceeded,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
				EndTime:             new(metav1.NewTime(now.Add(-time.Minute))),
			},
			enableRetainQuota: true,
			expectedSuccess:   true,
			expectedFinished:  true,
		},
		"completed job whose RayCluster is retained by the TTL, feature gate disabled": {
			status: rayv1.RayJobStatus{
				JobStatus:           rayv1.JobStatusSucceeded,
				JobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
				EndTime:             new(metav1.NewTime(now.Add(-time.Minute))),
			},
			ttlSecondsAfterFinished: 600,
			expectedSuccess:         true,
			expectedFinished:        true,
		},
	}

	for name, testcase := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RayJobRetainQuotaUntilClusterShutdown, testcase.enableRetainQuota)
			ctx, _ := utiltesting.ContextWithLog(t)
			rayJob := testingrayutil.MakeJob("job", "ns").TTLSecondsAfterFinished(testcase.ttlSecondsAfterFinished).Obj()
			rayJob.Status = testcase.status

			_, success, finished := ((*RayJob)(rayJob)).Finished(ctx)
			if success != testcase.expectedSuccess {
				t.Logf("actual success: %v", success)
				t.Logf("expected success: %v", testcase.expectedSuccess)
				t.Error("unexpected result for 'success'")
			}

			if finished != testcase.expectedFinished {
				t.Logf("actual finished: %v", finished)
				t.Logf("expected finished: %v", testcase.expectedFinished)
				t.Error("unexpected result for 'finished'")
			}
		})
	}
}

func Test_RayJobIsOnHold(t *testing.T) {
	testCases := map[string]struct {
		jobDeploymentStatus rayv1.JobDeploymentStatus
		expectedOnHold      bool
	}{
		"jobDeploymentStatus=Running": {
			jobDeploymentStatus: rayv1.JobDeploymentStatusRunning,
			expectedOnHold:      false,
		},
		"jobDeploymentStatus=Complete": {
			jobDeploymentStatus: rayv1.JobDeploymentStatusComplete,
			expectedOnHold:      false,
		},
		"jobDeploymentStatus=Failed": {
			jobDeploymentStatus: rayv1.JobDeploymentStatusFailed,
			expectedOnHold:      false,
		},
		"jobDeploymentStatus=ValidationFailed": {
			jobDeploymentStatus: rayv1.JobDeploymentStatusValidationFailed,
			expectedOnHold:      true,
		},
	}

	for name, testcase := range testCases {
		t.Run(name, func(t *testing.T) {
			rayJob := testingrayutil.MakeJob("job", "ns").Obj()
			rayJob.Status.JobDeploymentStatus = testcase.jobDeploymentStatus

			onHold := ((*RayJob)(rayJob)).IsOnHold()

			if onHold != testcase.expectedOnHold {
				t.Logf("actual onHold: %v", onHold)
				t.Logf("expected onHold: %v", testcase.expectedOnHold)
				t.Error("unexpected result for 'onHold'")
			}
		})
	}
}

func TestGetCustomAnnotations(t *testing.T) {
	headSpec := rayv1.HeadGroupSpec{
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head_c"}}},
		},
	}
	workerGroup := func(name string, replicas int32) rayv1.WorkerGroupSpec {
		return rayv1.WorkerGroupSpec{
			GroupName: name,
			Replicas:  new(replicas),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: name + "_c"}}},
			},
		}
	}

	testCases := map[string]struct {
		rayJob               *rayv1.RayJob
		rayCluster           *rayv1.RayCluster
		wantCustomAnnotation map[string]string
		wantGroupCount       int32
	}{
		"first call sets annotation with all podset counts": {
			rayJob: testingrayutil.MakeJob("rayjob", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithHeadGroupSpec(headSpec).
				WithWorkerGroups(workerGroup("group1", 1)).
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayCluster: testingraycluster.MakeCluster("test-cluster", "ns").
				WithWorkerGroups(workerGroup("group1", 5)).
				Obj(),
			wantCustomAnnotation: map[string]string{
				raycluster.RayClusterGenerationAnnotation: "0",
			},
			wantGroupCount: 5,
		},
		"skip patch when annotation already matches": {
			rayJob: testingrayutil.MakeJob("rayjob", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithHeadGroupSpec(headSpec).
				WithWorkerGroups(workerGroup("group1", 1)).
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayCluster: testingraycluster.MakeCluster("test-cluster", "ns").
				WithWorkerGroups(workerGroup("group1", 5)).
				Obj(),
			wantCustomAnnotation: map[string]string{
				raycluster.RayClusterGenerationAnnotation: "0",
			},
			wantGroupCount: 5,
		},
		"annotation updated after scale-down": {
			rayJob: testingrayutil.MakeJob("rayjob", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithHeadGroupSpec(headSpec).
				WithWorkerGroups(workerGroup("group1", 4)).
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayCluster: testingraycluster.MakeCluster("test-cluster", "ns").
				WithWorkerGroups(workerGroup("group1", 4)).
				Obj(),
			wantCustomAnnotation: map[string]string{
				raycluster.RayClusterGenerationAnnotation: "0",
			},
			wantGroupCount: 4,
		},
		"annotation updated when podset count differs from annotation length": {
			rayJob: testingrayutil.MakeJob("rayjob", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithHeadGroupSpec(headSpec).
				WithWorkerGroups(workerGroup("group1", 1)).
				WithEnableAutoscaling(new(true)).
				Obj(),
			rayCluster: testingraycluster.MakeCluster("test-cluster", "ns").
				WithWorkerGroups(workerGroup("group1", 5)).
				Obj(),
			wantCustomAnnotation: map[string]string{
				raycluster.RayClusterGenerationAnnotation: "0",
			},
			wantGroupCount: 5,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			tc.rayJob.Status.RayClusterName = tc.rayCluster.Name

			fakeClient := utiltesting.NewClientBuilder(rayv1.AddToScheme).
				WithObjects(tc.rayJob, tc.rayCluster).
				Build()

			job := (*RayJob)(tc.rayJob)
			podSets, err := job.PodSets(ctx, fakeClient)
			if err != nil {
				t.Fatalf("unexpected error from PodSets: %v", err)
			}

			// Verify the worker group count was updated
			for _, ps := range podSets {
				if ps.Name == "group1" {
					if ps.Count != tc.wantGroupCount {
						t.Errorf("group1 count = %d, want %d", ps.Count, tc.wantGroupCount)
					}
				}
			}

			// Verify GetCustomAnnotations returns the expected annotations
			gotAnnotations, err := job.GetCustomAnnotations(ctx, fakeClient)
			if err != nil {
				t.Fatalf("unexpected error from GetCustomAnnotations: %v", err)
			}

			if diff := cmp.Diff(tc.wantCustomAnnotation, gotAnnotations); diff != "" {
				t.Errorf("GetCustomAnnotations mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPodsReady(t *testing.T) {
	headReady := metav1.Condition{
		Type:               string(rayv1.HeadPodReady),
		Status:             metav1.ConditionTrue,
		Reason:             "HeadPodRunningAndReady",
		LastTransitionTime: metav1.Now(),
	}
	headNotReady := metav1.Condition{
		Type:               string(rayv1.HeadPodReady),
		Status:             metav1.ConditionFalse,
		Reason:             "ContainersNotReady",
		LastTransitionTime: metav1.Now(),
	}

	testCases := map[string]struct {
		gateEnabled    bool
		rayClusterSpec *rayv1.RayClusterSpec
		status         rayv1.RayClusterStatus
		want           bool
	}{
		"disabled: legacy state stays ready after a worker is lost": {
			gateEnabled: false,
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				Conditions:            []metav1.Condition{headReady},
				ReadyWorkerReplicas:   0,
				DesiredWorkerReplicas: 1,
			},
			want: true,
		},
		"enabled: head and all workers ready": {
			gateEnabled: true,
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				Conditions:            []metav1.Condition{headReady},
				ReadyWorkerReplicas:   1,
				DesiredWorkerReplicas: 1,
			},
			want: true,
		},
		"enabled: a desired worker is missing": {
			gateEnabled: true,
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				Conditions:            []metav1.Condition{headReady},
				ReadyWorkerReplicas:   0,
				DesiredWorkerReplicas: 1,
			},
			want: false,
		},
		"enabled: the head is not ready": {
			gateEnabled: true,
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				Conditions:            []metav1.Condition{headNotReady},
				ReadyWorkerReplicas:   1,
				DesiredWorkerReplicas: 1,
			},
			want: false,
		},
		"enabled: no workers are desired": {
			gateEnabled: true,
			status: rayv1.RayClusterStatus{
				State:      rayv1.Ready,
				Conditions: []metav1.Condition{headReady},
			},
			want: true,
		},
		"enabled: older KubeRay without the head condition falls back to state": {
			gateEnabled: true,
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				ReadyWorkerReplicas:   0,
				DesiredWorkerReplicas: 1,
			},
			want: true,
		},
		"enabled: older KubeRay without the head condition and not ready": {
			gateEnabled: true,
			status: rayv1.RayClusterStatus{
				State: rayv1.Failed,
			},
			want: false,
		},
		"enabled: autoscaling scale-up stays ready at the floor": {
			gateEnabled: true,
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
			},
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				Conditions:            []metav1.Condition{headReady},
				ReadyWorkerReplicas:   2,
				MinWorkerReplicas:     2,
				DesiredWorkerReplicas: 5,
			},
			want: true,
		},
		"enabled: autoscaling below the floor is not ready": {
			gateEnabled: true,
			rayClusterSpec: &rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
			},
			status: rayv1.RayClusterStatus{
				State:                 rayv1.Ready,
				Conditions:            []metav1.Condition{headReady},
				ReadyWorkerReplicas:   1,
				MinWorkerReplicas:     2,
				DesiredWorkerReplicas: 5,
			},
			want: false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RayJobPodsReadyFromConditions, tc.gateEnabled)
			job := &RayJob{
				Spec:   rayv1.RayJobSpec{RayClusterSpec: tc.rayClusterSpec},
				Status: rayv1.RayJobStatus{RayClusterStatus: tc.status},
			}
			if got := job.PodsReady(t.Context(), nil); got != tc.want {
				t.Errorf("PodsReady() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPodsReadyElastic(t *testing.T) {
	headReady := metav1.Condition{
		Type:               string(rayv1.HeadPodReady),
		Status:             metav1.ConditionTrue,
		Reason:             "HeadPodRunningAndReady",
		LastTransitionTime: metav1.Now(),
	}
	// Two worker groups, one with two hosts per replica, so the counts are in
	// pods: "small" is 3 replicas x 1 host and "multi" is 2 replicas x 2 hosts.
	rayClusterSpec := &rayv1.RayClusterSpec{
		EnableInTreeAutoscaling: new(true),
		WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
			{GroupName: "small", Replicas: new(int32(3)), NumOfHosts: 1},
			{GroupName: "multi", Replicas: new(int32(2)), NumOfHosts: 2},
		},
	}
	elastic := map[string]string{workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue}

	type granted struct {
		small, multi int32
		smallRetain  *int32
		admitted     bool
		missingMulti bool
	}
	makeWorkload := func(g granted) *kueue.Workload {
		podSets := []kueue.PodSet{
			*utiltestingapi.MakePodSet(headGroupPodSetName, 1).Obj(),
			*utiltestingapi.MakePodSet("small", int(g.small)).Obj(),
		}
		small := utiltestingapi.MakePodSetAssignment("small").Count(g.small)
		if g.smallRetain != nil {
			small = small.PartialPreemptionRetainedCount(*g.smallRetain)
		}
		assignments := []kueue.PodSetAssignment{
			utiltestingapi.MakePodSetAssignment(headGroupPodSetName).Count(1).Obj(),
			small.Obj(),
		}
		if !g.missingMulti {
			podSets = append(podSets, *utiltestingapi.MakePodSet("multi", int(g.multi)).Obj())
			assignments = append(assignments, utiltestingapi.MakePodSetAssignment("multi").Count(g.multi).Obj())
		}
		return utiltestingapi.MakeWorkload("wl", "ns").
			PodSets(podSets...).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(assignments...).Obj(), metav1.Now().Time).
			AdmittedAt(g.admitted, metav1.Now().Time).
			Obj()
	}

	// The autoscaler changes the RayCluster, not the RayJob spec.
	makeRayCluster := func(small, multi int32) *rayv1.RayCluster {
		return &rayv1.RayCluster{
			Name: "raycluster", Namespace: "ns",
			Spec: rayv1.RayClusterSpec{
				EnableInTreeAutoscaling: new(true),
				WorkerGroupSpecs: []rayv1.WorkerGroupSpec{
					{GroupName: "small", Replicas: new(small), NumOfHosts: 1},
					{GroupName: "multi", Replicas: new(multi), NumOfHosts: 2},
				},
			},
		}
	}

	testCases := map[string]struct {
		annotations       map[string]string
		noAutoscaling     bool
		rayCluster        *rayv1.RayCluster
		rayClusterErr     error
		partialPreemption bool
		workload          *kueue.Workload
		ready, desired    int32
		want              bool
	}{
		"admitted scale-up, all granted workers ready": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			ready:       7, desired: 7,
			want: true,
		},
		"a worker lost after an admitted scale-up is not ready": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			ready:       6, desired: 7,
			want: false,
		},
		"a pending scale-up slice does not raise the target": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			ready:       7, desired: 11,
			want: true,
		},
		"a scale-down the workload does not reflect yet": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			ready:       5, desired: 5,
			want: true,
		},
		"one group scales down while another waits to scale up": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			rayCluster:  makeRayCluster(1, 3),
			ready:       5, desired: 7,
			want: true,
		},
		"a worker lost while one group scales down and another waits to scale up": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			rayCluster:  makeRayCluster(1, 3),
			ready:       4, desired: 7,
			want: false,
		},
		"partial preemption lowers the target": {
			annotations:       elastic,
			partialPreemption: true,
			workload:          makeWorkload(granted{small: 3, multi: 4, smallRetain: new(int32(1)), admitted: true}),
			ready:             5, desired: 7,
			want: true,
		},
		"a retained count is ignored with partial preemption off": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, smallRetain: new(int32(1)), admitted: true}),
			ready:       5, desired: 7,
			want: false,
		},
		"partial preemption lowers the target without autoscaling": {
			annotations:       elastic,
			noAutoscaling:     true,
			partialPreemption: true,
			workload:          makeWorkload(granted{small: 3, multi: 4, smallRetain: new(int32(1)), admitted: true}),
			ready:             5, desired: 7,
			want: true,
		},
		"a retained worker lost without autoscaling": {
			annotations:       elastic,
			noAutoscaling:     true,
			partialPreemption: true,
			workload:          makeWorkload(granted{small: 3, multi: 4, smallRetain: new(int32(1)), admitted: true}),
			ready:             4, desired: 7,
			want: false,
		},
		"without autoscaling and without a workload all desired workers are needed": {
			annotations:   elastic,
			noAutoscaling: true,
			ready:         6, desired: 7,
			want: false,
		},
		"a lost worker is noticed when the RayCluster cannot be read": {
			annotations:   elastic,
			workload:      makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			rayCluster:    makeRayCluster(3, 2),
			rayClusterErr: errors.New("read failed"),
			ready:         6, desired: 7,
			want: false,
		},
		"all granted workers ready when the RayCluster cannot be read": {
			annotations:   elastic,
			workload:      makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			rayCluster:    makeRayCluster(3, 2),
			rayClusterErr: errors.New("read failed"),
			ready:         7, desired: 7,
			want: true,
		},
		"no workload: the floor is used": {
			annotations: elastic,
			ready:       2, desired: 7,
			want: true,
		},
		"workload not admitted: the floor is used": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, multi: 4, admitted: false}),
			ready:       2, desired: 7,
			want: true,
		},
		"not an elastic job: the floor is used": {
			workload: makeWorkload(granted{small: 3, multi: 4, admitted: true}),
			ready:    2, desired: 7,
			want: true,
		},
		"a worker group missing from the admission: the floor is used": {
			annotations: elastic,
			workload:    makeWorkload(granted{small: 3, missingMulti: true, admitted: true}),
			ready:       2, desired: 7,
			want: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RayJobPodsReadyFromConditions, true)
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, tc.partialPreemption)
			clientBuilder := utiltesting.NewClientBuilder(rayv1.AddToScheme)
			if tc.rayClusterErr != nil {
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tc.rayClusterErr
					},
				})
			}
			spec := rayClusterSpec.DeepCopy()
			spec.EnableInTreeAutoscaling = new(!tc.noAutoscaling)
			job := &RayJob{
				Name: "job", Namespace: "ns",
				Spec: rayv1.RayJobSpec{RayClusterSpec: spec},
				Status: rayv1.RayJobStatus{RayClusterStatus: rayv1.RayClusterStatus{
					State:                 rayv1.Ready,
					Conditions:            []metav1.Condition{headReady},
					ReadyWorkerReplicas:   tc.ready,
					MinWorkerReplicas:     2,
					DesiredWorkerReplicas: tc.desired,
				}},
			}
			job.SetAnnotations(tc.annotations)
			if tc.rayCluster != nil {
				clientBuilder = clientBuilder.WithObjects(tc.rayCluster)
				job.Status.RayClusterName = tc.rayCluster.Name
			}
			if got := job.PodsReady(t.Context(), clientBuilder.Build(), jobframework.WithWorkload(tc.workload)); got != tc.want {
				t.Errorf("PodsReady() = %v, want %v", got, tc.want)
			}
		})
	}
}
