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

package rayjob

import (
	"context"
	"strings"
	"time"

	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	resourcehelpers "k8s.io/component-helpers/resource"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	"sigs.k8s.io/kueue/pkg/metrics"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const workerClusterUID = "rayjob.workerClusterUID"

type placementReconciler struct {
	client   client.Client
	clock    clock.PassiveClock
	metrics  *metrics.RayJobMetrics
	started  time.Time
	attempts map[types.NamespacedName]*placementAttempt
}

type placementAttempt struct {
	workloadUID types.UID
	admitted    time.Time
	firstBound  time.Time
	held        float64
	placed      bool
	done        bool
}

func newPlacementReconciler(ctx context.Context, c client.Client, indexer client.FieldIndexer, _ events.EventRecorder, opts ...jobframework.Option) (jobframework.JobReconcilerInterface, error) {
	if err := indexer.IndexField(ctx, &corev1.Pod{}, workerClusterUID, indexWorkerCluster); err != nil {
		return nil, err
	}
	cl := jobframework.ProcessOptions(opts...).Clock
	return &placementReconciler{client: c, clock: cl, metrics: metrics.NewRayJobMetrics(cl), started: cl.Now(), attempts: make(map[types.NamespacedName]*placementAttempt)}, nil
}

func workerOwner(obj client.Object) *metav1.OwnerReference {
	owner := metav1.GetControllerOfNoCopy(obj)
	if obj.GetLabels()[rayutils.RayNodeTypeLabelKey] == string(rayv1.WorkerNode) && owner != nil && owner.Kind == "RayCluster" && owner.APIVersion == rayv1.GroupVersion.String() {
		return owner
	}
	return nil
}

func indexWorkerCluster(obj client.Object) []string {
	if owner := workerOwner(obj); owner != nil {
		return []string{string(owner.UID)}
	}
	return nil
}

func (r *placementReconciler) jobForPod(ctx context.Context, obj client.Object) []ctrl.Request {
	owner := workerOwner(obj)
	if owner == nil {
		return nil
	}
	var cluster rayv1.RayCluster
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: owner.Name}, &cluster); err != nil {
		if !apierrors.IsNotFound(err) {
			ctrl.LoggerFrom(ctx).Error(err, "Reading RayCluster for worker metric", "pod", client.ObjectKeyFromObject(obj))
		}
		return nil
	}
	job := metav1.GetControllerOfNoCopy(&cluster)
	if cluster.UID != owner.UID || job == nil || job.Kind != gvk.Kind || job.APIVersion != gvk.GroupVersion().String() {
		return nil
	}
	return []ctrl.Request{{Namespace: cluster.Namespace, Name: job.Name}}
}

func (r *placementReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.Add(r); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).Named("rayjob_worker_placement").
		For(&rayv1.RayJob{}).Owns(&kueue.Workload{}).Owns(&rayv1.RayCluster{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.jobForPod)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

// Start exposes the observers only while the RayJob integration is running on the leader.
func (r *placementReconciler) Start(ctx context.Context) error {
	if err := ctrlmetrics.Registry.Register(r.metrics); err != nil {
		return err
	}
	defer ctrlmetrics.Registry.Unregister(r.metrics)
	<-ctx.Done()
	return nil
}

func (r *placementReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var job rayv1.RayJob
	if err := r.client.Get(ctx, req.NamespacedName, &job); err != nil {
		if apierrors.IsNotFound(err) {
			r.end(req.NamespacedName, "cancelled")
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	spec := job.Spec.RayClusterSpec
	if spec == nil || len(job.Spec.ClusterSelector) > 0 || ptr.Deref(spec.EnableInTreeAutoscaling, false) || workloadslicing.Enabled(&job) {
		r.end(req.NamespacedName, "cancelled")
		return ctrl.Result{}, nil
	}
	wlName := jobframework.PrebuiltWorkloadNameFor(&job)
	if wlName == "" {
		wlName = GetWorkloadNameForRayJob(job.Name, job.UID)
	}
	var wl kueue.Workload
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: job.Namespace, Name: wlName}, &wl); err != nil {
		if apierrors.IsNotFound(err) {
			r.end(req.NamespacedName, "cancelled")
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(&wl, &job) {
		r.end(req.NamespacedName, "cancelled")
		return ctrl.Result{}, nil
	}
	if workload.IsEvicted(&wl) {
		r.end(req.NamespacedName, "evicted")
		return ctrl.Result{}, nil
	}
	admission := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
	if admission == nil || admission.Status != metav1.ConditionTrue || workload.IsFinished(&wl) ||
		!wl.DeletionTimestamp.IsZero() || !job.DeletionTimestamp.IsZero() || rayv1.IsJobDeploymentTerminal(job.Status.JobDeploymentStatus) {
		r.end(req.NamespacedName, "cancelled")
		return ctrl.Result{}, nil
	}
	a := r.attempts[req.NamespacedName]
	admitted := admission.LastTransitionTime.Time
	if a != nil && (a.workloadUID != wl.UID || !a.admitted.Equal(admitted)) {
		r.end(req.NamespacedName, "cancelled")
		a = nil
	}
	if job.Spec.Suspend {
		// Suspension can also precede the initial unsuspend after admission. Only
		// close an existing attempt; keep its marker until a new admission.
		if a != nil {
			r.finishPlacement(a, "cancelled", r.clock.Now())
			a.done = true
		}
		return ctrl.Result{}, nil
	}
	if a != nil && a.done {
		return ctrl.Result{}, nil
	}

	s, err := r.readPlacement(ctx, &job, admitted)
	if err != nil {
		return ctrl.Result{}, err
	}
	if a == nil {
		a = &placementAttempt{workloadUID: wl.UID, admitted: admitted}
		r.attempts[req.NamespacedName] = a
		// Do not replay completed milestones on the initial informer list.
		if admitted.Before(r.started) {
			a.placed, a.done = s.allBound, s.allReady
		}
	}
	r.observe(a, s)
	return ctrl.Result{}, nil
}

func (r *placementReconciler) readPlacement(ctx context.Context, job *rayv1.RayJob, admitted time.Time) (placement, error) {
	var pods corev1.PodList
	if job.Status.RayClusterName != "" {
		var cluster rayv1.RayCluster
		err := r.client.Get(ctx, client.ObjectKey{Namespace: job.Namespace, Name: job.Status.RayClusterName}, &cluster)
		if client.IgnoreNotFound(err) != nil {
			return placement{}, err
		}
		if err == nil && metav1.IsControlledBy(&cluster, job) {
			if err := r.client.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingFields{workerClusterUID: string(cluster.UID)}); err != nil {
				return placement{}, err
			}
		}
	}

	return workerPlacement(raycluster.WorkerGroupPodCounts(job.Spec.RayClusterSpec), pods.Items, admitted), nil
}

func (r *placementReconciler) observe(a *placementAttempt, s placement) {
	now := r.clock.Now()
	if !a.placed {
		if s.anyBound && a.firstBound.IsZero() {
			a.firstBound = now
		}
		if s.allBound {
			r.finishPlacement(a, "fully_placed", now)
		} else if a.held != s.gpus {
			r.metrics.AddHeldGPUs(s.gpus - a.held)
			a.held = s.gpus
		}
	}
	if s.allReady && !a.done {
		r.metrics.WorkersReady.Observe(max(0, now.Sub(a.admitted).Seconds()))
		a.done = true
	}
}

func (r *placementReconciler) end(key types.NamespacedName, outcome string) {
	if a := r.attempts[key]; a != nil {
		r.finishPlacement(a, outcome, r.clock.Now())
		delete(r.attempts, key)
	}
}

func (r *placementReconciler) finishPlacement(a *placementAttempt, outcome string, now time.Time) {
	if a.placed {
		return
	}
	if !a.firstBound.IsZero() {
		r.metrics.PartialPlacement.WithLabelValues(outcome).Observe(now.Sub(a.firstBound).Seconds())
	}
	if a.held != 0 {
		r.metrics.AddHeldGPUs(-a.held)
		a.held = 0
	}
	a.placed = true
}

type placement struct {
	anyBound, allBound, allReady bool
	gpus                         float64
}

func workerPlacement(wanted map[kueue.PodSetReference]int32, pods []corev1.Pod, admitted time.Time) placement {
	type counts struct{ bound, ready int32 }
	groups := make(map[kueue.PodSetReference]counts, len(wanted))
	var s placement
	for i := range pods {
		p := &pods[i]
		group := kueue.NewPodSetReference(p.Labels[rayutils.RayNodeGroupLabelKey])
		if wanted[group] == 0 || p.CreationTimestamp.Time.Before(admitted) || !p.DeletionTimestamp.IsZero() || utilpod.IsTerminated(p) || p.Spec.NodeName == "" {
			continue
		}
		n := groups[group]
		n.bound++
		s.anyBound = true
		if utilpod.HasCondition(p, &corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}) {
			n.ready++
		}
		groups[group] = n
		for name, qty := range resourcehelpers.PodRequests(p, resourcehelpers.PodResourcesOptions{}) {
			if strings.HasSuffix(string(name), "/gpu") {
				s.gpus += qty.AsApproximateFloat64()
			}
		}
	}
	s.allBound, s.allReady = s.anyBound, s.anyBound
	for group, n := range wanted {
		s.allBound = s.allBound && groups[group].bound >= n
		s.allReady = s.allReady && groups[group].ready >= n
	}
	return s
}
