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

package podset

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltolerations "sigs.k8s.io/kueue/pkg/util/tolerations"
)

var (
	ErrInvalidPodsetInfo   = errors.New("invalid podset infos")
	ErrInvalidPodSetUpdate = errors.New("invalid admission check PodSetUpdate")
)

type PodSetInfo struct {
	Name            kueue.PodSetReference
	Count           int32
	Annotations     map[string]string
	Labels          map[string]string
	NodeSelector    map[string]string
	Affinity        *corev1.Affinity
	Tolerations     []corev1.Toleration
	SchedulingGates []corev1.PodSchedulingGate
}

// FromAssignment returns a PodSetInfo based on the provided assignment and an error if unable
// to get any of the referenced flavors. If assigned flavors disagree on a node label key, the
// value from the first flavor in sorted resource order is kept.
func FromAssignment(ctx context.Context, client client.Client, assignment *kueue.PodSetAssignment, podSet *kueue.PodSet) (PodSetInfo, error) {
	processedFlvs := sets.New[kueue.ResourceFlavorReference]()
	nodeLabelOwners := make(map[string]kueue.ResourceFlavorReference)
	info := PodSetInfo{
		Name:         assignment.Name,
		NodeSelector: make(map[string]string),
		Count:        ptr.Deref(assignment.Count, podSet.Count),
		Labels:       make(map[string]string),
		Annotations:  make(map[string]string),
	}
	log := logr.FromContextOrDiscard(ctx)
	if features.Enabled(features.TopologyAwareScheduling) && assignment.TopologyAssignment != nil {
		// For implicit TAS we inject the "unconstrained" topology by default, even if unspecified.
		if utiltas.IsUnconstrainedByDefault(podSet.TopologyRequest) {
			info.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation] = "true"
		}
		info.SchedulingGates = append(info.SchedulingGates, corev1.PodSchedulingGate{
			Name: kueue.TopologySchedulingGate,
		})
	}
	for _, resName := range slices.Sorted(maps.Keys(assignment.Flavors)) {
		flvRef := assignment.Flavors[resName]
		if processedFlvs.Has(flvRef) {
			continue
		}
		// Lookup the ResourceFlavors to fetch the node affinity labels and toleration to apply on the job.
		flv := kueue.ResourceFlavor{}
		if err := client.Get(ctx, types.NamespacedName{Name: string(flvRef)}, &flv); err != nil {
			return info, err
		}
		for key := range flv.Spec.NodeLabels {
			if _, found := info.NodeSelector[key]; !found {
				nodeLabelOwners[key] = flvRef
			}
		}
		utilmaps.MergeKeepExisting(&info.NodeSelector, flv.Spec.NodeLabels, func(key string, kept, ignored string) {
			log.V(3).Info("Ignoring conflicting flavor node label",
				"key", key,
				"keptFlavor", klog.KRef("", string(nodeLabelOwners[key])),
				"ignoredFlavor", klog.KRef("", string(flvRef)),
				"keptValue", kept,
				"ignoredValue", ignored)
		})
		info.Tolerations = append(info.Tolerations, flv.Spec.Tolerations...)

		processedFlvs.Insert(flvRef)
	}
	return info, nil
}

// FromUpdate returns a PodSetInfo based on the provided PodSetUpdate
func FromUpdate(update *kueue.PodSetUpdate) PodSetInfo {
	return PodSetInfo{
		Annotations:  update.Annotations,
		Labels:       update.Labels,
		NodeSelector: update.NodeSelector,
		Tolerations:  update.Tolerations,
	}
}

// FromPodSet returns a PodSetInfo based on the provided PodSet
func FromPodSet(ps *kueue.PodSet) PodSetInfo {
	return PodSetInfo{
		Name:            ps.Name,
		Count:           ps.Count,
		Annotations:     maps.Clone(ps.Template.Annotations),
		Labels:          maps.Clone(ps.Template.Labels),
		NodeSelector:    maps.Clone(ps.Template.Spec.NodeSelector),
		Affinity:        ps.Template.Spec.Affinity,
		Tolerations:     slices.Clone(ps.Template.Spec.Tolerations),
		SchedulingGates: slices.Clone(ps.Template.Spec.SchedulingGates),
	}
}

func (podSetInfo *PodSetInfo) Merge(o PodSetInfo) error {
	if err := utilmaps.HaveConflict(podSetInfo.Annotations, o.Annotations); err != nil {
		return BadPodSetsUpdateError("annotations", err)
	}
	if err := utilmaps.HaveConflict(podSetInfo.Labels, o.Labels); err != nil {
		return BadPodSetsUpdateError("labels", err)
	}
	if err := utilmaps.HaveConflict(podSetInfo.NodeSelector, o.NodeSelector); err != nil {
		return BadPodSetsUpdateError("nodeSelector", err)
	}
	utilmaps.Copy(&podSetInfo.Annotations, o.Annotations)
	utilmaps.Copy(&podSetInfo.Labels, o.Labels)
	utilmaps.Copy(&podSetInfo.NodeSelector, o.NodeSelector)

	podSetInfo.Tolerations = utiltolerations.Merge(podSetInfo.Tolerations, o.Tolerations)
	// make sure we don't duplicate schedulingGates
	for _, t := range o.SchedulingGates {
		if slices.Index(podSetInfo.SchedulingGates, t) == -1 {
			podSetInfo.SchedulingGates = append(podSetInfo.SchedulingGates, t)
		}
	}
	return nil
}

// AddOrUpdateLabel adds or updates the label identified by k with value v
// allocating a new Labels nap if nil
func (podSetInfo *PodSetInfo) AddOrUpdateLabel(k, v string) {
	if podSetInfo.Labels == nil {
		podSetInfo.Labels = map[string]string{k: v}
	} else {
		podSetInfo.Labels[k] = v
	}
}

// isElasticAdmission reports whether info describes an elastic workload-slice
// admission.
func isElasticAdmission(info PodSetInfo) bool {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		return false
	}
	_, elastic := info.Annotations[kueue.WorkloadSliceNameAnnotation]
	return elastic
}

// filteredOutAnnotations returns admission annotations that must never be
// persisted on a shared elastic pod template. consume-provisioning-request
// names one ProvisioningRequest and changes with every slice, so it is dropped
// from both the incoming info and the template; the ElasticJobUngater stamps
// it on each gated Pod instead.
func filteredOutAnnotations(info PodSetInfo) []string {
	if features.Enabled(features.ElasticJobsViaWorkloadSlicesForProvisioningRequests) && isElasticAdmission(info) {
		return []string{autoscaling.ProvisioningRequestPodAnnotationKey}
	}
	return nil
}

// overrideableAnnotations returns the Kueue-owned pod template annotations
// that Merge may overwrite instead of reporting a conflict. For elastic jobs
// their values may legitimately change between admissions (e.g. when a new
// slice chain starts), so overwriting is restricted to elastic flows:
//  1. the workload-slice-name annotation, whenever the
//     ElasticJobsViaWorkloadSlices feature is enabled, and
//  2. the workload annotation, only for an elastic admission, identified by
//     workload-slice-name in info.
func overrideableAnnotations(info PodSetInfo) []string {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		return nil
	}
	annotations := []string{kueue.WorkloadSliceNameAnnotation}
	if isElasticAdmission(info) {
		annotations = append(annotations, kueue.WorkloadAnnotation)
	}
	return annotations
}

// Merge updates or appends the replica metadata & spec fields based on PodSetInfo.
// It returns error if there is a conflict.
func Merge(log logr.Logger, meta *metav1.ObjectMeta, spec *corev1.PodSpec, info PodSetInfo) error {
	if filteredOut := filteredOutAnnotations(info); len(filteredOut) > 0 {
		info.Annotations = maps.Clone(info.Annotations)
		for _, key := range filteredOut {
			delete(info.Annotations, key)
			delete(meta.Annotations, key)
		}
	}
	for _, key := range overrideableAnnotations(info) {
		newValue, found := info.Annotations[key]
		if !found {
			continue
		}
		if oldValue, found := meta.Annotations[key]; found && oldValue != newValue {
			// A leftover value from a previous admission is anomalous, e.g. the
			// previous Workload was deleted manually and the replacement got a
			// different name.
			log.V(1).Info("Overwriting stale Kueue-managed annotation on the pod template",
				"annotation", key, "previousValue", oldValue, "value", newValue)
			delete(meta.Annotations, key)
		}
	}
	tmp := PodSetInfo{
		Annotations:     meta.Annotations,
		Labels:          meta.Labels,
		NodeSelector:    spec.NodeSelector,
		Tolerations:     spec.Tolerations,
		SchedulingGates: spec.SchedulingGates,
	}
	if err := tmp.Merge(info); err != nil {
		return err
	}
	meta.Annotations = tmp.Annotations
	meta.Labels = tmp.Labels
	spec.NodeSelector = tmp.NodeSelector
	spec.Tolerations = tmp.Tolerations
	spec.SchedulingGates = tmp.SchedulingGates
	return nil
}

// RestorePodSpec sets replica metadata and spec fields based on PodSetInfo.
// It returns true if there is any change.
func RestorePodSpec(meta *metav1.ObjectMeta, spec *corev1.PodSpec, info PodSetInfo) bool {
	changed := RestoreAnnotations(&meta.Annotations, info.Annotations)
	if !maps.Equal(meta.Labels, info.Labels) {
		meta.Labels = maps.Clone(info.Labels)
		changed = true
	}
	if !maps.Equal(spec.NodeSelector, info.NodeSelector) {
		spec.NodeSelector = maps.Clone(info.NodeSelector)
		changed = true
	}
	// Toleration.TolerationSeconds is a pointer, so compare values, not addresses.
	if !equality.Semantic.DeepEqual(spec.Tolerations, info.Tolerations) {
		spec.Tolerations = slices.Clone(info.Tolerations)
		changed = true
	}
	if !slices.Equal(spec.SchedulingGates, info.SchedulingGates) {
		spec.SchedulingGates = slices.Clone(info.SchedulingGates)
		changed = true
	}
	return changed
}

// RestoreAnnotations sets *current to a copy of target, except that the
// kueue.x-k8s.io/partial-scale-up-podset-min-start-count annotation keeps its presence and value
// in *current.
// Kueue never sets that annotation, so *current holds the user's latest edit, and restoring the
// Workload's copy could get Kueue's stop patch rejected.
// It returns true if there is any change.
func RestoreAnnotations(current *map[string]string, target map[string]string) bool {
	key := constants.PodSetPartialScaleUpMinStartCountAnnotation
	value, found := (*current)[key]
	if _, targetFound := target[key]; found || targetFound {
		target = maps.Clone(target)
		delete(target, key)
		if found {
			if target == nil {
				target = make(map[string]string, 1)
			}
			target[key] = value
		} else if len(target) == 0 {
			target = nil
		}
	}
	if maps.Equal(*current, target) {
		return false
	}
	*current = maps.Clone(target)
	return true
}

func BadPodSetsInfoLenError(want, got int) error {
	return fmt.Errorf("%w: expecting %d podset, got %d", ErrInvalidPodsetInfo, want, got)
}

func BadPodSetsUpdateError(update string, err error) error {
	return fmt.Errorf("%w: conflict for %v: %w", ErrInvalidPodSetUpdate, update, err)
}

type permanentStartError struct {
	error
}

func (e *permanentStartError) Unwrap() error {
	return e.error
}

func PermanentStartError(err error) error {
	return &permanentStartError{err}
}

func IsPermanent(e error) bool {
	var startErr *permanentStartError
	return errors.Is(e, ErrInvalidPodsetInfo) || errors.Is(e, ErrInvalidPodSetUpdate) || errors.As(e, &startErr)
}
