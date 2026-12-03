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

package leaderworkerset

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/podset"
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
	obj := &leaderworkersetv1.LeaderWorkerSet{}
	if options.NoopWebhook {
		return webhook.SetupNoopWebhook(mgr, obj)
	}
	return ctrl.NewWebhookManagedBy(mgr, obj).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(roletracker.WebhookLogConstructor(options.RoleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-leaderworkerset-x-k8s-io-v1-leaderworkerset,mutating=true,failurePolicy=fail,sideEffects=None,groups="leaderworkerset.x-k8s.io",resources=leaderworkersets,verbs=create;update,versions=v1,name=mleaderworkerset.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*leaderworkersetv1.LeaderWorkerSet] = &Webhook{}

func (wh *Webhook) Default(ctx context.Context, obj *leaderworkersetv1.LeaderWorkerSet) error {
	lws := fromObject(obj)
	log := ctrl.LoggerFrom(ctx).WithName("leaderworkerset-webhook")
	log.V(5).Info("Applying defaults")

	oldLWSObj, err := webhook.OldObjectFromContext[leaderworkersetv1.LeaderWorkerSet](ctx)
	if err != nil {
		return err
	}
	// ValidateUpdate rejects adding the queue-name and priority class labels
	// to a running LeaderWorkerSet that did not have them.
	if oldLWSObj == nil || jobframework.CanApplyDefaultLocalQueue(oldLWSObj.Status.ReadyReplicas == 0, oldLWSObj) {
		if err := wh.integrationManager.ApplyDefaultLocalQueue(ctx, wh.client, obj, wh.queues.DefaultLocalQueueExist, wh.managedJobsNamespaceSelector); err != nil {
			return err
		}
	}
	if oldLWSObj == nil || jobframework.CanSetWorkloadPriorityClassName(oldLWSObj.Status.ReadyReplicas == 0, oldLWSObj) {
		if err := wh.integrationManager.ApplyDefaultWorkloadPriorityClass(ctx, wh.client, obj, wh.managedJobsNamespaceSelector); err != nil {
			return err
		}
	}
	suspend, err := wh.integrationManager.WorkloadShouldBeSuspended(
		ctx,
		lws.Object(),
		wh.client,
		wh.manageJobsWithoutQueueName,
		wh.managedJobsNamespaceSelector,
		jobframework.WithDeletingObjectTolerance(true),
	)
	if err != nil {
		return err
	}
	if suspend {
		if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
			wh.podTemplateSpecDefault(lws, lws.Spec.LeaderWorkerTemplate.LeaderTemplate, leaderPodSetName)
		}
		wh.podTemplateSpecDefault(lws, &lws.Spec.LeaderWorkerTemplate.WorkerTemplate, workerPodSetName)
	}

	return nil
}

func (wh *Webhook) podTemplateSpecDefault(
	lws *LeaderWorkerSet, podTemplateSpec *corev1.PodTemplateSpec, psName string,
) {
	if podTemplateSpec.Labels == nil {
		podTemplateSpec.Labels = make(map[string]string, 1)
	}
	if queueName := jobframework.QueueNameForObject(lws.Object()); queueName != "" {
		podTemplateSpec.Labels[constants.QueueLabel] = string(queueName)
	}
	if priorityClass := jobframework.WorkloadPriorityClassName(lws.Object()); priorityClass != "" {
		podTemplateSpec.Labels[constants.WorkloadPriorityClassLabel] = priorityClass
	}

	if podTemplateSpec.Annotations == nil {
		podTemplateSpec.Annotations = make(map[string]string, 2)
	}
	podTemplateSpec.Annotations[podconstants.SuspendedByParentAnnotation] = FrameworkName
	podTemplateSpec.Annotations[podconstants.GroupServingAnnotationKey] = podconstants.GroupServingAnnotationValue

	if features.Enabled(features.TopologyAwareScheduling) && psName == workerPodSetName && lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		// The offset is handled as PodSet group scheduling mechanism separately in topology-unGater
		// when the LeaderWorkerSet constructs PodSet group across Leaders and Workers.
		if _, isPodSetGroup := podTemplateSpec.Annotations[kueue.PodSetGroupName]; !isPodSetGroup {
			podTemplateSpec.Annotations[kueue.PodIndexOffsetAnnotation] = "1"
		}
	}
}

// +kubebuilder:webhook:path=/validate-leaderworkerset-x-k8s-io-v1-leaderworkerset,mutating=false,failurePolicy=fail,sideEffects=None,groups="leaderworkerset.x-k8s.io",resources=leaderworkersets,verbs=create;update,versions=v1,name=vleaderworkerset.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*leaderworkersetv1.LeaderWorkerSet] = &Webhook{}

var (
	labelsPath                    = field.NewPath("metadata", "labels")
	queueNameLabelPath            = labelsPath.Key(constants.QueueLabel)
	specPath                      = field.NewPath("spec")
	replicasPath                  = specPath.Child("replicas")
	leaderWorkerTemplatePath      = specPath.Child("leaderWorkerTemplate")
	leaderWorkerTemplateSizePath  = leaderWorkerTemplatePath.Child("size")
	leaderTemplatePath            = leaderWorkerTemplatePath.Child("leaderTemplate")
	leaderTemplateMetaPath        = leaderTemplatePath.Child("metadata")
	workerTemplatePath            = leaderWorkerTemplatePath.Child("workerTemplate")
	workerTemplateMetaPath        = workerTemplatePath.Child("metadata")
	workerTemplateAnnotationsPath = workerTemplateMetaPath.Child("annotations")
	podSetAnnotationsPathByName   = map[kueue.PodSetReference]*field.Path{
		"leader": leaderTemplateMetaPath.Child("annotations"),
		"worker": workerTemplateAnnotationsPath,
		"main":   workerTemplateAnnotationsPath,
	}
)

func (wh *Webhook) ValidateCreate(ctx context.Context, obj *leaderworkersetv1.LeaderWorkerSet) (warnings admission.Warnings, err error) {
	lws := fromObject(obj)

	log := ctrl.LoggerFrom(ctx).WithName("leaderworkerset-webhook")
	log.V(5).Info("Validating create")

	validationErrs, err := validateCreate(lws)
	if err != nil {
		return nil, err
	}
	validationErrs = append(validationErrs, jobframework.ValidateWaitForPodsReadyAnnotation(lws.Object(), wh.maxTimeoutOnWorkload)...)

	return nil, validationErrs.ToAggregate()
}

func (wh *Webhook) ValidateUpdate(ctx context.Context, oldObj, newObj *leaderworkersetv1.LeaderWorkerSet) (warnings admission.Warnings, err error) {
	oldLeaderWorkerSet := fromObject(oldObj)
	newLeaderWorkerSet := fromObject(newObj)

	log := ctrl.LoggerFrom(ctx).WithName("leaderworkerset-webhook")
	log.V(5).Info("Validating update")

	allErrs, err := validateCreate(newLeaderWorkerSet)
	if err != nil {
		return nil, err
	}
	allErrs = append(allErrs, jobframework.ValidateWaitForPodsReadyAnnotationOnUpdate(oldLeaderWorkerSet.Object(), newLeaderWorkerSet.Object(), wh.maxTimeoutOnWorkload)...)

	oldQueueName := jobframework.QueueNameForObject(oldLeaderWorkerSet.Object())
	newQueueName := jobframework.QueueNameForObject(newLeaderWorkerSet.Object())

	isSuspended := oldLeaderWorkerSet.Status.ReadyReplicas == 0

	queueErrs, err := jobframework.ValidateQueueNameUpdate(oldQueueName, newQueueName, isSuspended, func() (bool, error) {
		return hasWorkloadWithQuotaReservation(ctx, wh.client, oldObj)
	})
	if err != nil {
		return nil, err
	}
	allErrs = append(allErrs, queueErrs...)

	allErrs = append(allErrs, jobframework.ValidateUpdateForWorkloadPriorityClassName(
		isSuspended,
		oldObj,
		newObj,
	)...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnUpdate(oldLeaderWorkerSet.Object(), newLeaderWorkerSet.Object())...)
	}

	suspend, err := wh.integrationManager.WorkloadShouldBeSuspended(
		ctx,
		newLeaderWorkerSet.Object(),
		wh.client,
		wh.manageJobsWithoutQueueName,
		wh.managedJobsNamespaceSelector,
		jobframework.WithDeletingObjectTolerance(true),
	)
	if err != nil {
		return nil, err
	}
	if suspend {
		var in workload.AdjustmentInputs
		if features.Enabled(features.ValidateEffectiveRequestsOnPodTemplateUpdate) {
			if in, err = jobframework.ResolveLimitRangeForPodSpecUpdates(
				ctx, wh.client, newLeaderWorkerSet.Namespace, podSpecUpdates(newLeaderWorkerSet, oldLeaderWorkerSet)...,
			); err != nil {
				return nil, err
			}
		}
		allErrs = append(allErrs, validateImmutablePodTemplateSpec(
			newLeaderWorkerSet.Spec.LeaderWorkerTemplate.LeaderTemplate,
			oldLeaderWorkerSet.Spec.LeaderWorkerTemplate.LeaderTemplate,
			in,
			leaderTemplatePath,
		)...)
		allErrs = append(allErrs, validateImmutablePodTemplateSpec(
			&newLeaderWorkerSet.Spec.LeaderWorkerTemplate.WorkerTemplate,
			&oldLeaderWorkerSet.Spec.LeaderWorkerTemplate.WorkerTemplate,
			in,
			workerTemplatePath,
		)...)
		if features.Enabled(features.LWSImmutableGroupSize) {
			// Immutable while managed: Workload updates never recompute PodSets,
			// so growing Size would ungate extra pods without accounting for quota.
			allErrs = append(allErrs, apivalidation.ValidateImmutableField(
				ptr.Deref(newLeaderWorkerSet.Spec.LeaderWorkerTemplate.Size, defaultLeaderWorkerSetSize),
				ptr.Deref(oldLeaderWorkerSet.Spec.LeaderWorkerTemplate.Size, defaultLeaderWorkerSetSize),
				leaderWorkerTemplateSizePath,
			)...)
		}
	}

	return warnings, allErrs.ToAggregate()
}

func (wh *Webhook) ValidateDelete(_ context.Context, _ *leaderworkersetv1.LeaderWorkerSet) (warnings admission.Warnings, err error) {
	return nil, nil
}

func hasWorkloadWithQuotaReservation(ctx context.Context, c client.Client, lws *leaderworkersetv1.LeaderWorkerSet) (bool, error) {
	wlList := &kueue.WorkloadList{}
	if err := c.List(ctx, wlList, client.InNamespace(lws.Namespace),
		client.MatchingFields{indexer.OwnerReferenceUID: string(lws.UID)},
	); err != nil {
		return false, err
	}
	return slices.ContainsFunc(wlList.Items, func(wl kueue.Workload) bool {
		return workload.HasQuotaReservation(&wl)
	}), nil
}

func GetWorkloadName(uid types.UID, name string, groupIndex string) string {
	// Workload name should be unique by group index.
	return jobframework.GetWorkloadNameForOwnerWithGVK(fmt.Sprintf("%s-%s", name, groupIndex), uid, gvk)
}

func validateCreate(lws *LeaderWorkerSet) (field.ErrorList, error) {
	var allErrs field.ErrorList
	allErrs = append(allErrs, jobframework.ValidateQueueName(lws.Object())...)
	allErrs = append(allErrs, jobframework.ValidateElasticJobAnnotation(lws.Object(), lws.GVK())...)
	allErrs = append(allErrs, validateReplicasField(lws)...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnCreate(lws.Object())...)
	}

	if features.Enabled(features.TopologyAwareScheduling) {
		validationErrs, err := validateTopologyRequest(lws)
		if err != nil {
			return nil, err
		}
		allErrs = append(allErrs, validationErrs...)
	}
	return allErrs, nil
}

func validateReplicasField(lws *LeaderWorkerSet) field.ErrorList {
	replicas := ptr.Deref(lws.Spec.Replicas, defaultLeaderWorkerSetReplicas)
	if err := validateLeaderWorkerSetReplicaCount(replicas); err != nil {
		return field.ErrorList{field.Invalid(replicasPath, replicas, err.Error())}
	}
	return nil
}

func validateTopologyRequest(lws *LeaderWorkerSet) (field.ErrorList, error) {
	var allErrs field.ErrorList

	podSets, podSetsErr := podSets(new(leaderworkersetv1.LeaderWorkerSet(*lws)))

	defaultPodSetName := kueue.DefaultPodSetName

	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		defaultPodSetName = workerPodSetName

		allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(leaderTemplateMetaPath, &lws.Spec.LeaderWorkerTemplate.LeaderTemplate.ObjectMeta)...)

		if podSetsErr == nil {
			leaderPodSet := podset.FindPodSetByName(podSets, leaderPodSetName)
			allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(leaderTemplateMetaPath,
				&lws.Spec.LeaderWorkerTemplate.LeaderTemplate.ObjectMeta, leaderPodSet)...)
		}
	}

	allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(workerTemplateMetaPath, &lws.Spec.LeaderWorkerTemplate.WorkerTemplate.ObjectMeta)...)

	if podSetsErr == nil {
		workerPodSet := podset.FindPodSetByName(podSets, defaultPodSetName)
		allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(workerTemplateMetaPath,
			&lws.Spec.LeaderWorkerTemplate.WorkerTemplate.ObjectMeta, workerPodSet)...)
		allErrs = append(allErrs, jobframeworktas.ValidatePodSetGroupingTopology(podSets, podSetAnnotationsPathByName)...)
	}

	if len(allErrs) > 0 {
		return allErrs, nil
	}

	return nil, podSetsErr
}

func validateImmutablePodTemplateSpec(newPodTemplateSpec *corev1.PodTemplateSpec, oldPodTemplateSpec *corev1.PodTemplateSpec, in workload.AdjustmentInputs, fieldPath *field.Path) field.ErrorList {
	var allErrors field.ErrorList
	if newPodTemplateSpec == nil || oldPodTemplateSpec == nil {
		allErrors = append(allErrors, apivalidation.ValidateImmutableField(newPodTemplateSpec, oldPodTemplateSpec, fieldPath)...)
	} else {
		allErrors = append(allErrors, jobframework.ValidateImmutablePodGroupPodSpec(&newPodTemplateSpec.Spec, &oldPodTemplateSpec.Spec, in, fieldPath.Child("spec"))...)
	}
	return allErrors
}

// podSpecUpdates pairs the worker templates, and the leader templates when both
// LeaderWorkerSets have one, so the worker template is still validated against
// the LimitRanges when the leader template is added or removed.
func podSpecUpdates(newLWS, oldLWS *LeaderWorkerSet) []jobframework.PodSpecUpdate {
	oldLWT, newLWT := &oldLWS.Spec.LeaderWorkerTemplate, &newLWS.Spec.LeaderWorkerTemplate
	updates := []jobframework.PodSpecUpdate{{New: &newLWT.WorkerTemplate.Spec, Old: &oldLWT.WorkerTemplate.Spec}}
	if oldLWT.LeaderTemplate != nil && newLWT.LeaderTemplate != nil {
		updates = append(updates, jobframework.PodSpecUpdate{New: &newLWT.LeaderTemplate.Spec, Old: &oldLWT.LeaderTemplate.Spec})
	}
	return updates
}
