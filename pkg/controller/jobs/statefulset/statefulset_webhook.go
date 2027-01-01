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

package statefulset

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workload"
)

type Webhook struct {
	integrationManager           *jobframework.IntegrationManager
	client                       client.Client
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	queues                       *qcache.Manager
	maxTimeoutOnWorkload         *metav1.Duration
}

func SetupWebhook(mgr ctrl.Manager, opts ...jobframework.Option) error {
	options := jobframework.ProcessOptions(opts...)
	wh := &Webhook{
		integrationManager:           options.IntegrationManager,
		client:                       mgr.GetClient(),
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		queues:                       options.Queues,
		maxTimeoutOnWorkload:         options.MaxTimeoutOnWorkload,
	}
	obj := &appsv1.StatefulSet{}
	if options.NoopWebhook {
		return webhook.SetupNoopWebhook(mgr, obj)
	}
	return ctrl.NewWebhookManagedBy(mgr, obj).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(roletracker.WebhookLogConstructor(options.RoleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-apps-v1-statefulset,mutating=true,failurePolicy=fail,sideEffects=None,groups="apps",resources=statefulsets,verbs=create;update,versions=v1,name=mstatefulset.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*appsv1.StatefulSet] = &Webhook{}

func (wh *Webhook) Default(ctx context.Context, stsObj *appsv1.StatefulSet) error {
	log := ctrl.LoggerFrom(ctx).WithName("statefulset-webhook")

	if frameworkName, managed := managedByAnotherFramework(stsObj); managed {
		log.V(3).Info("Skipping defaulting because the object is managed by another framework", "framework", frameworkName)
		return nil
	}

	ss := fromObject(stsObj)

	log.V(5).Info("Propagating queue-name")

	oldSTSObj, err := webhook.OldObjectFromContext[appsv1.StatefulSet](ctx)
	if err != nil {
		return err
	}
	// ValidateUpdate rejects adding the queue-name and priority class labels
	// to a running StatefulSet that did not have them.
	if oldSTSObj == nil || jobframework.CanApplyDefaultLocalQueue(oldSTSObj.Status.ReadyReplicas == 0, oldSTSObj) {
		if err := wh.integrationManager.ApplyDefaultLocalQueue(ctx, wh.client, ss.Object(), wh.queues.DefaultLocalQueueExist, wh.managedJobsNamespaceSelector); err != nil {
			return err
		}
	}
	if oldSTSObj == nil || jobframework.CanSetWorkloadPriorityClassName(oldSTSObj.Status.ReadyReplicas == 0, oldSTSObj) {
		if err := wh.integrationManager.ApplyDefaultWorkloadPriorityClass(ctx, wh.client, ss.Object(), wh.managedJobsNamespaceSelector); err != nil {
			return err
		}
	}
	suspend, err := wh.integrationManager.WorkloadShouldBeSuspended(
		ctx,
		ss.Object(),
		wh.client,
		wh.manageJobsWithoutQueueName,
		wh.managedJobsNamespaceSelector,
		jobframework.WithDeletingObjectTolerance(true),
	)
	if err != nil {
		return err
	}
	if suspend {
		if ss.Spec.Template.Annotations == nil {
			ss.Spec.Template.Annotations = make(map[string]string, 1)
		}
		ss.Spec.Template.Annotations[podconstants.SuspendedByParentAnnotation] = FrameworkName
	}

	return nil
}

// +kubebuilder:webhook:path=/validate-apps-v1-statefulset,mutating=false,failurePolicy=fail,sideEffects=None,groups="apps",resources=statefulsets,verbs=create;update,versions=v1,name=vstatefulset.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*appsv1.StatefulSet] = &Webhook{}

func (wh *Webhook) ValidateCreate(ctx context.Context, stsObj *appsv1.StatefulSet) (warnings admission.Warnings, err error) {
	log := ctrl.LoggerFrom(ctx).WithName("statefulset-webhook")

	if frameworkName, managed := managedByAnotherFramework(stsObj); managed {
		log.V(3).Info("Skipping create validation because the object is managed by another framework", "framework", frameworkName)
		return nil, nil
	}

	log.V(5).Info("Validating create")

	sts := fromObject(stsObj)

	allErrs := jobframework.ValidateQueueName(sts.Object())
	allErrs = append(allErrs, jobframework.ValidateElasticJobAnnotation(sts.Object(), sts.GVK())...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnCreate(sts.Object())...)
	}
	allErrs = append(allErrs, jobframework.ValidateWaitForPodsReadyAnnotation(sts.Object(), wh.maxTimeoutOnWorkload)...)

	if features.Enabled(features.TopologyAwareScheduling) {
		allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(specTemplatePath.Child("metadata"), &sts.Spec.Template.ObjectMeta)...)
		if sliceErrs := validateSliceSize(sts); len(sliceErrs) > 0 {
			suspend, err := wh.integrationManager.WorkloadShouldBeSuspended(
				ctx,
				sts.Object(),
				wh.client,
				wh.manageJobsWithoutQueueName,
				wh.managedJobsNamespaceSelector,
			)
			if err != nil {
				return nil, err
			}
			if suspend {
				allErrs = append(allErrs, sliceErrs...)
			}
		}
	}

	return nil, allErrs.ToAggregate()
}

var (
	labelsPath                 = field.NewPath("metadata", "labels")
	queueNameLabelPath         = labelsPath.Key(controllerconstants.QueueLabel)
	priorityClassNameLabelPath = labelsPath.Key(controllerconstants.WorkloadPriorityClassLabel)
	specPath                   = field.NewPath("spec")
	replicasPath               = specPath.Child("replicas")
	specTemplatePath           = specPath.Child("template")
	podSpecPath                = specTemplatePath.Child("spec")
)

func (wh *Webhook) ValidateUpdate(ctx context.Context, oldSTSObj, newSTSObj *appsv1.StatefulSet) (warnings admission.Warnings, err error) {
	log := ctrl.LoggerFrom(ctx).WithName("statefulset-webhook")

	if frameworkName, managed := managedByAnotherFramework(newSTSObj); managed {
		log.V(3).Info("Skipping update validation because the object is managed by another framework", "framework", frameworkName)
		return nil, nil
	}

	oldStatefulSet := fromObject(oldSTSObj)
	newStatefulSet := fromObject(newSTSObj)

	log.V(5).Info("Validating update")

	oldQueueName := jobframework.QueueNameForObject(oldStatefulSet.Object())
	newQueueName := jobframework.QueueNameForObject(newStatefulSet.Object())

	allErrs := jobframework.ValidateQueueName(newStatefulSet.Object())
	allErrs = append(allErrs, jobframework.ValidateElasticJobAnnotation(newStatefulSet.Object(), newStatefulSet.GVK())...)

	isSuspended := oldStatefulSet.Status.ReadyReplicas == 0
	queueErrs, err := jobframework.ValidateQueueNameUpdate(oldQueueName, newQueueName, isSuspended, func() (bool, error) {
		_, wl, err := findWorkload(ctx, wh.client, oldSTSObj)
		if err != nil {
			return false, err
		}
		return wl != nil && workload.HasQuotaReservation(wl), nil
	})
	if err != nil {
		return nil, err
	}
	allErrs = append(allErrs, queueErrs...)
	allErrs = append(allErrs, jobframework.ValidateUpdateForWorkloadPriorityClassName(
		isSuspended,
		oldStatefulSet.Object(),
		newStatefulSet.Object(),
	)...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnUpdate(oldStatefulSet.Object(), newStatefulSet.Object())...)
	}
	allErrs = append(allErrs, jobframework.ValidateWaitForPodsReadyAnnotationOnUpdate(oldStatefulSet.Object(), newStatefulSet.Object(), wh.maxTimeoutOnWorkload)...)

	suspend, err := wh.integrationManager.WorkloadShouldBeSuspended(
		ctx,
		newStatefulSet.Object(),
		wh.client,
		wh.manageJobsWithoutQueueName,
		wh.managedJobsNamespaceSelector,
		jobframework.WithDeletingObjectTolerance(true),
	)
	if err != nil {
		return nil, err
	}
	if features.Enabled(features.TopologyAwareScheduling) {
		allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(specTemplatePath.Child("metadata"), &newStatefulSet.Spec.Template.ObjectMeta)...)
		if suspend {
			allErrs = append(allErrs, validateSliceSizeOnUpdate(oldStatefulSet, newStatefulSet)...)
		}
	}

	if suspend {
		newPodSpec, oldPodSpec := &newStatefulSet.Spec.Template.Spec, &oldStatefulSet.Spec.Template.Spec
		var in workload.AdjustmentInputs
		if features.Enabled(features.ValidateEffectiveRequestsOnPodTemplateUpdate) {
			if in, err = jobframework.ResolveLimitRangeForPodSpecUpdates(
				ctx, wh.client, newStatefulSet.Namespace, jobframework.PodSpecUpdate{New: newPodSpec, Old: oldPodSpec},
			); err != nil {
				return nil, err
			}
		}
		allErrs = append(allErrs, jobframework.ValidateImmutablePodGroupPodSpec(newPodSpec, oldPodSpec, in, podSpecPath)...)

		oldReplicas := ptr.Deref(oldStatefulSet.Spec.Replicas, 1)
		newReplicas := ptr.Deref(newStatefulSet.Spec.Replicas, 1)

		// Allow only scale down to zero and scale up from zero.
		// TODO(#3279): Support custom resizes later
		if newReplicas != 0 && oldReplicas != 0 {
			allErrs = append(allErrs, apivalidation.ValidateImmutableField(
				newStatefulSet.Spec.Replicas,
				oldStatefulSet.Spec.Replicas,
				replicasPath,
			)...)
		}

		if oldReplicas == 0 && newReplicas > 0 {
			if newStatefulSet.Status.Replicas > 0 {
				// Block if pods are still terminating
				allErrs = append(allErrs, field.Forbidden(replicasPath, "scaling down is still in progress"))
			} else {
				// Block if workload is still being deleted (exists without OnHold).
				// If the workload is on hold, it is intentionally kept alive during
				// scale-to-zero and will be re-admitted on scale-up.
				_, wl, err := findWorkload(ctx, wh.client, (*appsv1.StatefulSet)(oldStatefulSet))
				if err != nil {
					return nil, err
				} else if wl != nil && !workload.IsOnHold(wl) {
					allErrs = append(allErrs, field.Forbidden(replicasPath, "workload from previous scale-down is still being deleted"))
				}
			}
		}
	}

	return warnings, allErrs.ToAggregate()
}

func (wh *Webhook) ValidateDelete(_ context.Context, _ *appsv1.StatefulSet) (warnings admission.Warnings, err error) {
	return nil, nil
}

func validateSliceSize(sts *StatefulSet) field.ErrorList {
	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	// Any slice size exceeds zero replicas, so checking it would block scaling down to zero.
	if replicas == 0 {
		return nil
	}
	return jobframeworktas.ValidateSliceSizeAnnotationUpperBound(
		specTemplatePath.Child("metadata"),
		&sts.Spec.Template.ObjectMeta,
		&kueue.PodSet{Count: replicas},
	)
}

// Check only relevant changes so that existing StatefulSets stay updatable.
// Skip terminating ones; note removing a finalizer can also default the queue name.
func validateSliceSizeOnUpdate(oldSts, newSts *StatefulSet) field.ErrorList {
	if newSts.DeletionTimestamp != nil {
		return nil
	}

	oldAnnotations, newAnnotations := oldSts.Spec.Template.Annotations, newSts.Spec.Template.Annotations

	replicasChanged := ptr.Deref(oldSts.Spec.Replicas, 1) != ptr.Deref(newSts.Spec.Replicas, 1)
	sliceSizeChanged := oldAnnotations[kueue.PodSetSliceSizeAnnotation] != newAnnotations[kueue.PodSetSliceSizeAnnotation]
	constraintsChanged := oldAnnotations[kueue.PodSetSliceRequiredTopologyConstraintsAnnotation] !=
		newAnnotations[kueue.PodSetSliceRequiredTopologyConstraintsAnnotation]
	becameManaged := jobframework.QueueNameForObject(oldSts.Object()) == "" &&
		jobframework.QueueNameForObject(newSts.Object()) != ""

	if replicasChanged || sliceSizeChanged || constraintsChanged || becameManaged {
		return validateSliceSize(newSts)
	}
	return nil
}

func GetWorkloadName(uid types.UID, statefulSetName string) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(statefulSetName, uid, gvk)
}
