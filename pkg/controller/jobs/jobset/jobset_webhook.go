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

package jobset

import (
	"context"
	"fmt"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/webhook"
)

var (
	replicatedJobsPath = field.NewPath("spec", "replicatedJobs")
)

type JobSetWebhook struct {
	integrationManager           *jobframework.IntegrationManager
	client                       client.Client
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	queues                       *qcache.Manager
	cache                        *schdcache.Cache
	maxTimeoutOnWorkload         *metav1.Duration
}

// SetupJobSetWebhook configures the webhook for kubeflow JobSet.
func SetupJobSetWebhook(mgr ctrl.Manager, opts ...jobframework.Option) error {
	options := jobframework.ProcessOptions(opts...)
	wh := &JobSetWebhook{
		integrationManager:           options.IntegrationManager,
		client:                       mgr.GetClient(),
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		queues:                       options.Queues,
		cache:                        options.Cache,
		maxTimeoutOnWorkload:         options.MaxTimeoutOnWorkload,
	}
	obj := &jobsetapi.JobSet{}
	if options.NoopWebhook {
		return webhook.SetupNoopWebhook(mgr, obj)
	}
	return ctrl.NewWebhookManagedBy(mgr, obj).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(jobframework.WebhookLogConstructor(fromObject(obj).GVK(), options.RoleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-jobset-x-k8s-io-v1alpha2-jobset,mutating=true,failurePolicy=fail,sideEffects=None,groups=jobset.x-k8s.io,resources=jobsets,verbs=create,versions=v1alpha2,name=mjobset.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*jobsetapi.JobSet] = &JobSetWebhook{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (w *JobSetWebhook) Default(ctx context.Context, obj *jobsetapi.JobSet) error {
	jobSet := fromObject(obj)
	log := ctrl.LoggerFrom(ctx).WithName("jobset-webhook")
	log.V(5).Info("Applying defaults")

	if err := w.integrationManager.ApplyDefaultLocalQueue(ctx, w.client, obj, w.queues.DefaultLocalQueueExist, w.managedJobsNamespaceSelector); err != nil {
		return err
	}
	if err := w.integrationManager.ApplyDefaultWorkloadPriorityClass(ctx, w.client, obj, w.managedJobsNamespaceSelector); err != nil {
		return err
	}
	if err := w.integrationManager.ApplyDefaultForSuspend(ctx, jobSet, w.client, w.manageJobsWithoutQueueName, w.managedJobsNamespaceSelector); err != nil {
		return err
	}

	if err := jobframework.ApplyDefaultForManagedBy(ctx, jobSet, w.cache, w.client, w.managedJobsNamespaceSelector, log); err != nil {
		return err
	}

	return nil
}

// +kubebuilder:webhook:path=/validate-jobset-x-k8s-io-v1alpha2-jobset,mutating=false,failurePolicy=fail,sideEffects=None,groups=jobset.x-k8s.io,resources=jobsets,verbs=create;update,versions=v1alpha2,name=vjobset.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*jobsetapi.JobSet] = &JobSetWebhook{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *JobSetWebhook) ValidateCreate(ctx context.Context, obj *jobsetapi.JobSet) (admission.Warnings, error) {
	jobSet := fromObject(obj)
	log := ctrl.LoggerFrom(ctx).WithName("jobset-webhook")
	log.V(5).Info("Validating create")
	validationErrs, err := w.validateCreate(ctx, jobSet, w.maxTimeoutOnWorkload)
	if err != nil {
		return nil, err
	}
	return nil, validationErrs.ToAggregate()
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *JobSetWebhook) ValidateUpdate(ctx context.Context, oldObj, newObj *jobsetapi.JobSet) (admission.Warnings, error) {
	oldJobSet := fromObject(oldObj)
	newJobSet := fromObject(newObj)
	log := ctrl.LoggerFrom(ctx).WithName("jobset-webhook")
	log.V(5).Info("Validating update")
	validationErrs, err := w.validateUpdate(ctx, oldJobSet, newJobSet)
	if err != nil {
		return nil, err
	}
	return nil, validationErrs.ToAggregate()
}

func (w *JobSetWebhook) validateUpdate(ctx context.Context, oldJob, newJob *JobSet) (field.ErrorList, error) {
	allErrs := jobframework.ValidateJobOnUpdate(oldJob, newJob, w.queues.DefaultLocalQueueExist, w.maxTimeoutOnWorkload)
	allErrs = append(allErrs, jobframework.ValidateJobOnCreate(newJob, nil)...)
	if features.Enabled(features.TopologyAwareScheduling) {
		validationErrs, err := w.validateTopologyRequest(ctx, oldJob, newJob)
		if err != nil {
			return nil, err
		}
		allErrs = append(allErrs, validationErrs...)
	}
	return allErrs, nil
}

func (w *JobSetWebhook) validateCreate(ctx context.Context, jobSet *JobSet, maxTimeoutOnWorkload *metav1.Duration) (field.ErrorList, error) {
	allErrs := jobframework.ValidateJobOnCreate(jobSet, maxTimeoutOnWorkload)
	if features.Enabled(features.TopologyAwareScheduling) {
		validationErrs, err := w.validateTopologyRequest(ctx, nil, jobSet)
		if err != nil {
			return nil, err
		}
		allErrs = append(allErrs, validationErrs...)
	}
	return allErrs, nil
}

func (w *JobSetWebhook) isManaged(jobSet *JobSet) bool {
	return w.manageJobsWithoutQueueName || jobframework.QueueName(jobSet) != ""
}

func (w *JobSetWebhook) isNamespaceManaged(ctx context.Context, namespace string) (bool, error) {
	if w.client == nil {
		return true, nil
	}
	return jobframework.NamespaceMatchesSelector(ctx, w.client, namespace, w.managedJobsNamespaceSelector)
}

func (w *JobSetWebhook) validateTopologyRequest(ctx context.Context, oldJob, newJob *JobSet) (field.ErrorList, error) {
	var allErrs field.ErrorList

	if w.isManaged(newJob) && newJob.Spec.Scheduling != nil {
		nsManaged, err := w.isNamespaceManaged(ctx, newJob.Namespace)
		if err != nil {
			return nil, err
		}
		if nsManaged {
			var grandfatheredOld *JobSet
			if oldJob != nil && w.isManaged(oldJob) {
				grandfatheredOld = oldJob
			}
			allErrs = append(allErrs, validateNativeSchedulingTopology(grandfatheredOld, newJob)...)
		}
	}

	podSets, podSetsErr := jobframework.JobPodSets(ctx, newJob, nil)
	if podSetsErr == nil {
		for i, p := range podSets {
			rjobsPath := replicatedJobsPath.Index(i).Child("template", "spec", "template", "metadata")
			allErrs = append(allErrs, jobframeworktas.ValidateTASPodSetRequest(rjobsPath, &p.Template.ObjectMeta)...)
			allErrs = append(allErrs, jobframeworktas.ValidateSliceSizeAnnotationUpperBound(rjobsPath, &p.Template.ObjectMeta, &p)...)
		}
		allErrs = append(allErrs, jobframeworktas.ValidatePodSetGroupingTopology(podSets, buildPodSetAnnotationsPathByNameMap(newJob))...)
	}

	if len(allErrs) > 0 {
		return allErrs, nil
	}

	return nil, podSetsErr
}

const unsupportedGroupNativeTopologyMsg = "group-wide native topology constraints across multiple replicatedJobs are not supported with Topology Aware Scheduling"

func validateNativeSchedulingTopology(oldJob, newJob *JobSet) field.ErrorList {
	if newJob.Spec.Scheduling == nil {
		return nil
	}

	var allErrs field.ErrorList
	schedulingPath := field.NewPath("spec", "scheduling")

	if len(newJob.Spec.Scheduling.ReplicatedJobs) == 0 {
		if newJob.Spec.Scheduling.SchedulingConstraints != nil && len(newJob.Spec.Scheduling.SchedulingConstraints.Topology) > 0 && len(newJob.Spec.ReplicatedJobs) > 1 {
			nativeKey := newJob.Spec.Scheduling.SchedulingConstraints.Topology[0].Key
			unchangedTopLevel := oldJob != nil &&
				len(oldJob.Spec.ReplicatedJobs) > 1 &&
				oldJob.Spec.Scheduling != nil &&
				len(oldJob.Spec.Scheduling.ReplicatedJobs) == 0 &&
				apiequality.Semantic.DeepEqual(oldJob.Spec.Scheduling.SchedulingConstraints, newJob.Spec.Scheduling.SchedulingConstraints)
			alreadyUnsupported := unchangedTopLevel && !isSupportedTopLevelGroupedNativeTopology(oldJob.Spec.ReplicatedJobs, nativeKey)
			if !isSupportedTopLevelGroupedNativeTopology(newJob.Spec.ReplicatedJobs, nativeKey) {
				// Grandfather pre-existing unsupported group-wide constraints across unrelated updates.
				if !alreadyUnsupported {
					allErrs = append(allErrs, field.Invalid(
						schedulingPath.Child("schedulingConstraints", "topology"),
						newJob.Spec.Scheduling.SchedulingConstraints.Topology,
						unsupportedGroupNativeTopologyMsg,
					))
				}
			}
			if !unchangedTopLevel && len(nativeKey) > maxRequiredTopologyKeyLength {
				allErrs = append(allErrs, field.TooLong(
					schedulingPath.Child("schedulingConstraints", "topology").Index(0).Child("key"),
					nativeKey,
					maxRequiredTopologyKeyLength,
				))
			}
			return allErrs
		}
	} else {
		for i := range newJob.Spec.Scheduling.ReplicatedJobs {
			rjSched := &newJob.Spec.Scheduling.ReplicatedJobs[i]
			if rjSched.Job != nil && rjSched.Job.SchedulingConstraints != nil && len(rjSched.Job.SchedulingConstraints.Topology) > 0 {
				// Each replica has its own PodGroup. A PodSet-wide requirement
				// would force all replicas into one domain.
				if !perJobTopologyCovered(newJob, rjSched) && !unchangedPerJobTopology(oldJob, rjSched) {
					allErrs = append(allErrs, field.Forbidden(schedulingPath.Child("replicatedJobs").Index(i).Child("job", "schedulingConstraints", "topology"),
						"per-replica topology requires a matching PodSet required topology annotation"))
				}
				if key := rjSched.Job.SchedulingConstraints.Topology[0].Key; !hasMatchingPerJobTopology(oldJob, rjSched) && len(key) > maxRequiredTopologyKeyLength {
					allErrs = append(allErrs, field.TooLong(
						schedulingPath.Child("replicatedJobs").Index(i).Child("job", "schedulingConstraints", "topology").Index(0).Child("key"),
						key,
						maxRequiredTopologyKeyLength,
					))
				}
			}
			if len(rjSched.TargetReplicatedJobs) > 1 && rjSched.SchedulingConstraints != nil && len(rjSched.SchedulingConstraints.Topology) > 0 {
				nativeKey := rjSched.SchedulingConstraints.Topology[0].Key
				if !isSupportedGroupedNativeTopology(newJob.Spec.ReplicatedJobs, rjSched.TargetReplicatedJobs, nativeKey) &&
					!hasMatchingUnsupportedGroupNativeTopology(oldJob, rjSched) {
					allErrs = append(allErrs, field.Invalid(
						schedulingPath.Child("replicatedJobs").Index(i).Child("schedulingConstraints", "topology"),
						rjSched.SchedulingConstraints.Topology,
						unsupportedGroupNativeTopologyMsg,
					))
				}
				if !hasMatchingGroupNativeTopology(oldJob, rjSched) && len(nativeKey) > maxRequiredTopologyKeyLength {
					allErrs = append(allErrs, field.TooLong(
						schedulingPath.Child("replicatedJobs").Index(i).Child("schedulingConstraints", "topology").Index(0).Child("key"),
						nativeKey,
						maxRequiredTopologyKeyLength,
					))
				}
			}
		}
	}

	for idx := range newJob.Spec.ReplicatedJobs {
		rj := &newJob.Spec.ReplicatedJobs[idx]
		nativeKey := nativeRequiredTopologyForReplicatedJob(newJob.Spec.Scheduling, newJob.Spec.ReplicatedJobs, rj.Name)
		if nativeKey == "" {
			continue
		}
		var oldAnnotations map[string]string
		if oldJob != nil && nativeRequiredTopologyForReplicatedJob(oldJob.Spec.Scheduling, oldJob.Spec.ReplicatedJobs, rj.Name) == nativeKey {
			// Legacy keys outside the Workload API limit still use implicit TAS,
			// including the unconstrained annotation added on admission.
			if len(nativeKey) > maxRequiredTopologyKeyLength {
				continue
			}
			oldAnnotations = replicatedJobAnnotationsByName(oldJob.Spec.ReplicatedJobs, rj.Name)
		} else if len(nativeKey) > maxRequiredTopologyKeyLength {
			path := schedulingPath
			for i, target := range newJob.Spec.Scheduling.ReplicatedJobs {
				if len(target.TargetReplicatedJobs) == 1 && target.TargetReplicatedJobs[0] == rj.Name {
					path = path.Child("replicatedJobs").Index(i)
					break
				}
			}
			allErrs = append(allErrs, field.TooLong(path.Child("schedulingConstraints", "topology").Index(0).Child("key"), nativeKey, maxRequiredTopologyKeyLength))
		}
		allErrs = append(allErrs, validateNativeTopologyAnnotationConflict(idx, rj, nativeKey, oldAnnotations)...)
	}
	return allErrs
}

func perJobTopologyCovered(js *JobSet, target *jobsetapi.ReplicatedJobScheduling) bool {
	if len(target.TargetReplicatedJobs) != 1 {
		return false
	}
	annotations := replicatedJobAnnotationsByName(js.Spec.ReplicatedJobs, target.TargetReplicatedJobs[0])
	return annotations[kueue.PodSetRequiredTopologyAnnotation] == target.Job.SchedulingConstraints.Topology[0].Key
}

func hasMatchingPerJobTopology(old *JobSet, target *jobsetapi.ReplicatedJobScheduling) bool {
	if old == nil || old.Spec.Scheduling == nil {
		return false
	}
	for i := range old.Spec.Scheduling.ReplicatedJobs {
		prev := &old.Spec.Scheduling.ReplicatedJobs[i]
		if prev.Job != nil && apiequality.Semantic.DeepEqual(prev.TargetReplicatedJobs, target.TargetReplicatedJobs) &&
			apiequality.Semantic.DeepEqual(prev.Job.SchedulingConstraints, target.Job.SchedulingConstraints) {
			return true
		}
	}
	return false
}

func unchangedPerJobTopology(old *JobSet, target *jobsetapi.ReplicatedJobScheduling) bool {
	if old == nil || old.Spec.Scheduling == nil {
		return false
	}
	for i := range old.Spec.Scheduling.ReplicatedJobs {
		prev := &old.Spec.Scheduling.ReplicatedJobs[i]
		if prev.Job != nil && apiequality.Semantic.DeepEqual(prev.TargetReplicatedJobs, target.TargetReplicatedJobs) &&
			apiequality.Semantic.DeepEqual(prev.Job.SchedulingConstraints, target.Job.SchedulingConstraints) && !perJobTopologyCovered(old, prev) {
			return true
		}
	}
	return false
}

func isSupportedTopLevelGroupedNativeTopology(replicatedJobs []jobsetapi.ReplicatedJob, nativeKey string) bool {
	if len(replicatedJobs) != 2 {
		return false
	}
	return isSupportedGroupedNativeTopology(replicatedJobs, []string{replicatedJobs[0].Name, replicatedJobs[1].Name}, nativeKey)
}

// isSupportedGroupedNativeTopology reports whether targetNames identify two
// distinct ReplicatedJobs whose PodSetGroupName and PodSetRequiredTopologyAnnotation
// form a 2-PodSet TAS group (with at least one PodSet of count 1) enforcing nativeKey.
func isSupportedGroupedNativeTopology(replicatedJobs []jobsetapi.ReplicatedJob, targetNames []string, nativeKey string) bool {
	if len(targetNames) != 2 || targetNames[0] == targetNames[1] {
		return false
	}
	rj0 := findReplicatedJobByName(replicatedJobs, targetNames[0])
	rj1 := findReplicatedJobByName(replicatedJobs, targetNames[1])
	if rj0 == nil || rj1 == nil {
		return false
	}
	g0 := rj0.Template.Spec.Template.Annotations[kueue.PodSetGroupName]
	g1 := rj1.Template.Spec.Template.Annotations[kueue.PodSetGroupName]
	if g0 == "" || g0 != g1 {
		return false
	}
	if rj0.Template.Spec.Template.Annotations[kueue.PodSetRequiredTopologyAnnotation] != nativeKey ||
		rj1.Template.Spec.Template.Annotations[kueue.PodSetRequiredTopologyAnnotation] != nativeKey {
		return false
	}
	return podsCount(rj0) == 1 || podsCount(rj1) == 1
}

func findReplicatedJobByName(replicatedJobs []jobsetapi.ReplicatedJob, name string) *jobsetapi.ReplicatedJob {
	for i := range replicatedJobs {
		if replicatedJobs[i].Name == name {
			return &replicatedJobs[i]
		}
	}
	return nil
}

func hasMatchingGroupNativeTopology(oldJob *JobSet, target *jobsetapi.ReplicatedJobScheduling) bool {
	if oldJob == nil || oldJob.Spec.Scheduling == nil {
		return false
	}
	for i := range oldJob.Spec.Scheduling.ReplicatedJobs {
		oldRJ := &oldJob.Spec.Scheduling.ReplicatedJobs[i]
		if sets.New(oldRJ.TargetReplicatedJobs...).Equal(sets.New(target.TargetReplicatedJobs...)) &&
			apiequality.Semantic.DeepEqual(oldRJ.SchedulingConstraints, target.SchedulingConstraints) {
			return true
		}
	}
	return false
}

func hasMatchingUnsupportedGroupNativeTopology(oldJob *JobSet, target *jobsetapi.ReplicatedJobScheduling) bool {
	if oldJob == nil || oldJob.Spec.Scheduling == nil {
		return false
	}
	nativeKey := target.SchedulingConstraints.Topology[0].Key
	for i := range oldJob.Spec.Scheduling.ReplicatedJobs {
		oldRJ := &oldJob.Spec.Scheduling.ReplicatedJobs[i]
		if sets.New(oldRJ.TargetReplicatedJobs...).Equal(sets.New(target.TargetReplicatedJobs...)) &&
			apiequality.Semantic.DeepEqual(oldRJ.SchedulingConstraints, target.SchedulingConstraints) &&
			!isSupportedGroupedNativeTopology(oldJob.Spec.ReplicatedJobs, oldRJ.TargetReplicatedJobs, nativeKey) {
			return true
		}
	}
	return false
}

func replicatedJobAnnotationsByName(replicatedJobs []jobsetapi.ReplicatedJob, name string) map[string]string {
	for i := range replicatedJobs {
		if replicatedJobs[i].Name == name {
			return replicatedJobs[i].Template.Spec.Template.Annotations
		}
	}
	return nil
}

func validateNativeTopologyAnnotationConflict(idx int, rj *jobsetapi.ReplicatedJob, nativeKey string, oldAnnotations map[string]string) field.ErrorList {
	var allErrs field.ErrorList
	annotations := rj.Template.Spec.Template.Annotations
	annotationsPath := replicatedJobsPath.Index(idx).Child("template", "spec", "template", "metadata", "annotations")

	if req, ok := annotations[kueue.PodSetRequiredTopologyAnnotation]; ok && req != nativeKey {
		if oldReq, oldOK := oldAnnotations[kueue.PodSetRequiredTopologyAnnotation]; !oldOK || oldReq != req {
			allErrs = append(allErrs, field.Invalid(
				annotationsPath.Key(kueue.PodSetRequiredTopologyAnnotation),
				req,
				fmt.Sprintf("conflicts with native topology constraint %q", nativeKey),
			))
		}
	}
	for _, key := range []string{kueue.PodSetPreferredTopologyAnnotation, kueue.PodSetUnconstrainedTopologyAnnotation} {
		if val, ok := annotations[key]; ok {
			if oldVal, oldOK := oldAnnotations[key]; !oldOK || oldVal != val {
				allErrs = append(allErrs, field.Invalid(
					annotationsPath.Key(key),
					val,
					fmt.Sprintf("conflicts with native topology constraint %q", nativeKey),
				))
			}
		}
	}
	return allErrs
}

func buildPodSetAnnotationsPathByNameMap(jobSet *JobSet) map[kueue.PodSetReference]*field.Path {
	podSetAnnotationsPathByName := make(map[kueue.PodSetReference]*field.Path)
	for i, job := range jobSet.Spec.ReplicatedJobs {
		podSetAnnotationsPathByName[kueue.NewPodSetReference(job.Name)] = replicatedJobsPath.Index(i).Child("template", "spec", "template", "metadata", "annotations")
	}
	return podSetAnnotationsPathByName
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (w *JobSetWebhook) ValidateDelete(_ context.Context, _ *jobsetapi.JobSet) (admission.Warnings, error) {
	return nil, nil
}
