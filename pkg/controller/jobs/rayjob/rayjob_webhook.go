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

	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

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
)

const (
	clusterNotDeletedMsg = "a kueue managed job should delete the cluster after finishing: set shutdownAfterJobFinishes to true, " +
		"or set deletionStrategy.deletionRules that delete the cluster on every terminal state"
	incompleteDeletionRulesMsg = "a kueue managed job should delete the cluster after finishing: deletionRules must delete the cluster " +
		"(DeleteCluster or DeleteSelf) on jobStatus SUCCEEDED, FAILED and STOPPED, and on jobDeploymentStatus Failed"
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
	validationErrs, err := w.validateCreate(ctx, obj, w.maxTimeoutOnWorkload)
	if err != nil {
		return nil, err
	}
	// Validated only on create so that existing elastic jobs with required or
	// preferred topology remain updatable (e.g. by the autoscaler or Kueue) after
	// an upgrade or after enabling ElasticJobsViaWorkloadSlicesWithTAS.
	validationErrs = append(validationErrs, raycluster.ValidateElasticJobTopologyRequest(obj, obj.Spec.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath)...)
	if obj.Spec.RayClusterSpec != nil && obj.Spec.SubmissionMode == rayv1.K8sJobMode && obj.Spec.SubmitterPodTemplate != nil {
		submitterMetaPath := field.NewPath("spec", "submitterPodTemplate", "metadata")
		validationErrs = append(validationErrs, jobframeworktas.ValidateElasticJobTopologyRequest(obj, submitterMetaPath, &obj.Spec.SubmitterPodTemplate.ObjectMeta)...)
	}
	return nil, validationErrs.ToAggregate()
}

func (w *RayJobWebhook) validateCreate(ctx context.Context, job *rayv1.RayJob, maxTimeoutOnWorkload *metav1.Duration) (field.ErrorList, error) {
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

		allErrors = append(allErrors, validateClusterDeletedAfterJobFinishes(spec, specPath)...)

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
		validationErrs, err := w.validateTopologyRequest(ctx, job)
		if err != nil {
			return nil, err
		}
		allErrors = append(allErrors, validationErrs...)
	}

	return allErrors, nil
}

// validateClusterDeletedAfterJobFinishes checks that the RayCluster is deleted
// once the job ends, through shutdownAfterJobFinishes or through deletion
// rules, so that it does not keep running after Kueue releases the quota.
// KubeRay forbids setting both.
func validateClusterDeletedAfterJobFinishes(spec *rayv1.RayJobSpec, specPath *field.Path) field.ErrorList {
	if spec.ShutdownAfterJobFinishes {
		return nil
	}
	if spec.DeletionStrategy == nil || len(spec.DeletionStrategy.DeletionRules) == 0 {
		return field.ErrorList{field.Invalid(specPath.Child("shutdownAfterJobFinishes"), spec.ShutdownAfterJobFinishes, clusterNotDeletedMsg)}
	}
	if !deletionRulesGuaranteeClusterCleanup(spec.DeletionStrategy.DeletionRules) {
		return field.ErrorList{field.Invalid(specPath.Child("deletionStrategy", "deletionRules"), spec.DeletionStrategy.DeletionRules, incompleteDeletionRulesMsg)}
	}
	return nil
}

// deletionRulesGuaranteeClusterCleanup reports whether DeleteCluster or
// DeleteSelf rules cover every terminal state of the RayJob. A jobDeploymentStatus
// Failed rule is needed because a RayJob can fail without a terminal jobStatus,
// for example when activeDeadlineSeconds is exceeded. DeleteWorkers does not
// count, because the head Pod keeps running.
//
// TODO(#18504): use the KubeRay helper for this check once Kueue depends on a
// KubeRay release that has it. KubeRay v1.8.0 rejects STOPPED rules and
// suspended RayJobs with shutdownAfterJobFinishes set to false.
func deletionRulesGuaranteeClusterCleanup(rules []rayv1.DeletionRule) bool {
	coveredJobStatuses := map[rayv1.JobStatus]bool{}
	coveredJobDeploymentStatuses := map[rayv1.JobDeploymentStatus]bool{}
	for _, rule := range rules {
		if rule.Policy != rayv1.DeleteCluster && rule.Policy != rayv1.DeleteSelf {
			continue
		}
		if rule.Condition.JobStatus != nil {
			coveredJobStatuses[*rule.Condition.JobStatus] = true
		}
		if rule.Condition.JobDeploymentStatus != nil {
			coveredJobDeploymentStatuses[*rule.Condition.JobDeploymentStatus] = true
		}
	}
	return coveredJobStatuses[rayv1.JobStatusSucceeded] &&
		coveredJobStatuses[rayv1.JobStatusFailed] &&
		coveredJobStatuses[rayv1.JobStatusStopped] &&
		coveredJobDeploymentStatuses[rayv1.JobDeploymentStatusFailed]
}

func (w *RayJobWebhook) validateTopologyRequest(ctx context.Context, rayJob *rayv1.RayJob) (field.ErrorList, error) {
	job := (*RayJob)(rayJob)
	return raycluster.ValidateTopologyRequest(ctx, w.client, job, rayJob.Spec.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath)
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
	validationErrs, err := w.validateCreate(ctx, newObj, nil)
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
