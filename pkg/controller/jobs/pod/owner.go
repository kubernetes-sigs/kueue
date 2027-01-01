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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
)

// findParentDeployment traverses the owner reference chain
// Pod → ReplicaSet → Deployment. Returns nil when the pod is not
// owned by a Deployment or the parent cannot be resolved.
// It deliberately does not use the integration manager's ancestor walk:
// the pause needs the immediate parent without queue-name semantics or
// the integration-manager machinery.
func findParentDeployment(ctx context.Context, c client.Client, pod *corev1.Pod) (*appsv1.Deployment, error) {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" || owner.APIVersion != "apps/v1" {
		return nil, nil
	}

	var rs appsv1.ReplicaSet
	if err := c.Get(ctx, types.NamespacedName{Name: owner.Name, Namespace: pod.Namespace}, &rs); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting ReplicaSet %s: %w", owner.Name, err)
	}
	if rs.UID != owner.UID {
		return nil, nil
	}

	rsOwner := metav1.GetControllerOf(&rs)
	if rsOwner == nil || rsOwner.Kind != "Deployment" || rsOwner.APIVersion != "apps/v1" {
		return nil, nil
	}

	var deploy appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Name: rsOwner.Name, Namespace: pod.Namespace}, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting Deployment %s: %w", rsOwner.Name, err)
	}
	if deploy.UID != rsOwner.UID {
		return nil, nil
	}

	return &deploy, nil
}

// containerFailureReasons lists the waiting reasons that signal a pod is
// stuck failing rather than slow to start. k8s.io/api defines no constants
// for these values, so they are spelled as the kubelet writes them.
// Transient first attempts are deliberately excluded: ErrImagePull (the
// kubelet retries the pull) and an unschedulable pod (node pressure) either
// resolve on their own or escalate into one of the reasons below; unpausing
// for them would flap the pause on every blip and erode the quota-wait
// protection this feature exists for.
var containerFailureReasons = sets.New(
	"CrashLoopBackOff",
	"ImagePullBackOff",
	"RunContainerError",
	"CreateContainerError",
	"CreateContainerConfigError",
)

// podInFailureState reports whether the pod shows a terminal or repeating
// failure signal. Gated and still-starting pods are not failing: unpausing
// for them would reintroduce the false deadline errors this feature removes.
func podInFailureState(pod *corev1.Pod) bool {
	if isGated(pod) {
		return false
	}
	if pod.Status.Phase == corev1.PodFailed {
		return true
	}
	for _, st := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if st.State.Waiting != nil && containerFailureReasons.Has(st.State.Waiting.Reason) {
			return true
		}
	}
	return false
}

// deploymentPodsState reports whether any pod of the Deployment still carries
// the Kueue scheduling gate, and whether any pod is in a failure state. Only
// pods owned by the Deployment's ReplicaSets count: a neighboring pod that
// merely matches the selector cannot flip the pause state. Terminating pods
// count as neither: they are not waiting for quota, and the finalize reconcile
// must be able to lift the pause as soon as the last gated pod starts deleting.
func deploymentPodsState(ctx context.Context, c client.Client, deploy *appsv1.Deployment) (hasGated, hasFailing bool, err error) {
	rsUIDs, err := deploymentReplicaSetUIDs(ctx, c, deploy)
	if err != nil {
		return false, false, err
	}

	selector, err := metav1.LabelSelectorAsSelector(deploy.Spec.Selector)
	if err != nil {
		return false, false, fmt.Errorf("parsing Deployment selector: %w", err)
	}

	var podList corev1.PodList
	if err := c.List(ctx, &podList,
		client.InNamespace(deploy.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return false, false, fmt.Errorf("listing pods for Deployment %s: %w", deploy.Name, err)
	}

	for i := range podList.Items {
		pod := &podList.Items[i]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		owner := metav1.GetControllerOf(pod)
		if owner == nil || !rsUIDs.Has(string(owner.UID)) {
			continue
		}
		if isGated(pod) {
			hasGated = true
		}
		if podInFailureState(pod) {
			hasFailing = true
		}
	}
	return hasGated, hasFailing, nil
}

// deploymentReplicaSetUIDs returns the UIDs of the ReplicaSets controlled by
// the given Deployment.
func deploymentReplicaSetUIDs(ctx context.Context, c client.Client, deploy *appsv1.Deployment) (sets.Set[string], error) {
	var rsList appsv1.ReplicaSetList
	if err := c.List(ctx, &rsList,
		client.InNamespace(deploy.Namespace),
		client.MatchingFields{deploymentconstants.ReplicaSetControllerUIDIndexKey: string(deploy.UID)},
	); err != nil {
		return nil, fmt.Errorf("listing ReplicaSets for Deployment %s: %w", deploy.Name, err)
	}
	uids := sets.New[string]()
	for i := range rsList.Items {
		uids.Insert(string(rsList.Items[i].UID))
	}
	return uids, nil
}
