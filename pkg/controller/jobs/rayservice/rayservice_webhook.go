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
	"context"
	"fmt"

	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	headGroupSpecsPath   = field.NewPath("spec", "rayClusterConfig", "headGroupSpec")
	headGroupMetaPath    = headGroupSpecsPath.Child("template", "metadata")
	workerGroupSpecsPath = field.NewPath("spec", "rayClusterConfig", "workerGroupSpecs")
	upgradeStrategyPath  = field.NewPath("spec", "upgradeStrategy", "type")
)

type RayServiceWebhook struct {
	integrationManager           *jobframework.IntegrationManager
	client                       client.Client
	queues                       *qcache.Manager
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	cache                        *schdcache.Cache
	maxTimeoutOnWorkload         *metav1.Duration
}

func fromObject(obj runtime.Object) *RayService {
	return (*RayService)(obj.(*rayv1.RayService))
}

// SetupRayServiceWebhook configures the webhook for rayv1 RayService.
func SetupRayServiceWebhook(mgr ctrl.Manager, opts ...jobframework.Option) error {
	options := jobframework.ProcessOptions(opts...)
	wh := &RayServiceWebhook{
		integrationManager:           options.IntegrationManager,
		client:                       mgr.GetClient(),
		queues:                       options.Queues,
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		cache:                        options.Cache,
		maxTimeoutOnWorkload:         options.MaxTimeoutOnWorkload,
	}
	obj := &rayv1.RayService{}
	if options.NoopWebhook {
		return webhook.SetupNoopWebhook(mgr, obj)
	}
	return ctrl.NewWebhookManagedBy(mgr, obj).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(jobframework.WebhookLogConstructor(fromObject(obj).GVK(), options.RoleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-ray-io-v1-rayservice,mutating=true,failurePolicy=fail,sideEffects=None,groups=ray.io,resources=rayservices,verbs=create,versions=v1,name=mrayservice.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*rayv1.RayService] = &RayServiceWebhook{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (w *RayServiceWebhook) Default(ctx context.Context, obj *rayv1.RayService) error {
	job := fromObject(obj)
	log := ctrl.LoggerFrom(ctx).WithName("rayservice-webhook")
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

	if raycluster.IsAnElasticJob(obj) {
		managed, err := w.integrationManager.ShouldManageJob(ctx, job, w.client, w.manageJobsWithoutQueueName, w.managedJobsNamespaceSelector)
		if err != nil {
			return err
		}
		if managed {
			raycluster.GateElasticJobTemplates(&obj.Spec.RayClusterSpec)
		}
	}

	return nil
}

// +kubebuilder:webhook:path=/validate-ray-io-v1-rayservice,mutating=false,failurePolicy=fail,sideEffects=None,groups=ray.io,resources=rayservices,verbs=create;update,versions=v1,name=vrayservice.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*rayv1.RayService] = &RayServiceWebhook{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayServiceWebhook) ValidateCreate(ctx context.Context, obj *rayv1.RayService) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("rayservice-webhook")
	log.V(10).Info("Validating create")
	validationErrs, err := w.validateCreate(ctx, obj, w.maxTimeoutOnWorkload)
	if err != nil {
		return nil, err
	}
	// Validated only on create so that existing elastic jobs with required or
	// preferred topology remain updatable (e.g. by the autoscaler or Kueue) after
	// an upgrade or after enabling ElasticJobsViaWorkloadSlicesWithTAS.
	validationErrs = append(validationErrs, raycluster.ValidateElasticJobTopologyRequest(obj, &obj.Spec.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath)...)
	// Validated only on create so that existing RayServices remain updatable
	// (e.g. unsuspend or finalizer removal by Kueue) after an upgrade.
	if w.manageJobsWithoutQueueName || jobframework.QueueName(fromObject(obj)) != "" {
		validationErrs = append(validationErrs, validateUpgradeStrategy(obj)...)
		if raycluster.IsAnElasticJob(obj) {
			var shouldValidate bool
			var err error
			if w.integrationManager != nil {
				shouldValidate, err = w.integrationManager.ShouldManageJob(ctx, fromObject(obj), w.client, w.manageJobsWithoutQueueName, w.managedJobsNamespaceSelector)
			} else {
				shouldValidate, err = jobframework.NamespaceMatchesSelector(ctx, w.client, obj.GetNamespace(), w.managedJobsNamespaceSelector)
			}
			if err != nil {
				return nil, err
			}
			if shouldValidate {
				validationErrs = append(validationErrs, raycluster.ValidateElasticJobSchedulingGates(&obj.Spec.RayClusterSpec, field.NewPath("spec", "rayClusterConfig"))...)
			}
		}
	}
	return nil, validationErrs.ToAggregate()
}

func (w *RayServiceWebhook) validateCreate(ctx context.Context, job *rayv1.RayService, maxTimeoutOnWorkload *metav1.Duration) (field.ErrorList, error) {
	var allErrors field.ErrorList
	kueueJob := (*RayService)(job)

	if w.manageJobsWithoutQueueName || jobframework.QueueName(kueueJob) != "" {
		spec := &job.Spec
		specPath := field.NewPath("spec")

		clusterSpec := &spec.RayClusterSpec
		clusterSpecPath := specPath.Child("rayClusterConfig")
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

func validateUpgradeStrategy(job *rayv1.RayService) field.ErrorList {
	if !features.Enabled(features.RayServiceValidateUpgradeStrategy) {
		return nil
	}
	strategy := job.Spec.UpgradeStrategy
	if strategy != nil && strategy.Type != nil && *strategy.Type == rayv1.RayServiceUpgradeNone {
		return nil
	}
	if raycluster.IsAnElasticJob(job) {
		return nil
	}
	return field.ErrorList{field.Forbidden(
		upgradeStrategyPath,
		fmt.Sprintf("zero-downtime upgrades require enabling the %s feature gate and setting the %q annotation to %q, or setting .spec.upgradeStrategy.type to %q to disable zero-downtime upgrades",
			features.ElasticJobsViaWorkloadSlices,
			workloadslicing.EnabledAnnotationKey,
			workloadslicing.EnabledAnnotationValue,
			rayv1.RayServiceUpgradeNone),
	)}
}

func (w *RayServiceWebhook) validateTopologyRequest(ctx context.Context, rayService *rayv1.RayService) (field.ErrorList, error) {
	job := (*RayService)(rayService)
	return raycluster.ValidateTopologyRequest(ctx, w.client, job, &rayService.Spec.RayClusterSpec, headGroupMetaPath, workerGroupSpecsPath)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayServiceWebhook) ValidateUpdate(ctx context.Context, oldObj, newObj *rayv1.RayService) (admission.Warnings, error) {
	oldJob := fromObject(oldObj)
	newJob := fromObject(newObj)
	if !jobframework.ShouldValidateRayOrSparkJobOnUpdate(oldJob, newJob, w.manageJobsWithoutQueueName) {
		return nil, nil
	}
	log := ctrl.LoggerFrom(ctx).WithName("rayservice-webhook")
	log.V(5).Info("Validating update")
	allErrors := jobframework.ValidateJobOnUpdate(oldJob, newJob, w.queues.DefaultLocalQueueExist, w.maxTimeoutOnWorkload)
	validationErrs, err := w.validateCreate(ctx, newObj, nil)
	if err != nil {
		return nil, err
	}
	allErrors = append(allErrors, validationErrs...)
	if (w.manageJobsWithoutQueueName || jobframework.QueueName(newJob) != "") && raycluster.IsAnElasticJob(newObj) {
		nsManaged, err := jobframework.NamespaceMatchesSelector(ctx, w.client, newObj.GetNamespace(), w.managedJobsNamespaceSelector)
		if err != nil {
			return nil, err
		}
		if nsManaged {
			allErrors = append(allErrors, raycluster.ValidateElasticJobSchedulingGatesUpdate(&oldObj.Spec.RayClusterSpec, &newObj.Spec.RayClusterSpec, field.NewPath("spec", "rayClusterConfig"))...)
		}
	}
	return nil, allErrors.ToAggregate()
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (w *RayServiceWebhook) ValidateDelete(ctx context.Context, obj *rayv1.RayService) (admission.Warnings, error) {
	return nil, nil
}
