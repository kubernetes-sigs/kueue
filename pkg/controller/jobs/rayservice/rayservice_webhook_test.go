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

package rayservice

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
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
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayservice "sigs.k8s.io/kueue/pkg/util/testingjobs/rayservice"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestDefault(t *testing.T) {
	testCases := map[string]struct {
		oldService                   *rayv1.RayService
		newService                   *rayv1.RayService
		manageAll                    bool
		managedJobsNamespaceSelector labels.Selector
		featureGates                 map[featuregate.Feature]bool
	}{
		"managed elastic rayservice adds ElasticJobSchedulingGate": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
		},
		"non-elastic rayservice does not add ElasticJobSchedulingGate": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Obj(),
		},
		"elastic rayservice with ElasticJobsViaWorkloadSlices disabled does not add ElasticJobSchedulingGate": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
		"unmanaged elastic rayservice does not add ElasticJobSchedulingGate": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
		"elastic rayservice without queue when manageAll is true adds ElasticJobSchedulingGate": {
			manageAll: true,
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
		},
		"elastic rayservice in excluded namespace does not add ElasticJobSchedulingGate": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"kueue-managed": "true"}),
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder()
			if tc.managedJobsNamespaceSelector != nil {
				builder = builder.WithObjects(utiltesting.MakeNamespace("ns"))
			}
			cli := builder.Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			wh := &RayServiceWebhook{
				client:                       cli,
				manageJobsWithoutQueueName:   tc.manageAll,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
				queues:                       queueManager,
				cache:                        cqCache,
			}
			result := tc.oldService.DeepCopy()
			if err := wh.Default(ctx, result); err != nil {
				t.Fatalf("unexpected Default() error: %v", err)
			}
			if diff := cmp.Diff(tc.newService, result); diff != "" {
				t.Errorf("Default() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	tooManyWorkerGroups := testingraycluster.MakeWorkerGroups(jobframework.MaxPodSets)
	upgradeNone := rayv1.RayServiceUpgradeNone
	strategyWithoutType := testingrayservice.MakeService("rayservice", "ns").
		Queue("queue").
		Obj()
	strategyWithoutType.Spec.UpgradeStrategy = &rayv1.RayServiceUpgradeStrategy{}
	elasticServiceWithRequiredTopology := testingrayservice.MakeService("rayservice", "ns").
		Queue("queue").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		SchedulingGate(kueue.ElasticJobSchedulingGate).
		Obj()
	elasticServiceWithRequiredTopology.Spec.RayClusterSpec.HeadGroupSpec.Template.Annotations = map[string]string{
		kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
	}

	testCases := map[string]struct {
		service                      *rayv1.RayService
		manageAll                    bool
		managedJobsNamespaceSelector labels.Selector
		featureGates                 map[featuregate.Feature]bool
		wantErr                      field.ErrorList
	}{
		"valid rayservice": {
			service: &rayv1.RayService{
				Name:      "rayservice",
				Namespace: "ns",
				Labels: map[string]string{
					constants.QueueLabel: "queue",
				},
				Spec: rayv1.RayServiceSpec{
					UpgradeStrategy: &rayv1.RayServiceUpgradeStrategy{Type: &upgradeNone},
					RayClusterSpec: rayv1.RayClusterSpec{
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
			},
			manageAll: false,
		},
		"unmanaged rayservice can use the default upgrade strategy": {
			service: testingrayservice.MakeService("rayservice", "ns").Obj(),
		},
		"default strategy requires workload slicing": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(upgradeStrategyPath, "")},
		},
		"default strategy is allowed when validation is disabled": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.RayServiceValidateUpgradeStrategy: false},
		},
		"default strategy allows workload slicing": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
		},
		"elastic rayservice without ElasticJobSchedulingGate is rejected": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			wantErr: field.ErrorList{
				field.Invalid(workerGroupSpecsPath.Index(0).Child("template", "spec", "schedulingGates"), nil, ""),
				field.Invalid(headGroupSpecsPath.Child("template", "spec", "schedulingGates"), nil, ""),
			},
		},
		"elastic job with required topology is rejected with ElasticJobsViaWorkloadSlicesWithTAS": {
			service:      elasticServiceWithRequiredTopology,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithTAS: true},
			wantErr:      field.ErrorList{field.Forbidden(headGroupMetaPath.Child("annotations", kueue.PodSetRequiredTopologyAnnotation), "")},
		},
		"elastic job with required topology is accepted without ElasticJobsViaWorkloadSlicesWithTAS": {
			service: elasticServiceWithRequiredTopology,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"strategy without a type requires workload slicing": {
			service: strategyWithoutType,
			wantErr: field.ErrorList{field.Forbidden(upgradeStrategyPath, "")},
		},
		"None allows workload slicing to be disabled": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Obj(),
		},
		"NewCluster requires the feature gate": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				UpgradeStrategy(rayv1.RayServiceNewCluster).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{field.Forbidden(upgradeStrategyPath, "")},
		},
		"NewCluster requires the annotation": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				UpgradeStrategy(rayv1.RayServiceNewCluster).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			wantErr:      field.ErrorList{field.Forbidden(upgradeStrategyPath, "")},
		},
		"NewCluster allows workload slicing": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				UpgradeStrategy(rayv1.RayServiceNewCluster).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
		},
		"NewClusterWithIncrementalUpgrade allows workload slicing": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				UpgradeStrategy(rayv1.RayServiceNewClusterWithIncrementalUpgrade).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
		},
		"too many worker groups": {
			service: &rayv1.RayService{
				Name:      "rayservice",
				Namespace: "ns",
				Labels: map[string]string{
					constants.QueueLabel: "queue",
				},
				Spec: rayv1.RayServiceSpec{
					RayClusterSpec: rayv1.RayClusterSpec{
						HeadGroupSpec: rayv1.HeadGroupSpec{
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "head"}},
								},
							},
						},
						WorkerGroupSpecs: tooManyWorkerGroups,
					},
				},
			},
			manageAll: false,
			wantErr: field.ErrorList{
				field.TooMany(workerGroupSpecsPath, 0, 0),
				field.Forbidden(upgradeStrategyPath, ""),
			},
		},
		"autoscaling without elastic jobs feature": {
			service: &rayv1.RayService{
				Name:      "rayservice",
				Namespace: "ns",
				Labels: map[string]string{
					constants.QueueLabel: "queue",
				},
				Spec: rayv1.RayServiceSpec{
					RayClusterSpec: rayv1.RayClusterSpec{
						EnableInTreeAutoscaling: new(true),
						HeadGroupSpec: rayv1.HeadGroupSpec{
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "head"}},
								},
							},
						},
					},
				},
			},
			manageAll: false,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec", "rayClusterConfig", "enableInTreeAutoscaling"), nil, ""),
				field.Forbidden(upgradeStrategyPath, ""),
			},
		},
		"MultiKueue autoscaling with its feature gate disabled": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				ManagedBy(kueue.MultiKueueControllerName).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				EnableInTreeAutoscaling().
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:   true,
				features.MultiKueueRayInTreeAutoscaling: false,
			},
			wantErr: field.ErrorList{field.Forbidden(field.NewPath("spec", "rayClusterConfig", "enableInTreeAutoscaling"), "")},
		},
		"elastic rayservice in excluded namespace without ElasticJobSchedulingGate is accepted": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"kueue-managed": "true"}),
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
		},
		"MultiKueue autoscaling with its feature gate enabled": {
			service: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				ManagedBy(kueue.MultiKueueControllerName).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				EnableInTreeAutoscaling().
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:   true,
				features.MultiKueueRayInTreeAutoscaling: true,
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, false)
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			builder := utiltesting.NewClientBuilder()
			if tc.managedJobsNamespaceSelector != nil {
				builder = builder.WithObjects(utiltesting.MakeNamespace("ns"))
			}
			webhook := &RayServiceWebhook{
				client:                       builder.Build(),
				manageJobsWithoutQueueName:   tc.manageAll,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
			}
			warns, err := webhook.ValidateCreate(t.Context(), tc.service)
			if diff := cmp.Diff(tc.wantErr.ToAggregate(), err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("unexpected validation errors (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warns); diff != "" {
				t.Errorf("ValidateCreate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	testCases := map[string]struct {
		oldService           *rayv1.RayService
		newService           *rayv1.RayService
		defaultLqExist       bool
		featureGates         map[featuregate.Feature]bool
		wantErr              error
		maxTimeoutOnWorkload *metav1.Duration
	}{
		"valid update": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(true).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(false).
				Obj(),
			wantErr: nil,
		},
		"default upgrade strategy is not validated on update": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Suspend(true).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Suspend(false).
				Obj(),
			wantErr: nil,
		},
		"queue name unchanged while unsuspended": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(false).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(false).
				Label("test-label", "test-value").
				Obj(),
			wantErr: nil,
		},
		"queue name should not change while unsuspended": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(false).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue2").
				Suspend(false).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), kueue.LocalQueueName("queue2"), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"queue name can change while suspended": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(true).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue2").
				Suspend(true).
				Obj(),
			wantErr: nil,
		},
		"queue name removal is rejected when the job is unsuspended": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(false).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Suspend(false).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), kueue.LocalQueueName(""), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"queue name removal is rejected when the job is suspended in a namespace with a default queue": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue(string(constants.DefaultLocalQueueName)).
				Suspend(true).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Suspend(true).
				Obj(),
			defaultLqExist: true,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(constants.QueueLabel), "", "queue-name must not be empty in namespace with default queue"),
			}.ToAggregate(),
		},
		"queue name removal is allowed when the job is suspended in a namespace without a default queue": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Suspend(true).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Suspend(true).
				Obj(),
			wantErr: nil,
		},
		"prebuilt workload name change is not validated when the job is unmanaged": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Suspend(false).
				PrebuiltWorkloadLabel("wl1").
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Suspend(false).
				PrebuiltWorkloadLabel("wl2").
				Obj(),
			wantErr: nil,
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated on update": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			wantErr:              nil,
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected when the job gains a queue": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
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
			oldService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
				Queue("queue").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				UpgradeStrategy(rayv1.RayServiceUpgradeNone).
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
		"legacy ungated elastic rayservice allows metadata-only update": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Label("app", "demo").
				Obj(),
		},
		"removing ElasticJobSchedulingGate from elastic rayservice on update is rejected": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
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
		"removing ElasticJobSchedulingGate from elastic rayservice on update is allowed when ElasticJobsViaWorkloadSlices is disabled": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SchedulingGate(kueue.ElasticJobSchedulingGate).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"adding new ungated worker group to legacy elastic rayservice on update is rejected": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers-group-0", 1).Obj(),
					*testingraycluster.MakeWorkerGroup("new-worker-group", 1).Obj(),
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
		"adding new ungated worker group to legacy elastic rayservice on update is allowed when ElasticJobsViaWorkloadSlices is disabled": {
			oldService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newService: testingrayservice.MakeService("rayservice", "ns").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				WithWorkerGroups(
					*testingraycluster.MakeWorkerGroup("workers-group-0", 1).Obj(),
					*testingraycluster.MakeWorkerGroup("new-worker-group", 1).Obj(),
				).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
	}

	for name, tc := range testCases {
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
			webhook := &RayServiceWebhook{
				queues:               queueManager,
				cache:                cqCache,
				maxTimeoutOnWorkload: tc.maxTimeoutOnWorkload,
			}
			warnings, err := webhook.ValidateUpdate(ctx, tc.oldService, tc.newService)
			if diff := cmp.Diff(tc.wantErr, err); diff != "" {
				t.Errorf("ValidateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warnings); diff != "" {
				t.Errorf("ValidateUpdate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
