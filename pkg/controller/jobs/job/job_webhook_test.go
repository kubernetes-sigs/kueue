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

package job

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"k8s.io/utils/ptr"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/mpijob"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingutil "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingmpijob "sigs.k8s.io/kueue/pkg/util/testingjobs/mpijob"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	labelsPath                              = field.NewPath("metadata", "labels")
	annotationsPath                         = field.NewPath("metadata", "annotations")
	admissionGatedByAnnotationPath          = annotationsPath.Key(kueueconstants.AdmissionGatedByAnnotation)
	elasticJobScaleUpStrategyAnnotationPath = annotationsPath.Key(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey)
	prebuiltWorkloadAnnotationPath          = annotationsPath.Key(constants.PrebuiltWorkloadAnnotation)
	prebuiltWorkloadLabelPath               = labelsPath.Key(constants.PrebuiltWorkloadLabel)
	queueNameLabelPath                      = labelsPath.Key(constants.QueueLabel)
	maxExecTimeLabelPath                    = labelsPath.Key(constants.MaxExecTimeSecondsLabel)
	workloadPriorityClassNamePath           = labelsPath.Key(constants.WorkloadPriorityClassLabel)
)

func setPodFailurePolicyIgnoreDisruptionTarget(job *batchv1.Job) *batchv1.Job {
	job.Spec.PodFailurePolicy = &batchv1.PodFailurePolicy{
		Rules: []batchv1.PodFailurePolicyRule{{
			Action: batchv1.PodFailurePolicyActionIgnore,
			OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{
				Type:   corev1.DisruptionTarget,
				Status: corev1.ConditionTrue,
			}},
		}},
	}
	return job
}

func setRestartPolicy(job *batchv1.Job, policy corev1.RestartPolicy) *batchv1.Job {
	job.Spec.Template.Spec.RestartPolicy = policy
	return job
}

func TestValidateCreate(t *testing.T) {
	testCases := map[string]struct {
		job                *batchv1.Job
		wantValidationErrs field.ErrorList
		wantErr            error
		featureGates       map[featuregate.Feature]bool
	}{
		"simple": {
			job:                testingutil.MakeJob("job", "default").Queue("queue").Obj(),
			wantValidationErrs: nil,
		},
		"invalid queue-name label": {
			job:                testingutil.MakeJob("job", "default").Queue("queue name").Obj(),
			wantValidationErrs: field.ErrorList{field.Invalid(queueNameLabelPath, "queue name", utiltesting.InvalidRFC1123Message)},
		},
		"invalid partial admission annotation (format)": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "NaN").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, "NaN", `strconv.ParseInt: parsing "NaN": invalid syntax`),
			},
		},
		"invalid partial admission annotation (badValue)": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "5").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, 5, "should be greater than 0 and less than 4"),
			},
		},
		"invalid partial admission annotation (outside int32 range)": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "2147483648").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, "2147483648", `strconv.ParseInt: parsing "2147483648": value out of range`),
			},
		},
		"valid partial admission annotation": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid sync completions annotation (format)": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "-").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(syncCompletionAnnotationsPath, "-", `strconv.ParseBool: parsing "-": invalid syntax`),
			},
		},
		"valid sync completions annotation, wrong completions count": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "completions"),
					new(int32(6)),
					fmt.Sprintf("should be equal to parallelism when %s annotation is true", JobCompletionsEqualParallelismAnnotation),
				),
			},
		},
		"valid sync completions annotation, wrong job completions type (default)": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(syncCompletionAnnotationsPath, "true", "should not be enabled for NonIndexed jobs"),
			},
		},
		"valid sync completions annotation, wrong job completions type": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").
				Indexed(false).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(syncCompletionAnnotationsPath, "true", "should not be enabled for NonIndexed jobs"),
			},
		},
		"valid sync completions annotation": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").
				Indexed(true).
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid prebuilt workload": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				PrebuiltWorkloadLabel("workload name").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(prebuiltWorkloadLabelPath, "workload name", utiltesting.InvalidRFC1123Message),
			},
		},
		"valid prebuilt workload": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				PrebuiltWorkloadLabel("workload-name").
				Indexed(true).
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid prebuilt workload annotation, WorkloadIdentifierAnnotations enabled": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				PrebuiltWorkloadAnnotation("workload name").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(prebuiltWorkloadAnnotationPath, "workload name", utiltesting.InvalidRFC1123Message),
			},
		},
		"valid prebuilt workload annotation, WorkloadIdentifierAnnotations enabled": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				PrebuiltWorkloadAnnotation("workload-name").
				Indexed(true).
				Obj(),
		},
		"different prebuilt workload label and annotation, label ignored, WorkloadIdentifierAnnotations enabled": {
			job: testingutil.MakeJob("job", "default").
				PrebuiltWorkloadLabel("workload-label").
				PrebuiltWorkloadAnnotation("workload-annotation").
				Obj(),
		},
		"invalid maximum execution time": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "NaN").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(maxExecTimeLabelPath, "NaN", `strconv.Atoi: parsing "NaN": invalid syntax`),
			},
		},
		"zero maximum execution time": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "0").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(maxExecTimeLabelPath, 0, "should be greater than 0"),
			},
		},
		"negative maximum execution time": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "-10").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(maxExecTimeLabelPath, -10, "should be greater than 0"),
			},
		},
		"valid maximum execution time": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "10").
				Indexed(true).
				Obj(),
		},
		"maximum execution time equal to the int32 maximum": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "2147483647").
				Indexed(true).
				Obj(),
		},
		"maximum execution time just above the int32 maximum": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "2147483648").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(maxExecTimeLabelPath, 2147483648, "should be less than or equal to 2147483647"),
			},
		},
		"maximum execution time far above the int32 maximum": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(4).
				Label(constants.MaxExecTimeSecondsLabel, "3000000000").
				Indexed(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(maxExecTimeLabelPath, 3000000000, "should be less than or equal to 2147483647"),
			},
		},
		"valid topology request": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid topology request - both annotations": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations"), field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
						`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`),
			},
		},
		"invalid topology request - invalid required": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "some required value").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-required-topology"), "some required value",
					utiltesting.InvalidLabelKeyMessage).WithOrigin("format=k8s-label-key"),
			},
		},
		"invalid topology request - invalid preferred": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetPreferredTopologyAnnotation, "some preferred value").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-preferred-topology"), "some preferred value",
					utiltesting.InvalidLabelKeyMessage).WithOrigin("format=k8s-label-key"),
			},
		},
		"valid slice topology request": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "1").
				Obj(),
			wantValidationErrs: nil,
		},
		"valid topology request - slice-only topology - unconstrained with slices defined": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "1").
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid topology request - slice requested without slice size": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Required(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-slice-size"), "must be set when 'kueue.x-k8s.io/podset-slice-required-topology' is specified"),
			},
		},
		"invalid topology request - slice size is not a number": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "not a number").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-slice-size"), "not a number", "must be a numeric value"),
			},
		},
		"invalid topology request - slice size is negative": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "-1").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-slice-size"), "-1", "must be greater than or equal to 1"),
			},
		},
		"invalid topology request - slice size is zero": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "0").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-slice-size"), "0", "must be greater than or equal to 1"),
			},
		},
		"invalid topology request - slice size provided without slice topology": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "1").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-slice-size"), "may not be set when 'kueue.x-k8s.io/podset-slice-required-topology' is not specified"),
			},
		},
		"valid topology request - slice-only topology": {
			job: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "1").
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid slice topology request - slice size larger than number of podsets": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "20").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "20", "must not be greater than pod set count 4"),
			},
		},
		"elastic job with required topology is rejected": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(replicaMetaPath.Child("annotations", kueue.PodSetRequiredTopologyAnnotation),
					"required topology is not supported with elastic jobs"),
			},
		},
		"elastic job with preferred topology is rejected": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodAnnotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(replicaMetaPath.Child("annotations", kueue.PodSetPreferredTopologyAnnotation),
					"preferred topology is not supported with elastic jobs"),
			},
		},
		"elastic job with unconstrained topology is accepted": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Obj(),
			wantValidationErrs: nil,
		},
		"valid AdmissionGatedBy annotation with single gate": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller").
				Obj(),
			wantValidationErrs: nil,
		},
		"AdmissionGatedBy annotation - trailing space": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ").
				Obj(),
			wantValidationErrs: nil,
		},
		"AdmissionGatedBy annotation - space before comma": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ,example.com/gate2").
				Obj(),
			wantValidationErrs: nil,
		},
		"AdmissionGatedBy annotation - space after comma": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate, example.com/gate2").
				Obj(),
			wantValidationErrs: nil,
		},
		"AdmissionGatedBy annotation - leading space": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, " example.com/gate").
				Obj(),
			wantValidationErrs: nil,
		},
		"valid AdmissionGatedBy annotation with multiple gates": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/a,not.example.com/b").
				Obj(),
			wantValidationErrs: nil,
		},
		"invalid AdmissionGatedBy annotation - not in subdomain/path format": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationPath, "this is an invalid value", `must be a domain-prefixed path (such as "acme.io/foo")`),
			},
		},
		"invalid AdmissionGatedBy annotation - duplicate gates": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "duplicates.are/invalid,duplicates.are/invalid").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationPath, "duplicates.are/invalid,duplicates.are/invalid", "duplicate gate name: duplicates.are/invalid"),
			},
		},
		"invalid AdmissionGatedBy annotation - gate name too long": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "cannot.be.too.long/"+strings.Repeat("but-this-is-too-long", 20)).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.TooLong(admissionGatedByAnnotationPath, "", webhook.MaxGateNameLengthForAdmissionGatedBy),
			},
		},
		"invalid AdmissionGatedBy annotation - space in path component": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate name").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationPath, "gate name", utiltesting.InvalidPathMessage),
			},
		},
		"invalid AdmissionGatedBy annotation - space in domain component": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example .com/gate").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationPath, "example .com", utiltesting.InvalidRFC1123Message),
			},
		},
		"invalid AdmissionGatedBy annotation - multiple gates with one containing space": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "valid.com/gate,invalid gate.com/controller").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationPath, "invalid gate.com", utiltesting.InvalidRFC1123Message),
			},
		},
		"AdmissionGatedBy annotation with feature gate disabled - valid value": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate disabled - invalid value": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate enabled - empty string": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "").
				Obj(),
		},
		"partial admission and elastic job cannot be used together": {
			job: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "2").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, "2", "partial admission and elastic job cannot be used together"),
			},
		},
		"elastic job scale-up strategy atomic is allowed": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyAtomic).
				Obj(),
			wantValidationErrs: nil,
		},
		"elastic job scale-up strategy partial is allowed": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"elastic job scale-up strategy is ignored when partial replica scale-up gate is disabled": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
		},
		"elastic job scale-up strategy without elastic-job annotation is rejected": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(elasticJobScaleUpStrategyAnnotationPath,
					fmt.Sprintf("requires the %q annotation set to %q", workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)),
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"elastic job scale-up strategy is ignored when ElasticJobsViaWorkloadSlices is disabled": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: false,
			},
		},
		"elastic job scale-up strategy with invalid value is rejected": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "Partial").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.NotSupported(elasticJobScaleUpStrategyAnnotationPath, "Partial", []string{
					kueueconstants.ElasticJobScaleUpStrategyAtomic,
					kueueconstants.ElasticJobScaleUpStrategyPartial,
				}),
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"elastic job scale-up strategy with invalid value is ignored when partial replica scale-up gate is disabled": {
			job: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "Partial").
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
		},
		"valid partial preemption opt-in job": {
			job: setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"partial preemption opt-in is ignored when the gate is off": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj(),
			wantValidationErrs: nil,
			featureGates:       map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
		},
		"partial preemption opt-in requires an elastic job": {
			job: setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()),
			wantValidationErrs: field.ErrorList{
				field.Invalid(partialPreemptionAnnotationPath, "true",
					fmt.Sprintf("partial preemption requires the elastic job annotation %s", kueueconstants.ElasticJobAnnotation)),
			},
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
		},
		"partial preemption opt-in requires Indexed completion": {
			job: setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()),
			wantValidationErrs: field.ErrorList{
				field.Invalid(completionModePath, batchv1.NonIndexedCompletion,
					"must be Indexed when partial preemption is enabled"),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"partial preemption opt-in requires restartPolicy Never": {
			job: setRestartPolicy(setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()), corev1.RestartPolicyOnFailure),
			wantValidationErrs: field.ErrorList{
				field.Invalid(restartPolicyPath, corev1.RestartPolicyOnFailure,
					"must be Never when partial preemption is enabled"),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"partial preemption opt-in requires a podFailurePolicy ignoring DisruptionTarget": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Required(podFailurePolicyPath,
					fmt.Sprintf("must contain a rule with action %q ignoring the %q pod condition when partial preemption is enabled",
						batchv1.PodFailurePolicyActionIgnore, corev1.DisruptionTarget)),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"partial scale-up min start count of 0 is accepted without the partial scale-up strategy": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "0").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"partial scale-up min start count above the pod count is accepted": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(2).
				Completions(2).
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "5").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"negative partial scale-up min start count is rejected": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation), "-1", "must be a non-negative integer"),
			},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"negative partial scale-up min start count is accepted with the partial scale-up gate disabled": {
			job: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			jw := &JobWebhook{}

			ctx, _ := utiltesting.ContextWithLog(t)
			gotValidationErrs, gotErr := jw.validateCreate(ctx, (*Job)(tc.job))

			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("validateCreate() error mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantValidationErrs, gotValidationErrs); diff != "" {
				t.Errorf("validateCreate() validation errors mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	testCases := map[string]struct {
		oldJob               *batchv1.Job
		newJob               *batchv1.Job
		wantValidationErrs   field.ErrorList
		wantErr              error
		featureGates         map[featuregate.Feature]bool
		maxTimeoutOnWorkload *metav1.Duration
	}{
		"normal update": {
			oldJob:             testingutil.MakeJob("job", "default").Queue("queue").Obj(),
			newJob:             testingutil.MakeJob("job", "default").Queue("queue").Suspend(false).Obj(),
			wantValidationErrs: nil,
		},
		"add queue name with suspend is false": {
			oldJob: testingutil.MakeJob("job", "default").Obj(),
			newJob: testingutil.MakeJob("job", "default").Queue("queue").Suspend(false).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(queueNameLabelPath, kueue.LocalQueueName("queue"), apivalidation.FieldImmutableErrorMsg),
			},
		},
		"add queue name with suspend is true": {
			oldJob:             testingutil.MakeJob("job", "default").Obj(),
			newJob:             testingutil.MakeJob("job", "default").Queue("queue").Suspend(true).Obj(),
			wantValidationErrs: nil,
		},
		"change queue name with suspend is false": {
			oldJob: testingutil.MakeJob("job", "default").Queue("queue").Obj(),
			newJob: testingutil.MakeJob("job", "default").Queue("queue2").Suspend(false).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(queueNameLabelPath, kueue.LocalQueueName("queue2"), apivalidation.FieldImmutableErrorMsg),
			},
		},
		"change queue name with suspend is true": {
			oldJob:             testingutil.MakeJob("job", "default").Obj(),
			newJob:             testingutil.MakeJob("job", "default").Queue("queue").Suspend(true).Obj(),
			wantValidationErrs: nil,
		},
		"change queue name with suspend is true, but invalid value": {
			oldJob: testingutil.MakeJob("job", "default").Obj(),
			newJob: testingutil.MakeJob("job", "default").Queue("queue name").Suspend(true).Obj(),
			// Reported by both ValidateJobOnCreate and ValidateJobOnUpdate. ToAggregate
			// deduplicates identical errors, so the admission response contains it once.
			wantValidationErrs: field.ErrorList{
				field.Invalid(queueNameLabelPath, "queue name", utiltesting.InvalidRFC1123Message),
				field.Invalid(queueNameLabelPath, "queue name", utiltesting.InvalidRFC1123Message),
			},
		},
		"immutable parallelism while unsuspended with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(field.NewPath("spec", "parallelism"), "cannot change when partial admission is enabled and the job is not suspended"),
			},
		},
		"mutable parallelism while suspended with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				SetAnnotation(StoppingAnnotation, "true").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: nil,
		},
		"lower parallelism above the minimum while suspended with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: nil,
		},
		"lower parallelism below the minimum while suspended with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(2).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, 3, "should be greater than 0 and less than 2"),
			},
		},
		"lower parallelism to the minimum while suspended with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(3).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, 3, "should be greater than 0 and less than 3"),
			},
		},
		"restore parallelism to the minimum while stopping with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(1).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				SetAnnotation(StoppingAnnotation, "true").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(3).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			wantValidationErrs: nil,
		},
		"lower parallelism below the minimum while adding the stopping annotation to a suspended job with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(2).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				SetAnnotation(StoppingAnnotation, "true").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, 3, "should be greater than 0 and less than 2"),
			},
		},
		"unsuspend with parallelism below the minimum with partial admission enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(6).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "4").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Parallelism(3).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "4").
				Obj(),
			wantValidationErrs: nil,
		},
		"immutable sync completion annotation while unsuspended": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "false").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(syncCompletionAnnotationsPath, fmt.Sprintf("%s while the job is not suspended", apivalidation.FieldImmutableErrorMsg)),
			},
		},
		"mutable sync completion annotation while suspended": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Parallelism(5).
				Completions(6).
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "false").
				Obj(),
			wantValidationErrs: nil,
		},
		"set priority-class when job not suspend": {
			oldJob:             testingutil.MakeJob("job", "default").Suspend(false).Obj(),
			newJob:             testingutil.MakeJob("job", "default").Suspend(false).WorkloadPriorityClass("test").Obj(),
			wantValidationErrs: field.ErrorList{field.Invalid(workloadPriorityClassNamePath, "test", "WorkloadPriorityClass cannot be added to a non-suspended workload")},
		},
		"update priority-class when job not suspend": {
			oldJob: testingutil.MakeJob("job", "default").Suspend(false).WorkloadPriorityClass("test").Obj(),
			newJob: testingutil.MakeJob("job", "default").Suspend(false).WorkloadPriorityClass("new-test").Obj(),
		},
		"delete priority-class when job not suspend": {
			oldJob:             testingutil.MakeJob("job", "default").Suspend(false).WorkloadPriorityClass("test").Obj(),
			newJob:             testingutil.MakeJob("job", "default").Suspend(false).Obj(),
			wantValidationErrs: field.ErrorList{field.Invalid(workloadPriorityClassNamePath, "", "WorkloadPriorityClass cannot be removed from a workload")},
		},
		"set priority-class when job suspend": {
			oldJob: testingutil.MakeJob("job", "default").Suspend(true).Obj(),
			newJob: testingutil.MakeJob("job", "default").Suspend(true).WorkloadPriorityClass("test").Obj(),
		},
		"update priority-class when job suspend": {
			oldJob: testingutil.MakeJob("job", "default").Suspend(true).WorkloadPriorityClass("test").Obj(),
			newJob: testingutil.MakeJob("job", "default").Suspend(true).WorkloadPriorityClass("new-test").Obj(),
		},
		"delete priority-class when job suspend": {
			oldJob:             testingutil.MakeJob("job", "default").Suspend(true).WorkloadPriorityClass("test").Obj(),
			newJob:             testingutil.MakeJob("job", "default").Suspend(true).Obj(),
			wantValidationErrs: field.ErrorList{field.Invalid(workloadPriorityClassNamePath, "", "WorkloadPriorityClass cannot be removed from a workload")},
		},
		"immutable prebuilt workload ": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				PrebuiltWorkloadLabel("old-workload").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				PrebuiltWorkloadLabel("new-workload").
				Obj(),
			wantValidationErrs: apivalidation.ValidateImmutableField("new-workload", "old-workload", prebuiltWorkloadLabelPath),
		},
		"immutable prebuilt workload annotation, WorkloadIdentifierAnnotations enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				SetAnnotation(constants.PrebuiltWorkloadAnnotation, "old-workload").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				SetAnnotation(constants.PrebuiltWorkloadAnnotation, "new-workload").
				Obj(),
			wantValidationErrs: apivalidation.ValidateImmutableField("new-workload", "old-workload", prebuiltWorkloadAnnotationPath),
		},
		"migrate from label to annotation, WorkloadIdentifierAnnotations enabled": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				PrebuiltWorkloadLabel("workload-name").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				PrebuiltWorkloadAnnotation("workload-name").
				Obj(),
			wantValidationErrs: nil,
		},
		"immutable queue name not suspend": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Label(constants.QueueLabel, "old-queue").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Label(constants.QueueLabel, "new-queue").
				Obj(),
			wantValidationErrs: apivalidation.ValidateImmutableField(kueue.LocalQueueName("new-queue"), "old-queue", queueNameLabelPath),
		},
		"queue name can changes when it is  suspend": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				Label(constants.QueueLabel, "old-queue").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				Label(constants.QueueLabel, "new-queue").
				Obj(),
			wantValidationErrs: nil,
		},
		"can update the kueue.x-k8s.io/job-min-parallelism  annotation": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "2").
				Obj(),
			wantValidationErrs: nil,
		},
		"rejects adding an empty job-min-parallelism annotation": {
			oldJob: testingutil.MakeJob("job", "default").Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(JobMinParallelismAnnotation, "").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, "", `strconv.ParseInt: parsing "": invalid syntax`),
			},
		},
		"validates kueue.x-k8s.io/job-min-parallelism annotation value (bad format)": {
			oldJob: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Parallelism(4).
				Completions(6).
				SetAnnotation(JobMinParallelismAnnotation, "NaN").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(minPodsCountAnnotationsPath, "NaN", `strconv.ParseInt: parsing "NaN": invalid syntax`),
			},
		},
		"immutable max exec time while unsuspended": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Label(constants.MaxExecTimeSecondsLabel, "10").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Label(constants.MaxExecTimeSecondsLabel, "20").
				Obj(),
			wantValidationErrs: apivalidation.ValidateImmutableField("20", "10", maxExecTimeLabelPath),
		},
		"immutable max exec time while transitioning to unsuspended": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				Label(constants.MaxExecTimeSecondsLabel, "10").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(false).
				Label(constants.MaxExecTimeSecondsLabel, "20").
				Obj(),
			wantValidationErrs: apivalidation.ValidateImmutableField("20", "10", maxExecTimeLabelPath),
		},
		"mutable max exec time while suspended": {
			oldJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				Label(constants.MaxExecTimeSecondsLabel, "10").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Suspend(true).
				Label(constants.MaxExecTimeSecondsLabel, "20").
				Obj(),
		},
		"set valid TAS request": {
			oldJob: testingutil.MakeJob("job", "default").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
		},
		"attempt to set invalid TAS request": {
			oldJob: testingutil.MakeJob("job", "default").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations"), field.OmitValueType{},
					`must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
						`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`)},
		},
		"valid slice topology request": {
			oldJob: testingutil.MakeJob("job", "default").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceSizeAnnotation, "1").
				Obj(),
		},
		"attempt to set invalid slice topology request": {
			oldJob: testingutil.MakeJob("job", "default").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Required(replicaMetaPath.Child("annotations").Key("kueue.x-k8s.io/podset-slice-size"), "must be set when 'kueue.x-k8s.io/podset-slice-required-topology' is specified"),
			},
		},
		"reject adding AdmissionGatedBy annotation after Job creation": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationPath, "cannot add admission gate after creation"),
			},
		},
		"allow removing AdmissionGatedBy annotation with single gate": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Obj(),
			wantValidationErrs: nil,
		},
		"allow removing AdmissionGatedBy annotation with multiple gates": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Obj(),
			wantValidationErrs: nil,
		},
		"allow removing one gate from AdmissionGatedBy annotation": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
				Obj(),
			wantValidationErrs: nil,
		},
		"reject injecting new gate in AdmissionGatedBy annotation": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller3").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationPath, "can only remove gates, not add new ones"),
			},
		},
		"allow reordering gates in AdmissionGatedBy annotation": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2,example.com/controller1").
				Obj(),
			wantValidationErrs: nil,
		},
		"update adding elastic job scale-up strategy atomic is allowed": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyAtomic).
				Obj(),
			wantValidationErrs: nil,
		},
		"update adding elastic job scale-up strategy partial is allowed": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"update adding scale-up strategy is ignored when partial replica scale-up gate is disabled": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
		},
		"update adding scale-up strategy without elastic-job annotation is rejected": {
			oldJob: testingutil.MakeJob("job", "default").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Forbidden(elasticJobScaleUpStrategyAnnotationPath,
					fmt.Sprintf("requires the %q annotation set to %q", workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)),
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"update adding scale-up strategy is ignored when ElasticJobsViaWorkloadSlices is disabled": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: false,
			},
		},
		"update adding invalid scale-up strategy is rejected": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "Partial").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.NotSupported(elasticJobScaleUpStrategyAnnotationPath, "Partial", []string{
					kueueconstants.ElasticJobScaleUpStrategyAtomic,
					kueueconstants.ElasticJobScaleUpStrategyPartial,
				}),
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"update adding invalid scale-up strategy is ignored when partial replica scale-up gate is disabled": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "Partial").
				Obj(),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated on update": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			wantValidationErrs:   nil,
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"changed wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected on update": {
			oldJob: testingutil.MakeJob("job", "default").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			newJob: testingutil.MakeJob("job", "default").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("metadata", "annotations").Key(constants.WaitForPodsReadyAnnotation),
					`{"timeoutSeconds":3600}`,
					"timeoutSeconds must be less than or equal to 60 seconds",
				),
			},
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"partial preemption opt-in stays valid on update": {
			oldJob: setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()),
			newJob: setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()),
			wantValidationErrs: nil,
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"adding a partial preemption opt-in is rejected on update": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			newJob: setPodFailurePolicyIgnoreDisruptionTarget(testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj()),
			wantValidationErrs: field.ErrorList{
				field.Invalid(partialPreemptionAnnotationPath, true, apivalidation.FieldImmutableErrorMsg),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"rejects adding an empty partial preemption floor": {
			oldJob: testingutil.MakeJob("job", "default").Queue("queue").Obj(),
			newJob: testingutil.MakeJob("job", "default").Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, "", "must be a non-negative integer"),
			},
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
		},
		"ignores an empty partial preemption floor when disabled": {
			oldJob: testingutil.MakeJob("job", "default").Queue("queue").Obj(),
			newJob: testingutil.MakeJob("job", "default").Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: false},
		},
		"changing the partial preemption floor to an invalid value is rejected on update": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(4).
				Completions(4).
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "1").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(4).
				Completions(4).
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "5").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, 5, "should be less than 4"),
			},
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
		},
		"partial preemption floor is revalidated when the pod count drops while suspended": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(4).
				Completions(4).
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(2).
				Completions(2).
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "3").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(partialPreemptionMinRetainedCountAnnotationPath, 3, "should be less than 2"),
			},
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
		},
		"unchanged invalid partial preemption floor does not block unrelated updates": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "abc").
				Label("team", "a").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "abc").
				Label("team", "b").
				Obj(),
			wantValidationErrs: nil,
			featureGates:       map[featuregate.Feature]bool{features.PartialPreemption: true},
		},
		"suspend update with the opt-in unchanged is rejected for a job without a podFailurePolicy": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Suspend(false).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Suspend(true).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Required(podFailurePolicyPath,
					fmt.Sprintf("must contain a rule with action %q ignoring the %q pod condition when partial preemption is enabled",
						batchv1.PodFailurePolicyActionIgnore, corev1.DisruptionTarget)),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"unsuspend update with the opt-in unchanged is rejected for a job without a podFailurePolicy": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Suspend(true).
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Indexed(true).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Suspend(false).
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Required(podFailurePolicyPath,
					fmt.Sprintf("must contain a rule with action %q ignoring the %q pod condition when partial preemption is enabled",
						batchv1.PodFailurePolicyActionIgnore, corev1.DisruptionTarget)),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:            true,
				features.ElasticJobsViaWorkloadSlices: true,
			},
		},
		"changing the partial scale-up min start count is accepted": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "2").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"adding the partial scale-up min start count is accepted": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "2").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"removing the partial scale-up min start count is accepted": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "2").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"changing the partial scale-up min start count to a negative value is rejected": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").
				Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(replicaMetaPath.Child("annotations").Key(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation), "-1", "must be a non-negative integer"),
			},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"unchanged invalid partial scale-up min start count does not block unrelated updates": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "abc").
				Label("team", "a").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "abc").
				Label("team", "b").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
		"unchanged partial scale-up min start count above the new pod count is accepted": {
			oldJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(4).
				Completions(4).
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "3").
				Obj(),
			newJob: testingutil.MakeJob("job", "default").
				Queue("queue").
				Parallelism(2).
				Completions(2).
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "3").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			gotValidationErrs, gotErr := new(JobWebhook{maxTimeoutOnWorkload: tc.maxTimeoutOnWorkload}).validateUpdate(ctx, (*Job)(tc.oldJob), (*Job)(tc.newJob))
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{})); diff != "" {
				t.Errorf("validateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantValidationErrs, gotValidationErrs, cmpopts.IgnoreFields(field.Error{})); diff != "" {
				t.Errorf("validateUpdate() validation errors mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestDefault(t *testing.T) {
	testCases := map[string]struct {
		job                        *batchv1.Job
		objs                       []runtime.Object
		queues                     []kueue.LocalQueue
		clusterQueues              []kueue.ClusterQueue
		admissionCheck             *kueue.AdmissionCheck
		manageJobsWithoutQueueName bool
		// managedJobsNamespaceSelector defaults to labels.Everything().
		managedJobsNamespaceSelector labels.Selector
		featureGates                 map[featuregate.Feature]bool
		defaultLqExist               bool
		enableIntegrations           []string
		want                         *batchv1.Job
		wantErr                      error
	}{
		"update the suspend field with 'manageJobsWithoutQueueName=false'": {
			job:  testingutil.MakeJob("job", "default").Queue("queue").Suspend(false).Obj(),
			want: testingutil.MakeJob("job", "default").Queue("queue").Obj(),
		},
		"update the suspend field 'manageJobsWithoutQueueName=true'": {
			job:                        testingutil.MakeJob("job", "default").Suspend(false).Obj(),
			manageJobsWithoutQueueName: true,
			want:                       testingutil.MakeJob("job", "default").Obj(),
		},
		"a job with a queue name in an unmanaged namespace isn't suspended": {
			job:                          testingutil.MakeJob("job", "unmanaged").Queue("queue").Suspend(false).Obj(),
			objs:                         []runtime.Object{utiltesting.MakeNamespace("unmanaged")},
			managedJobsNamespaceSelector: labels.SelectorFromSet(map[string]string{"managed-by-kueue": "true"}),
			want:                         testingutil.MakeJob("job", "unmanaged").Queue("queue").Suspend(false).Obj(),
		},
		"a job with a queue name in a managed namespace is suspended": {
			job:                          testingutil.MakeJob("job", "managed").Queue("queue").Suspend(false).Obj(),
			objs:                         []runtime.Object{utiltesting.MakeNamespaceWrapper("managed").Label("managed-by-kueue", "true").Obj()},
			managedJobsNamespaceSelector: labels.SelectorFromSet(map[string]string{"managed-by-kueue": "true"}),
			want:                         testingutil.MakeJob("job", "managed").Queue("queue").Obj(),
		},
		"no change in managed by: features.MultiKueue disabled": {
			job:          testingutil.MakeJob("job", "default").Queue("queue").Suspend(false).Obj(),
			featureGates: map[featuregate.Feature]bool{features.MultiKueue: false},
			want:         testingutil.MakeJob("job", "default").Queue("queue").Obj(),
		},
		"managed by is defaulted: queue label was set": {
			job: testingutil.MakeJob("job", "default").
				Queue("local-queue").
				Suspend(false).
				Obj(),
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			want: testingutil.MakeJob("job", "default").
				Queue("local-queue").
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
		},
		"managed by is defaulted: local queue is held": {
			job: testingutil.MakeJob("job", "default").
				Queue("local-queue").
				Suspend(false).
				Obj(),
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					StopPolicy(kueue.Hold).
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			want: testingutil.MakeJob("job", "default").
				Queue("local-queue").
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
		},
		"managed by is defaulted in a managed namespace": {
			job: testingutil.MakeJob("job", "managed").
				Queue("local-queue").
				Suspend(false).
				Obj(),
			objs:                         []runtime.Object{utiltesting.MakeNamespaceWrapper("managed").Label("managed-by-kueue", "true").Obj()},
			managedJobsNamespaceSelector: labels.SelectorFromSet(map[string]string{"managed-by-kueue": "true"}),
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "managed").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			want: testingutil.MakeJob("job", "managed").
				Queue("local-queue").
				ManagedBy(kueue.MultiKueueControllerName).
				Obj(),
		},
		"managed by isn't defaulted in an unmanaged namespace": {
			job: testingutil.MakeJob("job", "unmanaged").
				Queue("local-queue").
				Suspend(false).
				Obj(),
			objs:                         []runtime.Object{utiltesting.MakeNamespace("unmanaged")},
			managedJobsNamespaceSelector: labels.SelectorFromSet(map[string]string{"managed-by-kueue": "true"}),
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "unmanaged").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			want: testingutil.MakeJob("job", "unmanaged").
				Queue("local-queue").
				Suspend(false).
				Obj(),
		},
		"no change in managed by: user specified managed by": {
			job: testingutil.MakeJob("job", "default").
				Queue("local-queue").
				ManagedBy("example.com/foo").
				Suspend(false).
				Obj(),
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			want: testingutil.MakeJob("job", "default").
				Queue("local-queue").
				ManagedBy("example.com/foo").
				Obj(),
		},
		"invalid queue name": {
			job: testingutil.MakeJob("job", "default").
				Queue("invalid-local-queue").
				Suspend(false).
				Obj(),
			want: testingutil.MakeJob("job", "default").
				Queue("invalid-local-queue").
				Obj(),
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			job:            testingutil.MakeJob("test-job", "default").Obj(),
			want: testingutil.MakeJob("test-job", "default").
				Queue("default").
				Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			job:            testingutil.MakeJob("test-job", "default").Queue("test-queue").Obj(),
			want: testingutil.MakeJob("test-job", "default").
				Queue("test-queue").
				Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			job:            testingutil.MakeJob("test-job", "default").Obj(),
			want: testingutil.MakeJob("test-job", "default").
				Obj(),
		},
		"job is managed by Kueue managed owner, job doesn't have queue label": {
			defaultLqExist: true,
			// MPIJob callBackFunction is registered as integrations since we initialize MPIJob integration package.
			enableIntegrations: []string{"kubeflow.org/mpijob"},
			job: testingutil.MakeJob("test-job", metav1.NamespaceDefault).
				OwnerReference("owner", kfmpi.SchemeGroupVersionKind).
				Obj(),
			objs: []runtime.Object{
				testingmpijob.MakeMPIJob("owner", "default").UID("owner").Obj(),
			},
			want: testingutil.MakeJob("test-job", metav1.NamespaceDefault).
				OwnerReference("owner", kfmpi.SchemeGroupVersionKind).
				Obj(),
		},
		"job is managed by non Kueue managed owner, job has queue label": {
			defaultLqExist: true,
			job: testingutil.MakeJob("test-job", metav1.NamespaceDefault).
				OwnerReference("owner", jobsetapi.SchemeGroupVersion.WithKind("JobSet")).
				Obj(),
			want: testingutil.MakeJob("test-job", metav1.NamespaceDefault).
				OwnerReference("owner", jobsetapi.SchemeGroupVersion.WithKind("JobSet")).
				Queue("default").
				Obj(),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, log := utiltesting.ContextWithLog(t)

			clientBuilder := utiltesting.NewClientBuilder(kfmpi.AddToScheme).
				WithObjects(utiltesting.MakeNamespace("default")).
				WithRuntimeObjects(tc.objs...)
			cl := clientBuilder.Build()
			cqCache := schdcache.New(cl)
			queueManager := qcache.NewManagerForUnitTests(cl, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}

			for _, q := range tc.queues {
				// Like the LocalQueue controller, keep held LocalQueues out of the queue manager.
				if ptr.Deref(q.Spec.StopPolicy, kueue.None) != kueue.None {
					continue
				}
				if err := queueManager.AddLocalQueue(ctx, &q); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", q.Namespace, q.Name, err)
				}
			}
			for _, cq := range tc.clusterQueues {
				if err := cqCache.AddClusterQueue(ctx, &cq); err != nil {
					t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
				}
				if tc.admissionCheck != nil {
					cqCache.AddOrUpdateAdmissionCheck(log, tc.admissionCheck)
					if err := queueManager.AddClusterQueue(ctx, &cq); err != nil {
						t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
					}
				}
			}
			for _, q := range tc.queues {
				if err := cqCache.AddLocalQueue(&q); err != nil {
					t.Fatalf("Inserting queue %s/%s in cache: %v", q.Namespace, q.Name, err)
				}
			}
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, tc.enableIntegrations...))
			namespaceSelector := tc.managedJobsNamespaceSelector
			if namespaceSelector == nil {
				namespaceSelector = labels.Everything()
			}
			w := &JobWebhook{
				integrationManager:           integrationManager,
				client:                       cl,
				manageJobsWithoutQueueName:   tc.manageJobsWithoutQueueName,
				managedJobsNamespaceSelector: namespaceSelector,
				queues:                       queueManager,
				cache:                        cqCache,
			}
			gotErr := w.Default(ctx, tc.job)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Default() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, tc.job); len(diff) != 0 {
				t.Errorf("Default() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func newTestIntegrationManager(t *testing.T) *jobframework.IntegrationManager {
	t.Helper()
	manager := jobframework.NewIntegrationManager()
	for _, registerIntegration := range []func(*jobframework.IntegrationManager) error{RegisterIntegration, mpijob.RegisterIntegration} {
		if err := registerIntegration(manager); err != nil {
			t.Fatalf("RegisterIntegration() error = %v", err)
		}
	}
	return manager
}

func Test_applyWorkloadSliceSchedulingGate(t *testing.T) {
	// Test case matrix covers combinations of:
	//   - WorkloadSlice feature enabled: true or false
	//   - Job opt-in via annotation: present or absent
	tests := map[string]struct {
		featureGates map[featuregate.Feature]bool
		job          *Job
		want         []corev1.PodSchedulingGate
	}{
		"FeatureDisabledAndNotOptIn": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			job:          &Job{},
		},
		"FeatureDisabledAndOptIn": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			job: &Job{
				Annotations: map[string]string{
					workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
				},
			},
		},
		"FeatureEnabledButNotOptIn": {
			job: &Job{},
		},
		"FeatureEnabledAndOptIn": {
			job: &Job{
				Annotations: map[string]string{
					workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
				},
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							SchedulingGates: []corev1.PodSchedulingGate{
								// To assert that other gates are not removed as a side effect.
								{Name: "SomeOtherGate"},
							},
						},
					},
				},
			},
			want: []corev1.PodSchedulingGate{
				{Name: "SomeOtherGate"},
				{Name: kueue.ElasticJobSchedulingGate},
			},
		},
		"FeatureEnabledAndOptIn_SpecAlreadyContainsWorkloadSliceGate": {
			job: &Job{
				Annotations: map[string]string{
					workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
				},
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							SchedulingGates: []corev1.PodSchedulingGate{
								{Name: kueue.ElasticJobSchedulingGate},
							},
						},
					},
				},
			},
			want: []corev1.PodSchedulingGate{
				{Name: kueue.ElasticJobSchedulingGate},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tt.featureGates)
			applyWorkloadSliceSchedulingGate(tt.job)
			if diff := cmp.Diff(tt.job.Spec.Template.Spec.SchedulingGates, tt.want); diff != "" {
				t.Errorf("applyWorkloadSliceSchedulingGate() got(-),want(+): %s", diff)
			}
		})
	}
}
