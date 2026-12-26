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

package indexer

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utilresource "sigs.k8s.io/kueue/pkg/util/resource"
	"sigs.k8s.io/kueue/pkg/util/slices"
)

const (
	WorkloadQueueKey                            = "spec.queueName"
	WorkloadClusterQueueKey                     = "status.admission.clusterQueue"
	QueueClusterQueueKey                        = "spec.clusterQueue"
	LimitRangeHasContainerOrPodType             = "spec.hasContainerOrPodType"
	WorkloadQuotaReservedKey                    = "status.quotaReserved"
	WorkloadRuntimeClassKey                     = "spec.runtimeClass"
	OwnerReferenceUID                           = "metadata.ownerReferences.uid"
	WorkloadAdmissionCheckKey                   = "status.admissionChecks"
	WorkloadPriorityClassKey                    = "spec.priorityClassRef"
	DeviceClassExtendedResourceNameIndex        = "spec.extendedResourceName"
	WorkloadExtendedResourceKey                 = "spec.extendedResources"
	WorkloadResourceClaimTemplateKey            = "spec.resourceClaimTemplates"
	DynamicQuotaOrchestratorCapacityProviderKey = "spec.capacityDiscovery.providers.name"
	DynamicQuotaOrchestratorIsDistributingKey   = "spec.capacityDistribution.isDistributing"
	ClusterQueueCohortKey                       = "spec.cohortName"
	CohortParentKey                             = "spec.parentName"
	CapacityProviderControllerNameKey           = "spec.controllerName"
	// WorkloadSliceNameKey is an index for pods by their workload slice name annotation.
	// Used to find pods belonging to an elastic workload slice chain.
	WorkloadSliceNameKey = "metadata.workloadSliceName"

	// OwnerReferenceGroupKindFmt defines the format string used to construct a field path
	// for indexing or matching against a specific owner Group and Kind in a Kubernetes object's metadata.
	//
	// The format expects two placeholders: the owner's Group and Kind, and produces a path like:
	// ".metadata.ownerReferences[<group>.<kind>]"
	// which can be used as an index key in field selectors.
	//
	// Example:
	//
	//	fmt.Sprintf(OwnerReferenceGroupKindFmt, "batch", "Job")
	//	=> ".metadata.ownerReferences[batch.Job]"
	ownerReferenceGroupKindFmt = ".metadata.ownerReferences[%s.%s]"
)

// OwnerReferenceIndexKey returns an index key based on the workload owner's GroupVersionKind and Name.
func OwnerReferenceIndexKey(ownerGVK schema.GroupVersionKind) string {
	return fmt.Sprintf(ownerReferenceGroupKindFmt, ownerGVK.Group, ownerGVK.Kind)
}

// OwnerReferenceIndexFieldMatcher returns a field matcher used to filter objects based on a specific OwnerReference.
func OwnerReferenceIndexFieldMatcher(gvk schema.GroupVersionKind, name string) client.MatchingFields {
	return client.MatchingFields{OwnerReferenceIndexKey(gvk): name}
}

// SetupWorkloadOwnerIndex registers a field index on kueue.Workload objects based on their OwnerReferences
// that match the specified GroupVersionKind.
func SetupWorkloadOwnerIndex(ctx context.Context, indexer client.FieldIndexer, gvk schema.GroupVersionKind) error {
	return indexer.IndexField(ctx, &kueue.Workload{}, OwnerReferenceIndexKey(gvk), WorkloadOwnerIndexFunc(gvk))
}

// WorkloadOwnerIndexFunc returns the field indexing function for kueue.Workload objects based on their OwnerReferences
// that match the specified GroupVersionKind.
func WorkloadOwnerIndexFunc(gvk schema.GroupVersionKind) client.IndexerFunc {
	return func(object client.Object) []string {
		wl, ok := object.(*kueue.Workload)
		if !ok || len(wl.OwnerReferences) == 0 {
			return nil
		}
		owners := make([]string, 0, len(wl.OwnerReferences))
		for i := range wl.OwnerReferences {
			owner := &wl.OwnerReferences[i]
			if owner.Kind == gvk.Kind && owner.APIVersion == gvk.GroupVersion().String() {
				owners = append(owners, owner.Name)
			}
		}
		return owners
	}
}

func IndexQueueClusterQueue(obj client.Object) []string {
	q, ok := obj.(*kueue.LocalQueue)
	if !ok {
		return nil
	}
	return []string{string(q.Spec.ClusterQueue)}
}

func IndexWorkloadQueue(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}
	return []string{string(wl.Spec.QueueName)}
}

func IndexWorkloadClusterQueue(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}
	if wl.Status.Admission == nil {
		return nil
	}
	return []string{string(wl.Status.Admission.ClusterQueue)}
}

func IndexLimitRangeHasContainerOrPodType(obj client.Object) []string {
	lr, ok := obj.(*corev1.LimitRange)
	if !ok {
		return nil
	}
	for i := range lr.Spec.Limits {
		t := lr.Spec.Limits[i].Type
		if t == corev1.LimitTypeContainer || t == corev1.LimitTypePod {
			return []string{"true"}
		}
	}
	return nil
}

func IndexWorkloadQuotaReserved(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}

	cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
	if cond == nil {
		return []string{string(metav1.ConditionFalse)}
	}

	return []string{string(cond.Status)}
}

func IndexWorkloadRuntimeClass(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}
	set := sets.New[string]()
	for _, ps := range wl.Spec.PodSets {
		if ps.Template.Spec.RuntimeClassName != nil {
			set.Insert(*ps.Template.Spec.RuntimeClassName)
		}
	}
	if set.Len() > 0 {
		return set.UnsortedList()
	}
	return nil
}

func IndexOwnerUID(obj client.Object) []string {
	return slices.Map(obj.GetOwnerReferences(), func(o *metav1.OwnerReference) string { return string(o.UID) })
}

// IndexWorkloadSliceName indexes the workload slices of an elastic job. Every
// slice in a chain carries the name of the chain's first slice in the
// WorkloadSliceNameAnnotation, so indexing on it lists all Workloads of a job by
// that name, including after the first slice itself has been deleted.
func IndexWorkloadSliceName(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}
	if value, found := wl.Annotations[kueue.WorkloadSliceNameAnnotation]; found {
		return []string{value}
	}
	// The chain's first slice names itself, and is indexed before the annotation
	// is applied.
	return []string{wl.Name}
}

// IndexPodWorkloadSliceName indexes pods by their workload slice name annotation.
// Uses WorkloadSliceNameAnnotation if present, otherwise falls back to WorkloadAnnotation
// for non-elastic workloads.
func IndexPodWorkloadSliceName(obj client.Object) []string {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	// Prefer workload slice name annotation for elastic workloads.
	if value, found := pod.Annotations[kueue.WorkloadSliceNameAnnotation]; found {
		return []string{value}
	}
	// Fall back to workload annotation for non-elastic workloads.
	if value, found := pod.Annotations[kueue.WorkloadAnnotation]; found {
		return []string{value}
	}
	return nil
}

func IndexWorkloadAdmissionCheck(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok || len(wl.Status.AdmissionChecks) == 0 {
		return nil
	}
	return slices.Map(wl.Status.AdmissionChecks, func(checkState *kueue.AdmissionCheckState) string {
		return string(checkState.Name)
	})
}

func IndexWorkloadPriorityClass(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok || wl.Spec.PriorityClassRef == nil {
		return nil
	}
	if wl.Spec.PriorityClassRef.Kind != kueue.WorkloadPriorityClassKind ||
		wl.Spec.PriorityClassRef.Group != kueue.WorkloadPriorityClassGroup {
		return nil
	}
	return []string{wl.Spec.PriorityClassRef.Name}
}

// IndexWorkloadExtendedResources indexes Workloads by the extended resource names
// in their container requests or limits. Used by the DeviceClass handler to find workloads
// affected by a specific DeviceClass change.
func IndexWorkloadExtendedResources(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}

	resNames := sets.New[string]()
	for _, ps := range wl.Spec.PodSets {
		for _, containers := range [][]corev1.Container{ps.Template.Spec.InitContainers, ps.Template.Spec.Containers} {
			for _, c := range containers {
				for _, resources := range []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
					for name, qty := range resources {
						if !qty.IsZero() && utilresource.IsExtendedResourceName(name) {
							resNames.Insert(string(name))
						}
					}
				}
			}
		}
	}

	if resNames.Len() > 0 {
		return resNames.UnsortedList()
	}
	return nil
}

// IndexWorkloadResourceClaimTemplates indexes Workloads by the ResourceClaimTemplates
// their PodSets reference.
func IndexWorkloadResourceClaimTemplates(obj client.Object) []string {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return nil
	}

	names := sets.New[string]()
	for _, ps := range wl.Spec.PodSets {
		for _, prc := range ps.Template.Spec.ResourceClaims {
			if prc.ResourceClaimTemplateName != nil {
				names.Insert(*prc.ResourceClaimTemplateName)
			}
		}
	}

	if names.Len() > 0 {
		return names.UnsortedList()
	}
	return nil
}

// IndexDeviceClassExtendedResourceName indexes DeviceClasses by spec.extendedResourceName.
func IndexDeviceClassExtendedResourceName(obj client.Object) []string {
	dc, ok := obj.(*resourceapi.DeviceClass)
	if !ok {
		return nil
	}
	if dc.Spec.ExtendedResourceName == nil || *dc.Spec.ExtendedResourceName == "" {
		return nil
	}
	return []string{*dc.Spec.ExtendedResourceName}
}

// IndexDynamicQuotaOrchestratorCapacityProvider indexes DynamicQuotaOrchestrator by referenced CapacityProvider names.
func IndexDynamicQuotaOrchestratorCapacityProvider(obj client.Object) []string {
	dqo, ok := obj.(*kueuealpha.DynamicQuotaOrchestrator)
	if !ok {
		return nil
	}
	providers := make([]string, 0, len(dqo.Spec.CapacityDiscovery.Providers))
	for _, p := range dqo.Spec.CapacityDiscovery.Providers {
		providers = append(providers, string(p.Name))
	}
	return providers
}

// IndexCapacityProviderControllerName indexes CapacityProviders by the controller that serves them.
func IndexCapacityProviderControllerName(obj client.Object) []string {
	cp, ok := obj.(*kueuealpha.CapacityProvider)
	if !ok {
		return nil
	}
	return []string{string(cp.Spec.ControllerName)}
}

// IndexDynamicQuotaOrchestratorIsDistributing indexes DynamicQuotaOrchestrator by whether it has capacity distribution configured.
func IndexDynamicQuotaOrchestratorIsDistributing(obj client.Object) []string {
	dqo, ok := obj.(*kueuealpha.DynamicQuotaOrchestrator)
	if !ok {
		return nil
	}
	if dqo.Spec.CapacityDistribution != nil {
		return []string{"true"}
	}
	return nil
}

// IndexClusterQueueCohort indexes ClusterQueue by spec.cohortName.
func IndexClusterQueueCohort(obj client.Object) []string {
	cq, ok := obj.(*kueue.ClusterQueue)
	if !ok || cq == nil || cq.Spec.CohortName == "" {
		return nil
	}
	return []string{string(cq.Spec.CohortName)}
}

// IndexCohortParent indexes Cohort by spec.parentName.
func IndexCohortParent(obj client.Object) []string {
	cohort, ok := obj.(*kueue.Cohort)
	if !ok || cohort == nil || cohort.Spec.ParentName == "" {
		return nil
	}
	return []string{string(cohort.Spec.ParentName)}
}

type Option func(*options)

type options struct {
	podWorkloadSliceNameIndex bool
}

func WithPodWorkloadSliceNameIndex() Option {
	return func(o *options) {
		o.podWorkloadSliceNameIndex = true
	}
}

// Setup sets the index with the given fields for core apis.
func Setup(ctx context.Context, indexer client.FieldIndexer, opts ...Option) error {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadQueueKey, IndexWorkloadQueue); err != nil {
		return fmt.Errorf("setting index on queue for Workload: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadClusterQueueKey, IndexWorkloadClusterQueue); err != nil {
		return fmt.Errorf("setting index on clusterQueue for Workload: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadQuotaReservedKey, IndexWorkloadQuotaReserved); err != nil {
		return fmt.Errorf("setting index on admitted for Workload: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadRuntimeClassKey, IndexWorkloadRuntimeClass); err != nil {
		return fmt.Errorf("setting index on runtimeClass for Workload: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadAdmissionCheckKey, IndexWorkloadAdmissionCheck); err != nil {
		return fmt.Errorf("setting index on admissionCheck for Workload: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadPriorityClassKey, IndexWorkloadPriorityClass); err != nil {
		return fmt.Errorf("setting index on priorityClass for Workload: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.LocalQueue{}, QueueClusterQueueKey, IndexQueueClusterQueue); err != nil {
		return fmt.Errorf("setting index on clusterQueue for localQueue: %w", err)
	}
	if err := indexer.IndexField(ctx, &corev1.LimitRange{}, LimitRangeHasContainerOrPodType, IndexLimitRangeHasContainerOrPodType); err != nil {
		return fmt.Errorf("setting index on hasContainerOrPodType for limitRange: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Workload{}, OwnerReferenceUID, IndexOwnerUID); err != nil {
		return fmt.Errorf("setting index on ownerReferences.uid for Workload: %w", err)
	}
	if o.podWorkloadSliceNameIndex || features.Enabled(features.ElasticJobsViaWorkloadSlices) || features.Enabled(features.TopologyAwareScheduling) ||
		features.Enabled(features.CapacityBufferACC) {
		if err := indexer.IndexField(ctx, &corev1.Pod{}, WorkloadSliceNameKey, IndexPodWorkloadSliceName); err != nil {
			return fmt.Errorf("setting index on workloadSliceName for Pod: %w", err)
		}
	}
	if features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadSliceNameKey, IndexWorkloadSliceName); err != nil {
			return fmt.Errorf("setting index on workloadSliceName for Workload: %w", err)
		}
	}
	if features.Enabled(features.KueueDRAIntegration) {
		if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadResourceClaimTemplateKey, IndexWorkloadResourceClaimTemplates); err != nil {
			return fmt.Errorf("setting index on resource claim templates for Workload: %w", err)
		}
	}
	// Index DeviceClasses by extendedResourceName for fast lookup during extended resource translation.
	// The index is skipped if the DeviceClass API is not available on the cluster.
	if features.Enabled(features.KueueDRAIntegrationExtendedResource) {
		if err := indexer.IndexField(ctx, &resourceapi.DeviceClass{}, DeviceClassExtendedResourceNameIndex, IndexDeviceClassExtendedResourceName); err != nil && !apimeta.IsNoMatchError(err) {
			return fmt.Errorf("setting index on extendedResourceName for DeviceClass: %w", err)
		}
		if err := indexer.IndexField(ctx, &kueue.Workload{}, WorkloadExtendedResourceKey, IndexWorkloadExtendedResources); err != nil {
			return fmt.Errorf("setting index on extended resources for Workload: %w", err)
		}
	}
	if features.Enabled(features.DynamicQuotaOrchestration) {
		return SetupDynamicQuotaOrchestration(ctx, indexer)
	}
	return nil
}

// SetupDynamicQuotaOrchestration sets the indexes used by the DynamicQuotaOrchestrator controller.
func SetupDynamicQuotaOrchestration(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &kueuealpha.DynamicQuotaOrchestrator{}, DynamicQuotaOrchestratorCapacityProviderKey, IndexDynamicQuotaOrchestratorCapacityProvider); err != nil {
		return fmt.Errorf("setting index on capacity provider for DynamicQuotaOrchestrator: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueuealpha.DynamicQuotaOrchestrator{}, DynamicQuotaOrchestratorIsDistributingKey, IndexDynamicQuotaOrchestratorIsDistributing); err != nil {
		return fmt.Errorf("setting index on isDistributing for DynamicQuotaOrchestrator: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueuealpha.CapacityProvider{}, CapacityProviderControllerNameKey, IndexCapacityProviderControllerName); err != nil {
		return fmt.Errorf("setting index on controllerName for CapacityProvider: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.ClusterQueue{}, ClusterQueueCohortKey, IndexClusterQueueCohort); err != nil {
		return fmt.Errorf("setting index on cohort for ClusterQueue: %w", err)
	}
	if err := indexer.IndexField(ctx, &kueue.Cohort{}, CohortParentKey, IndexCohortParent); err != nil {
		return fmt.Errorf("setting index on parent for Cohort: %w", err)
	}
	return nil
}
