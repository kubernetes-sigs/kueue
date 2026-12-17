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
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
)

var (
	errFailedRefAPIVersionParse = errors.New("could not parse single pod OwnerReference APIVersion")
)

func reconcileRequestForPod(p *corev1.Pod) reconcile.Request {
	groupName := utilpod.GetPodGroupName(p)

	if groupName == "" {
		return reconcile.Request{
			Namespace: p.Namespace,
			Name:      p.Name,
		}
	}
	return reconcileRequestForPodGroup(p.Namespace, groupName)
}

func reconcileRequestForPodGroup(namespace, groupName string) reconcile.Request {
	return reconcile.Request{
		Name:      groupName,
		Namespace: fmt.Sprintf("group/%s", namespace),
	}
}

// podToReconcileRequests maps a Pod to the request that reconciles it: its
// group's when it is in one, since a request for the Pod alone fails there.
func podToReconcileRequests(_ context.Context, obj client.Object) []reconcile.Request {
	p, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	return []reconcile.Request{reconcileRequestForPod(p)}
}

// podEventHandler will convert reconcile requests for pods in group from "<namespace>/<pod-name>" to
// "group/<namespace>/<group-name>".
type podEventHandler struct {
	cleanedUpPodsExpectations *expectations.Store
}

func (h *podEventHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.Object, q)
}

func (h *podEventHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.ObjectNew, q)
}

func (h *podEventHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	p, ok := e.Object.(*corev1.Pod)
	if !ok {
		return
	}

	log := ctrl.LoggerFrom(ctx)
	if groupName := utilpod.GetPodGroupName(p); groupName != "" {
		// If the watch was temporarily unavailable, it is possible that the object reported in the event still
		// has a finalizer, but we can consider this Pod cleaned up, as it is being deleted.
		h.cleanedUpPodsExpectations.ObservedUID(log.WithValues("pod", klog.KObj(p)), types.NamespacedName{Namespace: p.Namespace, Name: groupName}, p.UID)
	}

	if logV := log.V(5); logV.Enabled() {
		logV.Info("Queueing reconcile for pod", "pod", klog.KObj(p))
	}

	q.Add(reconcileRequestForPod(p))
}

func (h *podEventHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *podEventHandler) queueReconcileForPod(ctx context.Context, object client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	p, ok := object.(*corev1.Pod)
	if !ok {
		return
	}

	log := ctrl.LoggerFrom(ctx)
	if groupName := utilpod.GetPodGroupName(p); groupName != "" {
		if !slices.Contains(p.Finalizers, podconstants.PodFinalizer) {
			h.cleanedUpPodsExpectations.ObservedUID(log.WithValues("pod", klog.KObj(p)), types.NamespacedName{Namespace: p.Namespace, Name: groupName}, p.UID)
		}
	}

	if logV := log.V(5); logV.Enabled() {
		logV.Info("Queueing reconcile for pod", "pod", klog.KObj(p))
	}

	q.Add(reconcileRequestForPod(p))
}

type workloadHandler struct{}

func (h *workloadHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForChildPod(ctx, e.Object, q)
}

func (h *workloadHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForChildPod(ctx, e.ObjectNew, q)
}

func (h *workloadHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForBlockedPodGroup(ctx, e.Object, q)
	h.queueReconcileForChildPod(ctx, e.Object, q)
}

func (h *workloadHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// queueReconcileForBlockedPodGroup requeues the pod group named after a deleted Workload
// which was not created by the pod group framework. Such a Workload makes the pod group
// refuse adoption with errNotPodGroupWorkload, which is unretryable, so without this
// enqueue the group would stay blocked until an unrelated pod event or a resync.
func (h *workloadHandler) queueReconcileForBlockedPodGroup(ctx context.Context, object client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if !features.Enabled(features.PodIntegrationValidateGroupOwner) {
		return
	}
	w, ok := object.(*kueue.Workload)
	if !ok || w.Annotations[podconstants.IsGroupWorkloadAnnotationKey] == podconstants.IsGroupWorkloadAnnotationValue {
		return
	}
	if logV := ctrl.LoggerFrom(ctx).V(5); logV.Enabled() {
		logV.Info("Queueing reconcile for the pod group unblocked by the deleted workload",
			"workload", klog.KObj(w))
	}
	q.Add(reconcileRequestForPodGroup(w.Namespace, w.Name))
}

func (h *workloadHandler) queueReconcileForChildPod(ctx context.Context, object client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	w, ok := object.(*kueue.Workload)
	if !ok {
		return
	}
	if len(w.OwnerReferences) == 0 {
		return
	}

	log := ctrl.LoggerFrom(ctx)
	if logV := log.V(5); logV.Enabled() {
		logV.Info("Queueing reconcile for parent pods", "workload", klog.KObj(w))
	}

	// Compose request for a pod group if workload has an "is-group-workload" annotation
	if w.Annotations[podconstants.IsGroupWorkloadAnnotationKey] == podconstants.IsGroupWorkloadAnnotationValue {
		if logV := log.V(5); logV.Enabled() {
			logV.Info("Queueing reconcile for the pod group", "workload", klog.KObj(w), "groupName", w.Name, "namespace", w.Namespace)
		}
		q.Add(reconcileRequestForPodGroup(w.Namespace, w.Name))
		return
	}

	// Get controller reference to a single pod object
	if ref := metav1.GetControllerOf(object); ref != nil {
		if logV := log.V(5); logV.Enabled() {
			logV.Info("Queueing reconcile for the single pod", "workload", klog.KObj(w), "controllerReference", ref)
		}

		// Parse the Group out of the OwnerReference to compare it to what was parsed out of the requested OwnerType
		refGV, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			log.Error(errFailedRefAPIVersionParse, "Failed to enqueue single pod request", "workload", klog.KObj(w), "apiVersion", ref.APIVersion)
			return
		}

		// Check if the OwnerReference is pointing to a Pod object.
		if ref.Kind == "Pod" && refGV.Group == "" {
			// Match found - add a Request for the object referred to in the OwnerReference
			q.Add(reconcile.Request{
				Name:      ref.Name,
				Namespace: object.GetNamespace()})
			return
		}
	}
}
