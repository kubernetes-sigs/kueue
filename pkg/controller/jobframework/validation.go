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

package jobframework

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	kftrainer "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	jobset "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const EffectiveRequestsChangedErrMessage = "containers, init containers and pod-level resources cannot change the effective resource requests of the pods while the job is managed by Kueue"

var (
	metaPath                                = field.NewPath("metadata")
	labelsPath                              = metaPath.Child("labels")
	annotationsPath                         = metaPath.Child("annotations")
	queueNameLabelPath                      = labelsPath.Key(constants.QueueLabel)
	maxExecTimeLabelPath                    = labelsPath.Key(constants.MaxExecTimeSecondsLabel)
	workloadPriorityClassNamePath           = labelsPath.Key(constants.WorkloadPriorityClassLabel)
	prebuiltWorkloadLabelPath               = labelsPath.Key(constants.PrebuiltWorkloadLabel)
	prebuiltWorkloadAnnotationPath          = annotationsPath.Key(constants.PrebuiltWorkloadAnnotation)
	elasticJobAnnotationPath                = annotationsPath.Key(workloadslicing.EnabledAnnotationKey)
	elasticJobScaleUpStrategyAnnotationPath = annotationsPath.Key(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey)
	partialPreemptionAnnotationPath         = annotationsPath.Key(kueueconstants.PartialPreemptionAnnotation)
	waitForPodsReadyAnnotationPath          = annotationsPath.Key(constants.WaitForPodsReadyAnnotation)
	supportedElasticJobScaleUpStrategies    = sets.New(kueueconstants.ElasticJobScaleUpStrategyAtomic, kueueconstants.ElasticJobScaleUpStrategyPartial)
	supportedElasticJobGVKs                 = sets.New(
		batchv1.SchemeGroupVersion.WithKind("Job").String(),
		rayv1.GroupVersion.WithKind("RayCluster").String(),
		rayv1.GroupVersion.WithKind("RayJob").String(),
		rayv1.GroupVersion.WithKind("RayService").String(),
		sparkv1beta2.GroupVersion.WithKind("SparkApplication").String(),
	)
	supportedPrebuiltWlJobGVKs = sets.New(
		batchv1.SchemeGroupVersion.WithKind("Job").String(),
		jobset.SchemeGroupVersion.WithKind("JobSet").String(),
		kftraining.SchemeGroupVersion.WithKind(kftraining.TFJobKind).String(),
		kftraining.SchemeGroupVersion.WithKind(kftraining.PaddleJobKind).String(),
		kftraining.SchemeGroupVersion.WithKind(kftraining.PyTorchJobKind).String(),
		kftraining.SchemeGroupVersion.WithKind(kftraining.XGBoostJobKind).String(),
		kftraining.SchemeGroupVersion.WithKind(kftraining.JAXJobKind).String(),
		kftrainer.SchemeGroupVersion.WithKind(kftrainer.TrainJobKind).String(),
		kfmpi.SchemeGroupVersion.WithKind(kfmpi.Kind).String(),
		rayv1.SchemeGroupVersion.WithKind("RayJob").String(),
		corev1.SchemeGroupVersion.WithKind("Pod").String(),
		rayv1.SchemeGroupVersion.WithKind("RayCluster").String(),
		rayv1.SchemeGroupVersion.WithKind("RayService").String(),
		awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind).String(),
		sparkv1beta2.GroupVersion.WithKind("SparkApplication").String(),
	)
)

// ValidateJobOnCreate encapsulates all GenericJob validations that must be performed on a Create operation
func ValidateJobOnCreate(job GenericJob, maxTimeoutOnWorkload *metav1.Duration) field.ErrorList {
	allErrs := ValidateQueueName(job.Object())
	allErrs = append(allErrs, validateCreateForPrebuiltWorkload(job)...)
	allErrs = append(allErrs, validateCreateForMaxExecTime(job)...)
	allErrs = append(allErrs, ValidateElasticJobAnnotation(job.Object(), job.GVK())...)
	allErrs = append(allErrs, ValidateWaitForPodsReadyAnnotation(job.Object(), maxTimeoutOnWorkload)...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnCreate(job.Object())...)
	}

	return allErrs
}

// ShouldValidateRayOrSparkJobOnUpdate reports whether an update must be validated.
// Jobs that Kueue does not manage are never validated on update. A job that was
// managed before the update is also validated, so removing its queue-name label
// cannot leave it running unmanaged.
func ShouldValidateRayOrSparkJobOnUpdate(oldJob, newJob GenericJob, manageJobsWithoutQueueName bool) bool {
	return manageJobsWithoutQueueName || QueueName(newJob) != "" || QueueName(oldJob) != ""
}

// ValidateJobOnUpdate encapsulates all GenericJob validations that must be performed on a Update operation
func ValidateJobOnUpdate(oldJob, newJob GenericJob, defaultQueueExist func(string) bool, maxTimeoutOnWorkload *metav1.Duration) field.ErrorList {
	allErrs := validateUpdateForQueueName(oldJob, newJob, defaultQueueExist)
	allErrs = append(allErrs, validateUpdateForPrebuiltWorkload(oldJob, newJob)...)
	allErrs = append(allErrs, validateUpdateForMaxExecTime(oldJob, newJob)...)
	allErrs = append(allErrs, validateJobUpdateForWorkloadPriorityClassName(oldJob, newJob)...)
	allErrs = append(allErrs, validatedUpdateForEnabledWorkloadSlice(oldJob, newJob)...)
	allErrs = append(allErrs, validateUpdateForPartialPreemptionAnnotation(oldJob, newJob)...)
	allErrs = append(allErrs, ValidateWaitForPodsReadyAnnotationOnUpdate(oldJob.Object(), newJob.Object(), maxTimeoutOnWorkload)...)
	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnUpdate(oldJob.Object(), newJob.Object())...)
	}

	return allErrs
}

func validateCreateForPrebuiltWorkload(job GenericJob) field.ErrorList {
	var allErrs field.ErrorList
	allErrs = append(allErrs, ValidatePrebuiltWorkloadName(job.Object())...)

	// this rule should be relaxed when its confirmed that running with a prebuilt wl is fully supported by each integration
	if PrebuiltWorkloadNameFor(job.Object()) != "" {
		gvk := job.GVK().String()
		if !supportedPrebuiltWlJobGVKs.Has(gvk) {
			allErrs = append(allErrs, field.Forbidden(GetPrebuiltWorkloadPath(job.Object()), fmt.Sprintf("Is not supported for %q", gvk)))
		}
	}
	return allErrs
}

// ValidateElasticJobAnnotation rejects the elastic-job annotation on unsupported frameworks
// and validates the optional elastic-job-scale-up-strategy annotation.
func ValidateElasticJobAnnotation(obj client.Object, gvk schema.GroupVersionKind) field.ErrorList {
	allErrs := validateElasticJobScaleUpStrategyAnnotation(obj)
	if !workloadslicing.Enabled(obj) {
		return allErrs
	}
	if !supportedElasticJobGVKs.Has(gvk.String()) {
		allErrs = append(allErrs, field.Forbidden(elasticJobAnnotationPath, fmt.Sprintf("elastic job is not supported for %q", gvk)))
	}
	return allErrs
}

// validateElasticJobScaleUpStrategyAnnotation validates kueue.x-k8s.io/elastic-job-scale-up-strategy
// only when ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp is enabled. When that gate is
// off, the annotation is allowed and ignored (any value; elastic-job is not required;
// ElasticJobsViaWorkloadSlices may be off). When the gate is on, ElasticJobsViaWorkloadSlices
// must be enabled, the job must be opted into elastic-job, and the value must be "atomic" or
// "partial". Missing annotation is valid (defaults to atomic).
func validateElasticJobScaleUpStrategyAnnotation(obj client.Object) field.ErrorList {
	annotations := obj.GetAnnotations()
	strategy, found := annotations[kueueconstants.ElasticJobScaleUpStrategyAnnotationKey]
	if !found {
		return nil
	}
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp) {
		return nil
	}

	var allErrs field.ErrorList
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		allErrs = append(allErrs, field.Forbidden(elasticJobScaleUpStrategyAnnotationPath, "requires the ElasticJobsViaWorkloadSlices feature gate"))
	}
	if annotations[workloadslicing.EnabledAnnotationKey] != workloadslicing.EnabledAnnotationValue {
		allErrs = append(allErrs, field.Forbidden(elasticJobScaleUpStrategyAnnotationPath,
			fmt.Sprintf("requires the %q annotation set to %q", workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)))
	}
	if !supportedElasticJobScaleUpStrategies.Has(strategy) {
		allErrs = append(allErrs, field.NotSupported(elasticJobScaleUpStrategyAnnotationPath, strategy, sets.List(supportedElasticJobScaleUpStrategies)))
	}
	return allErrs
}

func ValidateLabelAsCRDName(obj client.Object, crdNameLabel string) field.ErrorList {
	var allErrs field.ErrorList
	if value, exists := obj.GetLabels()[crdNameLabel]; exists {
		if errs := validation.IsDNS1123Subdomain(value); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(labelsPath.Key(crdNameLabel), value, strings.Join(errs, ",")))
		}
	}
	return allErrs
}

func ValidateAnnotationAsCRDName(obj client.Object, crdNameAnnotation string) field.ErrorList {
	var allErrs field.ErrorList
	if value, exists := obj.GetAnnotations()[crdNameAnnotation]; exists {
		if errs := validation.IsDNS1123Subdomain(value); len(errs) > 0 {
			allErrs = append(allErrs, field.Invalid(annotationsPath.Key(crdNameAnnotation), value, strings.Join(errs, ",")))
		}
	}
	return allErrs
}

func ValidatePrebuiltWorkloadName(obj client.Object) field.ErrorList {
	prebuiltAnnotation := obj.GetAnnotations()[constants.PrebuiltWorkloadAnnotation]
	if (features.Enabled(features.WorkloadIdentifierAnnotations) || len(prebuiltAnnotation) > validation.LabelValueMaxLength) && prebuiltAnnotation != "" {
		return ValidateAnnotationAsCRDName(obj, constants.PrebuiltWorkloadAnnotation)
	}
	return ValidateLabelAsCRDName(obj, constants.PrebuiltWorkloadLabel)
}

func ValidateQueueName(obj client.Object) field.ErrorList {
	var allErrs field.ErrorList
	allErrs = append(allErrs, ValidateLabelAsCRDName(obj, constants.QueueLabel)...)
	return allErrs
}

// ValidateQueueNameUpdate checks whether a queue change is allowed for a job with existing Workloads.
// hasQuotaReservation is called only when the queue changes to a nonempty value while the job is suspended.
// This check is not atomic with quota reservation or subsequent Workload updates.
func ValidateQueueNameUpdate(oldQueueName, newQueueName kueue.LocalQueueName, isSuspended bool, hasQuotaReservation func() (bool, error)) (field.ErrorList, error) {
	if newQueueName == oldQueueName {
		return nil, nil
	}
	if !isSuspended || newQueueName == "" {
		return apivalidation.ValidateImmutableField(newQueueName, oldQueueName, queueNameLabelPath), nil
	}
	reserved, err := hasQuotaReservation()
	if err != nil {
		return nil, err
	}
	if reserved {
		return apivalidation.ValidateImmutableField(newQueueName, oldQueueName, queueNameLabelPath), nil
	}
	return nil, nil
}

func validateUpdateForQueueName(oldJob, newJob GenericJob, defaultQueueExist func(string) bool) field.ErrorList {
	var allErrs field.ErrorList
	if !newJob.IsSuspended() {
		allErrs = append(allErrs, apivalidation.ValidateImmutableField(QueueName(newJob), QueueName(oldJob), queueNameLabelPath)...)
	} else if newQueueName := QueueName(newJob); newQueueName != "" && newQueueName != QueueName(oldJob) {
		// Only a changed value is validated, so jobs already persisted with an invalid
		// queue-name stay updatable, e.g. for finalizer removal. An empty value removes
		// the queue and is handled below.
		allErrs = append(allErrs, ValidateQueueName(newJob.Object())...)
	}
	if QueueName(newJob) == "" && QueueName(oldJob) != "" && defaultQueueExist(oldJob.Object().GetNamespace()) {
		allErrs = append(allErrs, field.Invalid(queueNameLabelPath, "", "queue-name must not be empty in namespace with default queue"))
	}

	return allErrs
}

func validateUpdateForPrebuiltWorkload(oldJob, newJob GenericJob) field.ErrorList {
	if newJob.IsSuspended() || workloadslicing.Enabled(oldJob.Object()) {
		return validateCreateForPrebuiltWorkload(newJob)
	}

	oldWlName := PrebuiltWorkloadNameFor(oldJob.Object())
	newWlName := PrebuiltWorkloadNameFor(newJob.Object())
	return apivalidation.ValidateImmutableField(newWlName, oldWlName, GetPrebuiltWorkloadPath(newJob.Object()))
}

func validateJobUpdateForWorkloadPriorityClassName(oldJob, newJob GenericJob) field.ErrorList {
	return ValidateUpdateForWorkloadPriorityClassName(newJob.IsSuspended(), oldJob.Object(), newJob.Object())
}

// validatedUpdateForEnabledWorkloadSlice validates that the workload-slicing toggle remains immutable on update.
//
// It compares the boolean returned by workloadslicing.Enabled for the old and new Job objects.
// If the value changed, it returns a field.ErrorList with a single field.Invalid pointing at
// annotations[workloadslicing.EnabledAnnotationKey] and using apivalidation.FieldImmutableErrorMsg.
// If the value did not change, // it returns nil.
func validatedUpdateForEnabledWorkloadSlice(oldJob, newJob GenericJob) field.ErrorList {
	if oldEnabled, newEnabled := workloadslicing.Enabled(oldJob.Object()), workloadslicing.Enabled(newJob.Object()); oldEnabled != newEnabled {
		return field.ErrorList{field.Invalid(elasticJobAnnotationPath, newEnabled, apivalidation.FieldImmutableErrorMsg)}
	}
	return nil
}

// validateUpdateForPartialPreemptionAnnotation validates that the partial-preemption opt-in
// remains immutable on update.
//
// It compares the opt-in state (PartialPreemption feature gate and the
// kueue.x-k8s.io/partial-preemption annotation) for the old and new Job objects.
// If the value changed, it returns a field.ErrorList with a single field.Invalid pointing at
// annotations[kueue.x-k8s.io/partial-preemption] and using apivalidation.FieldImmutableErrorMsg.
// If the value did not change, it returns nil. The immutability keeps the copy Kueue stamps on
// the Workload in sync with the Job, so the scheduler never partially preempts an opted-out Job
// or fully preempts an opted-in one.
func validateUpdateForPartialPreemptionAnnotation(oldJob, newJob GenericJob) field.ErrorList {
	oldEnabled := features.Enabled(features.PartialPreemption) &&
		oldJob.Object().GetAnnotations()[kueueconstants.PartialPreemptionAnnotation] == "true"
	newEnabled := features.Enabled(features.PartialPreemption) &&
		newJob.Object().GetAnnotations()[kueueconstants.PartialPreemptionAnnotation] == "true"
	if oldEnabled != newEnabled {
		return field.ErrorList{field.Invalid(partialPreemptionAnnotationPath, newEnabled, apivalidation.FieldImmutableErrorMsg)}
	}
	return nil
}

// CanSetWorkloadPriorityClassName reports whether an update can leave the
// WorkloadPriorityClass label set. Jobs, StatefulSets and LeaderWorkerSets cannot
// add the label to a non-suspended (running) workload that did not have it before
// the update. Deployments allow adding it explicitly, so for them this only decides
// whether the default WorkloadPriorityClass is applied on an update.
func CanSetWorkloadPriorityClassName(isSuspended bool, oldObj client.Object) bool {
	return isSuspended || !IsWorkloadPriorityClassNameEmpty(oldObj)
}

func ValidateUpdateForWorkloadPriorityClassName(isSuspended bool, oldObj, newObj client.Object) field.ErrorList {
	if !CanSetWorkloadPriorityClassName(isSuspended, oldObj) && !IsWorkloadPriorityClassNameEmpty(newObj) {
		return field.ErrorList{field.Invalid(workloadPriorityClassNamePath, WorkloadPriorityClassName(newObj), "WorkloadPriorityClass cannot be added to a non-suspended workload")}
	}
	return ValidateWorkloadPriorityClassNameNotRemoved(oldObj, newObj)
}

// ValidateWorkloadPriorityClassNameNotRemoved rejects an update that removes the
// WorkloadPriorityClass label, regardless of whether the workload is running.
// It does not restrict adding or changing the label.
func ValidateWorkloadPriorityClassNameNotRemoved(oldObj, newObj client.Object) field.ErrorList {
	if IsWorkloadPriorityClassNameEmpty(newObj) && !IsWorkloadPriorityClassNameEmpty(oldObj) {
		return field.ErrorList{field.Invalid(workloadPriorityClassNamePath, WorkloadPriorityClassName(newObj), "WorkloadPriorityClass cannot be removed from a workload")}
	}
	return nil
}

func validateCreateForMaxExecTime(job GenericJob) field.ErrorList {
	if strVal, found := job.Object().GetLabels()[constants.MaxExecTimeSecondsLabel]; found {
		v, err := strconv.Atoi(strVal)
		if err != nil {
			return field.ErrorList{field.Invalid(maxExecTimeLabelPath, strVal, err.Error())}
		}

		if v <= 0 {
			return field.ErrorList{field.Invalid(maxExecTimeLabelPath, v, "should be greater than 0")}
		}

		// MaximumExecutionTimeSecondsForObject parses the label as a 32-bit value
		// and Workload.spec.maximumExecutionTimeSeconds is an int32, so a larger
		// value would be silently dropped and the job would run without a limit.
		if v > math.MaxInt32 {
			return field.ErrorList{field.Invalid(maxExecTimeLabelPath, v, fmt.Sprintf("should be less than or equal to %d", math.MaxInt32))}
		}
	}
	return nil
}

func validateUpdateForMaxExecTime(oldJob, newJob GenericJob) field.ErrorList {
	newValue, newFound := newJob.Object().GetLabels()[constants.MaxExecTimeSecondsLabel]
	oldValue, oldFound := oldJob.Object().GetLabels()[constants.MaxExecTimeSecondsLabel]
	if oldFound == newFound && oldValue == newValue {
		return nil
	}
	if !newJob.IsSuspended() || !oldJob.IsSuspended() {
		return field.ErrorList{field.Invalid(maxExecTimeLabelPath, newValue, apivalidation.FieldImmutableErrorMsg)}
	}
	// Only a changed value is validated, so jobs already persisted with an invalid
	// value stay updatable, e.g. for finalizer removal.
	return validateCreateForMaxExecTime(newJob)
}

// ValidateImmutablePodGroupPodSpec validates an update of the PodSpec of a
// serving workload that Kueue manages. It rejects changes to the fields that
// the role hash is computed from and, when the
// ValidateEffectiveRequestsOnPodTemplateUpdate feature gate is enabled, changes
// to the effective requests of the pods.
func ValidateImmutablePodGroupPodSpec(
	newPodSpec, oldPodSpec *corev1.PodSpec,
	in workload.AdjustmentInputs,
	fieldPath *field.Path,
) field.ErrorList {
	if errs := ValidateImmutablePodGroupPodSpecShape(newPodSpec, oldPodSpec, fieldPath); len(errs) != 0 {
		return errs
	}
	if !features.Enabled(features.ValidateEffectiveRequestsOnPodTemplateUpdate) {
		return nil
	}
	return ValidateImmutablePodEffectiveRequests(newPodSpec, oldPodSpec, in, fieldPath)
}

// ValidateImmutablePodGroupPodSpecShape rejects changes to the fields of the
// PodSpec that the role hash is computed from.
func ValidateImmutablePodGroupPodSpecShape(newPodSpec, oldPodSpec *corev1.PodSpec, fieldPath *field.Path) field.ErrorList {
	return validateImmutablePodGroupPodSpecPath(utilpod.SpecShape(newPodSpec), utilpod.SpecShape(oldPodSpec), fieldPath)
}

// ValidateImmutablePodEffectiveRequests rejects an update of the PodSpec that
// changes the effective requests of the pods, computed with the given inputs.
func ValidateImmutablePodEffectiveRequests(newPodSpec, oldPodSpec *corev1.PodSpec, in workload.AdjustmentInputs, fieldPath *field.Path) field.ErrorList {
	changes := workload.EffectiveRequestsChanges(newPodSpec, oldPodSpec, in)
	if len(changes) == 0 {
		return nil
	}
	return field.ErrorList{field.Forbidden(fieldPath, fmt.Sprintf(
		"%s (per pod: %s)", EffectiveRequestsChangedErrMessage, strings.Join(changes, ", "),
	))}
}

type PodSpecUpdate struct {
	New, Old *corev1.PodSpec
}

// ResolveLimitRangeForPodSpecUpdates returns the inputs to compute the effective requests
// of the pods of the updated PodSpecs with. It lists the LimitRanges of the
// namespace only when an update changes the fields that the effective requests
// depend on, because otherwise the effective requests cannot change.
func ResolveLimitRangeForPodSpecUpdates(ctx context.Context, c client.Client, namespace string, updates ...PodSpecUpdate) (workload.AdjustmentInputs, error) {
	var in workload.AdjustmentInputs
	if !slices.ContainsFunc(updates, func(u PodSpecUpdate) bool { return !sameEffectiveRequestInputs(u.New, u.Old) }) {
		return in, nil
	}
	var err error
	in.LimitRangeSummary, err = workload.ResolveLimitRangeSummary(ctx, c, namespace)
	return in, err
}

// sameEffectiveRequestInputs reports whether the fields that the effective
// requests of the pods depend on are unchanged.
func sameEffectiveRequestInputs(newPodSpec, oldPodSpec *corev1.PodSpec) bool {
	sameInitContainers := slices.EqualFunc(newPodSpec.InitContainers, oldPodSpec.InitContainers, func(new, old corev1.Container) bool {
		return apiequality.Semantic.DeepEqual(new.Resources, old.Resources) &&
			ptr.Equal(new.RestartPolicy, old.RestartPolicy)
	})
	sameContainers := slices.EqualFunc(newPodSpec.Containers, oldPodSpec.Containers, func(new, old corev1.Container) bool {
		return apiequality.Semantic.DeepEqual(new.Resources, old.Resources)
	})
	samePodResources := apiequality.Semantic.DeepEqual(newPodSpec.Resources, oldPodSpec.Resources)

	return sameInitContainers && sameContainers && samePodResources
}

// hasWaitForPodsReadyAnnotationChanged reports whether the parsed WaitForPodsReady
// annotation configuration differs between oldObj and newObj. It compares the
// raw strings first and parse only when they differ.
func hasWaitForPodsReadyAnnotationChanged(oldObj, newObj client.Object) bool {
	oldValue := oldObj.GetAnnotations()[constants.WaitForPodsReadyAnnotation]
	newValue := newObj.GetAnnotations()[constants.WaitForPodsReadyAnnotation]
	if oldValue == newValue {
		return false
	}
	newCfg, err := waitforpodsready.ParseAnnotation(newValue)
	if err != nil {
		return true
	}
	oldCfg, err := waitforpodsready.ParseAnnotation(oldValue)
	if err != nil || !apiequality.Semantic.DeepEqual(oldCfg, newCfg) {
		return true
	}
	return false
}

// becomesManaged reports whether newObj becomes managed on this update by
// gaining a queue-name label. The check applies to every integration, not only
// Ray and Spark. An object that already has a queue-name is already managed.
// With manageJobsWithoutQueueName, an object is managed before it has the label,
// so gaining the label is not the only way an object becomes managed.
func becomesManaged(oldObj, newObj client.Object) bool {
	return QueueNameForObject(oldObj) == "" && QueueNameForObject(newObj) != ""
}

// ValidateWaitForPodsReadyAnnotationOnUpdate checks the annotation when its
// parsed value changes, or when the object becomes managed (see becomesManaged).
// Updates to unmanaged Ray and Spark objects are not validated, so an annotation
// above maxTimeoutOnWorkload can be stored until the queue-name label is added.
// An unchanged annotation on an already managed object is not rechecked, so a
// lowered maxTimeoutOnWorkload does not block later updates such as suspension.
func ValidateWaitForPodsReadyAnnotationOnUpdate(oldObj, newObj client.Object, maxTimeoutOnWorkload *metav1.Duration) field.ErrorList {
	if !features.Enabled(features.WorkloadLevelWaitForPodsReady) {
		return nil
	}
	if !hasWaitForPodsReadyAnnotationChanged(oldObj, newObj) && !becomesManaged(oldObj, newObj) {
		return nil
	}
	return ValidateWaitForPodsReadyAnnotation(newObj, maxTimeoutOnWorkload)
}

func ValidateWaitForPodsReadyAnnotation(obj client.Object, maxTimeoutOnWorkload *metav1.Duration) field.ErrorList {
	if !waitforpodsready.WorkloadLevelWaitForPodsReadyEnabled() {
		return nil
	}
	annotationValue, exists := obj.GetAnnotations()[constants.WaitForPodsReadyAnnotation]
	if !exists || annotationValue == "" {
		return nil
	}
	cfg, err := waitforpodsready.ParseAnnotation(annotationValue)
	if err != nil {
		return field.ErrorList{field.Invalid(waitForPodsReadyAnnotationPath, annotationValue, fmt.Sprintf("must be a valid JSON object: %v", err))}
	}
	return validateWaitForPodsReadyConfig(cfg, annotationValue, maxTimeoutOnWorkload)
}

// validateWaitForPodsReadyConfig checks the values of an already parsed
// wait-for-pods-ready annotation. It does not check the feature gate.
func validateWaitForPodsReadyConfig(cfg *waitforpodsready.WorkloadLevelConfig, annotationValue string, maxTimeoutOnWorkload *metav1.Duration) field.ErrorList {
	var allErrs field.ErrorList
	if cfg != nil {
		if cfg.Timeout == nil && cfg.RecoveryTimeout == nil {
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyAnnotationPath, annotationValue, "at least one of timeoutSeconds or recoveryTimeoutSeconds must be set"))
		}
		if cfg.Timeout != nil && *cfg.Timeout <= 0 {
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyAnnotationPath, annotationValue, "timeoutSeconds must be greater than 0"))
		}
		if cfg.RecoveryTimeout != nil && *cfg.RecoveryTimeout <= 0 {
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyAnnotationPath, annotationValue, "recoveryTimeoutSeconds must be greater than 0 seconds"))
		}
		if maxTimeoutOnWorkload != nil && cfg.Timeout != nil && *cfg.Timeout > maxTimeoutOnWorkload.Duration {
			errMsg := fmt.Sprintf("timeoutSeconds must be less than or equal to %d seconds", int64(maxTimeoutOnWorkload.Seconds()))
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyAnnotationPath, annotationValue, errMsg))
		}
		if maxTimeoutOnWorkload != nil && cfg.RecoveryTimeout != nil && *cfg.RecoveryTimeout > maxTimeoutOnWorkload.Duration {
			errMsg := fmt.Sprintf("recoveryTimeoutSeconds must be less than or equal to %d seconds", int64(maxTimeoutOnWorkload.Seconds()))
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyAnnotationPath, annotationValue, errMsg))
		}
	}

	return allErrs
}

// parseValidWaitForPodsReady returns the WaitForPodsReady configuration from the
// annotation on obj, or an error when the webhook would reject the annotation.
// An object created while WorkloadLevelWaitForPodsReady was disabled can carry
// such an annotation, and copying it to the Workload spec would make the API
// server reject the Workload. The maximum timeout is a webhook policy that the
// Workload API does not enforce, so it is not checked here.
func parseValidWaitForPodsReady(obj client.Object) (*kueue.WaitForPodsReady, error) {
	annotationValue := obj.GetAnnotations()[constants.WaitForPodsReadyAnnotation]
	cfg, err := waitforpodsready.ParseAnnotation(annotationValue)
	if err != nil {
		return nil, err
	}
	if errs := validateWaitForPodsReadyConfig(cfg, annotationValue, nil); len(errs) > 0 {
		return nil, errs.ToAggregate()
	}
	return waitforpodsready.ToWaitForPodsReady(cfg), nil
}

func validateImmutablePodGroupPodSpecPath(newShape, oldShape map[string]any, fieldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	fields := sets.New[string]()
	fields.Insert(slices.Collect(maps.Keys(newShape))...)
	fields.Insert(slices.Collect(maps.Keys(oldShape))...)

	for _, fieldName := range fields.UnsortedList() {
		childFieldPath := fieldPath.Child(fieldName)

		switch newValue := newShape[fieldName].(type) {
		case []map[string]any:
			oldValue := oldShape[fieldName].([]map[string]any)

			if len(newValue) != len(oldValue) {
				allErrs = append(allErrs, apivalidation.ValidateImmutableField(newValue, oldValue, childFieldPath)...)
				continue
			}

			for i := range newValue {
				allErrs = append(allErrs, validateImmutablePodGroupPodSpecPath(newValue[i], oldValue[i], childFieldPath.Index(i))...)
			}
		case map[string]any:
			oldValue := oldShape[fieldName].(map[string]any)
			allErrs = append(allErrs, validateImmutablePodGroupPodSpecPath(newValue, oldValue, childFieldPath)...)
		default:
			allErrs = append(allErrs, apivalidation.ValidateImmutableField(newShape[fieldName], oldShape[fieldName], childFieldPath)...)
		}
	}

	return allErrs
}

func IsWorkloadPriorityClassNameEmpty(obj client.Object) bool {
	return WorkloadPriorityClassName(obj) == ""
}

func GetPrebuiltWorkloadPath(obj client.Object) *field.Path {
	prebuiltWorkloadAnnotation := obj.GetAnnotations()[constants.PrebuiltWorkloadAnnotation]
	if (features.Enabled(features.WorkloadIdentifierAnnotations) || len(prebuiltWorkloadAnnotation) > validation.LabelValueMaxLength) && prebuiltWorkloadAnnotation != "" {
		return prebuiltWorkloadAnnotationPath
	}
	return prebuiltWorkloadLabelPath
}
