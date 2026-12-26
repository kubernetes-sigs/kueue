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
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utilstatefulset "sigs.k8s.io/kueue/pkg/util/statefulset"
	utiltolerations "sigs.k8s.io/kueue/pkg/util/tolerations"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	leaderPodSetName = "leader"
	workerPodSetName = "worker"
	lwsDomainPrefix  = "leaderworkerset.sigs.k8s.io"
	lwsNameLabel     = "leaderworkerset.sigs.k8s.io/name"
)

type workloadToCreate struct {
	name  string
	index int
}

type Reconciler struct {
	integrationManager           *jobframework.IntegrationManager
	queues                       *qcache.Manager
	client                       client.Client
	logName                      string
	record                       events.EventRecorder
	labelKeysToCopy              sets.Set[string]
	annotationsToCopy            sets.Set[string]
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	roleTracker                  *roletracker.RoleTracker
	customLabels                 *metrics.CustomLabels
}

const controllerName = "leaderworkerset"

func NewReconciler(_ context.Context, client client.Client, _ client.FieldIndexer, eventRecorder events.EventRecorder, opts ...jobframework.Option) (jobframework.JobReconcilerInterface, error) {
	options := jobframework.ProcessOptions(opts...)
	if options.IntegrationManager == nil {
		options.IntegrationManager = jobframework.NewIntegrationManager()
	}

	return &Reconciler{
		integrationManager:           options.IntegrationManager,
		queues:                       options.Queues,
		client:                       client,
		logName:                      "leaderworkerset-reconciler",
		record:                       eventRecorder,
		labelKeysToCopy:              options.LabelKeysToCopy,
		annotationsToCopy:            options.AnnotationsToCopy,
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		roleTracker:                  options.RoleTracker,
		customLabels:                 options.CustomLabels,
	}, nil
}

func (r *Reconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

var _ jobframework.JobReconcilerInterface = (*Reconciler)(nil)

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	mgr.GetLogger().WithName(r.logName).V(1).Info("Setting up LeaderWorkerSet reconciler")

	b := ctrl.NewControllerManagedBy(mgr).
		For(&leaderworkersetv1.LeaderWorkerSet{}, builder.WithPredicates(r)).
		Named(controllerName).
		Watches(&kueue.Workload{}, &lwsWorkloadHandler{}).
		Watches(&corev1.Pod{}, &lwsPodHandler{}).
		Watches(&appsv1.StatefulSet{}, &lwsStatefulSetHandler{}).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(r.roleTracker, "leaderworkerset-reconciler"),
		})
	return jobframework.WatchWorkloadPriorityClasses(b, mgr.GetClient(), gvk, r.managedRequests).Complete(r)
}

// managedRequests skips LeaderWorkerSets Kueue does not manage so
// WorkloadPriorityClass events do not enqueue them unnecessarily.
func (r *Reconciler) managedRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	lws, isLws := obj.(*leaderworkersetv1.LeaderWorkerSet)
	if !isLws {
		return nil
	}
	managed, err := r.isManaged(ctx, lws)
	if err != nil {
		ctrl.LoggerFrom(ctx).WithValues("leaderWorkerSet", klog.KObj(lws)).Error(err, "Failed to determine if the LeaderWorkerSet should be managed by Kueue")
		return nil
	}
	if !managed {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(lws)}}
}

// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets,verbs=get;list;watch
// +kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets/status,verbs=get;patch;update

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile LeaderWorkerSet")

	lws, err := r.getLeaderWorkerSet(ctx, req)
	if err != nil {
		return ctrl.Result{}, err
	}

	var statefulSets []appsv1.StatefulSet
	if lws != nil {
		if !lws.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, nil
		}
		// Workload, Pod, and StatefulSet events bypass the predicate.
		managed, err := r.isManaged(ctx, lws)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("determining if LeaderWorkerSet is managed: %w", err)
		}
		if !managed {
			return ctrl.Result{}, nil
		}

		statefulSets, err = r.getStatefulSets(ctx, req)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	pods, err := r.getPods(ctx, req)
	if err != nil {
		return ctrl.Result{}, err
	}

	// If the LeaderWorkerSet is deleted, there is nothing to do with the workloads.
	if lws != nil {
		err = r.reconcileWorkloads(ctx, lws)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	// Reconcile Pods only after reconciling workloads to ensure all workloads are recreated if needed.
	err = r.reconcilePods(ctx, lws, statefulSets, pods)
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) getLeaderWorkerSet(ctx context.Context, req reconcile.Request) (*leaderworkersetv1.LeaderWorkerSet, error) {
	lws := &leaderworkersetv1.LeaderWorkerSet{}
	if err := r.client.Get(ctx, req.NamespacedName, lws); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("getting LeaderWorkerSet: %w", err)
		}
		return nil, nil
	}
	return lws, nil
}

func (r *Reconciler) getStatefulSets(ctx context.Context, req reconcile.Request) ([]appsv1.StatefulSet, error) {
	statefulSets := &appsv1.StatefulSetList{}
	if err := r.client.List(ctx, statefulSets, client.InNamespace(req.Namespace),
		client.MatchingLabels{leaderworkersetv1.SetNameLabelKey: req.Name},
	); err != nil {
		return nil, fmt.Errorf("listing StatefulSets: %w", err)
	}
	return statefulSets.Items, nil
}

func (r *Reconciler) getPods(ctx context.Context, req reconcile.Request) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	err := r.client.List(ctx, pods, client.InNamespace(req.Namespace),
		client.MatchingLabels{leaderworkersetv1.SetNameLabelKey: req.Name},
	)
	if err != nil {
		return nil, fmt.Errorf("listing Pods: %w", err)
	}
	managed := pods.Items[:0]
	for _, pod := range pods.Items {
		if pod.Annotations[podconstants.SuspendedByParentAnnotation] == FrameworkName {
			managed = append(managed, pod)
		}
	}
	return managed, nil
}

func (r *Reconciler) reconcileWorkloads(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet) error {
	log := ctrl.LoggerFrom(ctx)
	log.V(4).Info("Reconcile LeaderWorkerSet Workloads")

	wlList := &kueue.WorkloadList{}
	if err := r.client.List(ctx, wlList, client.InNamespace(lws.GetNamespace()),
		client.MatchingFields{indexer.OwnerReferenceUID: string(lws.GetUID())},
	); err != nil {
		return fmt.Errorf("listing Workloads: %w", err)
	}

	toCreate, toUpdate, toDelete, err := r.filterWorkloads(lws, wlList.Items)
	if err != nil {
		return err
	}

	// The branches hold disjoint sets of Workloads, so one failing is no reason
	// to abandon the others. A derived context would cancel them, and
	// parallelize.Until checks for cancellation before each item, so a delete
	// that failed first could stop the other branches before they ran at all.
	// The reconcile context still carries shutdown and any deadline.
	var eg errgroup.Group

	eg.Go(func() error {
		return parallelize.Until(ctx, len(toCreate), func(i int) error {
			return r.createWorkload(ctx, lws, toCreate[i].name, toCreate[i].index)
		})
	})

	eg.Go(func() error {
		// One call resolves the class once, so every component moving to it gets
		// the same value. It goes first: a refused update stays on the in-memory
		// Workload, and a later call would resend it, fail, and skip the rest.
		priorityErr := jobframework.UpdateWorkloadPriority(ctx, r.client, r.record, lws, nil, toUpdate...)
		if priorityErr != nil {
			log.Error(priorityErr, "Failed to update Workload priority")
		}
		updateErr := parallelize.Until(ctx, len(toUpdate), func(i int) error {
			return r.updateWorkload(ctx, lws, toUpdate[i])
		})
		return errors.Join(priorityErr, updateErr)
	})

	eg.Go(func() error {
		return parallelize.Until(ctx, len(toDelete), func(i int) error {
			return r.deleteWorkload(ctx, toDelete[i])
		})
	})

	return eg.Wait()
}

// filterWorkloads compares the desired state of a LeaderWorkerSet with existing workloads,
// determining which workloads need to be created, updated, or deleted.
//
// It accepts a LeaderWorkerSet and a slice of existing Workload objects as input and returns:
// 1. A slice of workloads to be created (with name and index)
// 2. A slice of workloads that may require updates
// 3. A slice of Workload pointers to be deleted
//
// During rolling updates with maxSurge, status.Replicas may temporarily exceed spec.Replicas.
// This function ensures workloads exist for all groups including surge replicas.
func (r *Reconciler) filterWorkloads(lws *leaderworkersetv1.LeaderWorkerSet, existingWorkloads []kueue.Workload) ([]workloadToCreate, []*kueue.Workload, []*kueue.Workload, error) {
	var (
		toCreate []workloadToCreate
		toUpdate []*kueue.Workload
		toDelete = utilslices.ToRefMap(existingWorkloads, func(e *kueue.Workload) string {
			return e.Name
		})
		replicas = ptr.Deref(lws.Spec.Replicas, defaultLeaderWorkerSetReplicas)
	)

	// During normal scale-down, status.Replicas lags behind spec.Replicas,
	// which prevents excess workloads from being moved to toDelete on time.
	if lws.Status.Replicas > replicas {
		surging, err := isRollingUpdateWithSurge(lws)
		if err != nil {
			return nil, nil, nil, err
		}
		if surging {
			replicas = lws.Status.Replicas
		}
	}

	_, isMultiKueueRemote := lws.Labels[kueue.MultiKueueOriginLabel]

	ownerUID := GetOwnerUID(lws)
	for i := range replicas {
		workloadName := GetWorkloadName(ownerUID, lws.Name, fmt.Sprint(i))
		if wl, ok := toDelete[workloadName]; ok {
			toUpdate = append(toUpdate, wl)
			delete(toDelete, workloadName)
		} else if !isMultiKueueRemote {
			toCreate = append(toCreate, workloadToCreate{name: workloadName, index: int(i)})
		}
	}

	return toCreate, toUpdate, slices.Collect(maps.Values(toDelete)), nil
}

// isRollingUpdateWithSurge reports whether the LeaderWorkerSet is rolling out
// with room for surge replicas. A percentage maxSurge is scaled against the
// replicas the update started from, rounding up as the LeaderWorkerSet API does.
func isRollingUpdateWithSurge(lws *leaderworkersetv1.LeaderWorkerSet) (bool, error) {
	if lws.Spec.RolloutStrategy.RollingUpdateConfiguration == nil {
		return false, nil
	}
	replicas := ptr.Deref(lws.Spec.Replicas, defaultLeaderWorkerSetReplicas)
	maxSurge, err := intstr.GetScaledValueFromIntOrPercent(&lws.Spec.RolloutStrategy.RollingUpdateConfiguration.MaxSurge, int(replicas), true)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errInvalidMaxSurge, err)
	}
	return maxSurge > 0 && lws.Status.UpdatedReplicas < replicas, nil
}

func (r *Reconciler) createWorkload(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet, workloadName string, index int) error {
	log := ctrl.LoggerFrom(ctx).WithValues(
		"workload", klog.ObjectRef{Name: workloadName, Namespace: lws.Namespace},
		"index", index,
	)

	createdWorkload, err := r.constructWorkload(lws, workloadName, index)
	if err != nil {
		log.Error(err, "Failed to construct Workload")
		return fmt.Errorf("constructing Workload %s: %w", klog.KRef(lws.Namespace, workloadName), err)
	}

	err = jobframework.PrepareWorkloadPriority(ctx, r.client, r.record, lws, createdWorkload, nil)
	if err != nil {
		log.Error(err, "Failed to prepare Workload priority")
		return fmt.Errorf("preparing priority of Workload %s: %w", klog.KRef(lws.Namespace, workloadName), err)
	}

	_, err = workload.Create(ctx, r.client, r.record, lws, lws.GroupVersionKind().Kind, createdWorkload, jobframework.RecordLocalQueueMetrics(r.queues, createdWorkload), r.customLabels, r.roleTracker)
	if err != nil {
		log.Error(err, "Failed to create Workload")
		return fmt.Errorf("creating Workload %s: %w", klog.KRef(lws.Namespace, workloadName), err)
	}

	return nil
}

func (r *Reconciler) constructWorkload(lws *leaderworkersetv1.LeaderWorkerSet, workloadName string, index int) (*kueue.Workload, error) {
	podSets, err := podSets(lws)
	if err != nil {
		return nil, err
	}

	createdWorkload := podcontroller.NewGroupWorkload(workloadName, lws, podSets, r.labelKeysToCopy, r.annotationsToCopy)

	if createdWorkload.Labels == nil {
		createdWorkload.Labels = make(map[string]string, 1)
	}
	createdWorkload.Labels[controllerconstants.JobUIDLabel] = string(lws.UID)

	// Add job owner annotations for reliable MultiKueue adapter lookup.
	// These annotations persist even after Kubernetes GC removes owner references.
	if createdWorkload.Annotations == nil {
		createdWorkload.Annotations = make(map[string]string)
	}
	createdWorkload.Annotations[controllerconstants.JobOwnerGVKAnnotation] = gvk.String()
	createdWorkload.Annotations[controllerconstants.JobOwnerNameAnnotation] = lws.Name
	createdWorkload.Annotations[controllerconstants.ComponentWorkloadIndexAnnotation] = strconv.Itoa(index)

	if features.Enabled(features.AdmissionGatedBy) {
		jobframework.PropagateAdmissionGatedByAnnotation(lws, createdWorkload)
	}

	if err := controllerutil.SetOwnerReference(lws, createdWorkload, r.client.Scheme()); err != nil {
		return nil, err
	}
	return createdWorkload, nil
}

func dropLWSPrefixedKeys(m map[string]string) {
	for k := range m {
		if strings.HasPrefix(k, lwsDomainPrefix) && k != lwsNameLabel {
			delete(m, k)
		}
	}
}

func newPodSet(name kueue.PodSetReference, count int32, template *corev1.PodTemplateSpec, podIndexLabel *string) (*kueue.PodSet, error) {
	podSet := &kueue.PodSet{
		Name:     name,
		Count:    count,
		Template: *template.DeepCopy(),
	}
	dropLWSPrefixedKeys(podSet.Template.Labels)
	dropLWSPrefixedKeys(podSet.Template.Annotations)
	jobframework.SanitizePodSet(podSet)
	if features.Enabled(features.TopologyAwareScheduling) {
		topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(template.ObjectMeta.DeepCopy()).
			PodIndexLabel(podIndexLabel).
			Build()
		if err != nil {
			return nil, err
		}
		podSet.TopologyRequest = topologyRequest
	}
	return podSet, nil
}

func podSets(lws *leaderworkersetv1.LeaderWorkerSet) ([]kueue.PodSet, error) {
	podSets := make([]kueue.PodSet, 0, 2)

	defaultPodSetName := kueue.DefaultPodSetName
	defaultPodSetCount := ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, defaultLeaderWorkerSetSize)

	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		defaultPodSetName = workerPodSetName
		defaultPodSetCount--

		leaderPodSet, err := newPodSet(leaderPodSetName, 1, lws.Spec.LeaderWorkerTemplate.LeaderTemplate, nil)
		if err != nil {
			return nil, err
		}

		podSets = append(podSets, *leaderPodSet)
	}

	workerPodSet, err := newPodSet(
		defaultPodSetName,
		defaultPodSetCount,
		&lws.Spec.LeaderWorkerTemplate.WorkerTemplate,
		new(leaderworkersetv1.WorkerIndexLabelKey),
	)
	if err != nil {
		return nil, err
	}

	podSets = append(podSets, *workerPodSet)

	return podSets, nil
}

func (r *Reconciler) updateWorkload(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet, wl *kueue.Workload) error {
	log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(wl))
	ctx = ctrl.LoggerInto(ctx, log)
	log.V(5).Info("Update LeaderWorkerSet Workload")

	previousQueueName := wl.Spec.QueueName
	res := syncWorkload(ctx, lws, wl)
	if !res.updated {
		if res.waitForPodsReadyEvent == jobframework.WaitForPodsReadyEventInvalid {
			jobframework.RecordWaitForPodsReadyUpdateEvent(r.record, lws, wl, res.waitForPodsReadyEvent, res.waitForPodsReadyErr)
		}
		return nil
	}
	if err := r.client.Update(ctx, wl); err != nil {
		log.Error(err, "Failed to update Workload")
		return fmt.Errorf("updating Workload %s: %w", klog.KObj(wl), err)
	}
	if res.queueNameUpdated {
		log.V(3).Info("Updated Workload queue name",
			"previousLocalQueue", klog.KRef(wl.Namespace, string(previousQueueName)),
			"localQueue", klog.KRef(wl.Namespace, string(wl.Spec.QueueName)))
	}
	if res.tolerationsUpdated {
		log.V(3).Info("Updated Workload tolerations")
	}
	if res.admissionGatedByUpdated {
		jobframework.RecordAdmissionGatedByUpdateEvent(r.record, lws)
	}
	if res.waitForPodsReadyEvent != jobframework.WaitForPodsReadyEventNone {
		jobframework.RecordWaitForPodsReadyUpdateEvent(r.record, lws, wl, res.waitForPodsReadyEvent, res.waitForPodsReadyErr)
	}

	return nil
}

type workloadSyncResult struct {
	updated                 bool
	queueNameUpdated        bool
	tolerationsUpdated      bool
	admissionGatedByUpdated bool
	waitForPodsReadyEvent   jobframework.WaitForPodsReadyEvent
	waitForPodsReadyErr     error
}

func syncWorkload(
	ctx context.Context,
	lws *leaderworkersetv1.LeaderWorkerSet,
	wl *kueue.Workload,
) workloadSyncResult {
	var res workloadSyncResult

	if queueName := jobframework.QueueNameForObject(lws); wl.Spec.QueueName != queueName {
		wl.Spec.QueueName = queueName
		res.queueNameUpdated = true
		res.updated = true
	}

	if syncTolerations(lws, wl) {
		res.tolerationsUpdated = true
		res.updated = true
	}

	if jobframework.PropagateAdmissionGatedByAnnotation(lws, wl) {
		res.admissionGatedByUpdated = true
		res.updated = true
	}

	if waitforpodsready.WorkloadLevelWaitForPodsReadyEnabled() {
		var waitForPodsReadyUpdated bool
		waitForPodsReadyUpdated, res.waitForPodsReadyEvent, res.waitForPodsReadyErr = jobframework.SyncWaitForPodsReady(ctx, lws, wl)
		if waitForPodsReadyUpdated {
			res.updated = true
		}
	}

	return res
}

// syncTolerations copies the pod template tolerations to the Workload PodSets
// and reports whether any PodSet changed. The webhook only allows adding
// tolerations, so a Workload that holds a quota reservation gets them as well:
// TAS checks node taints against them while the new pods run. The Workload on
// a MultiKueue worker is a copy of the one on the manager cluster, so it is
// left unchanged.
func syncTolerations(lws *leaderworkersetv1.LeaderWorkerSet, wl *kueue.Workload) bool {
	if !features.Enabled(features.AllowAddingPodTemplateTolerations) {
		return false
	}
	if _, isMultiKueueRemote := lws.Labels[kueue.MultiKueueOriginLabel]; isMultiKueueRemote {
		return false
	}
	return utiltolerations.CopyAddedByName(workload.PodTemplates(wl), podTemplates(lws))
}

// podTemplates returns the pod templates of the LeaderWorkerSet by the name of
// the PodSet that podSets builds from them.
func podTemplates(lws *leaderworkersetv1.LeaderWorkerSet) map[kueue.PodSetReference]*corev1.PodTemplateSpec {
	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate == nil {
		return map[kueue.PodSetReference]*corev1.PodTemplateSpec{
			kueue.DefaultPodSetName: &lws.Spec.LeaderWorkerTemplate.WorkerTemplate,
		}
	}
	return map[kueue.PodSetReference]*corev1.PodTemplateSpec{
		leaderPodSetName: lws.Spec.LeaderWorkerTemplate.LeaderTemplate,
		workerPodSetName: &lws.Spec.LeaderWorkerTemplate.WorkerTemplate,
	}
}

func (r *Reconciler) deleteWorkload(ctx context.Context, wl *kueue.Workload) error {
	log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(wl))

	deleted, err := workload.Delete(ctx, r.client, wl)
	if err != nil {
		log.Error(err, "Failed to delete Workload")
		return fmt.Errorf("deleting Workload %s: %w", klog.KObj(wl), err)
	}
	if deleted {
		log.V(3).Info("Deleted LeaderWorkerSet Workload")
	}
	return nil
}

func (r *Reconciler) reconcilePods(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet, statefulSets []appsv1.StatefulSet, pods []corev1.Pod) error {
	statefulSetsMap := utilslices.ToRefMap(statefulSets, func(e *appsv1.StatefulSet) string {
		return e.Name
	})

	return parallelize.Until(ctx, len(pods), func(i int) error {
		pod := &pods[i]
		var sts *appsv1.StatefulSet
		if ref := metav1.GetControllerOf(pod); ref != nil {
			sts = statefulSetsMap[ref.Name]
		}
		return r.reconcilePod(ctx, lws, sts, pod)
	})
}

func (r *Reconciler) reconcilePod(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet, sts *appsv1.StatefulSet, pod *corev1.Pod) error {
	log := ctrl.LoggerFrom(ctx).WithValues(
		"pod", klog.KObj(pod),
		"podRevision", pod.Labels[appsv1.ControllerRevisionHashLabelKey],
		"group", utilpod.GetPodGroupName(pod))
	if sts != nil {
		log = log.WithValues(
			"statefulSet", klog.KObj(sts),
			"currentRevision", sts.Status.CurrentRevision,
			"updateRevision", sts.Status.UpdateRevision,
		)
	}
	log.V(5).Info("Reconcile LeaderWorkerSet Pod")

	// Kueue stops managing the Pods of a deleted LeaderWorkerSet or StatefulSet, so it releases them.
	if lws == nil || sts == nil {
		var ungated bool
		err := clientutil.Patch(ctx, r.client, pod, func() (bool, error) {
			ungated = utilstatefulset.UngatePod(pod)
			return ungated, nil
		})
		if client.IgnoreNotFound(err) != nil {
			log.Error(err, "Failed to ungate Pod")
			return fmt.Errorf("ungating Pod %s: %w", klog.KObj(pod), err)
		}
		if err == nil {
			if ungated {
				log.V(3).Info("Ungated LeaderWorkerSet Pod")
			} else {
				log.V(5).Info("Skipped ungating LeaderWorkerSet Pod")
			}
		}
	} else if !utilpod.IsTerminated(pod) && pod.DeletionTimestamp == nil {
		var updated bool
		err := clientutil.Patch(ctx, r.client, pod, func() (bool, error) {
			updated = r.setDefault(lws, pod)
			return updated, nil
		})
		if client.IgnoreNotFound(err) != nil {
			log.Error(err, "Failed to set default values")
			return fmt.Errorf("setting default values on Pod %s: %w", klog.KObj(pod), err)
		}
		if err == nil && updated {
			log.V(3).Info("Set default values on LeaderWorkerSet Pod")
		}
	}

	return nil
}

func (r *Reconciler) setDefault(lws *leaderworkersetv1.LeaderWorkerSet, pod *corev1.Pod) bool {
	queueName := jobframework.QueueNameForObject(lws)

	if _, ok := pod.Labels[constants.ManagedByKueueLabelKey]; ok {
		// TODO(#13968): Candidate for removal once LeaderWorkerSets admitted before #4932
		// are gone, no earlier than 0.21. The webhook stamps the queue name on the pod
		// templates, so it is only missing here on those, which #4932 did not migrate.
		// Only gated pods qualify: the pod webhook rejects the change on others.
		if queueName != "" && utilpod.HasGate(pod, podconstants.SchedulingGateName) &&
			pod.Labels[controllerconstants.QueueLabel] != string(queueName) {
			pod.Labels[controllerconstants.QueueLabel] = string(queueName)
			return true
		}
		return false
	}

	// We should wait for GroupIndexLabelKey.
	if _, ok := pod.Labels[leaderworkersetv1.GroupIndexLabelKey]; !ok {
		return false
	}

	wlName := GetWorkloadName(GetOwnerUID(lws), lws.Name, pod.Labels[leaderworkersetv1.GroupIndexLabelKey])

	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}

	pod.Labels[constants.ManagedByKueueLabelKey] = constants.ManagedByKueueLabelValue
	// TODO(#13968): Candidate for removal together with the backfill above, no earlier
	// than 0.21. Normally the webhook has already stamped the queue name on the pod
	// template, so this only matters for a LeaderWorkerSet admitted before #4932;
	// setting it here saves reconciling the pod a second time to backfill it.
	// Only gated pods qualify: the pod webhook rejects the change on others.
	if queueName != "" && utilpod.HasGate(pod, podconstants.SchedulingGateName) {
		pod.Labels[controllerconstants.QueueLabel] = string(queueName)
	}
	podcontroller.SetPodGroupName(pod, wlName)
	jobframework.SetPrebuiltWorkloadName(pod, wlName)
	pod.Annotations[podconstants.GroupTotalCountAnnotation] = fmt.Sprint(ptr.Deref(lws.Spec.LeaderWorkerTemplate.Size, defaultLeaderWorkerSetSize))
	pod.Annotations[podconstants.RoleHashAnnotation] = string(kueue.DefaultPodSetName)

	if lws.Spec.LeaderWorkerTemplate.LeaderTemplate != nil {
		if _, ok := pod.Annotations[leaderworkersetv1.LeaderPodNameAnnotationKey]; !ok {
			pod.Annotations[podconstants.RoleHashAnnotation] = leaderPodSetName
		} else {
			pod.Annotations[podconstants.RoleHashAnnotation] = workerPodSetName
		}
	}

	return true
}

var _ predicate.Predicate = (*Reconciler)(nil)

func (r *Reconciler) Generic(event.GenericEvent) bool {
	return false
}

func (r *Reconciler) Create(e event.CreateEvent) bool {
	return r.handle(e.Object)
}

func (r *Reconciler) Update(e event.UpdateEvent) bool {
	return r.handle(e.ObjectNew)
}

// Delete requeues a deleted LeaderWorkerSet, so that the Pods it leaves
// behind, for example after a delete with --cascade=orphan, are released.
func (r *Reconciler) Delete(event.DeleteEvent) bool {
	return true
}

func (r *Reconciler) handle(obj client.Object) bool {
	lws, isLws := obj.(*leaderworkersetv1.LeaderWorkerSet)
	if !isLws {
		return false
	}

	log := r.logger().WithValues("leaderWorkerSet", klog.KObj(lws))
	managed, err := r.isManaged(ctrl.LoggerInto(context.Background(), log), lws)
	if err != nil {
		log.Error(err, "Failed to determine if the LeaderWorkerSet should be managed by Kueue")
	}
	return managed
}

func (r *Reconciler) isManaged(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet) (bool, error) {
	return r.integrationManager.WorkloadShouldBeSuspended(ctx, lws, r.client, r.manageJobsWithoutQueueName, r.managedJobsNamespaceSelector)
}

// lwsWorkloadHandler watches for workload deletions and triggers reconciliation
// of the owning LeaderWorkerSet. This ensures that during rolling updates, when
// workloads are deleted, the LWS reconciler is triggered to recreate them.
type lwsWorkloadHandler struct{}

var _ handler.EventHandler = (*lwsWorkloadHandler)(nil)

func (h *lwsWorkloadHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.enqueue(ctx, e.Object, q)
}

func (h *lwsWorkloadHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.enqueue(ctx, e.ObjectNew, q)
}

func (h *lwsWorkloadHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *lwsWorkloadHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.enqueue(ctx, e.Object, q)
}

// enqueue processes a workload object and enqueues a reconcile request for its owning LeaderWorkerSet if applicable.
func (h *lwsWorkloadHandler) enqueue(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	wl, ok := obj.(*kueue.Workload)
	if !ok {
		return
	}

	log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(wl))
	log.V(5).Info("Enqueue LeaderWorkerSet Workload")

	for _, ownerRef := range wl.OwnerReferences {
		if ownerRef.APIVersion == gvk.GroupVersion().String() && ownerRef.Kind == gvk.Kind {
			log.V(5).Info("Queueing reconcile for owning LeaderWorkerSet",
				"leaderWorkerSet", klog.KRef(wl.Namespace, ownerRef.Name),
			)
			q.AddAfter(
				reconcile.Request{
					Namespace: wl.Namespace,
					Name:      ownerRef.Name,
				},
				constants.UpdatesBatchPeriod,
			)
			return
		}
	}
}

// lwsPodHandler watches for Pod create and update events and triggers reconciliation
// of the owning LeaderWorkerSet. This ensures that we will ungate Pods and set
// default values.
type lwsPodHandler struct{}

var _ handler.EventHandler = (*lwsPodHandler)(nil)

func (h *lwsPodHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.enqueue(ctx, e.Object, q)
}

func (h *lwsPodHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.enqueue(ctx, e.ObjectNew, q)
}

func (h *lwsPodHandler) Delete(_ context.Context, _ event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *lwsPodHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// enqueue processes the given Pod object and adds a reconcile request for the owning LeaderWorkerSet to the queue.
func (h *lwsPodHandler) enqueue(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}

	log := ctrl.LoggerFrom(ctx).WithValues("pod", klog.KObj(pod))
	log.V(5).Info("Enqueue LeaderWorkerSet Pod")

	// Handle only Pods suspended by LeaderWorkerSet.
	if pod.Annotations[podconstants.SuspendedByParentAnnotation] != FrameworkName {
		log.V(5).Info("Pod is not suspended by parent")
		return
	}

	lwsName, ok := pod.Labels[leaderworkersetv1.SetNameLabelKey]
	if !ok {
		log.V(5).Info("Pod doesn't have LeaderWorkerSet name label")
		return
	}

	log.V(5).Info("Queueing reconcile for owning LeaderWorkerSet",
		"leaderWorkerSet", klog.KRef(pod.Namespace, lwsName),
	)

	q.AddAfter(
		reconcile.Request{
			Namespace: pod.Namespace,
			Name:      lwsName,
		},
		constants.UpdatesBatchPeriod,
	)
}

// lwsStatefulSetHandler watches for StatefulSet delete events and triggers
// reconciliation of the owning LeaderWorkerSet so orphaned gated Pods are released.
type lwsStatefulSetHandler struct{}

var _ handler.EventHandler = (*lwsStatefulSetHandler)(nil)

func (h *lwsStatefulSetHandler) Create(_ context.Context, _ event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *lwsStatefulSetHandler) Update(_ context.Context, _ event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *lwsStatefulSetHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *lwsStatefulSetHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	sts, ok := e.Object.(*appsv1.StatefulSet)
	if !ok {
		return
	}

	lwsName := sts.Labels[leaderworkersetv1.SetNameLabelKey]
	if lwsName == "" {
		return
	}

	ctrl.LoggerFrom(ctx).V(5).Info("Queueing reconcile for owning LeaderWorkerSet of deleted StatefulSet",
		"statefulSet", klog.KObj(sts),
		"leaderWorkerSet", klog.KRef(sts.Namespace, lwsName),
	)
	q.AddAfter(
		reconcile.Request{
			Namespace: sts.Namespace,
			Name:      lwsName,
		},
		constants.UpdatesBatchPeriod,
	)
}
