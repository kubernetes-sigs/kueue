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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	podsetinfo "sigs.k8s.io/kueue/pkg/podset"
	utilclient "sigs.k8s.io/kueue/pkg/util/client"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utilpodset "sigs.k8s.io/kueue/pkg/util/podset"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltaints "sigs.k8s.io/kueue/pkg/util/taints"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/util/tas/ranks"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	nodeMultipleFailuresEvictionMessageFormat = "Workload eviction triggered due to multiple TAS assigned node failures, including: %s"
	reconcileBatchPeriod                      = 100 * time.Millisecond

	// Matches the API limit on Workload.Status.UnhealthyNodes.
	maxUnhealthyNodes = 8

	podTerminatedByKueueConditionType    = "TerminatedByKueue"
	podTerminatedByKueueConditionReason  = "UnschedulableOnAssignedNode"
	podTerminatedByKueueConditionMessage = "Pod terminated by Kueue NodeController due to node taint"
	podTerminatedByKueueEventReason      = "PodTerminatedByKueue"

	// podReasonDeletionByDeviceTaintManager is the DisruptionTarget reason that the
	// kube-controller-manager device taint eviction controller sets on a Pod before
	// deleting it for an untolerated NoExecute device taint.
	podReasonDeletionByDeviceTaintManager = "DeletionByDeviceTaintManager"
)

type workloadStatus int

const (
	// workloadHealthy indicates that the workload does not need to be replaced on the node.
	// This happens if the node is healthy, if the workload has permanent tolerations for the node's taints,
	// or if all of the workload's pods assigned to the node have succeeded.
	workloadHealthy workloadStatus = iota

	// workloadUnhealthy indicates that the workload needs to be replaced or evicted from the node,
	// and is ready for it (e.g. all of its pods on the node have fully terminated).
	workloadUnhealthy

	// workloadHealthUnknown indicates that it's impossible to determine the workload health
	// from the node (e.g. error fetching resources).
	workloadHealthUnknown
)

type taintToleration int

const (
	toleratedTemporarily taintToleration = iota
	toleratedPermanently
	untoleratedTaint
)

type NodeUpdateWatcher interface {
	NotifyNodeUpdate(oldNode *corev1.Node, newNode *corev1.Node)
}

type nodeReconcilerOptions struct {
	watchers     []NodeUpdateWatcher
	customLabels *metrics.CustomLabels
}

// NodeReconcilerOption configures the reconciler.
type NodeReconcilerOption func(*nodeReconcilerOptions)

func WithWatchers(watchers ...NodeUpdateWatcher) NodeReconcilerOption {
	return func(o *nodeReconcilerOptions) {
		o.watchers = watchers
	}
}

func withCustomLabels(cl *metrics.CustomLabels) NodeReconcilerOption {
	return func(o *nodeReconcilerOptions) {
		o.customLabels = cl
	}
}

// workloadHealthCheck holds the health status of a workload on a specific node and any pods that need termination.
type workloadHealthCheck struct {
	status          workloadStatus
	podsToTerminate []*corev1.Pod
}

// nodeReconciler reconciles Nodes to detect failures and update affected Workloads
type nodeReconciler struct {
	client       client.Client
	cache        *schdcache.Cache
	clock        clock.Clock
	logName      string
	recorder     events.EventRecorder
	roleTracker  *roletracker.RoleTracker
	watchers     []NodeUpdateWatcher
	customLabels *metrics.CustomLabels

	// deviceTaintMarks remembers the Pods that the device taint eviction controller
	// evicted. The evicted Pod is the only signal, and it can be gone before the
	// Node is marked or replaced.
	deviceTaintMarks deviceTaintMarks
}

func (r *nodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile Node")

	// req.Name is the node's kubernetes.io/hostname label value, which is what
	// hostname-level TopologyAssignments and Pod nodeSelectors refer to. It can
	// differ from the Node name, so the Node is looked up by the label.
	var nodes corev1.NodeList
	if err := r.client.List(ctx, &nodes, client.MatchingFields{indexer.NodeHostnameKey: req.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if len(nodes.Items) > 1 {
		// The label is not guaranteed to be unique. Picking one of the Nodes would
		// apply its readiness and its Pods to the workloads assigned to the other,
		// and no retry can disambiguate them, so skip the hostname. Adding or
		// removing a Node triggers another reconcile once the conflict is resolved.
		log.Error(nil, "Multiple Nodes share the hostname, skipping the reconcile",
			"nodes", utilslices.Map(nodes.Items, func(n *corev1.Node) string { return n.Name }))
		return ctrl.Result{}, nil
	}
	nodeExists := len(nodes.Items) > 0

	var node *corev1.Node
	var readyCondition *corev1.NodeCondition
	if nodeExists {
		node = &nodes.Items[0]
		readyCondition = utiltas.GetNodeCondition(node, corev1.NodeReady)
	}

	tasWorkloads, err := r.getWorkloadsOnNodeFromTASAssignment(ctx, req.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	affectedWorkloads := sets.New[types.NamespacedName]()
	for i := range tasWorkloads {
		affectedWorkloads.Insert(client.ObjectKeyFromObject(&tasWorkloads[i]))
	}

	if !nodeExists || readyCondition == nil {
		if !nodeExists {
			r.deviceTaintMarks.retainWorkloads(req.Name, nil)
			log.V(3).Info("Node not found. Marking as failed immediately")
		} else {
			log.V(3).Info("NodeReady condition is missing. Marking as failed immediately")
		}
		if features.Enabled(features.TASReplaceNodeOnPodTermination) && features.Enabled(features.TASKeepNodeWithSucceededPods) {
			affectedWorkloads, err = r.withoutCompletedWorkloads(ctx, req.Name, tasWorkloads)
			if err != nil {
				return ctrl.Result{}, err
			}
		}
		_, err := r.handleUnhealthyNode(ctx, req.Name, affectedWorkloads)
		return ctrl.Result{}, err
	}

	nodeSelectorPodsByWorkload, err := r.listPodsAssignedByNodeSelector(ctx, req.Name)
	if err != nil {
		return ctrl.Result{}, err
	}

	latePodWorkloads, err := r.getWorkloadsFromPodsOnNode(ctx, req.Name, affectedWorkloads, nodeSelectorPodsByWorkload)
	if err != nil {
		return ctrl.Result{}, err
	}
	affectedWorkloads = affectedWorkloads.Union(latePodWorkloads)

	return r.reconcileWorkloadsOnNode(ctx, req.Name, node, affectedWorkloads, nodeSelectorPodsByWorkload)
}

var _ reconcile.Reconciler = (*nodeReconciler)(nil)
var _ predicate.TypedPredicate[*corev1.Node] = (*nodeReconciler)(nil)

func (r *nodeReconciler) Generic(event.TypedGenericEvent[*corev1.Node]) bool {
	return false
}

func (r *nodeReconciler) Create(e event.TypedCreateEvent[*corev1.Node]) bool {
	r.cache.TASCache().SyncNode(e.Object)
	r.notifyWatchers(nil, e.Object)
	return features.Enabled(features.TASFailedNodeReplacement)
}

func (r *nodeReconciler) Update(e event.TypedUpdateEvent[*corev1.Node]) bool {
	r.cache.TASCache().SyncNode(e.ObjectNew)
	r.notifyWatchers(e.ObjectOld, e.ObjectNew)
	if !features.Enabled(features.TASFailedNodeReplacement) {
		return false
	}
	newReady := utiltas.IsNodeStatusConditionTrue(e.ObjectNew.Status.Conditions, corev1.NodeReady)
	oldReady := utiltas.IsNodeStatusConditionTrue(e.ObjectOld.Status.Conditions, corev1.NodeReady)
	if oldReady != newReady {
		r.logger().V(4).Info("Node Ready status changed, triggering reconcile", "node", klog.KObj(e.ObjectNew), "previousReady", oldReady, "ready", newReady)
		return true
	}
	if features.Enabled(features.TASReplaceNodeOnNodeTaints) && !equality.Semantic.DeepEqual(e.ObjectOld.Spec.Taints, e.ObjectNew.Spec.Taints) {
		r.logger().V(4).Info("Node taints changed, triggering reconcile", "node", klog.KObj(e.ObjectNew))
		return true
	}
	return false
}

func (r *nodeReconciler) Delete(e event.TypedDeleteEvent[*corev1.Node]) bool {
	r.cache.TASCache().DeleteNodeByName(e.Object.Name)
	r.notifyWatchers(e.Object, nil)
	return features.Enabled(features.TASFailedNodeReplacement)
}

//+kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods/status,verbs=patch
//+kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
//+kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;patch

func newNodeReconciler(
	client client.Client,
	recorder events.EventRecorder,
	cache *schdcache.Cache,
	roleTracker *roletracker.RoleTracker,
	opts ...NodeReconcilerOption,
) *nodeReconciler {
	options := nodeReconcilerOptions{}
	for _, opt := range opts {
		opt(&options)
	}
	return &nodeReconciler{
		client:       client,
		cache:        cache,
		logName:      "tas-node-reconciler",
		clock:        clock.RealClock{},
		recorder:     recorder,
		roleTracker:  roleTracker,
		watchers:     options.watchers,
		customLabels: options.customLabels,
	}
}

func (r *nodeReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

func (r *nodeReconciler) notifyWatchers(oldNode, newNode *corev1.Node) {
	for _, w := range r.watchers {
		w.NotifyNodeUpdate(oldNode, newNode)
	}
}

func (r *nodeReconciler) SetupWithManager(mgr ctrl.Manager, cfg *config.Configuration) (string, error) {
	podHandler := &nodeFailurePodHandler{client: r.client, deviceTaintMarks: &r.deviceTaintMarks, roleTracker: r.roleTracker}
	return TASNodeController, builder.ControllerManagedBy(mgr).
		Named("tas_node_controller").
		WatchesRawSource(source.TypedKind(
			mgr.GetCache(),
			&corev1.Node{},
			handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, node *corev1.Node) []reconcile.Request {
				return []reconcile.Request{{Name: utiltas.NodeHostname(node)}}
			}),
			r,
		)).
		Watches(&corev1.Pod{}, podHandler).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[corev1.SchemeGroupVersion.WithKind("Node").GroupKind().String()],
			LogConstructor:          roletracker.NewLogConstructor(r.roleTracker, "tas-node-reconciler"),
		}).
		Complete(core.WithLeadingManager(mgr, r, &corev1.Node{}, cfg))
}

// / listPodsAssignedByNodeSelector returns a map of pods that are assigned to this node via nodeSelector, grouped by workload.
func (r *nodeReconciler) listPodsAssignedByNodeSelector(ctx context.Context, nodeName string) (map[types.NamespacedName][]*corev1.Pod, error) {
	var podList corev1.PodList
	if err := r.client.List(ctx, &podList, client.MatchingFields{indexer.PodNodeSelectorHostnameKey: nodeName}); err != nil {
		return nil, fmt.Errorf("failed to list pods for node selector %s: %w", nodeName, err)
	}

	return groupPodsByWorkload(podList.Items), nil
}

func groupPodsByWorkload(pods []corev1.Pod) map[types.NamespacedName][]*corev1.Pod {
	result := make(map[types.NamespacedName][]*corev1.Pod)
	for i := range pods {
		pod := &pods[i]
		if wlName, found := pod.Annotations[kueue.WorkloadAnnotation]; found {
			key := types.NamespacedName{Name: wlName, Namespace: pod.Namespace}
			result[key] = append(result[key], pod)
		}
	}
	return result
}

// withoutCompletedWorkloads returns the keys of the workloads that still need the
// failed node, leaving out those whose pod indexes assigned to the node have all
// completed. The Node object is gone or not reporting readiness, so the pods are
// found by their hostname nodeSelector.
func (r *nodeReconciler) withoutCompletedWorkloads(ctx context.Context, hostname string, workloads []kueue.Workload) (sets.Set[types.NamespacedName], error) {
	podsByWorkload, err := r.listPodsAssignedByNodeSelector(ctx, hostname)
	if err != nil {
		return nil, err
	}
	result := sets.New[types.NamespacedName]()
	for i := range workloads {
		wl := &workloads[i]
		wlKey := client.ObjectKeyFromObject(wl)
		if !allAssignedPodsSucceeded(wl, hostname, podsByWorkload[wlKey]) {
			result.Insert(wlKey)
		}
	}
	return result, nil
}

// getWorkloadsFromPodsOnNode returns the set of workloads that pods on the node belong to.
// It ignores the workloads that are already in the existingWorkloads set.
func (r *nodeReconciler) getWorkloadsFromPodsOnNode(
	ctx context.Context,
	nodeName string,
	existingWorkloads sets.Set[types.NamespacedName],
	nodeSelectorPodsByWorkload map[types.NamespacedName][]*corev1.Pod,
) (sets.Set[types.NamespacedName], error) {
	latePodWorkloads := sets.New[types.NamespacedName]()
	log := ctrl.LoggerFrom(ctx)
	for wlKey := range nodeSelectorPodsByWorkload {
		if existingWorkloads.Has(wlKey) {
			continue
		}
		var wl kueue.Workload
		if err := r.client.Get(ctx, wlKey, &wl); err != nil {
			log.V(4).Info("Failed to get workload", "nodeHostname", nodeName, "workload", klog.KRef(wlKey.Namespace, wlKey.Name), "error", err)
			continue
		}
		if !workload.IsFinished(&wl) && !workload.IsEvicted(&wl) {
			latePodWorkloads.Insert(wlKey)
		}
	}
	return latePodWorkloads, nil
}

// getWorkloadsOnNodeFromTASAssignment gets all workloads that have the given node assigned in TAS topology assignment
func (r *nodeReconciler) getWorkloadsOnNodeFromTASAssignment(ctx context.Context, nodeName string) ([]kueue.Workload, error) {
	var workloadsOnNode kueue.WorkloadList
	if err := r.client.List(ctx, &workloadsOnNode, client.MatchingFields{indexer.AdmittedWorkloadNodesKey: nodeName}); err != nil {
		return nil, fmt.Errorf("failed to list workloads: %w", err)
	}
	return workloadsOnNode.Items, nil
}

func (r *nodeReconciler) getWorkloadStatus(
	ctx context.Context,
	nodeName string,
	node *corev1.Node,
	wlKey types.NamespacedName,
	wl *kueue.Workload,
	nodeSelectorAssignedPods []*corev1.Pod,
) (workloadHealthCheck, error) {
	if err := r.client.Get(ctx, wlKey, wl); err != nil {
		if apierrors.IsNotFound(err) {
			return workloadHealthCheck{status: workloadHealthy}, nil
		}
		return workloadHealthCheck{status: workloadHealthUnknown}, err
	}

	ready := utiltas.IsNodeStatusConditionTrue(node.Status.Conditions, corev1.NodeReady)
	hasTASAssignment := utiltas.HasTASAssignmentOnNode(wl.Status.Admission, nodeName)

	switch {
	case !hasTASAssignment:
		r.deviceTaintMarks.removeWorkload(nodeName, wlKey)
		// If a pod arrives late (via nodeSelector) and its node is no longer part
		// of the topology assignment, catch and fail the stray pod.
		return workloadHealthCheck{status: workloadHealthy, podsToTerminate: getPodsToTerminate(nodeSelectorAssignedPods)}, nil
	case !ready:
		if !features.Enabled(features.TASReplaceNodeOnPodTermination) {
			return workloadHealthCheck{status: workloadUnhealthy}, nil
		}
	case !features.Enabled(features.TASReplaceNodeOnNodeTaints) || !hasSchedulingTaints(node.Spec.Taints):
		return r.checkDeviceTaintEviction(ctx, node, wl, nodeSelectorAssignedPods)
	default:
		podSets, err := r.podSetsWithEffectiveTolerationsOnNode(ctx, wl, nodeName)
		if err != nil {
			return workloadHealthCheck{status: workloadHealthUnknown}, err
		}
		untolerated, temporarilyTolerated := classifyTaints(ctx, node.Spec.Taints, podSets)
		if len(untolerated) > 0 && !features.Enabled(features.TASReplaceNodeOnPodTermination) {
			return workloadHealthCheck{status: workloadUnhealthy}, nil
		}
		if len(untolerated) == 0 && len(temporarilyTolerated) == 0 {
			return r.checkDeviceTaintEviction(ctx, node, wl, nodeSelectorAssignedPods)
		}
	}
	// The node is NotReady or has taints the workload does not tolerate permanently,
	// so its health depends on whether its pods on the node are still progressing.
	return r.checkPodsOnNode(ctx, node, wl, nodeSelectorAssignedPods)
}

// checkDeviceTaintEviction checks a Node whose taints the workload tolerates.
// A NoExecute device taint evicts only the Pods that use the tainted device and
// leaves the Node Ready and untainted, while the replacement Pods stay pinned to
// the Node. Once all of the workload's Pods there are terminating or terminated,
// the Node is marked unhealthy so that the scheduler replaces it.
// Elastic workloads are not supported yet.
func (r *nodeReconciler) checkDeviceTaintEviction(
	ctx context.Context,
	node *corev1.Node,
	wl *kueue.Workload,
	nodeSelectorAssignedPods []*corev1.Pod,
) (workloadHealthCheck, error) {
	if !deviceTaintEvictionEnabled() || workload.IsElasticWorkload(wl) {
		return workloadHealthCheck{status: workloadHealthy}, nil
	}
	pods, err := r.listPodsOnNode(ctx, wl, node.Name)
	if err != nil {
		return workloadHealthCheck{status: workloadHealthUnknown}, err
	}
	hostname := utiltas.NodeHostname(node)
	for _, pod := range pods {
		if c := deviceTaintEvictionCondition(pod); c != nil && !pod.DeletionTimestamp.IsZero() && !isStaleEviction(pod, c, wl) {
			r.deviceTaintMarks.recordEvictedPod(hostname, wl, pod.UID)
		}
	}
	if features.Enabled(features.TASKeepNodeWithSucceededPods) && allAssignedPodsSucceeded(wl, hostname, nodeSelectorAssignedPods) {
		r.deviceTaintMarks.markNodeKept(hostname, wl)
		return workloadHealthCheck{status: workloadHealthy}, nil
	}
	if hasProgressingPods(pods) {
		r.deviceTaintMarks.markNodeReplaced(hostname, wl)
		return workloadHealthCheck{status: workloadHealthy}, nil
	}
	status := r.deviceTaintMarks.checkNodeStatus(hostname, wl)
	if status != workloadUnhealthy {
		return workloadHealthCheck{status: status}, nil
	}
	return workloadHealthCheck{status: workloadUnhealthy, podsToTerminate: getPodsToTerminate(nodeSelectorAssignedPods)}, nil
}

func hasSchedulingTaints(taints []corev1.Taint) bool {
	return slices.ContainsFunc(taints, func(taint corev1.Taint) bool {
		return utiltaints.IsSchedulingTaint(&taint)
	})
}

func (r *nodeReconciler) podSetsWithEffectiveTolerationsOnNode(ctx context.Context, wl *kueue.Workload, nodeName string) ([]kueue.PodSet, error) {
	if wl.Status.Admission == nil {
		return nil, nil
	}

	var result []kueue.PodSet
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if !utiltas.HasNodeInPodSetAssignment(psa, nodeName) {
			continue
		}

		ps := utilpodset.FindPodSetByName(wl.Spec.PodSets, psa.Name)
		if ps == nil {
			continue
		}

		effective := ps.DeepCopy()
		info, err := podsetinfo.FromAssignment(ctx, r.client, psa, ps)
		if err != nil {
			return nil, err
		}

		for _, admissionCheck := range wl.Status.AdmissionChecks {
			for _, podSetUpdate := range admissionCheck.PodSetUpdates {
				if podSetUpdate.Name == psa.Name {
					if err := info.Merge(podsetinfo.FromUpdate(&podSetUpdate)); err != nil {
						return nil, fmt.Errorf("in admission check %q: %w", admissionCheck.Name, err)
					}
					break
				}
			}
		}
		if err := podsetinfo.Merge(ctrl.LoggerFrom(ctx), &effective.Template.ObjectMeta, &effective.Template.Spec, info); err != nil {
			return nil, err
		}
		result = append(result, *effective)
	}
	return result, nil
}

// checkPodsOnNode reports the workload as healthy while any of its pods bound
// to the node is still progressing, and as unhealthy otherwise.
func (r *nodeReconciler) checkPodsOnNode(
	ctx context.Context,
	node *corev1.Node,
	wl *kueue.Workload,
	nodeSelectorAssignedPods []*corev1.Pod,
) (workloadHealthCheck, error) {
	boundPods, err := r.listPodsOnNode(ctx, wl, node.Name)
	if err != nil {
		return workloadHealthCheck{status: workloadHealthUnknown}, fmt.Errorf("failed to list scheduled pods on node %s: %w", node.Name, err)
	}
	status := workloadUnhealthy
	hostname := utiltas.NodeHostname(node)
	if hasProgressingPods(boundPods) {
		status = workloadHealthy
	} else if features.Enabled(features.TASKeepNodeWithSucceededPods) && allAssignedPodsSucceeded(wl, hostname, nodeSelectorAssignedPods) {
		r.deviceTaintMarks.markNodeKept(hostname, wl)
		status = workloadHealthy
	}
	return workloadHealthCheck{status: status, podsToTerminate: getPodsToTerminate(nodeSelectorAssignedPods)}, nil
}

// podIndex identifies a pod index within a PodSet of the workload.
type podIndex struct {
	podSet   kueue.PodSetReference
	index    int
	subGroup int // -1 when the PodSet has no subgroup
}

// allAssignedPodsSucceeded reports whether every pod index that the workload's
// TopologyAssignment places on the node has completed, so no pod of the
// workload needs to run on the node again.
//
// Only the job integration or the user knows whether a Pod can still run in the
// place of a succeeded one, so the Pods must also be annotated with
// PodSetFailedNodeWithSucceededPodsAnnotation set to Keep. Other workloads keep
// the node unhealthy.
//
// Completion is tracked per pod index rather than per Pod object: an index can
// have several Pods (for example, a failed Pod and its successful retry, or two
// Pods created for the same index), and only one success counts. When a Pod's
// index cannot be determined, the node is conservatively treated as still needed.
//
// Only Pods scheduled since the current quota reservation count, together with
// Pods that Kueue failed since then before they were bound. A Pod that
// succeeded before the workload was evicted and admitted again does not fill a
// slot of the current TopologyAssignment, so it must not keep the node.
//
// hostname is the node's kubernetes.io/hostname label, used by the TopologyAssignment,
// and pods are the workload's Pods whose nodeSelector assigns them to that hostname.
func allAssignedPodsSucceeded(wl *kueue.Workload, hostname string, pods []*corev1.Pod) bool {
	if wl.Status.Admission == nil {
		return false
	}
	quotaReserved := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
	if quotaReserved == nil || quotaReserved.Status != metav1.ConditionTrue {
		return false
	}
	indexes := sets.New[podIndex]()
	succeeded := sets.New[podIndex]()
	for _, pod := range pods {
		// A Pod that is still running needs the node, even when another Pod of the
		// same index has succeeded.
		if isProgressingPod(pod) {
			return false
		}
		if !scheduledSince(pod, quotaReserved.LastTransitionTime.Time) &&
			!terminatedByKueueSince(pod, quotaReserved.LastTransitionTime.Time) {
			continue
		}
		// For example, a JobSet that can restart recreates its Jobs together with
		// their succeeded Pods, and a serving workload replaces its succeeded Pods.
		if pod.Annotations[kueue.PodSetFailedNodeWithSucceededPodsAnnotation] != kueue.PodSetFailedNodeWithSucceededPodsKeep {
			return false
		}
		key, ok := podIndexKey(wl, pod)
		if !ok {
			return false
		}
		indexes.Insert(key)
		if pod.Status.Phase == corev1.PodSucceeded {
			succeeded.Insert(key)
		}
	}
	if !succeeded.Equal(indexes) {
		return false
	}
	completedCount := make(map[kueue.PodSetReference]int32)
	for key := range succeeded {
		completedCount[key.podSet]++
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		// Indexes whose Pods are not created yet still need the node.
		if completedCount[psa.Name] < utiltas.PodCountOnNodeInPodSetAssignment(psa, hostname) {
			return false
		}
	}
	return true
}

// scheduledSince reports whether the Pod was bound to a node at or after t.
// The API server sets the PodScheduled condition when it binds the Pod, so the
// time is comparable with the Workload's conditions. Timestamps have a
// granularity of one second, so a Pod bound in the same second as t counts.
func scheduledSince(pod *corev1.Pod, t time.Time) bool {
	for i := range pod.Status.Conditions {
		cond := &pod.Status.Conditions[i]
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionTrue {
			return !cond.LastTransitionTime.Time.Before(t)
		}
	}
	return false
}

// terminatedByKueueSince reports whether Kueue failed the Pod at or after t.
// Kueue fails a Pod that cannot be scheduled on its assigned node, so the Pod
// is never bound and scheduledSince does not count it.
func terminatedByKueueSince(pod *corev1.Pod, t time.Time) bool {
	for i := range pod.Status.Conditions {
		cond := &pod.Status.Conditions[i]
		if cond.Type == podTerminatedByKueueConditionType && cond.Status == corev1.ConditionTrue {
			return !cond.LastTransitionTime.Time.Before(t)
		}
	}
	return false
}

// podIndexKey returns the pod index of the pod within its PodSet.
// It returns false when the index cannot be determined.
func podIndexKey(wl *kueue.Workload, pod *corev1.Pod) (podIndex, bool) {
	psName := utilpod.PodSetName(pod)
	ps := utilpodset.FindPodSetByName(wl.Spec.PodSets, psName)
	if ps == nil {
		return podIndex{}, false
	}
	key := podIndex{podSet: psName, subGroup: -1}
	if ps.TopologyRequest == nil || ps.TopologyRequest.PodIndexLabel == nil {
		// A PodSet of count one can still have several indexes, for example a Job with
		// parallelism 1 and completions above 1. So pods of a single-pod PodSet are treated
		// as the same index only when the PodSet declares no index label; a pod that lacks
		// a declared index label, such as a pod of a NonIndexed Job, has an unknown index.
		return key, ps.Count == 1
	}
	index, subGroupIndex, err := ranks.IndexesForPod(pod, ps.TopologyRequest)
	if err != nil {
		return podIndex{}, false
	}
	key.index = index
	if subGroupIndex != nil {
		key.subGroup = *subGroupIndex
	}
	return key, true
}

// evictWorkloadIfNeeded idempotently evicts the workload when the node has failed.
// It returns whether the workload was evicted, and whether an error was encountered.
//
// TASReplaceMultipleFailedNodes allows up to eight unhealthy nodes to wait for replacement.
func (r *nodeReconciler) evictWorkloadIfNeeded(ctx context.Context, log logr.Logger, wl *kueue.Workload, nodeName string) (bool, error) {
	if workload.HasUnhealthyNodes(wl) && !workload.HasUnhealthyNode(wl, nodeName) && !workload.IsEvicted(wl) {
		if features.Enabled(features.TASReplaceMultipleFailedNodes) && len(wl.Status.UnhealthyNodes) < maxUnhealthyNodes {
			if logV := log.V(3); logV.Enabled() {
				logV.Info("Skipping eviction; replacing failed nodes in place (within eviction threshold)",
					"unhealthyNodes", workload.UnhealthyNodeNames(wl), "nodeHostname", nodeName, "evictionThreshold", maxUnhealthyNodes)
			}
			return false, nil
		}
		unhealthyNodeNames := workload.UnhealthyNodeNames(wl)
		allUnhealthyNodeNames := append(unhealthyNodeNames, nodeName)
		unhealthyNodesList := strings.Join(allUnhealthyNodeNames, ", ")
		evictionMsg := fmt.Sprintf(nodeMultipleFailuresEvictionMessageFormat, unhealthyNodesList)
		if evictionErr := workload.Evict(
			ctx, r.client, r.recorder, wl,
			kueue.WorkloadEvictedDueToNodeFailures, evictionMsg, "",
			r.clock, r.cache.RecordLocalQueueMetricsForWorkload, r.roleTracker, r.customLabels,
		); evictionErr != nil {
			evictionErr = fmt.Errorf("evicting workload %s due to failures of nodes %s: %w", klog.KObj(wl), unhealthyNodesList, evictionErr)
			return false, utillogging.ErrorWithValues(evictionErr,
				"workload", klog.KObj(wl),
				"unhealthyNodes", allUnhealthyNodeNames)
		}
		log.V(3).Info("Evicted workload due to multiple node failures", "unhealthyNodes", allUnhealthyNodeNames)
		// Evict writes the condition but reports nothing for a workload without a quota reservation.
		if wl.Status.Admission != nil {
			cqName := wl.Status.Admission.ClusterQueue
			metrics.ReportTASNodeReplacement(cqName, metrics.TASNodeReplacementResultMultipleNodeFailures, r.customLabels.CQGet(cqName), r.roleTracker)
		}
		return true, nil
	}
	return false, nil
}

// handleUnhealthyNode finds workloads with pods on the specified node
// and patches their status to indicate the node is to replace.
// It also terminates any late pods assigned to the node via nodeSelector.
// It returns a set of workloads that were evicted during this process.
func (r *nodeReconciler) handleUnhealthyNode(ctx context.Context, nodeName string, affectedWorkloads sets.Set[types.NamespacedName]) (sets.Set[types.NamespacedName], error) {
	log := ctrl.LoggerFrom(ctx)
	var workloadProcessingErrors []error
	evictedWorkloads := sets.New[types.NamespacedName]()
	for wlKey := range affectedWorkloads {
		wlRef := klog.KRef(wlKey.Namespace, wlKey.Name)
		wlLog := log.WithValues("workload", wlRef)
		var wl kueue.Workload
		if err := r.client.Get(ctx, wlKey, &wl); err != nil {
			if apierrors.IsNotFound(err) {
				wlLog.V(4).Info("Workload not found, skipping")
			} else {
				err = fmt.Errorf("getting workload %s: %w", wlRef, err)
				workloadProcessingErrors = append(workloadProcessingErrors, utillogging.ErrorWithValues(err, "workload", wlRef))
			}
			continue
		}
		// evict workload when workload already has a different node marked for replacement
		evictedNow, err := r.evictWorkloadIfNeeded(ctx, wlLog, &wl, nodeName)
		if err != nil {
			workloadProcessingErrors = append(workloadProcessingErrors, err)
			continue
		}
		if evictedNow || workload.IsEvicted(&wl) {
			r.deviceTaintMarks.forgetEvictedWorkload(&wl)
			evictedWorkloads.Insert(wlKey)
			continue
		}
		if err := r.addUnhealthyNode(ctx, &wl, nodeName); err != nil {
			err = fmt.Errorf("adding node to unhealthyNodes for workload %s: %w", wlRef, err)
			workloadProcessingErrors = append(workloadProcessingErrors, utillogging.ErrorWithValues(err, "workload", wlRef))
			continue
		}
		r.deviceTaintMarks.markNodeReported(nodeName, wlKey)
	}
	if len(workloadProcessingErrors) > 0 {
		return evictedWorkloads, errors.Join(workloadProcessingErrors...)
	}
	return evictedWorkloads, nil
}

func (r *nodeReconciler) reconcileWorkloadsOnNode(
	ctx context.Context,
	nodeName string,
	node *corev1.Node,
	allTASWorkloads sets.Set[types.NamespacedName],
	nodeSelectorPodsByWorkload map[types.NamespacedName][]*corev1.Pod,
) (ctrl.Result, error) {
	r.deviceTaintMarks.retainWorkloads(nodeName, allTASWorkloads)
	if allTASWorkloads.Len() == 0 {
		return ctrl.Result{}, nil
	}

	unhealthyWorkloads := sets.New[types.NamespacedName]()
	notUnhealthyWorkloads := sets.New[types.NamespacedName]()
	podsToTerminateMap := make(map[types.NamespacedName][]*corev1.Pod)

	for wlKey := range allTASWorkloads {
		var wl kueue.Workload
		result, err := r.getWorkloadStatus(ctx, nodeName, node, wlKey, &wl, nodeSelectorPodsByWorkload[wlKey])
		if err != nil {
			return ctrl.Result{}, err
		}

		if len(result.podsToTerminate) > 0 {
			podsToTerminateMap[wlKey] = result.podsToTerminate
		}

		switch result.status {
		case workloadUnhealthy:
			unhealthyWorkloads.Insert(wlKey)
		case workloadHealthy:
			notUnhealthyWorkloads.Insert(wlKey)
		}
	}

	evictedWorkloads := sets.New[types.NamespacedName]()
	if len(unhealthyWorkloads) > 0 {
		evicted, err := r.handleUnhealthyNode(ctx, nodeName, unhealthyWorkloads)
		if err != nil {
			return ctrl.Result{}, err
		}
		evictedWorkloads = evicted
	}

	if len(notUnhealthyWorkloads) > 0 {
		if err := r.handleHealthyNode(ctx, nodeName, notUnhealthyWorkloads); err != nil {
			return ctrl.Result{}, err
		}
	}

	for wlKey, pods := range podsToTerminateMap {
		if evictedWorkloads.Has(wlKey) {
			continue
		}
		if err := r.markPodsFailed(ctx, pods); err != nil {
			return ctrl.Result{}, fmt.Errorf("marking pods as failed: %w", err)
		}
	}

	return ctrl.Result{}, nil
}

func (r *nodeReconciler) markPodsFailed(ctx context.Context, pods []*corev1.Pod) error {
	for _, p := range pods {
		err := utilclient.PatchStatus(ctx, r.client, p, func() (bool, error) {
			p.Status.Phase = corev1.PodFailed
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
				Type:               podTerminatedByKueueConditionType,
				Status:             corev1.ConditionTrue,
				Reason:             podTerminatedByKueueConditionReason,
				Message:            podTerminatedByKueueConditionMessage,
				LastTransitionTime: metav1.NewTime(r.clock.Now()),
			})
			return true, nil
		})
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		} else {
			r.recorder.Eventf(p, nil, corev1.EventTypeNormal, podTerminatedByKueueEventReason, "PodTerminated", podTerminatedByKueueConditionMessage)
		}
	}
	return nil
}

// handleHealthyNode clears the unhealthyNodes field for each of the specified workloads.
func (r *nodeReconciler) handleHealthyNode(ctx context.Context, nodeName string, affectedWorkloads sets.Set[types.NamespacedName]) error {
	log := ctrl.LoggerFrom(ctx)
	var workloadProcessingErrors []error
	for wlKey := range affectedWorkloads {
		wlRef := klog.KRef(wlKey.Namespace, wlKey.Name)
		var wl kueue.Workload
		if err := r.client.Get(ctx, wlKey, &wl); err != nil {
			if apierrors.IsNotFound(err) {
				log.V(4).Info("Workload not found, skipping", "workload", wlRef)
			} else {
				err = fmt.Errorf("getting workload %s: %w", wlRef, err)
				workloadProcessingErrors = append(workloadProcessingErrors, utillogging.ErrorWithValues(err, "workload", wlRef))
			}
			continue
		}

		if !slices.Contains(wl.Status.UnhealthyNodes, kueue.UnhealthyNode{Name: nodeName}) {
			continue
		}

		log.V(4).Info("Removing node from unhealthyNodes", "workload", wlRef)
		if err := r.removeUnhealthyNodes(ctx, &wl, nodeName); err != nil {
			err = fmt.Errorf("removing node from unhealthyNodes for workload %s: %w", wlRef, err)
			workloadProcessingErrors = append(workloadProcessingErrors, utillogging.ErrorWithValues(err, "workload", wlRef))
			continue
		}
		log.V(3).Info("Successfully removed node from the unhealthyNodes field", "workload", wlRef)
	}
	if len(workloadProcessingErrors) > 0 {
		return errors.Join(workloadProcessingErrors...)
	}
	return nil
}

func (r *nodeReconciler) removeUnhealthyNodes(ctx context.Context, wl *kueue.Workload, nodeName string) error {
	if workload.HasUnhealthyNode(wl, nodeName) {
		return workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			wl.Status.UnhealthyNodes = slices.DeleteFunc(wl.Status.UnhealthyNodes, func(n kueue.UnhealthyNode) bool {
				return n.Name == nodeName
			})
			return true, nil
		})
	}
	return nil
}

func (r *nodeReconciler) addUnhealthyNode(ctx context.Context, wl *kueue.Workload, nodeName string) error {
	if !workload.HasUnhealthyNode(wl, nodeName) {
		return workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			wl.Status.UnhealthyNodes = append(wl.Status.UnhealthyNodes, kueue.UnhealthyNode{Name: nodeName})
			return true, nil
		})
	}
	return nil
}

// getPodsToTerminate returns the pending pods that are assigned to the node by topology but not yet scheduled.
func getPodsToTerminate(nodeSelectorAssignedPods []*corev1.Pod) []*corev1.Pod {
	var podsToTerminate []*corev1.Pod
	for _, pod := range nodeSelectorAssignedPods {
		if len(pod.Spec.NodeName) == 0 && pod.Status.Phase == corev1.PodPending && !utilpod.HasGate(pod, kueue.TopologySchedulingGate) {
			podsToTerminate = append(podsToTerminate, pod)
		}
	}
	return podsToTerminate
}

// hasProgressingPods reports whether at least one pod is still running or pending (e.g. any scheduled pod to retain).
func hasProgressingPods(pods []*corev1.Pod) bool {
	return slices.ContainsFunc(pods, isProgressingPod)
}

// isProgressingPod reports whether the pod is still running or pending and not being deleted.
func isProgressingPod(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp.IsZero() && !utilpod.IsTerminated(pod)
}

// listPodsOnNode returns the pods of the workload slice that are bound to the node.
func (r *nodeReconciler) listPodsOnNode(ctx context.Context, wl *kueue.Workload, nodeName string) ([]*corev1.Pod, error) {
	return workloadslicing.ListPodsForWorkloadSlice(ctx, r.client, wl.Namespace, workloadslicing.SliceName(wl), client.MatchingFields{
		indexer.PodNodeNameKey: nodeName,
	})
}

func deviceTaintEvictionEnabled() bool {
	return features.Enabled(features.TASFailedNodeReplacement) && features.Enabled(features.TASReplaceNodeOnDeviceTaintEviction)
}

func deviceTaintEvictionCondition(pod *corev1.Pod) *corev1.PodCondition {
	i := slices.IndexFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue && c.Reason == podReasonDeletionByDeviceTaintManager
	})
	if i < 0 {
		return nil
	}
	return &pod.Status.Conditions[i]
}

// Nested jobs can have different controllers. Only a different UID for
// the same controller kind and name proves that the owner was recreated.
func isStaleEviction(pod *corev1.Pod, evicted *corev1.PodCondition, wl *kueue.Workload) bool {
	if p, w := metav1.GetControllerOf(pod), metav1.GetControllerOf(wl); p != nil && w != nil &&
		p.UID != w.UID && p.APIVersion == w.APIVersion && p.Kind == w.Kind && p.Name == w.Name {
		return true
	}
	evictedAt := evicted.LastTransitionTime.Time
	if evictedAt.IsZero() && pod.DeletionTimestamp != nil {
		evictedAt = pod.DeletionTimestamp.Time
	}
	return !evictedAt.IsZero() && evictedAt.Unix() < admissionStart(wl).Unix()
}

func checkTaintTolerations(logger logr.Logger, taint *corev1.Taint, podSets []kueue.PodSet) taintToleration {
	isUntolerated := true
	isPermanentlyTolerated := true

	for _, ps := range podSets {
		if !corev1helpers.TolerationsTolerateTaint(logger, ps.Template.Spec.Tolerations, taint, false) {
			isUntolerated = false
			break
		}

		// check if the taint is permanently tolerated,
		// if the taint is not permanently tolerated, the node will be watched
		permanentTolerations := make([]corev1.Toleration, 0, len(ps.Template.Spec.Tolerations))
		for _, t := range ps.Template.Spec.Tolerations {
			if t.TolerationSeconds == nil {
				permanentTolerations = append(permanentTolerations, t)
			}
		}
		if !corev1helpers.TolerationsTolerateTaint(logger, permanentTolerations, taint, false) {
			isPermanentlyTolerated = false
		}
	}

	if !isUntolerated {
		return untoleratedTaint
	}
	if !isPermanentlyTolerated {
		return toleratedTemporarily
	}
	return toleratedPermanently
}

func classifyTaints(ctx context.Context, taints []corev1.Taint, podSets []kueue.PodSet) (untolerated, temporarilyTolerated []corev1.Taint) {
	logger := ctrl.LoggerFrom(ctx)
	for _, taint := range taints {
		if !utiltaints.IsSchedulingTaint(&taint) {
			continue
		}

		switch checkTaintTolerations(logger, &taint, podSets) {
		case untoleratedTaint:
			untolerated = append(untolerated, taint)
		case toleratedTemporarily:
			temporarilyTolerated = append(temporarilyTolerated, taint)
		case toleratedPermanently:
			// if the taint is permanently tolerated, the node is considered healthy for this workload
		}
	}
	if len(untolerated) > 0 || len(temporarilyTolerated) > 0 {
		logger.V(4).Info("Classified taints", "untolerated", untolerated, "temporarilyTolerated", temporarilyTolerated)
	}
	return untolerated, temporarilyTolerated
}

var _ handler.EventHandler = (*nodeFailurePodHandler)(nil)

type nodeFailurePodHandler struct {
	client           client.Client
	deviceTaintMarks *deviceTaintMarks
	roleTracker      *roletracker.RoleTracker
}

func (h *nodeFailurePodHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.Object, false, q)
}

func (h *nodeFailurePodHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.ObjectNew, false, q)
}

func (h *nodeFailurePodHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.Object, true, q)
}

func (h *nodeFailurePodHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *nodeFailurePodHandler) queueReconcileForPod(ctx context.Context, object client.Object, deleted bool, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	pod, isPod := object.(*corev1.Pod)
	if !isPod || !utiltas.IsTAS(pod) {
		return
	}

	// queue for potential stuck pending pods
	if len(pod.Spec.NodeName) == 0 {
		if hostname := utiltas.PodNodeSelectorHostname(pod); hostname != "" {
			q.AddAfter(reconcile.Request{Name: hostname}, reconcileBatchPeriod)
		}
	}

	if len(pod.Spec.NodeName) > 0 {
		hostname := utiltas.PodNodeSelectorHostname(pod)
		if hostname == "" {
			hostname = pod.Spec.NodeName
		}
		// Until the deletion, the eviction can be canceled and the condition left
		// on a Pod that then terminates on its own.
		evicted := (deleted || !pod.DeletionTimestamp.IsZero()) && h.recordDeviceTaintEviction(ctx, pod, hostname)
		// queue pods that are failed, being deleted, or evicted for a device taint
		if evicted || !pod.DeletionTimestamp.IsZero() || utilpod.IsTerminated(pod) {
			q.AddAfter(reconcile.Request{Name: hostname}, reconcileBatchPeriod)
		}
	}
}

// recordDeviceTaintEviction records a Pod that the device taint eviction
// controller evicted, since the Pod can be gone before the next reconcile.
// It returns whether the Pod was evicted from its current workload.
func (h *nodeFailurePodHandler) recordDeviceTaintEviction(ctx context.Context, pod *corev1.Pod, hostname string) bool {
	if !deviceTaintEvictionEnabled() {
		return false
	}
	evicted := deviceTaintEvictionCondition(pod)
	// A follower does not reconcile, so it could never clear the record, and
	// would act on it after it is elected.
	if evicted == nil || roletracker.GetRole(h.roleTracker) == roletracker.RoleFollower {
		return false
	}
	key := workloadslicing.KeyForPod(pod)
	if key == nil {
		return false
	}
	var wl kueue.Workload
	if err := h.client.Get(ctx, *key, &wl); err != nil || workload.IsElasticWorkload(&wl) || isStaleEviction(pod, evicted, &wl) {
		return false
	}
	h.deviceTaintMarks.recordEvictedPod(hostname, &wl, pod.UID)
	return true
}
