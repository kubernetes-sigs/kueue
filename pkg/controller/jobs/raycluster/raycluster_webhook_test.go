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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingrayutil "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestValidateDefault(t *testing.T) {
	testcases := map[string]struct {
		oldJob                       *rayv1.RayCluster
		newJob                       *rayv1.RayCluster
		manageAll                    bool
		defaultLqExist               bool
		managedJobsNamespaceSelector labels.Selector
	}{
		"unmanaged": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(false).
				Obj(),
		},
		"managed - by config": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(true).
				Obj(),
			manageAll: true,
		},
		"managed - by queue": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(true).
				Obj(),
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			oldJob:         testingrayutil.MakeCluster("test-job", "default").Obj(),
			newJob: testingrayutil.MakeCluster("test-job", "default").
				Queue("default").
				Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			oldJob:         testingrayutil.MakeCluster("test-job", "").Queue("test-queue").Obj(),
			newJob: testingrayutil.MakeCluster("test-job", "").
				Queue("test-queue").
				Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			oldJob:         testingrayutil.MakeCluster("test-job", "").Obj(),
			newJob: testingrayutil.MakeCluster("test-job", "").
				Obj(),
		},
		"managed elastic cluster adds ElasticJobSchedulingGate": {
			oldJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
		},
		"unmanaged elastic cluster does not add ElasticJobSchedulingGate": {
			oldJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
		"elastic cluster without queue when manageAll is true adds ElasticJobSchedulingGate": {
			manageAll: true,
			oldJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
		},
		"elastic cluster in excluded namespace does not add ElasticJobSchedulingGate": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"kueue-managed": "true"}),
			oldJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("elastic-cluster", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder()
			if tc.managedJobsNamespaceSelector != nil {
				builder = builder.WithObjects(utiltesting.MakeNamespace("ns"))
			}
			cli := builder.Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}

			wh := &RayClusterWebhook{
				client:                       cli,
				manageJobsWithoutQueueName:   tc.manageAll,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
				queues:                       queueManager,
				cache:                        cqCache,
			}
			result := tc.oldJob.DeepCopy()
			if err := wh.Default(ctx, result); err != nil {
				t.Errorf("unexpected Default() error: %s", err)
			}
			if diff := cmp.Diff(tc.newJob, result); diff != "" {
				t.Errorf("Default() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	bigWorkerGroup := testingrayutil.MakeWorkerGroups(jobframework.MaxPodSets)

	testcases := map[string]struct {
		job                          *rayv1.RayCluster
		manageAll                    bool
		managedJobsNamespaceSelector labels.Selector
		wantErr                      error
		featureGates                 map[featuregate.Feature]bool
	}{
		"invalid unmanaged": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeCluster("job", "ns").
				Obj(),
			wantErr: nil,
		},
		"invalid managed - has auto scaler": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				WithEnableAutoscaling(new(true)).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "enableInTreeAutoscaling"),
					new(true),
					fmt.Sprintf("a kueue-managed job can use autoscaling only as an elastic job: "+
						"enable the ElasticJobsViaWorkloadSlices feature gate and set the %q: %q annotation",
						workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue),
				),
			}.ToAggregate(),
		},
		"invalid managed - head pod has no containers": {
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{}).
				Obj(),
			wantErr: field.ErrorList{
				field.Required(
					field.NewPath("spec", "headGroupSpec", "template", "spec", "containers"),
					"must have at least one container",
				),
			}.ToAggregate(),
		},
		"invalid MultiKueue elastic autoscaling when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ManagedBy(kueue.MultiKueueControllerName).
				WithEnableAutoscaling(new(true)).
				FirstWorkerGroupReplicas(1, 1, 5).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(
					field.NewPath("spec", "enableInTreeAutoscaling"),
					fmt.Sprintf("in-tree autoscaling for a MultiKueue-managed elastic job requires enabling the %s feature gate", features.MultiKueueRayInTreeAutoscaling),
				),
			}.ToAggregate(),
		},
		"valid MultiKueue elastic autoscaling when feature gate is enabled": {
			// The autoscaler runs on the worker and its resizes are written back
			// to the manager, so a range (minReplicas < maxReplicas) is allowed.
			featureGates: map[featuregate.Feature]bool{features.MultiKueueRayInTreeAutoscaling: true, features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ManagedBy(kueue.MultiKueueControllerName).
				WithEnableAutoscaling(new(true)).
				FirstWorkerGroupReplicas(1, 1, 5).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			wantErr: nil,
		},
		"valid managed - elastic MultiKueue job without auto scaler": {
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ManagedBy(kueue.MultiKueueControllerName).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			wantErr: nil,
		},
		"invalid managed - too many worker groups": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				WithWorkerGroups(bigWorkerGroup...).
				Obj(),
			wantErr: field.ErrorList{
				field.TooMany(field.NewPath("spec", "workerGroupSpecs"), jobframework.MaxPodSets+1, jobframework.MaxPodSets),
			}.ToAggregate(),
		},
		"worker group uses head name": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				WithWorkerGroups(rayv1.WorkerGroupSpec{
					GroupName: headGroupPodSetName,
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(field.NewPath("spec", "workerGroupSpecs").Index(0).Child("groupName"), fmt.Sprintf("%q is reserved for the head group", headGroupPodSetName)),
			}.ToAggregate(),
		},
		"elastic job with required or preferred topology is rejected with ElasticJobsViaWorkloadSlicesWithTAS": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				NodeAnnotation(rayv1.HeadNode, kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				NodeAnnotation(rayv1.WorkerNode, kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(headGroupMetaPath.Child("annotations", kueue.PodSetRequiredTopologyAnnotation),
					"required topology is not supported with elastic jobs"),
				field.Forbidden(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations", kueue.PodSetPreferredTopologyAnnotation),
					"preferred topology is not supported with elastic jobs"),
			}.ToAggregate(),
		},
		"elastic job with unconstrained topology is accepted with ElasticJobsViaWorkloadSlicesWithTAS": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				NodeAnnotation(rayv1.WorkerNode, kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Obj(),
		},
		"elastic job with required topology is accepted without ElasticJobsViaWorkloadSlicesWithTAS": {
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				NodeAnnotation(rayv1.WorkerNode, kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
		},
		"valid topology request": {
			job: testingrayutil.MakeCluster("raycluster", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "wg2",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
					rayv1.WorkerGroupSpec{GroupName: "wg3"},
				).
				Obj(),
		},
		"invalid topology request": {
			job: testingrayutil.MakeCluster("raycluster", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								kueue.PodSetRequiredTopologyAnnotation:  "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
									kueue.PodSetRequiredTopologyAnnotation:  "cloud.com/block",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
						`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`),
				field.Invalid(
					field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
						`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`),
			}.ToAggregate(),
		},
		"invalid slice topology request - slice size larger than number of podsets": {
			job: testingrayutil.MakeCluster("raycluster", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetRequiredTopologyAnnotation:      "cloud.com/block",
								kueue.PodSetSliceRequiredTopologyAnnotation: "cloud.com/block",
								kueue.PodSetSliceSizeAnnotation:             "2",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation:      "cloud.com/block",
									kueue.PodSetSliceRequiredTopologyAnnotation: "cloud.com/block",
									kueue.PodSetSliceSizeAnnotation:             "10",
								},
							},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "wg2",
						Replicas:  new(int32(10)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetRequiredTopologyAnnotation:      "cloud.com/block",
									kueue.PodSetSliceRequiredTopologyAnnotation: "cloud.com/block",
									kueue.PodSetSliceSizeAnnotation:             "20",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec.headGroupSpec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "2", "must not be greater than pod set count 1"),
				field.Invalid(field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "10", "must not be greater than pod set count 5"),
				field.Invalid(field.NewPath("spec.workerGroupSpecs[1].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "20", "must not be greater than pod set count 10"),
			}.ToAggregate(),
		},
		"valid PodSet grouping request": {
			job: testingrayutil.MakeCluster("raycluster", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                  "groupname",
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "groupname",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
				).
				Obj(),
		},
		"invalid PodSet grouping request - groups of size other than 2": {
			job: testingrayutil.MakeCluster("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                  "1podset",
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "3podsets",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "wg2",
						Replicas:  new(int32(10)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "3podsets",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "wg3",
						Replicas:  new(int32(10)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "3podsets",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec.headGroupSpec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "1podset", "can only define groups of exactly 2 pod sets, got: 1 pod set(s)"),
				field.Invalid(field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
				field.Invalid(field.NewPath("spec.workerGroupSpecs[1].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
				field.Invalid(field.NewPath("spec.workerGroupSpecs[2].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - no leader in group": {
			job: testingrayutil.MakeCluster("rayjob", "ns").Queue("queue").
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "groupname",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
					rayv1.WorkerGroupSpec{
						GroupName: "wg2",
						Replicas:  new(int32(10)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "groupname",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "groupname", "can only define groups where at least one pod set has only 1 replica, got: 5 replica(s) and 10 replica(s) in the group"),
				field.Invalid(field.NewPath("spec.workerGroupSpecs[1].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "groupname", "can only define groups where at least one pod set has only 1 replica, got: 5 replica(s) and 10 replica(s) in the group"),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - required topology does not match": {
			job: testingrayutil.MakeCluster("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                  "groupname",
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "groupname",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/rack",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.workerGroupSpecs[0].template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.headGroupSpec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - preferred topology does not match": {
			job: testingrayutil.MakeCluster("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                   "groupname",
								kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                   "groupname",
									kueue.PodSetPreferredTopologyAnnotation: "cloud.com/rack",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.workerGroupSpecs[0].template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.headGroupSpec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - different topology annotations within group": {
			job: testingrayutil.MakeCluster("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                   "groupname",
								kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ray-head"}}},
					},
				}).
				WithWorkerGroups(
					rayv1.WorkerGroupSpec{
						GroupName: "wg1",
						Replicas:  new(int32(5)),
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									kueue.PodSetGroupName:                  "groupname",
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/rack",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.workerGroupSpecs[0].template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.headGroupSpec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"valid with prebuilt workload annotation, WorkloadIdentifierAnnotations enabled": {
			job: testingrayutil.MakeCluster("raycluster", "ns").
				Queue("queue").
				PrebuiltWorkloadAnnotation("wl1").
				Obj(),
		},
		"invalid partial preemption annotations": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				NodeAnnotation(rayv1.HeadNode, kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "1").
				NodeAnnotation(rayv1.WorkerNode, kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "-1").
				WithNumOfHosts("workers-group-0", 2).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "annotations").Key(kueueconstants.PartialPreemptionAnnotation), "true",
					fmt.Sprintf("partial preemption requires the elastic job annotation %s", kueueconstants.ElasticJobAnnotation)),
				field.Forbidden(headGroupMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation),
					"partial preemption is not supported for the head group"),
				field.Invalid(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations").Key(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation),
					"-1", "must be a non-negative integer"),
				field.Forbidden(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations").Key(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation),
					"partial preemption is not supported for worker groups with numOfHosts > 1"),
			}.ToAggregate(),
		},
		"elastic cluster in excluded namespace without ElasticJobSchedulingGate is accepted": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"kueue-managed": "true"}),
			job: testingrayutil.MakeCluster("elastic-cluster", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
		"partial preemption annotations are not validated with the PartialPreemption gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: false},
			job: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				NodeAnnotation(rayv1.HeadNode, kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "1").
				NodeAnnotation(rayv1.WorkerNode, kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "-1").
				WithNumOfHosts("workers-group-0", 2).
				Obj(),
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			builder := utiltesting.NewClientBuilder()
			if tc.managedJobsNamespaceSelector != nil {
				builder = builder.WithObjects(utiltesting.MakeNamespace("ns"))
			}
			wh := &RayClusterWebhook{
				client:                       builder.Build(),
				manageJobsWithoutQueueName:   tc.manageAll,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
			}
			ctx, _ := utiltesting.ContextWithLog(t)
			warns, result := wh.ValidateCreate(ctx, tc.job)
			if diff := cmp.Diff(tc.wantErr, result); diff != "" {
				t.Errorf("ValidateCreate() errors mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warns); diff != "" {
				t.Errorf("ValidateCreate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestDefaultChildRayClusterWithManagedAncestor(t *testing.T) {
	im := jobframework.NewIntegrationManager()
	if err := RegisterIntegration(im); err != nil {
		t.Fatalf("RegisterIntegration() failed: %v", err)
	}
	t.Cleanup(im.EnableIntegrationsForTest(t, FrameworkName))

	parentGVK := rayv1.GroupVersion.WithKind("RayCluster")

	testcases := map[string]struct {
		parent                       *rayv1.RayCluster
		child                        *rayv1.RayCluster
		manageAll                    bool
		managedJobsNamespaceSelector labels.Selector
		want                         *rayv1.RayCluster
	}{
		"child of managed elastic ancestor is gated when manageAll is true": {
			parent: testingrayutil.MakeCluster("parent-cluster", "ns").
				UID("parent-uid").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			child: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			manageAll: true,
			want: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
		},
		"child of managed elastic ancestor is gated when manageAll is false": {
			parent: testingrayutil.MakeCluster("parent-cluster", "ns").
				UID("parent-uid").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			child: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			manageAll: false,
			want: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
		},
		"child of managed elastic ancestor in excluded namespace is not gated": {
			parent: testingrayutil.MakeCluster("parent-cluster", "ns").
				UID("parent-uid").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			child: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			manageAll:                    true,
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"kueue-managed": "true"}),
			want: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
		"child of managed non-elastic ancestor is not gated": {
			parent: testingrayutil.MakeCluster("parent-cluster", "ns").
				UID("parent-uid").
				Queue("queue").
				Obj(),
			child: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			manageAll: true,
			want: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cli := utiltesting.NewClientBuilder(rayv1.AddToScheme).WithObjects(utiltesting.MakeNamespace("ns"), tc.parent).Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			wh := &RayClusterWebhook{
				integrationManager:           im,
				client:                       cli,
				manageJobsWithoutQueueName:   tc.manageAll,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
				queues:                       queueManager,
				cache:                        cqCache,
			}

			child := tc.child.DeepCopy()
			if err := wh.Default(ctx, child); err != nil {
				t.Fatalf("unexpected Default() error: %v", err)
			}
			if diff := cmp.Diff(tc.want, child); diff != "" {
				t.Errorf("Default() mismatch (-want +got):\n%s", diff)
			}
			if _, err := wh.ValidateCreate(ctx, child); err != nil {
				t.Errorf("unexpected ValidateCreate() error after Default(): %v", err)
			}
		})
	}
}

func TestValidateUpdateChildRayClusterWithManagedAncestor(t *testing.T) {
	im := jobframework.NewIntegrationManager()
	if err := RegisterIntegration(im); err != nil {
		t.Fatalf("RegisterIntegration() failed: %v", err)
	}
	t.Cleanup(im.EnableIntegrationsForTest(t, FrameworkName))

	parentGVK := rayv1.GroupVersion.WithKind("RayCluster")
	deletionTime := time.Now()

	testcases := map[string]struct {
		parent       *rayv1.RayCluster
		oldChild     *rayv1.RayCluster
		newChild     *rayv1.RayCluster
		manageAll    bool
		featureGates map[featuregate.Feature]bool
		wantErr      error
		wantErrIs    error
	}{
		"elastic child of non-elastic managed ancestor can add ungated worker group on update": {
			parent: testingrayutil.MakeCluster("parent-cluster", "ns").
				UID("parent-uid").
				Queue("queue").
				Obj(),
			oldChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithWorkerGroups(
					*testingrayutil.MakeWorkerGroup("workers-group-0", 1).Obj(),
					*testingrayutil.MakeWorkerGroup("new-worker-group", 1).Obj(),
				).
				Obj(),
			manageAll: true,
		},
		"elastic child of elastic managed ancestor rejects new ungated worker group on update": {
			parent: testingrayutil.MakeCluster("parent-cluster", "ns").
				UID("parent-uid").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			oldChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			newChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("parent-cluster", parentGVK, "parent-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				WithWorkerGroups(
					*testingrayutil.MakeWorkerGroup("workers-group-0", 1).SchedulingGate(kueue.ElasticJobSchedulingGate).Obj(),
					*testingrayutil.MakeWorkerGroup("new-worker-group", 1).Obj(),
				).
				Obj(),
			manageAll: true,
			wantErr: field.ErrorList{
				field.Invalid(
					workerGroupSpecsPath.Index(1).Child("template", "spec", "schedulingGates"),
					[]corev1.PodSchedulingGate(nil),
					"an elastic job must have the ElasticJobSchedulingGate",
				),
			}.ToAggregate(),
		},
		"deleting elastic child with missing owner allows finalizer removal": {
			oldChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("missing-parent", parentGVK, "missing-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				DeletionTimestamp(deletionTime).
				Finalizers("ray.io/test-finalizer").
				Obj(),
			newChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("missing-parent", parentGVK, "missing-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				DeletionTimestamp(deletionTime).
				Obj(),
			manageAll: true,
		},
		"deleting elastic child with missing owner fails when SkipAncestorCheckForDeletedWorkloads is disabled": {
			oldChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("missing-parent", parentGVK, "missing-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				DeletionTimestamp(deletionTime).
				Finalizers("ray.io/test-finalizer").
				Obj(),
			newChild: testingrayutil.MakeCluster("child-cluster", "ns").
				OwnerReferenceWithUID("missing-parent", parentGVK, "missing-uid").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				DeletionTimestamp(deletionTime).
				Obj(),
			manageAll:    true,
			featureGates: map[featuregate.Feature]bool{features.SkipAncestorCheckForDeletedWorkloads: false},
			wantErrIs:    jobframework.ErrWorkloadOwnerNotFound,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(rayv1.AddToScheme).WithObjects(utiltesting.MakeNamespace("ns"))
			if tc.parent != nil {
				builder = builder.WithObjects(tc.parent)
			}
			cli := builder.Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			wh := &RayClusterWebhook{
				integrationManager:         im,
				client:                     cli,
				manageJobsWithoutQueueName: tc.manageAll,
				queues:                     queueManager,
				cache:                      cqCache,
			}

			warns, err := wh.ValidateUpdate(ctx, tc.oldChild, tc.newChild)
			if tc.wantErrIs != nil {
				if !errors.Is(err, tc.wantErrIs) {
					t.Errorf("ValidateUpdate() error = %v, want %v", err, tc.wantErrIs)
				}
			} else if diff := cmp.Diff(tc.wantErr, err); diff != "" {
				t.Errorf("ValidateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warns); diff != "" {
				t.Errorf("ValidateUpdate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	testcases := map[string]struct {
		oldJob               *rayv1.RayCluster
		newJob               *rayv1.RayCluster
		manageAll            bool
		defaultLqExist       bool
		featureGates         map[featuregate.Feature]bool
		wantErr              error
		maxTimeoutOnWorkload *metav1.Duration
	}{
		"existing elastic job with required topology can be updated with ElasticJobsViaWorkloadSlicesWithTAS": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			oldJob: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				NodeAnnotation(rayv1.WorkerNode, kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				NodeAnnotation(rayv1.WorkerNode, kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				FirstWorkerGroupReplicas(2, 1, 5).
				Obj(),
		},
		"invalid unmanaged": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Obj(),
			wantErr: nil,
		},
		"queue name unchanged while unsuspended": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(false).
				Label("test-label", "test-value").
				Obj(),
			wantErr: nil,
		},
		"invalid managed - queue name should not change while unsuspended": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue2").
				Suspend(false).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), kueue.LocalQueueName("queue2"), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"managed - queue name can change while suspended": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(true).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue2").
				Suspend(true).
				Obj(),
			wantErr: nil,
		},
		"queue name removal is rejected when the job is unsuspended": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(false).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), kueue.LocalQueueName(""), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"queue name removal is rejected when the job is suspended in a namespace with a default queue": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue(string(constants.DefaultLocalQueueName)).
				Suspend(true).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(true).
				Obj(),
			defaultLqExist: true,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), "", "queue-name must not be empty in namespace with default queue"),
			}.ToAggregate(),
		},
		"queue name removal is allowed when the job is suspended in a namespace without a default queue": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				Suspend(true).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(true).
				Obj(),
			wantErr: nil,
		},
		"prebuilt workload name change is not validated when the job is unmanaged": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(false).
				PrebuiltWorkloadLabel("wl1").
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Suspend(false).
				PrebuiltWorkloadLabel("wl2").
				Obj(),
			wantErr: nil,
		},
		"priorityClassName is mutable": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				WorkloadPriorityClass("test-1").
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				WorkloadPriorityClass("test-2").
				Obj(),
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated on update": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			wantErr:              nil,
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected when the job gains a queue": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("metadata", "annotations").Key(constants.WaitForPodsReadyAnnotation),
					`{"timeoutSeconds":3600}`,
					"timeoutSeconds must be less than or equal to 60 seconds",
				),
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"changed wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected on update": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("metadata", "annotations").Key(constants.WaitForPodsReadyAnnotation),
					`{"timeoutSeconds":3600}`,
					"timeoutSeconds must be less than or equal to 60 seconds",
				),
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"legacy ungated elastic cluster allows metadata-only update": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Label("app", "demo").
				Obj(),
		},
		"removing ElasticJobSchedulingGate from elastic cluster on update is rejected": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					workerGroupSpecsPath.Index(0).Child("template", "spec", "schedulingGates"),
					[]corev1.PodSchedulingGate(nil),
					"an elastic job must have the ElasticJobSchedulingGate",
				),
				field.Invalid(
					headGroupSpecsPath.Child("template", "spec", "schedulingGates"),
					[]corev1.PodSchedulingGate(nil),
					"an elastic job must have the ElasticJobSchedulingGate",
				),
			}.ToAggregate(),
		},
		"removing ElasticJobSchedulingGate from elastic cluster on update is allowed when ElasticJobsViaWorkloadSlices is disabled": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"adding new ungated worker group to legacy elastic cluster on update is rejected": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithWorkerGroups(
					*testingrayutil.MakeWorkerGroup("workers-group-0", 1).Obj(),
					*testingrayutil.MakeWorkerGroup("new-worker-group", 1).Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					workerGroupSpecsPath.Index(1).Child("template", "spec", "schedulingGates"),
					[]corev1.PodSchedulingGate(nil),
					"an elastic job must have the ElasticJobSchedulingGate",
				),
			}.ToAggregate(),
		},
		"adding new ungated worker group to legacy elastic cluster on update is allowed when ElasticJobsViaWorkloadSlices is disabled": {
			oldJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingrayutil.MakeCluster("job", "ns").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithWorkerGroups(
					*testingrayutil.MakeWorkerGroup("workers-group-0", 1).Obj(),
					*testingrayutil.MakeWorkerGroup("new-worker-group", 1).Obj(),
				).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			cli := utiltesting.NewClientBuilder().Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue(
					string(constants.DefaultLocalQueueName), "ns").ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("Failed to add the default LocalQueue: %v", err)
				}
			}
			wh := &RayClusterWebhook{
				maxTimeoutOnWorkload:       tc.maxTimeoutOnWorkload,
				manageJobsWithoutQueueName: tc.manageAll,
				queues:                     queueManager,
				cache:                      cqCache,
			}
			warnings, result := wh.ValidateUpdate(ctx, tc.oldJob, tc.newJob)
			if diff := cmp.Diff(tc.wantErr, result); diff != "" {
				t.Errorf("ValidateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warnings); diff != "" {
				t.Errorf("ValidateUpdate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
