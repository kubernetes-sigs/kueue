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
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	headGroupSpecsPath   = field.NewPath("spec", "headGroupSpec")
	headGroupMetaPath    = headGroupSpecsPath.Child("template", "metadata")
	workerGroupSpecsPath = field.NewPath("spec", "workerGroupSpecs")
)

type RayClusterWebhook struct {
	integrationManager           *jobframework.IntegrationManager
	client                       client.Client
	queues                       *qcache.Manager
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	cache                        *schdcache.Cache
	maxTimeoutOnWorkload         *metav1.Duration
}

// SetupRayClusterWebhook configures the webhook for rayv1 RayCluster.
func SetupRayClusterWebhook(mgr ctrl.Manager, opts ...jobframework.Option) error {
	options := jobframework.ProcessOptions(opts...)
	wh := &RayClusterWebhook{
		integrationManager:           options.IntegrationManager,
		client:                       mgr.GetClient(),
		queues:                       options.Queues,
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		cache:                        options.Cache,
		maxTimeoutOnWorkload:         options.MaxTimeoutOnWorkload,
	}
	obj := &rayv1.RayCluster{}
	if options.NoopWebhook {
		return webhook.SetupNoopWebhook(mgr, obj)
	}
	return ctrl.NewWebhookManagedBy(mgr, obj).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(jobframework.WebhookLogConstructor(fromObject(obj).GVK(), options.RoleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-ray-io-v1-raycluster,mutating=true,failurePolicy=fail,sideEffects=None,groups=ray.io,resources=rayclusters,verbs=create,versions=v1,name=mraycluster.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*rayv1.RayCluster] = &RayClusterWebhook{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (w *RayClusterWebhook) Default(ctx context.Context, obj *rayv1.RayCluster) error {
	job := fromObject(obj)
	log := ctrl.LoggerFrom(ctx).WithName("raycluster-webhook")
	log.V(10).Info("Applying defaults")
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

	if IsAnElasticJob(obj) {
		managed, err := w.shouldGateElasticJob(ctx, obj)
		if err != nil {
			return err
		}
		if managed {
			GateElasticJobTemplates(&job.Spec)
		}
	}

	return nil
}

func (w *RayClusterWebhook) shouldGateElasticJob(ctx context.Context, obj *rayv1.RayCluster) (bool, error) {
	nsManaged, err := jobframework.NamespaceMatchesSelector(ctx, w.client, obj.GetNamespace(), w.managedJobsNamespaceSelector)
	if err != nil || !nsManaged {
		return false, err
	}
	if w.integrationManager == nil {
		return w.manageJobsWithoutQueueName || jobframework.QueueName(fromObject(obj)) != "", nil
	}
	job := fromObject(obj)
	managed, err := w.integrationManager.ShouldManageJob(ctx, job, w.client, w.manageJobsWithoutQueueName, w.managedJobsNamespaceSelector)
	if err != nil || managed {
		return managed, err
	}
	if jobframework.SkipCheckForDeletedObject(obj) {
		return false, nil
	}
	// Child RayClusters created from a Kueue-managed RayJob/RayService return
	// managed=false from ShouldManageJob, but their templates still need the
	// gate when the ancestor is elastic so they satisfy validation and get
	// ungated from the parent's Workload.
	ancestor, err := w.integrationManager.FindAncestorJobManagedByKueue(ctx, w.client, obj, w.manageJobsWithoutQueueName)
	if err != nil || ancestor == nil {
		return false, err
	}
	return workloadslicing.Enabled(ancestor), nil
}

// +kubebuilder:webhook:path=/validate-ray-io-v1-raycluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=ray.io,resources=rayclusters,verbs=create;update,versions=v1,name=vraycluster.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*rayv1.RayCluster] = &RayClusterWebhook{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayClusterWebhook) ValidateCreate(ctx context.Context, obj *rayv1.RayCluster) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("raycluster-webhook")
	log.V(10).Info("Validating create")
	validationErrs, err := w.validateCreate(ctx, obj, w.maxTimeoutOnWorkload)
	if err != nil {
		return nil, err
	}
	// Validated only on create so that existing elastic jobs with required or
	// preferred topology remain updatable (e.g. by the autoscaler or Kueue) after
	// an upgrade or after enabling ElasticJobsViaWorkloadSlicesWithTAS.
	validationErrs = append(validationErrs, ValidateElasticJobTopologyRequest(obj, &obj.Spec, headGroupMetaPath, workerGroupSpecsPath)...)
	if (w.manageJobsWithoutQueueName || jobframework.QueueName(fromObject(obj)) != "") && IsAnElasticJob(obj) {
		shouldGate, err := w.shouldGateElasticJob(ctx, obj)
		if err != nil {
			return nil, err
		}
		if shouldGate {
			validationErrs = append(validationErrs, ValidateElasticJobSchedulingGates(&obj.Spec, field.NewPath("spec"))...)
		}
	}
	return nil, validationErrs.ToAggregate()
}

func (w *RayClusterWebhook) validateCreate(ctx context.Context, job *rayv1.RayCluster, maxTimeoutOnWorkload *metav1.Duration) (field.ErrorList, error) {
	var allErrors field.ErrorList
	kueueJob := (*RayCluster)(job)

	if w.manageJobsWithoutQueueName || jobframework.QueueName(kueueJob) != "" {
		spec := &job.Spec
		specPath := field.NewPath("spec")

		allErrors = append(allErrors, ValidateCreate(job, spec, specPath)...)
	}

	allErrors = append(allErrors, jobframework.ValidateJobOnCreate(kueueJob, maxTimeoutOnWorkload)...)
	if features.Enabled(features.TopologyAwareScheduling) {
		validationErrs, err := w.validateTopologyRequest(ctx, kueueJob)
		if err != nil {
			return nil, err
		}
		allErrors = append(allErrors, validationErrs...)
	}

	return allErrors, nil
}

func (w *RayClusterWebhook) validateTopologyRequest(ctx context.Context, rayJob *RayCluster) (field.ErrorList, error) {
	var allErrs field.ErrorList

	podSets, podSetsErr := jobframework.JobPodSets(ctx, rayJob, nil)
	allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(headGroupMetaPath, &rayJob.Spec.HeadGroupSpec.Template.ObjectMeta)...)
	if podSetsErr == nil {
		allErrs = append(allErrs, jobframeworktas.ValidatePodSetGroupingTopology(podSets, buildPodSetAnnotationsPathByNameMap(&rayJob.Spec, headGroupMetaPath, workerGroupSpecsPath))...)
		for i, p := range podSets {
			switch p.Name {
			case headGroupPodSetName:
				allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(headGroupMetaPath, &p.Template.ObjectMeta, &p)...)
			default:
				// the raycluster PodSets function places the worker podsets from index 1
				workerGroupMetaPath := workerGroupSpecsPath.Index(i-1).Child("template", "metadata")
				allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(workerGroupMetaPath, &p.Template.ObjectMeta)...)
				allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(workerGroupMetaPath, &p.Template.ObjectMeta, &p)...)
			}
		}
	}

	if len(allErrs) > 0 {
		return allErrs, nil
	}

	return nil, podSetsErr
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayClusterWebhook) ValidateUpdate(ctx context.Context, oldObj, newObj *rayv1.RayCluster) (admission.Warnings, error) {
	oldJob := fromObject(oldObj)
	newJob := fromObject(newObj)
	if !jobframework.ShouldValidateRayOrSparkJobOnUpdate(oldJob, newJob, w.manageJobsWithoutQueueName) {
		return nil, nil
	}
	log := ctrl.LoggerFrom(ctx).WithName("raycluster-webhook")
	log.V(5).Info("Validating update")
	allErrors := jobframework.ValidateJobOnUpdate(oldJob, newJob, w.queues.DefaultLocalQueueExist, w.maxTimeoutOnWorkload)
	validationErrs, err := w.validateCreate(ctx, newObj, nil)
	if err != nil {
		return nil, err
	}
	allErrors = append(allErrors, validationErrs...)
	if (w.manageJobsWithoutQueueName || jobframework.QueueName(newJob) != "") && IsAnElasticJob(newObj) {
		shouldGate, err := w.shouldGateElasticJob(ctx, newObj)
		if err != nil {
			return nil, err
		}
		if shouldGate {
			allErrors = append(allErrors, ValidateElasticJobSchedulingGatesUpdate(&oldObj.Spec, &newObj.Spec, field.NewPath("spec"))...)
		}
	}
	return nil, allErrors.ToAggregate()
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayClusterWebhook) ValidateDelete(_ context.Context, _ *rayv1.RayCluster) (admission.Warnings, error) {
	return nil, nil
}
