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

package pod

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
)

// restoreLegacyGroupRoles lets equivalent replacements use reservations created
// before restartPolicy contributed to the role hash. Persist the role before
// filtering group members so matching, ungating and finalization use one identity.
// TODO: Remove only when Workloads with pre-restartPolicy role hashes no longer
// need to survive upgrades.
func (p *Pod) restoreLegacyGroupRoles(ctx context.Context, c client.Client, wl *kueue.Workload) error {
	if !p.isGroup {
		return nil
	}
	var candidates []*corev1.Pod
	for i := range p.list.Items {
		pod := &p.list.Items[i]
		// Only gated replacements can adopt a persisted role. The Pod webhook
		// already stamped the role of members running before the upgrade.
		if !isGated(pod) || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		role, err := getRoleHash(*pod)
		if err != nil {
			return errRoleHashCalculationForPod(pod.Name, err)
		}
		if !slices.ContainsFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool { return string(ps.Name) == role }) {
			candidates = append(candidates, pod)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		legacyRole, err := utilpod.GenerateLegacyRoleHash(&ps.Template.Spec)
		if err != nil {
			return fmt.Errorf("failed to calculate legacy role for podset %q: %w", ps.Name, err)
		}
		if string(ps.Name) != legacyRole {
			continue
		}
		shape := utilpod.RoleShape(&ps.Template.Spec)
		for _, pod := range candidates {
			if !apiequality.Semantic.DeepEqual(shape, utilpod.RoleShape(&pod.Spec)) {
				continue
			}
			computedRole, err := utilpod.GenerateRoleHash(&pod.Spec)
			if err != nil {
				return errRoleHashCalculationForPod(pod.Name, err)
			}
			// A distinct caller-supplied role is intentional, not an automatic
			// hash to migrate. An absent annotation also denotes an automatic role.
			if role, present := pod.Annotations[podconstants.RoleHashAnnotation]; present && role != computedRole {
				continue
			}
			if err := clientutil.Patch(ctx, c, pod, func() (bool, error) {
				if pod.Annotations == nil {
					pod.Annotations = make(map[string]string)
				}
				pod.Annotations[podconstants.RoleHashAnnotation] = legacyRole
				return true, nil
			}); err != nil {
				return err
			}
			if pod.Name == p.pod.Name && pod.Namespace == p.pod.Namespace {
				p.pod = *pod.DeepCopy()
			}
		}
	}
	return nil
}

// A gated sidecar with a new automatic hash can match a legacy PodSet
// except for the placement of its restartable init containers. Never mask
// an explicit role, a different resource shape or an existing current role.
//
// A group created partly before and partly after the upgrade mixes roles:
// its newer members already created a PodSet for the new hash, so a
// replacement of a legacy member is skipped here and later deleted as
// excess. Setting the role-hash annotation to the legacy role on the
// replacement works around it.
func shouldExcludeLegacyReplacement(pod *corev1.Pod, wl *kueue.Workload) (bool, error) {
	if !isGated(pod) || !slices.ContainsFunc(pod.Spec.InitContainers, func(c corev1.Container) bool {
		return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
	}) {
		return false, nil
	}
	current, err := utilpod.GenerateRoleHash(&pod.Spec)
	if err != nil {
		return false, errRoleHashCalculationForPod(pod.Name, err)
	}
	if role, ok := pod.Annotations[podconstants.RoleHashAnnotation]; ok && role != current {
		return false, nil
	}
	if slices.ContainsFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool { return string(ps.Name) == current }) {
		return false, nil
	}
	legacy, err := utilpod.GenerateLegacyRoleHash(&pod.Spec)
	if err != nil {
		return false, errRoleHashCalculationForPod(pod.Name, err)
	}
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if string(ps.Name) == legacy && apiequality.Semantic.DeepEqual(utilpod.SpecShape(&pod.Spec), utilpod.SpecShape(&ps.Template.Spec)) {
			// A deleting Pod skips role restoration. Even a compatible replacement
			// must be finalized before Run sees its unmatched automatic hash.
			return !pod.DeletionTimestamp.IsZero() || !apiequality.Semantic.DeepEqual(utilpod.RoleShape(&pod.Spec), utilpod.RoleShape(&ps.Template.Spec)), nil
		}
	}
	return false, nil
}

// Ordinary groups already filter members by role in FindMatchingWorkloads.
// For prebuilt groups, exclude rejected replacements before comparing PodSets
// so they cannot finish the Workload and stop admitted siblings. Live
// replacements are collected in excludedReplacements so Stop deletes them
// with the group when its Workload is deleted.
func (p *Pod) handleLegacyGroupRoleMismatches(ctx context.Context, c client.Client, wl *kueue.Workload, recorder events.EventRecorder) error {
	var deleting []corev1.Pod
	kept := p.list.Items[:0]
	for i := range p.list.Items {
		pod := &p.list.Items[i]
		exclude, err := shouldExcludeLegacyReplacement(pod, wl)
		if err != nil {
			return err
		}
		if !exclude {
			kept = append(kept, *pod)
			continue
		}
		if !pod.DeletionTimestamp.IsZero() {
			deleting = append(deleting, *pod)
			continue
		}
		p.excludedReplacements = append(p.excludedReplacements, *pod)
		recorder.Eventf(pod, wl, corev1.EventTypeWarning, ReasonLegacyPodGroupRoleMismatch, "Admission",
			"Sidecar replacement does not match the legacy PodSet role in Workload %q. Stop and recreate the entire PodGroup and its Workload to rebuild role reservations", wl.Name)
	}
	p.list.Items = kept
	return p.finalizePods(ctx, c, deleting)
}
