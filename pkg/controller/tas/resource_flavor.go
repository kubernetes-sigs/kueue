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

package tas

import (
	"context"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/leaderaware"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

type rfReconciler struct {
	logName      string
	queues       *qcache.Manager
	cache        *schdcache.Cache
	client       client.Client
	recorder     events.EventRecorder
	roleTracker  *roletracker.RoleTracker
	nodeUpdateCh chan event.GenericEvent
}

var _ reconcile.Reconciler = (*rfReconciler)(nil)
var _ predicate.TypedPredicate[*kueue.ResourceFlavor] = (*rfReconciler)(nil)

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=topologies,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch

func newRfReconciler(c client.Client, queues *qcache.Manager, cache *schdcache.Cache, recorder events.EventRecorder, roleTracker *roletracker.RoleTracker) *rfReconciler {
	return &rfReconciler{
		logName:      "tas-resourceflavor-reconciler",
		client:       c,
		queues:       queues,
		cache:        cache,
		recorder:     recorder,
		roleTracker:  roleTracker,
		nodeUpdateCh: make(chan event.GenericEvent, updateChBuffer),
	}
}

func (r *rfReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

func (r *rfReconciler) setupWithManager(mgr ctrl.Manager, cache *schdcache.Cache, cfg *configapi.Configuration) (string, error) {
	bld := builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("tas_resource_flavor_controller").
		WatchesRawSource(cache.TrackInitialSync(source.TypedKind(
			mgr.GetCache(),
			&kueue.ResourceFlavor{},
			&handler.TypedEnqueueRequestForObject[*kueue.ResourceFlavor]{},
			r,
		))).
		WatchesRawSource(source.Channel(r.nodeUpdateCh, &nodeHandler{cache: cache}))
	if features.Enabled(features.KueueDRADeviceFeasibility) {
		h := &draDeviceHandler{cache: cache}
		bld = bld.Watches(&resourcev1.ResourceSlice{}, h).
			Watches(&resourcev1.DeviceClass{}, h).
			Watches(&resourcev1.ResourceClaim{}, h)
		if features.Enabled(features.KueueDRAIntegrationDeviceTaints) && cache.DeviceTaintRulesServed() {
			bld = bld.Watches(&resourcev1.DeviceTaintRule{}, h)
		}
	}
	return TASResourceFlavorController, bld.
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("ResourceFlavor").GroupKind().String()],
		}).
		WithLogConstructor(roletracker.NewLogConstructor(r.roleTracker, "tas-resourceflavor-reconciler")).
		Complete(leaderaware.WithLeadingManager(mgr, r, &kueue.ResourceFlavor{}, cfg))
}

var _ NodeUpdateWatcher = (*rfReconciler)(nil)

func (r *rfReconciler) NotifyNodeUpdate(oldNode *corev1.Node, newNode *corev1.Node) {
	if oldNode != nil && newNode != nil && checkNodeSchedulingPropertiesChanged(newNode, oldNode) == nodeUnchanged {
		if logV := r.logger().V(5); logV.Enabled() {
			logV.Info("Skipping node update as scheduling properties are unchanged", "node", klog.KObj(newNode))
		}
		return
	}
	if oldNode != nil {
		r.nodeUpdateCh <- event.GenericEvent{Object: oldNode}
	}
	if newNode != nil {
		r.nodeUpdateCh <- event.GenericEvent{Object: newNode}
	}
}

var _ handler.EventHandler = (*nodeHandler)(nil)

// nodeHandler handles node update events.
type nodeHandler struct {
	cache *schdcache.Cache
}

func (h *nodeHandler) Create(_ context.Context, _ event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *nodeHandler) Update(_ context.Context, _ event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *nodeHandler) Delete(_ context.Context, _ event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *nodeHandler) Generic(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	node, isNode := e.Object.(*corev1.Node)
	if !isNode {
		return
	}
	// trigger reconcile for TAS flavors affected by the node being created or updated
	for name, cache := range h.cache.CloneTASCache() {
		if utiltas.NodeMatchesFlavor(node.Labels, cache.NodeLabels(), cache.TopologyLevels()) {
			q.AddAfter(reconcile.Request{
				Name: string(name)}, constants.UpdatesBatchPeriod)
		}
	}
}

var _ handler.EventHandler = (*draDeviceHandler)(nil)

// draDeviceHandler requeues TAS flavors on the DRA events that can make devices available.
type draDeviceHandler struct {
	cache *schdcache.Cache
}

func (h *draDeviceHandler) Create(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if makesDevicesAvailable(nil, e.Object, false) {
		h.requeue(q)
	}
}

func (h *draDeviceHandler) Update(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if makesDevicesAvailable(e.ObjectOld, e.ObjectNew, false) {
		h.requeue(q)
	}
}

func (h *draDeviceHandler) Delete(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if makesDevicesAvailable(e.Object, nil, e.DeleteStateUnknown) {
		h.requeue(q)
	}
}

func (h *draDeviceHandler) Generic(context.Context, event.GenericEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// makesDevicesAvailable reports whether a DRA object going from oldObj to newObj can make
// devices available. A nil oldObj is a creation and a nil newObj a deletion.
func makesDevicesAvailable(oldObj, newObj client.Object, finalStateUnknown bool) bool {
	oldClaim, oldIsClaim := oldObj.(*resourcev1.ResourceClaim)
	newClaim, newIsClaim := newObj.(*resourcev1.ResourceClaim)
	if !oldIsClaim && !newIsClaim {
		// ResourceSlices, DeviceClasses and DeviceTaintRules change rarely, and even a delete
		// can help: deleting the newer of two DeviceClasses for one extended resource makes
		// the other one resolve.
		return true
	}
	// Claims change with every Pod, so only a claim that frees its devices counts, as in
	// kube-scheduler. With the final state unknown, the deallocation may have been missed.
	switch {
	case newClaim == nil:
		return finalStateUnknown || oldClaim.Status.Allocation != nil
	case oldClaim == nil:
		return false
	default:
		return oldClaim.Status.Allocation != nil && newClaim.Status.Allocation == nil
	}
}

func (h *draDeviceHandler) requeue(q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	for name := range h.cache.CloneTASCache() {
		q.AddAfter(reconcile.Request{Name: string(name)}, constants.UpdatesBatchPeriod)
	}
}

func (r *rfReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile TAS Resource Flavor")

	flv := &kueue.ResourceFlavor{}
	if err := r.client.Get(ctx, req.NamespacedName, flv); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return reconcile.Result{}, err
		}
	}
	if flv.Spec.TopologyName != nil {
		// requeue inadmissible workloads as a change to the resource flavor,
		// the set of nodes or their devices can allow admitting a workload
		// which was previously inadmissible.
		if cqNames := r.cache.ClusterQueuesUsingFlavor(kueue.ResourceFlavorReference(req.Name)); len(cqNames) > 0 {
			qcache.NotifyRetryInadmissible(r.queues, sets.New(cqNames...))
		}
	}
	return reconcile.Result{}, nil
}

func (r *rfReconciler) Create(event event.TypedCreateEvent[*kueue.ResourceFlavor]) bool {
	if event.Object.Spec.TopologyName != nil {
		log := r.logger().WithValues("resourceFlavor", klog.KObj(event.Object))
		log.V(3).Info("Topology TAS ResourceFlavor create event")

		r.cache.AddOrUpdateResourceFlavor(log, event.Object)
		return true
	}
	return false
}

func (r *rfReconciler) Delete(event event.TypedDeleteEvent[*kueue.ResourceFlavor]) bool {
	return event.Object.Spec.TopologyName != nil
}

func (r *rfReconciler) Update(event event.TypedUpdateEvent[*kueue.ResourceFlavor]) bool {
	switch {
	case ptr.Equal(event.ObjectOld.Spec.TopologyName, event.ObjectNew.Spec.TopologyName):
		if event.ObjectNew.Spec.TopologyName != nil &&
			(!equality.Semantic.DeepEqual(event.ObjectOld.Spec.Tolerations, event.ObjectNew.Spec.Tolerations) ||
				!equality.Semantic.DeepEqual(event.ObjectOld.Spec.NodeTaints, event.ObjectNew.Spec.NodeTaints) ||
				!equality.Semantic.DeepEqual(event.ObjectOld.Spec.NodeLabels, event.ObjectNew.Spec.NodeLabels)) {
			log := r.logger().WithValues("resourceFlavor", klog.KObj(event.ObjectNew))
			log.V(3).Info("TAS ResourceFlavor tolerations, nodeTaints or nodeLabels updated")
			r.cache.AddOrUpdateResourceFlavor(log, event.ObjectNew)
			return true
		}
		return false
	case event.ObjectOld.Spec.TopologyName == nil:
		return true
	default:
		// topologyName was set so is changed or removed
		return event.ObjectNew.Spec.TopologyName != nil
	}
}

func (r *rfReconciler) Generic(event event.TypedGenericEvent[*kueue.ResourceFlavor]) bool {
	return false
}

type eventType int64

const (
	nodeAllocatableChanged eventType = 1 << iota
	nodeLabelsChanged
	nodeTaintsChanged
	nodeConditionsChanged
	nodeAnnotationsChanged
	nodeSpecUnschedulableChanged

	nodeUnchanged eventType = 0
)

type nodeChangeExtractor func(newNode, oldNode *corev1.Node) eventType

var nodeChangeExtractors = []nodeChangeExtractor{
	extractNodeSpecUnschedulableChange,
	extractNodeAllocatableChange,
	extractNodeLabelsChange,
	extractNodeTaintsChange,
	extractNodeConditionsChange,
	extractNodeAnnotationsChange,
}

func checkNodeSchedulingPropertiesChanged(newNode, oldNode *corev1.Node) eventType {
	var et eventType
	for _, fn := range nodeChangeExtractors {
		et |= fn(newNode, oldNode)
	}
	return et
}

func extractNodeAllocatableChange(newNode, oldNode *corev1.Node) eventType {
	if equality.Semantic.DeepEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable) {
		return nodeUnchanged
	}
	return nodeAllocatableChanged
}

func extractNodeLabelsChange(newNode, oldNode *corev1.Node) eventType {
	if equality.Semantic.DeepEqual(newNode.GetLabels(), oldNode.GetLabels()) {
		return nodeUnchanged
	}
	return nodeLabelsChanged
}

func extractNodeTaintsChange(newNode, oldNode *corev1.Node) eventType {
	if equality.Semantic.DeepEqual(newNode.Spec.Taints, oldNode.Spec.Taints) {
		return nodeUnchanged
	}
	return nodeTaintsChanged
}

func extractNodeConditionsChange(newNode, oldNode *corev1.Node) eventType {
	strip := func(conditions []corev1.NodeCondition) map[corev1.NodeConditionType]corev1.ConditionStatus {
		conditionStatuses := make(map[corev1.NodeConditionType]corev1.ConditionStatus, len(conditions))
		for i := range conditions {
			conditionStatuses[conditions[i].Type] = conditions[i].Status
		}
		return conditionStatuses
	}
	if equality.Semantic.DeepEqual(strip(oldNode.Status.Conditions), strip(newNode.Status.Conditions)) {
		return nodeUnchanged
	}
	return nodeConditionsChanged
}

func extractNodeSpecUnschedulableChange(newNode, oldNode *corev1.Node) eventType {
	if newNode.Spec.Unschedulable == oldNode.Spec.Unschedulable {
		return nodeUnchanged
	}
	return nodeSpecUnschedulableChanged
}

func extractNodeAnnotationsChange(newNode, oldNode *corev1.Node) eventType {
	if equality.Semantic.DeepEqual(oldNode.GetAnnotations(), newNode.GetAnnotations()) {
		return nodeUnchanged
	}
	return nodeAnnotationsChanged
}
