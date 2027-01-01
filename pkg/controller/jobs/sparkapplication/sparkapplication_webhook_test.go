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

package sparkapplication

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	sparkappv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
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
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	sparkapplicationtesting "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestValidateCreate(t *testing.T) {
	testSparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "test").Suspend(false)
	testcases := map[string]struct {
		sparkApp     *sparkappv1beta2.SparkApplication
		featureGates map[featuregate.Feature]bool
		wantErr      error
	}{
		"base": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").Obj(),
			wantErr:  nil,
		},
		"partial preemption without elastic job": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(constants.PartialPreemptionAnnotation, "true").Obj(),
			wantErr: field.ErrorList{field.Invalid(
				partialPreemptionAnnotationPath,
				"true",
				"partial preemption requires the elastic job annotation kueue.x-k8s.io/elastic-job",
			)}.ToAggregate(),
		},
		"partial preemption without elastic job, feature gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: false},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(constants.PartialPreemptionAnnotation, "true").Obj(),
			wantErr: nil,
		},
		"partial preemption with elastic job": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
				features.PartialPreemption:                               true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(constants.PartialPreemptionAnnotation, "true").
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: nil,
		},
		"partial preemption floor below the executor instances": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "3").Obj(),
		},
		"partial preemption floor is not an integer": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "two").Obj(),
			wantErr: field.ErrorList{field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, "two", "must be a non-negative integer")}.ToAggregate(),
		},
		"partial preemption floor is negative": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "-1").Obj(),
			wantErr: field.ErrorList{field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, -1, "must be a non-negative integer")}.ToAggregate(),
		},
		"partial preemption floor at the executor instances": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "4").Obj(),
			wantErr: field.ErrorList{field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, 4, "should be less than 4")}.ToAggregate(),
		},
		"partial preemption floor at maxExecutors": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
				features.PartialPreemption:                               true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(6))}).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "6").Obj(),
			wantErr: field.ErrorList{field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, 6, "should be less than 6")}.ToAggregate(),
		},
		"partial preemption floor with dynamicAllocation and no maxExecutors": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
				features.PartialPreemption:                               true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "100").Obj(),
		},
		"partial preemption floor is not validated with the feature gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: false},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).
				ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "two").Obj(),
		},
		"partial preemption floor is not validated for an unmanaged app": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			sparkApp:     testSparkApp.Clone().ExecutorInstances(4).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "two").Obj(),
		},
		"dynamicAllocation without elastic job feature": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").DynamicAllocation(&sparkappv1beta2.DynamicAllocation{
				Enabled:          true,
				MinExecutors:     new(int32(1)),
				InitialExecutors: new(int32(2)),
				MaxExecutors:     new(int32(3)),
			}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					dynamicAllocationEnabledPath,
					true,
					`a kueue managed job can use dynamicAllocation only as an elastic job: enable the ElasticJobsViaWorkloadSlices and ElasticJobsViaWorkloadSlicesForSparkApplication feature gates and set the "kueue.x-k8s.io/elastic-job": "true" annotation`,
				),
			}.ToAggregate(),
		},
		"dynamicAllocation with elastic job feature": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).DynamicAllocation(&sparkappv1beta2.DynamicAllocation{
				Enabled:          true,
				MinExecutors:     new(int32(1)),
				InitialExecutors: new(int32(2)),
				MaxExecutors:     new(int32(3)),
			}).ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: nil,
		},
		"elastic job without the ElasticJobSchedulingGate": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).Obj(),
			wantErr: field.ErrorList{field.Invalid(
				executorSpecPath.Child("template").Child("spec").Child("schedulingGates"),
				[]corev1.PodSchedulingGate(nil),
				"an elastic job must have the ElasticJobSchedulingGate",
			)}.ToAggregate(),
		},
		"elastic job with dynamicAllocation enabled only in sparkConf is sized from it": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).SparkConf("spark.dynamicAllocation.enabled", "True").
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: nil,
		},
		"elastic job with dynamicAllocation enabled in sparkConf and disabled in spec is sized from sparkConf": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).SparkConf("spark.dynamicAllocation.enabled", "true").
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: false}).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: nil,
		},
		"elastic job with dynamicAllocation in both sparkConf and spec": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).SparkConf("spark.dynamicAllocation.enabled", "true").
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: nil,
		},
		"elastic job without the SparkApplication elastic feature": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: false,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: field.ErrorList{field.Forbidden(
				elasticJobAnnotationPath,
				"an elastic SparkApplication requires the ElasticJobsViaWorkloadSlicesForSparkApplication feature gate",
			)}.ToAggregate(),
		},
		"elastic job with required or preferred topology is rejected with ElasticJobsViaWorkloadSlicesWithTAS": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS:             true,
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DriverAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				ExecutorAnnotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(driverSpecPath.Child("annotations", kueue.PodSetRequiredTopologyAnnotation),
					"required topology is not supported with elastic jobs"),
				field.Forbidden(executorSpecPath.Child("annotations", kueue.PodSetPreferredTopologyAnnotation),
					"preferred topology is not supported with elastic jobs"),
			}.ToAggregate(),
		},
		"elastic job with required topology is accepted without ElasticJobsViaWorkloadSlicesWithTAS": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				ExecutorAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").Obj(),
		},
		"job with a prebuilt workload": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").Label(controllerconstants.PrebuiltWorkloadLabel, "workload").Obj(),
			wantErr:  nil,
		},
		"job managed by MultiKueue": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").ManagedBy(kueue.MultiKueueControllerName).Obj(),
			wantErr:  nil,
		},
		"elastic job managed by MultiKueue": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ManagedBy(kueue.MultiKueueControllerName).Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).Obj(),
			wantErr: field.ErrorList{field.Forbidden(
				elasticJobAnnotationPath,
				"an elastic SparkApplication is not supported with MultiKueue",
			)}.ToAggregate(),
		},
		"job with the elastic annotation managed by MultiKueue without ElasticJobsViaWorkloadSlices": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			sparkApp: testSparkApp.Clone().Queue("local-queue").ManagedBy(kueue.MultiKueueControllerName).Annotation(
				workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue,
			).Obj(),
			wantErr: nil,
		},
		"base with TAS": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorAnnotation(
				kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block",
			).Obj(),
			wantErr: nil,
		},
		"invalid TAS configuration": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").ExecutorAnnotation(
				kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block",
			).ExecutorAnnotation(
				kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block",
			).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					executorSpecPath.Child("annotations"),
					field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", "kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`,
				),
			}.ToAggregate(),
		},
		"partial scale-up min start count is forbidden on the driver and on executors without dynamic allocation": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				DriverTemplate(&corev1.PodTemplateSpec{
					Annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"},
				}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "").Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(driverSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the driver"),
				field.Forbidden(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for executors without dynamic allocation"),
			}.ToAggregate(),
		},
		"partial scale-up min start count on executors with dynamic allocation is accepted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "0").Obj(),
		},
		"negative partial scale-up min start count on executors with dynamic allocation is rejected": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"-1", "must be a non-negative integer"),
			}.ToAggregate(),
		},
		"partial scale-up min start count on the driver is accepted with the partial scale-up gate disabled": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			webhook := &SparkApplicationWebhook{}
			ctx, _ := utiltesting.ContextWithLog(t)
			warns, gotErr := webhook.ValidateCreate(ctx, tc.sparkApp)

			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("validateCreate() errors mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warns); diff != "" {
				t.Errorf("validateCreate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	testSparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "test").Suspend(false)
	elasticSparkApp := testSparkApp.Clone().Queue("local-queue").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate})
	testcases := map[string]struct {
		oldSparkApp          *sparkappv1beta2.SparkApplication
		newSparkApp          *sparkappv1beta2.SparkApplication
		manageAll            bool
		defaultLqExist       bool
		featureGates         map[featuregate.Feature]bool
		wantErr              error
		maxTimeoutOnWorkload *metav1.Duration
	}{
		"elastic job must not drop the ElasticJobSchedulingGate": {
			oldSparkApp:  elasticSparkApp.Clone().Obj(),
			newSparkApp:  elasticSparkApp.Clone().ExecutorSchedulingGates().Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true},
			wantErr: field.ErrorList{field.Invalid(
				executorSpecPath.Child("template").Child("spec").Child("schedulingGates"),
				[]corev1.PodSchedulingGate(nil),
				"an elastic job must have the ElasticJobSchedulingGate",
			)}.ToAggregate(),
		},
		"elastic job created with the SparkApplication elastic feature can be updated without it": {
			oldSparkApp: elasticSparkApp.Clone().Obj(),
			newSparkApp: elasticSparkApp.Clone().Label("test-label", "test-value").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: false,
			},
		},
		"elastic job with dynamicAllocation can be suspended without the SparkApplication elastic feature": {
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).Obj(),
			newSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).Suspend(true).Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: false,
			},
		},
		"elastic job must not drop the ElasticJobSchedulingGate without the SparkApplication elastic feature": {
			oldSparkApp: elasticSparkApp.Clone().Obj(),
			newSparkApp: elasticSparkApp.Clone().ExecutorSchedulingGates().Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: false,
			},
			wantErr: field.ErrorList{field.Invalid(
				executorSpecPath.Child("template").Child("spec").Child("schedulingGates"),
				[]corev1.PodSchedulingGate(nil),
				"an elastic job must have the ElasticJobSchedulingGate",
			)}.ToAggregate(),
		},
		"existing elastic job with required topology can be updated with ElasticJobsViaWorkloadSlicesWithTAS": {
			oldSparkApp: elasticSparkApp.Clone().ExecutorAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").Obj(),
			newSparkApp: elasticSparkApp.Clone().ExecutorAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Label("test-label", "test-value").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS:             true,
				features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
			},
		},
		"partial preemption floor can be added below the executor instances": {
			oldSparkApp:  testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).Obj(),
			newSparkApp:  testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2").Obj(),
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
		},
		"partial preemption floor cannot be changed to the executor instances": {
			oldSparkApp:  testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2").Obj(),
			newSparkApp:  testSparkApp.Clone().Queue("local-queue").ExecutorInstances(4).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "4").Obj(),
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			wantErr:      field.ErrorList{field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, 4, "should be less than 4")}.ToAggregate(),
		},
		"running app can scale its executors down to the partial preemption floor": {
			oldSparkApp:  elasticSparkApp.Clone().ExecutorInstances(4).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2").Obj(),
			newSparkApp:  elasticSparkApp.Clone().ExecutorInstances(2).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2").Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForSparkApplication: true, features.PartialPreemption: true},
		},
		"suspended app cannot lower its executors to the partial preemption floor": {
			oldSparkApp:  testSparkApp.Clone().Queue("local-queue").Suspend(true).ExecutorInstances(4).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2").Obj(),
			newSparkApp:  testSparkApp.Clone().Queue("local-queue").Suspend(true).ExecutorInstances(2).ExecutorAnnotation(constants.PodSetPartialPreemptionMinRetainedCountAnnotation, "2").Obj(),
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			wantErr:      field.ErrorList{field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, 2, "should be less than 2")}.ToAggregate(),
		},
		"queue name unchanged while unsuspended": {
			oldSparkApp: testSparkApp.Clone().Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue").Label("test-label", "test-value").Obj(),
			wantErr:     nil,
		},
		"queue name should not change while unsuspended": {
			oldSparkApp: testSparkApp.Clone().Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue-2").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(controllerconstants.QueueLabel), kueue.LocalQueueName("local-queue-2"), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"queue name can change while suspended": {
			oldSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue-2").Obj(),
			wantErr:     nil,
		},
		"queue name removal is rejected when the job is unsuspended": {
			oldSparkApp: testSparkApp.Clone().Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(controllerconstants.QueueLabel), kueue.LocalQueueName(""), apivalidation.FieldImmutableErrorMsg),
			}.ToAggregate(),
		},
		"queue name removal is rejected when the job is suspended in a namespace with a default queue": {
			oldSparkApp:    testSparkApp.Clone().Suspend(true).Queue(string(controllerconstants.DefaultLocalQueueName)).Obj(),
			newSparkApp:    testSparkApp.Clone().Suspend(true).Obj(),
			defaultLqExist: true,
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata", "labels").Key(controllerconstants.QueueLabel), "", "queue-name must not be empty in namespace with default queue"),
			}.ToAggregate(),
		},
		"queue name removal is allowed when the job is suspended in a namespace without a default queue": {
			oldSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).Obj(),
			wantErr:     nil,
		},
		"prebuilt workload name change is not validated when the job is unmanaged": {
			oldSparkApp: testSparkApp.Clone().
				Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
				Obj(),
			newSparkApp: testSparkApp.Clone().
				Label(controllerconstants.PrebuiltWorkloadLabel, "wl2").
				Obj(),
			wantErr: nil,
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated on update": {
			oldSparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			wantErr:              nil,
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected when the job gains a queue": {
			oldSparkApp: testSparkApp.Clone().Suspend(true).
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("metadata", "annotations").Key(controllerconstants.WaitForPodsReadyAnnotation),
					`{"timeoutSeconds":3600}`,
					"timeoutSeconds must be less than or equal to 60 seconds",
				),
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"changed wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected on update": {
			oldSparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("metadata", "annotations").Key(controllerconstants.WaitForPodsReadyAnnotation),
					`{"timeoutSeconds":3600}`,
					"timeoutSeconds must be less than or equal to 60 seconds",
				),
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"adding an empty partial scale-up min start count to executors without dynamic allocation is rejected": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldSparkApp:  testSparkApp.Clone().Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "").Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for executors without dynamic allocation"),
			}.ToAggregate(),
		},
		"adding the partial scale-up min start count to the driver on update is rejected": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldSparkApp:  testSparkApp.Clone().Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue").
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(driverSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the driver"),
			}.ToAggregate(),
		},
		"changing the partial scale-up min start count of executors with dynamic allocation is accepted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "2").Obj(),
		},
		"removing the partial scale-up min start count of executors is accepted": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).Obj(),
		},
		"changing the partial scale-up min start count of executors to a negative value is rejected": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"-1", "must be a non-negative integer"),
			}.ToAggregate(),
		},
		"turning dynamic allocation off with the partial scale-up min start count on executors is rejected": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: elasticSparkApp.Clone().
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for executors without dynamic allocation"),
			}.ToAggregate(),
		},
		"removing the partial scale-up min start count of executors does not revalidate an unchanged driver": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
		},
		"turning dynamic allocation off does not revalidate an unchanged driver": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: elasticSparkApp.Clone().
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
		},
		"removing the partial scale-up min start count of the driver does not revalidate unchanged executors": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
			newSparkApp: elasticSparkApp.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
		},
		"Kueue copying the partial scale-up min start count from the executor template to the executor annotations on restore is allowed": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldSparkApp: testSparkApp.Clone().Queue("local-queue").
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"},
				}).Obj(),
			newSparkApp: testSparkApp.Clone().Queue("local-queue").
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"},
				}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
		},
		"unmanaged suspended app with forbidden driver and executor partial scale-up min start counts is rejected when gaining a queue": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldSparkApp: testSparkApp.Clone().Suspend(true).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue").
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(driverSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for the driver"),
				field.Forbidden(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"partial scale-up is not supported for executors without dynamic allocation"),
			}.ToAggregate(),
		},
		"unmanaged suspended app with invalid executor partial scale-up min start count is rejected when gaining a queue": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			oldSparkApp: testSparkApp.Clone().Suspend(true).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
				DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(executorSpecPath.Child("annotations").Key(constants.PodSetPartialScaleUpMinStartCountAnnotation),
					"-1", "must be a non-negative integer"),
			}.ToAggregate(),
		},
		"unqueued app with unchanged invalid partial scale-up min start counts is accepted when gaining a queue with manageJobsWithoutQueueName enabled": {
			manageAll:    true,
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldSparkApp: testSparkApp.Clone().Suspend(true).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).Queue("local-queue").
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").Obj(),
		},
		"removing queue-name while adding a forbidden driver partial scale-up min start count is accepted when manageJobsWithoutQueueName is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
			oldSparkApp:  testSparkApp.Clone().Suspend(true).Queue("local-queue").Obj(),
			newSparkApp: testSparkApp.Clone().Suspend(true).
				DriverAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").Obj(),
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
					string(controllerconstants.DefaultLocalQueueName), "test").ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("Failed to add the default LocalQueue: %v", err)
				}
			}
			webhook := &SparkApplicationWebhook{
				manageJobsWithoutQueueName: tc.manageAll,
				queues:                     queueManager,
				cache:                      cqCache,
				maxTimeoutOnWorkload:       tc.maxTimeoutOnWorkload,
			}
			warnings, gotErr := webhook.ValidateUpdate(ctx, tc.oldSparkApp, tc.newSparkApp)
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("ValidateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warnings); diff != "" {
				t.Errorf("ValidateUpdate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestDefault(t *testing.T) {
	testManagedNamespace := utiltesting.MakeNamespaceWrapper("ns").Label(corev1.LabelMetadataName, "ns")
	testUnManagedNamespace := utiltesting.MakeNamespaceWrapper("ns-unmanaged").Label(corev1.LabelMetadataName, "ns-unmanaged")
	testSparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", testManagedNamespace.Name).Suspend(false)
	testClusterQueue := utiltestingapi.MakeClusterQueue("cluster-queue")
	testLocalQueue := utiltestingapi.MakeLocalQueue("local-queue", testManagedNamespace.Name).ClusterQueue(testClusterQueue.Obj().Name)

	testCases := map[string]struct {
		sparkApp                      *sparkappv1beta2.SparkApplication
		defaultQueue                  *kueue.LocalQueue
		managedJobsNamespacesSelector labels.Selector
		manageJobsWithoutQueueName    bool
		withDefaultLocalQueue         bool
		withMultiKueueAdmissionCheck  bool
		featureGates                  map[featuregate.Feature]bool
		wantSparkApp                  *sparkappv1beta2.SparkApplication
		wantErr                       error
	}{
		"should not suspend a SparkApplication in unmanaged namespace": {
			managedJobsNamespacesSelector: labels.SelectorFromSet(labels.Set{corev1.LabelMetadataName: testManagedNamespace.Name}),
			sparkApp:                      sparkapplicationtesting.MakeSparkApplication("test-sparkapp", testUnManagedNamespace.Name).Suspend(false).Obj(),
			wantSparkApp:                  sparkapplicationtesting.MakeSparkApplication("test-sparkapp", testUnManagedNamespace.Name).Suspend(false).Obj(),
		},
		"should suspend a SparkApplication": {
			sparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).Obj(),
			wantSparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Suspend(true).
				Obj(),
		},
		"should not suspend a SparkApplication without a queue label if manageJobsWithoutQueueName is not enabled": {
			sparkApp:     testSparkApp.DeepCopy(),
			wantSparkApp: testSparkApp.DeepCopy(),
		},
		"should suspend a SparkApplication without a queue label if manageJobsWithoutQueueName is enabled": {
			sparkApp: testSparkApp.DeepCopy(),
			wantSparkApp: testSparkApp.Clone().
				Suspend(true).
				Obj(),
			manageJobsWithoutQueueName: true,
		},
		"should set the default local queue if enabled and the user didn't specify any": {
			sparkApp: testSparkApp.DeepCopy(),
			wantSparkApp: testSparkApp.Clone().
				Suspend(true).
				Queue(string(controllerconstants.DefaultLocalQueueName)).
				Obj(),
			withDefaultLocalQueue: true,
		},
		"should not set the default local queue if doesn't exists": {
			sparkApp:              testSparkApp.DeepCopy(),
			wantSparkApp:          testSparkApp.DeepCopy(),
			withDefaultLocalQueue: false,
		},
		"should set managedBy to MultiKueue if the user didn't specify any": {
			sparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).Obj(),
			wantSparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Suspend(true).
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
			withMultiKueueAdmissionCheck: true,
		},
		"should set managedBy to MultiKueue if the user specified the Spark Operator": {
			sparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).ManagedBy(sparkcommon.SparkOperatorManagerName).Obj(),
			wantSparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Suspend(true).
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
			withMultiKueueAdmissionCheck: true,
		},
		"should not set managedBy to MultiKueue if the selected ClusterQueue doesn't have the corresponding AdmissionCheck": {
			sparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).Obj(),
			wantSparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Suspend(true).
				Obj(),
			withMultiKueueAdmissionCheck: false,
		},
		"should not set managedBy to MultiKueue if the MultiKueue feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.MultiKueue: false},
			sparkApp:     testSparkApp.Clone().Queue(testLocalQueue.Name).Obj(),
			wantSparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Suspend(true).
				Obj(),
			withMultiKueueAdmissionCheck: true,
		},
		"should gate the executors of an elastic SparkApplication": {
			sparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantSparkApp: testSparkApp.Clone().Queue(testLocalQueue.Name).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Suspend(true).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers:      []corev1.Container{{Name: sparkcommon.Spark3DefaultExecutorContainerName}},
						SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.ElasticJobSchedulingGate}},
					},
				}).
				Obj(),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForSparkApplication, true)
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)

			kClient := utiltesting.NewClientBuilder().WithObjects(testManagedNamespace.Obj()).Build()
			cqCache := schdcache.New(kClient)
			queueManager := qcache.NewManagerForUnitTests(kClient, cqCache)

			cq := testClusterQueue.Clone()
			if tc.withMultiKueueAdmissionCheck {
				admissionCheck := utiltestingapi.MakeAdmissionCheck("admission-check").
					ControllerName(kueue.MultiKueueControllerName).
					Active(metav1.ConditionTrue).
					Obj()
				cqCache.AddOrUpdateAdmissionCheck(log, admissionCheck)
				cq.AdmissionChecks("admission-check")
			}

			if err := cqCache.AddClusterQueue(ctx, cq.Obj()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Obj().Name, err)
			}

			if err := queueManager.AddLocalQueue(ctx, testLocalQueue.Obj()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", testLocalQueue.Namespace, testLocalQueue.Name, err)
			}
			if err := cqCache.AddLocalQueue(testLocalQueue.Obj()); err != nil {
				t.Fatalf("Inserting queue %s/%s in cache: %v", testLocalQueue.Namespace, testLocalQueue.Name, err)
			}

			if tc.withDefaultLocalQueue {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", testManagedNamespace.Name).
					ClusterQueue(cq.Obj().Name).Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}

			webhook := &SparkApplicationWebhook{
				client:                       kClient,
				manageJobsWithoutQueueName:   tc.manageJobsWithoutQueueName,
				managedJobsNamespaceSelector: tc.managedJobsNamespacesSelector,
				queues:                       queueManager,
				cache:                        cqCache,
			}

			err := webhook.Default(ctx, tc.sparkApp)
			if err != nil {
				t.Errorf("Default() errored:%v", err)
			}
			if diff := cmp.Diff(tc.wantSparkApp, tc.sparkApp); diff != "" {
				t.Errorf("Default() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestStopAfterDynamicAllocationDisabledIsAccepted guards Kueue's stop patch after the user removes
// the partial scale-up min start count annotation from the executors of a running elastic
// SparkApplication and disables dynamic allocation.
// RestorePodSetsInfo must not write the annotation back from the Workload, because executors
// without dynamic allocation forbid it.
func TestStopAfterDynamicAllocationDisabledIsAccepted(t *testing.T) {
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.ElasticJobsViaWorkloadSlices:                          true,
		features.ElasticJobsViaWorkloadSlicesForSparkApplication:       true,
		features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
	})
	ctx, _ := utiltesting.ContextWithLog(t)
	base := sparkapplicationtesting.MakeSparkApplication("sparkapp", "ns").
		Queue("queue").
		Suspend(false).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
		ExecutorInstances(2)
	running := base.Clone().
		DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: true}).
		ExecutorAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
		Obj()
	podSets, err := fromObject(running).PodSets(ctx, nil)
	if err != nil {
		t.Fatalf("PodSets() returned error: %v", err)
	}
	podSetsInfo := make([]podset.PodSetInfo, 0, len(podSets))
	for i := range podSets {
		podSetsInfo = append(podSetsInfo, podset.FromPodSet(&podSets[i]))
	}

	edited := base.Clone().DynamicAllocation(&sparkappv1beta2.DynamicAllocation{Enabled: false}).Obj()
	cli := utiltesting.NewClientBuilder().Build()
	cqCache := schdcache.New(cli)
	webhook := &SparkApplicationWebhook{
		queues: qcache.NewManagerForUnitTests(cli, cqCache),
		cache:  cqCache,
	}
	if _, err := webhook.ValidateUpdate(ctx, running, edited); err != nil {
		t.Fatalf("ValidateUpdate() rejected the edit: %v", err)
	}

	stopped := edited.DeepCopy()
	fromObject(stopped).Suspend()
	fromObject(stopped).RestorePodSetsInfo(ctx, podSetsInfo)

	if _, err := webhook.ValidateUpdate(ctx, edited, stopped); err != nil {
		t.Errorf("ValidateUpdate() rejected the stop patch: %v", err)
	}
	if diff := cmp.Diff(edited.Spec.Executor.Annotations, stopped.Spec.Executor.Annotations); diff != "" {
		t.Errorf("executor annotations mismatch (-want,+got):\n%s", diff)
	}
}
