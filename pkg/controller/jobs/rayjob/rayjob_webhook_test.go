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
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayutil "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestDefault(t *testing.T) {
	testcases := map[string]struct {
		oldJob         *rayv1.RayJob
		newJob         *rayv1.RayJob
		manageAll      bool
		defaultLqExist bool
	}{
		"unmanaged": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				Obj(),
		},
		"managed - by config": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Suspend(true).
				Obj(),
			manageAll: true,
		},
		"managed - by queue": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(false).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(true).
				Obj(),
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			oldJob:         testingrayutil.MakeJob("test-job", "default").Obj(),
			newJob: testingrayutil.MakeJob("test-job", "default").
				Queue("default").
				Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			oldJob:         testingrayutil.MakeJob("test-job", "").Queue("test-queue").Obj(),
			newJob: testingrayutil.MakeJob("test-job", "").
				Queue("test-queue").
				Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			oldJob:         testingrayutil.MakeJob("test-job", "").Obj(),
			newJob: testingrayutil.MakeJob("test-job", "").
				Obj(),
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder()
			cli := builder.Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %v", err)
				}
			}
			wh := &RayJobWebhook{
				client:                     cli,
				manageJobsWithoutQueueName: tc.manageAll,
				queues:                     queueManager,
				cache:                      cqCache,
			}
			result := tc.oldJob.DeepCopy()
			if err := wh.Default(ctx, result); err != nil {
				t.Errorf("unexpected Default() error: %v", err)
			}
			if diff := cmp.Diff(tc.newJob, result); diff != "" {
				t.Errorf("Default() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	bigWorkerGroup := testingraycluster.MakeWorkerGroups(jobframework.MaxPodSets)
	elasticJobWithRequiredTopology := testingrayutil.MakeJob("job", "ns").Queue("queue").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Obj()
	elasticJobWithRequiredTopology.Spec.RayClusterSpec.WorkerGroupSpecs[0].Template.Annotations = map[string]string{
		kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
	}
	elasticJobWithSubmitterRequiredTopology := testingrayutil.MakeJob("job", "ns").Queue("queue").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		WithSubmissionMode(rayv1.K8sJobMode).
		WithSubmitterPodTemplate(corev1.PodTemplateSpec{
			Annotations: map[string]string{
				kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
			},
		}).
		Obj()
	elasticJobWithSubmitterPreferredTopology := elasticJobWithSubmitterRequiredTopology.DeepCopy()
	elasticJobWithSubmitterPreferredTopology.Spec.SubmitterPodTemplate.Annotations = map[string]string{
		kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
	}

	testcases := map[string]struct {
		job          *rayv1.RayJob
		manageAll    bool
		wantErr      error
		featureGates map[featuregate.Feature]bool
	}{
		"invalid unmanaged": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(false).
				Obj(),
			wantErr: nil,
		},

		"invalid managed - no cluster selector and no RayClusterSpec": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				RayClusterSpec(nil).
				Obj(),
			wantErr: field.ErrorList{
				field.Required(field.NewPath("spec", "rayClusterSpec"), "rayClusterSpec is required for Kueue-managed jobs that don't use clusterSelector"),
			}.ToAggregate(),
		},
		"invalid managed - head pod has no containers": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithHeadGroupSpec(rayv1.HeadGroupSpec{}).
				Obj(),
			wantErr: field.ErrorList{
				field.Required(field.NewPath("spec", "rayClusterSpec", "headGroupSpec", "template", "spec", "containers"), "must have at least one container"),
			}.ToAggregate(),
		},
		"invalid unmanaged - local queue default": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(false).
				Obj(),
			wantErr: nil,
		},
		"invalid managed - by config": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(false).
				Obj(),
			manageAll: true,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "shutdownAfterJobFinishes"), false, "a kueue managed job should delete the cluster after finishing"),
			}.ToAggregate(),
		},
		"invalid managed - by queue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				ShutdownAfterJobFinishes(false).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "shutdownAfterJobFinishes"), false, "a kueue managed job should delete the cluster after finishing"),
			}.ToAggregate(),
		},
		"invalid managed - has cluster selector and RayClusterSpec": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				ClusterSelector(map[string]string{
					"k1": "v1",
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "clusterSelector"), map[string]string{"k1": "v1"}, "a kueue managed job should not use an existing cluster"),
			}.ToAggregate(),
		},
		"invalid managed - has auto scaler": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithEnableAutoscaling(new(true)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: nil,
		},
		"invalid MultiKueue managed elastic job with autoscaling feature disabled": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithEnableAutoscaling(new(true)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.MultiKueueRayInTreeAutoscaling: false,
			},
			wantErr: field.ErrorList{
				field.Forbidden(
					field.NewPath("spec", "rayClusterSpec", "enableInTreeAutoscaling"),
					fmt.Sprintf("in-tree autoscaling for a MultiKueue-managed elastic job requires enabling the %s feature gate", features.MultiKueueRayInTreeAutoscaling),
				),
			}.ToAggregate(),
		},
		"valid MultiKueue managed elastic job with autoscaling feature enabled": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithEnableAutoscaling(new(true)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.MultiKueueRayInTreeAutoscaling: true,
			},
			wantErr: nil,
		},
		"invalid managed - too many worker groups": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithWorkerGroups(bigWorkerGroup...).
				Obj(),
			wantErr: field.ErrorList{
				field.TooMany(field.NewPath("spec", "rayClusterSpec", "workerGroupSpecs"), jobframework.MaxPodSets+1, jobframework.MaxPodSets),
			}.ToAggregate(),
		},
		"valid managed - max worker groups with gcs fault tolerance": {
			job: func() *rayv1.RayJob {
				job := testingrayutil.MakeJob("job", "ns").Queue("queue").
					WithWorkerGroups(bigWorkerGroup[:7]...).
					Obj()
				job.Spec.RayClusterSpec.GcsFaultToleranceOptions = &rayv1.GcsFaultToleranceOptions{RedisAddress: "redis:6379"}
				return job
			}(),
		},
		"worker group uses head name": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithWorkerGroups(rayv1.WorkerGroupSpec{
					GroupName: headGroupPodSetName,
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(field.NewPath("spec", "rayClusterSpec", "workerGroupSpecs").Index(0).Child("groupName"), fmt.Sprintf("%q is reserved for the head group", headGroupPodSetName)),
			}.ToAggregate(),
		},
		"elastic job with required topology is rejected with ElasticJobsViaWorkloadSlicesWithTAS": {
			job:          elasticJobWithRequiredTopology,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			wantErr: field.ErrorList{
				field.Forbidden(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations", kueue.PodSetRequiredTopologyAnnotation),
					"required topology is not supported with elastic jobs"),
			}.ToAggregate(),
		},
		"elastic job with required topology is accepted without ElasticJobsViaWorkloadSlicesWithTAS": {
			job: elasticJobWithRequiredTopology,
		},
		"elastic job with submitter required topology is rejected with ElasticJobsViaWorkloadSlicesWithTAS": {
			job:          elasticJobWithSubmitterRequiredTopology,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			wantErr: field.ErrorList{
				field.Forbidden(field.NewPath("spec", "submitterPodTemplate", "metadata", "annotations", kueue.PodSetRequiredTopologyAnnotation),
					"required topology is not supported with elastic jobs"),
			}.ToAggregate(),
		},
		"elastic job with submitter preferred topology is rejected with ElasticJobsViaWorkloadSlicesWithTAS": {
			job:          elasticJobWithSubmitterPreferredTopology,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			wantErr: field.ErrorList{
				field.Forbidden(field.NewPath("spec", "submitterPodTemplate", "metadata", "annotations", kueue.PodSetPreferredTopologyAnnotation),
					"preferred topology is not supported with elastic jobs"),
			}.ToAggregate(),
		},
		"elastic job with submitter required topology is accepted without ElasticJobsViaWorkloadSlicesWithTAS": {
			job:          elasticJobWithSubmitterRequiredTopology,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: false},
		},
		"non-elastic job with submitter required topology is accepted": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(*elasticJobWithSubmitterRequiredTopology.Spec.SubmitterPodTemplate).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
		},
		"elastic job with ignored submitter template in SidecarMode is accepted": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithSubmissionMode(rayv1.SidecarMode).
				WithSubmitterPodTemplate(*elasticJobWithSubmitterRequiredTopology.Spec.SubmitterPodTemplate).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
		},
		"elastic job using an existing cluster with submitter required topology is accepted": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ClusterSelector(map[string]string{"ray.io/cluster": "existing-cluster"}).
				RayClusterSpec(nil).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(*elasticJobWithSubmitterRequiredTopology.Spec.SubmitterPodTemplate).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
		},
		"elastic job with submitter unconstrained topology is accepted": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetUnconstrainedTopologyAnnotation: "true",
					},
				}).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
		},
		"elastic job with default submitter template is accepted": {
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithSubmissionMode(rayv1.K8sJobMode).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
		},
		"valid topology request": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
								kueue.PodSetRequiredTopologyAnnotation:  "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
					field.NewPath("spec.rayClusterSpec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
						`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`),
				field.Invalid(
					field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
						`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`),
			}.ToAggregate(),
		},
		"invalid slice topology request - slice size larger than number of podsets": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetRequiredTopologyAnnotation:      "cloud.com/block",
								kueue.PodSetSliceRequiredTopologyAnnotation: "cloud.com/block",
								kueue.PodSetSliceSizeAnnotation:             "2",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
			wantErr: field.ErrorList{field.Invalid(field.NewPath("spec.rayClusterSpec.headGroupSpec.template.metadata.annotations").
				Key("kueue.x-k8s.io/podset-slice-size"), "2", "must not be greater than pod set count 1"),
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "10", "must not be greater than pod set count 5"),
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[1].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "20", "must not be greater than pod set count 10"),
			}.ToAggregate(),
		},
		"valid PodSet grouping request": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                  "groupname",
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                  "1podset",
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
				field.Invalid(field.NewPath("spec.rayClusterSpec.headGroupSpec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "1podset", "can only define groups of exactly 2 pod sets, got: 1 pod set(s)"),
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[1].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[2].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - no leader in group": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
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
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "groupname", "can only define groups where at least one pod set has only 1 replica, got: 5 replica(s) and 10 replica(s) in the group"),
				field.Invalid(field.NewPath("spec.rayClusterSpec.workerGroupSpecs[1].template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "groupname", "can only define groups where at least one pod set has only 1 replica, got: 5 replica(s) and 10 replica(s) in the group"),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - required topology does not match": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                  "groupname",
								kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
					field.NewPath("spec.rayClusterSpec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.rayClusterSpec.headGroupSpec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - preferred topology does not match": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                   "groupname",
								kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
					field.NewPath("spec.rayClusterSpec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.rayClusterSpec.headGroupSpec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - different topology annotations within group": {
			job: testingrayutil.MakeJob("rayjob", "ns").Queue("queue").
				WithHeadGroupSpec(rayv1.HeadGroupSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								kueue.PodSetGroupName:                   "groupname",
								kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
							},
						},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "head-container"}}},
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
									kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
								},
							},
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.rayClusterSpec.headGroupSpec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.rayClusterSpec.workerGroupSpecs[0].template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.rayClusterSpec.headGroupSpec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"valid with prebuilt workload annotation, WorkloadIdentifierAnnotations enabled": {
			job: testingrayutil.MakeJob("rayjob", "ns").
				Queue("queue").
				PrebuiltWorkloadAnnotation("wl1").
				Obj(),
		},
		"partial scale-up min start count is forbidden on the submitter": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(submitterMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the submitter"),
				field.Invalid(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"-1", "must be a non-negative integer"),
			}.ToAggregate(),
		},
		"partial scale-up min start count on the submitter is accepted outside K8sJobMode": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			job: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.HTTPMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				Obj(),
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			wh := &RayJobWebhook{
				manageJobsWithoutQueueName: tc.manageAll,
			}
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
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

func TestValidateUpdate(t *testing.T) {
	elasticJobWithSubmitterRequiredTopology := testingrayutil.MakeJob("job", "ns").Queue("queue").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		WithSubmissionMode(rayv1.K8sJobMode).
		WithSubmitterPodTemplate(corev1.PodTemplateSpec{
			Annotations: map[string]string{
				kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
			},
		}).
		Obj()
	unsuspendedElasticJob := elasticJobWithSubmitterRequiredTopology.DeepCopy()
	unsuspendedElasticJob.Spec.Suspend = false

	testcases := map[string]struct {
		oldJob               *rayv1.RayJob
		newJob               *rayv1.RayJob
		manageAll            bool
		defaultLqExist       bool
		featureGates         map[featuregate.Feature]bool
		wantErr              error
		maxTimeoutOnWorkload *metav1.Duration
	}{
		"existing elastic job with submitter required topology can be unsuspended": {
			oldJob:       elasticJobWithSubmitterRequiredTopology,
			newJob:       unsuspendedElasticJob,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
		},
		"invalid unmanaged": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(false).
				Obj(),
			wantErr: nil,
		},
		"invalid new managed - by config": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				ShutdownAfterJobFinishes(false).
				Obj(),
			manageAll: true,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "shutdownAfterJobFinishes"), false, "a kueue managed job should delete the cluster after finishing"),
			}.ToAggregate(),
		},
		"invalid new managed - by queue": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				ShutdownAfterJobFinishes(false).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "shutdownAfterJobFinishes"), false, "a kueue managed job should delete the cluster after finishing"),
			}.ToAggregate(),
		},
		"queue name unchanged while unsuspended": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(false).
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(false).
				ShutdownAfterJobFinishes(true).
				Label("test-label", "test-value").
				Obj(),
			wantErr: nil,
		},
		"invalid managed - queue name should not change while unsuspended": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(false).
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue2").
				Suspend(false).
				ShutdownAfterJobFinishes(true).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), kueue.LocalQueueName("queue2"), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"managed - queue name can change while suspended": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(true).
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue2").
				Suspend(true).
				ShutdownAfterJobFinishes(true).
				Obj(),
			wantErr: nil,
		},
		"queue name removal is rejected when the job is unsuspended": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(false).
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				ShutdownAfterJobFinishes(true).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), kueue.LocalQueueName(""), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"queue name removal is rejected when the job is suspended in a namespace with a default queue": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue(string(constants.DefaultLocalQueueName)).
				Suspend(true).
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Suspend(true).
				ShutdownAfterJobFinishes(true).
				Obj(),
			defaultLqExist: true,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), "", "queue-name must not be empty in namespace with default queue"),
			}.ToAggregate(),
		},
		"queue name removal is allowed when the job is suspended in a namespace without a default queue": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(true).
				ShutdownAfterJobFinishes(true).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Suspend(true).
				ShutdownAfterJobFinishes(true).
				Obj(),
			wantErr: nil,
		},
		"prebuilt workload name change is not validated when the job is unmanaged": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				PrebuiltWorkloadLabel("wl1").
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Suspend(false).
				PrebuiltWorkloadLabel("wl2").
				Obj(),
			wantErr: nil,
		},
		"priorityClassName is immutable": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				WorkloadPriorityClass("test-1").
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				WorkloadPriorityClass("test-2").
				Obj(),
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated on update": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			wantErr:              nil,
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is allowed when a clusterSelector RayJob gains a queue": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				RayClusterSpec(nil).
				ClusterSelector(map[string]string{"ray.io/cluster": "existing-cluster"}).
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				RayClusterSpec(nil).
				ClusterSelector(map[string]string{"ray.io/cluster": "existing-cluster"}).
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			wantErr:              nil,
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected when the job gains a queue": {
			oldJob: testingrayutil.MakeJob("job", "ns").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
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
			oldJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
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
		"changing the partial scale-up min start count of a worker group is accepted": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
				).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "2").Obj(),
				).
				Obj(),
		},
		"adding the partial scale-up min start count to the submitter on update is rejected": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{}).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(submitterMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the submitter"),
			}.ToAggregate(),
		},
		"pre-existing forbidden submitter and invalid worker partial scale-up min start counts remain updatable on unrelated updates": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Suspend(true).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
				).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Suspend(false).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
				).
				Obj(),
		},
		"switching submission mode from HTTPMode to K8sJobMode with an annotated submitter is rejected": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.HTTPMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(submitterMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the submitter"),
			}.ToAggregate(),
		},
		"materializing an unannotated submitterPodTemplate on update is accepted": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Suspend(true).
				WithSubmissionMode(rayv1.K8sJobMode).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Suspend(false).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{}).
				Obj(),
		},
		"setting an annotated submitterPodTemplate from nil on update is rejected": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(submitterMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the submitter"),
			}.ToAggregate(),
		},
		"switching from clusterSelector to rayClusterSpec with an invalid partial scale-up min start count is rejected": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Suspend(true).
				RayClusterSpec(nil).
				ClusterSelector(map[string]string{"ray.io/cluster": "existing-cluster"}).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").Queue("queue").
				Suspend(true).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"-1", "must be a non-negative integer"),
			}.ToAggregate(),
		},
		"unmanaged RayJob with invalid partial scale-up min start counts is rejected when gaining a queue": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldJob: testingrayutil.MakeJob("job", "ns").
				Suspend(true).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
				).
				Obj(),
			newJob: testingrayutil.MakeJob("job", "ns").
				Queue("queue").
				Suspend(true).
				WithSubmissionMode(rayv1.K8sJobMode).
				WithSubmitterPodTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation: "1",
					},
				}).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers", 2).PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(submitterMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the submitter"),
				field.Invalid(workerGroupSpecsPath.Index(0).Child("template", "metadata", "annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation),
					"-1", "must be a non-negative integer"),
			}.ToAggregate(),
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
			wh := &RayJobWebhook{
				manageJobsWithoutQueueName: tc.manageAll,
				queues:                     queueManager,
				cache:                      cqCache,
				maxTimeoutOnWorkload:       tc.maxTimeoutOnWorkload,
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
