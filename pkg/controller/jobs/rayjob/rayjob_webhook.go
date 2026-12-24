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
	"slices"

	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	"sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/webhook"
)

var (
	headGroupSpecsPath   = field.NewPath("spec", "rayClusterSpec", "headGroupSpec")
	headGroupMetaPath    = headGroupSpecsPath.Child("template", "metadata")
	workerGroupSpecsPath = field.NewPath("spec", "rayClusterSpec", "workerGroupSpecs")
	submitterMetaPath    = field.NewPath("spec", "submitterPodTemplate", "metadata")

	// submitterTopologyAnnotations lists the submitter Pod template annotations
	// that validateSubmitterTopologyRequest checks.
	submitterTopologyAnnotations = []string{
		kueue.PodSetRequiredTopologyAnnotation,
		kueue.PodSetPreferredTopologyAnnotation,
		kueue.PodSetUnconstrainedTopologyAnnotation,
		kueue.PodSetSliceRequiredTopologyAnnotation,
		kueue.PodSetSliceSizeAnnotation,
		kueue.PodSetSliceRequiredTopologyConstraintsAnnotation,
		kueue.PodSetGroupName,
		kueue.PodSetTopologySpreadingAnnotation,
		kueue.PodIndexOffsetAnnotation,
	}
)

type RayJobWebhook struct {
	integrationManager           *jobframework.IntegrationManager
	client                       client.Client
	queues                       *qcache.Manager
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	cache                        *schdcache.Cache
	maxTimeoutOnWorkload         *metav1.Duration
}

// SetupRayJobWebhook configures the webhook for RayJob.
func SetupRayJobWebhook(mgr ctrl.Manager, opts ...jobframework.Option) error {
	options := jobframework.ProcessOptions(opts...)
	wh := &RayJobWebhook{
		integrationManager:           options.IntegrationManager,
		client:                       mgr.GetClient(),
		queues:                       options.Queues,
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		cache:                        options.Cache,
		maxTimeoutOnWorkload:         options.MaxTimeoutOnWorkload,
	}
	obj := &rayv1.RayJob{}
	if options.NoopWebhook {
		return webhook.SetupNoopWebhook(mgr, obj)
	}
	return ctrl.NewWebhookManagedBy(mgr, obj).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(jobframework.WebhookLogConstructor(fromObject(obj).GVK(), options.RoleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-ray-io-v1-rayjob,mutating=true,failurePolicy=fail,sideEffects=None,groups=ray.io,resources=rayjobs,verbs=create,versions=v1,name=mrayjob.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*rayv1.RayJob] = &RayJobWebhook{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (w *RayJobWebhook) Default(ctx context.Context, obj *rayv1.RayJob) error {
	job := fromObject(obj)
	log := ctrl.LoggerFrom(ctx).WithName("rayjob-webhook")
	log.V(5).Info("Applying defaults")
	if err := w.integrationManager.ApplyDefaultLocalQueue(ctx, w.client, job.Object(), w.queues.DefaultLocalQueueExist, w.managedJobsNamespaceSelector); err != nil {
		return err
	}
	if err := w.integrationManager.ApplyDefaultWorkloadPriorityClass(ctx, w.client, job.Object(), w.managedJobsNamespaceSelector); err != nil {
		return err
	}
	if err := w.integrationManager.ApplyDefaultForSuspend(ctx, job, w.client, w.manageJobsWithoutQueueName, w.managedJobsNamespaceSelector); err != nil {
		return err
	}
	if err := jobframework.ApplyDefaultForManagedBy(ctx, job, w.cache, w.client, w.managedJobsNamespaceSelector, log); err != nil {
		return err
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-ray-io-v1-rayjob,mutating=false,failurePolicy=fail,sideEffects=None,groups=ray.io,resources=rayjobs,verbs=create;update,versions=v1,name=vrayjob.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*rayv1.RayJob] = &RayJobWebhook{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayJobWebhook) ValidateCreate(ctx context.Context, obj *rayv1.RayJob) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("rayjob-webhook")
	log.V(5).Info("Validating create")
	validationErrs, err := w.validateCreate(ctx, obj, w.maxTimeoutOnWorkload, true)
	if err != nil {
		return nil, err
	}
	// Validated only on create so that existing elastic jobs with required or
	// preferred topology remain updatable (e.g. by the autoscaler or Kueue) after
	// an upgrade or after enabling ElasticJobsViaWorkloadSlicesWithTAS.
	validationErrs = append(validationErrs, raycluster.ValidateElasticJobTopologyRequest(obj, obj.Spec.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath)...)
	if meta := submitterMeta(obj); meta != nil {
		validationErrs = append(validationErrs, jobframeworktas.ValidateElasticJobTopologyRequest(obj, submitterMetaPath, meta)...)
	}
	return nil, validationErrs.ToAggregate()
}

// submitterMeta returns the metadata of the submitter Pod template that the
// submitter PodSet is built from, or nil when the RayJob has no such PodSet or
// uses the default submitter template.
func submitterMeta(job *rayv1.RayJob) *metav1.ObjectMeta {
	if job.Spec.RayClusterSpec == nil || job.Spec.SubmissionMode != rayv1.K8sJobMode || job.Spec.SubmitterPodTemplate == nil {
		return nil
	}
	return &job.Spec.SubmitterPodTemplate.ObjectMeta
}

// validateSubmitterTopologyRequest checks the TAS annotations of the submitter
// Pod template, as ValidateTopologyRequest does for the head and worker groups.
// Otherwise an invalid value is only rejected when the Workload is created, and
// the RayJob stays suspended.
func validateSubmitterTopologyRequest(meta *metav1.ObjectMeta) field.ErrorList {
	allErrs := jobframeworktas.ValidateTASPodSetRequest(submitterMetaPath, meta)
	if len(allErrs) > 0 {
		return allErrs
	}
	// The submitter PodSet has a single Pod.
	return jobframeworktas.ValidateSliceSizeAnnotationUpperBound(submitterMetaPath, meta, &kueue.PodSet{Name: submitterJobPodSetName, Count: 1})
}

// submitterTopologyAnnotationsChanged reports whether the update adds the
// submitter Pod template or changes its TAS annotations.
func submitterTopologyAnnotationsChanged(oldJob, newJob *rayv1.RayJob) bool {
	newMeta := submitterMeta(newJob)
	if newMeta == nil {
		return false
	}
	oldMeta := submitterMeta(oldJob)
	if oldMeta == nil {
		return true
	}
	return slices.ContainsFunc(submitterTopologyAnnotations, func(key string) bool {
		oldValue, oldFound := oldMeta.Annotations[key]
		newValue, newFound := newMeta.Annotations[key]
		return oldFound != newFound || oldValue != newValue
	})
}

func (w *RayJobWebhook) validateCreate(ctx context.Context, job *rayv1.RayJob, maxTimeoutOnWorkload *metav1.Duration, validateSubmitterTopology bool) (field.ErrorList, error) {
	var allErrors field.ErrorList
	kueueJob := (*RayJob)(job)

	if w.manageJobsWithoutQueueName || jobframework.QueueName(kueueJob) != "" {
		spec := &job.Spec
		specPath := field.NewPath("spec")
		hasClusterSelector := len(spec.ClusterSelector) > 0
		hasRayClusterSpec := spec.RayClusterSpec != nil

		// Validate the combination of clusterSelector and RayClusterSpec
		if hasClusterSelector && hasRayClusterSpec {
			// len(spec.ClusterSelector)>0 && spec.RayClusterSpec != nil -> validation error
			allErrors = append(allErrors, field.Invalid(specPath.Child("clusterSelector"), spec.ClusterSelector, "a kueue managed job should not use an existing cluster"))
			return allErrors, nil
		}

		if hasClusterSelector && !hasRayClusterSpec {
			// len(spec.ClusterSelector)>0 && spec.RayClusterSpec == nil -> valid (skip validation)
			// RayJobs using existing clusters are not managed by Kueue
			return allErrors, nil
		}

		if !hasClusterSelector && !hasRayClusterSpec {
			// len(spec.ClusterSelector)==0 && spec.RayClusterSpec == nil -> validation error
			allErrors = append(allErrors, field.Required(specPath.Child("rayClusterSpec"), "rayClusterSpec is required for Kueue-managed jobs that don't use clusterSelector"))
			return allErrors, nil
		}
		// len(spec.ClusterSelector)==0 && spec.RayClusterSpec != nil -> valid + perform additional validation

		// Should always delete the cluster after the job has ended, otherwise it will continue to the queue's resources.
		if !spec.ShutdownAfterJobFinishes {
			allErrors = append(allErrors, field.Invalid(specPath.Child("shutdownAfterJobFinishes"), spec.ShutdownAfterJobFinishes, "a kueue managed job should delete the cluster after finishing"))
		}

		clusterSpec := spec.RayClusterSpec
		clusterSpecPath := specPath.Child("rayClusterSpec")
		rayClusterSpecErrors := raycluster.ValidateCreate(job, clusterSpec, clusterSpecPath)
		allErrors = append(allErrors, rayClusterSpecErrors...)
		if len(rayClusterSpecErrors) > 0 {
			return allErrors, nil
		}
	}

	allErrors = append(allErrors, jobframework.ValidateJobOnCreate(kueueJob, maxTimeoutOnWorkload)...)
	if features.Enabled(features.TopologyAwareScheduling) {
		validationErrs, err := w.validateTopologyRequest(ctx, job, validateSubmitterTopology)
		if err != nil {
			return nil, err
		}
		allErrors = append(allErrors, validationErrs...)
	}

	return allErrors, nil
}

// validateTopologyRequest checks the submitter annotations only when
// validateSubmitterTopology is set, so that RayJobs created before this check
// can still be updated.
func (w *RayJobWebhook) validateTopologyRequest(ctx context.Context, rayJob *rayv1.RayJob, validateSubmitterTopology bool) (field.ErrorList, error) {
	job := (*RayJob)(rayJob)
	allErrs, err := raycluster.ValidateTopologyRequest(ctx, w.client, job, rayJob.Spec.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath)
	if meta := submitterMeta(rayJob); validateSubmitterTopology && meta != nil {
		allErrs = append(allErrs, validateSubmitterTopologyRequest(meta)...)
	}
	// An invalid submitter annotation, such as a non-numeric slice size, also
	// fails building the PodSets. Report the field errors instead of that error.
	if len(allErrs) > 0 {
		return allErrs, nil
	}
	return nil, err
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayJobWebhook) ValidateUpdate(ctx context.Context, oldObj, newObj *rayv1.RayJob) (admission.Warnings, error) {
	oldJob := fromObject(oldObj)
	newJob := fromObject(newObj)
	if !jobframework.ShouldValidateRayOrSparkJobOnUpdate(oldJob, newJob, w.manageJobsWithoutQueueName) {
		return nil, nil
	}
	log := ctrl.LoggerFrom(ctx).WithName("rayjob-webhook")
	log.V(5).Info("Validating update")
	// RayJob.Skip reports a job that selects an existing cluster. It stays
	// unmanaged, so pass a nil limit and let the shared helper stay unaware of RayJob.
	maxTimeoutOnWorkload := w.maxTimeoutOnWorkload
	if newJob.Skip(ctx) {
		maxTimeoutOnWorkload = nil
	}
	allErrors := jobframework.ValidateJobOnUpdate(oldJob, newJob, w.queues.DefaultLocalQueueExist, maxTimeoutOnWorkload)
	validationErrs, err := w.validateCreate(ctx, newObj, nil, submitterTopologyAnnotationsChanged(oldObj, newObj))
	if err != nil {
		return nil, err
	}
	allErrors = append(allErrors, validationErrs...)
	return nil, allErrors.ToAggregate()
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayJobWebhook) ValidateDelete(_ context.Context, _ *rayv1.RayJob) (admission.Warnings, error) {
	return nil, nil
}
