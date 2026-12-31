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
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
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
		Owns(&appsv1.StatefulSet{}, builder.WithPredicates(statefulSetPredicate)).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(r.roleTracker, "leaderworkerset-reconciler"),
		})
	return jobframework.WatchWorkloadPriorityClasses(b, mgr.GetClient(), gvk, r.managedRequests).Complete(r)
}

// managedRequests skips the LeaderWorkerSets Kueue does not manage, as the event
// predicate does: Reconcile would create Workloads for them.
func (r *Reconciler) managedRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	if !r.isManaged(ctx, obj) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
}

// statefulSetPredicate passes updates that change the generation, such as a new number of
// replicas or a new partition. Owns drops the worker StatefulSets, because leader Pods
// control them.
//
// Creation and deletion are ignored: the LeaderWorkerSet controller recreates a deleted
// leader StatefulSet with spec.replicas groups, and a reconcile before the new one owns
// the Pods would ungate them.
var statefulSetPredicate = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		sts, ok := e.ObjectNew.(*appsv1.StatefulSet)
		// Without the annotation, Kueue does not manage the LeaderWorkerSet, and Reconcile
		// would create Workloads for it.
		return ok && sts.Spec.Template.Annotations[podconstants.SuspendedByParentAnnotation] == FrameworkName &&
			sts.Generation != e.ObjectOld.GetGeneration()
	},
}

// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=admissionchecks,verbs=get;list;watch
// +kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets,verbs=get;list;watch
// +kubebuilder:rbac:groups=leaderworkerset.x-k8s.io,resources=leaderworkersets/status,verbs=get;patch;update

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile LeaderWorkerSet")

	lws, err := r.getLeaderWorkerSet(ctx, req)
	if err != nil {
		return ctrl.Result{}, err
	}

	statefulSets, err := r.getStatefulSets(ctx, req)
	if err != nil {
		return ctrl.Result{}, err
	}

	pods, err := r.getPods(ctx, req)
	if err != nil {
		return ctrl.Result{}, err
	}

	// If the LeaderWorkerSet is deleted, there is nothing to do with the workloads.
	if lws != nil {
		err = r.reconcileWorkloads(ctx, lws, statefulSets)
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
	return pods.Items, nil
}

func (r *Reconciler) reconcileWorkloads(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet, statefulSets []appsv1.StatefulSet) error {
	log := ctrl.LoggerFrom(ctx)
	log.V(4).Info("Reconcile LeaderWorkerSet Workloads")

	wlList := &kueue.WorkloadList{}
	if err := r.client.List(ctx, wlList, client.InNamespace(lws.GetNamespace()),
		client.MatchingFields{indexer.OwnerReferenceUID: string(lws.GetUID())},
	); err != nil {
		return fmt.Errorf("listing Workloads: %w", err)
	}

	groups, err := r.groupCount(ctx, lws, statefulSets, wlList.Items)
	if err != nil {
		return err
	}
	toCreate, toUpdate, toDelete := r.filterWorkloads(lws, groups, wlList.Items)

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
// It accepts a LeaderWorkerSet, the result of groupCount and a slice of existing Workload objects as input and returns:
// 1. A slice of workloads to be created (with name and index)
// 2. A slice of workloads that may require updates
// 3. A slice of Workload pointers to be deleted
func (r *Reconciler) filterWorkloads(lws *leaderworkersetv1.LeaderWorkerSet, groups int32, existingWorkloads []kueue.Workload) ([]workloadToCreate, []*kueue.Workload, []*kueue.Workload) {
	var (
		toCreate []workloadToCreate
		toUpdate []*kueue.Workload
		toDelete = utilslices.ToRefMap(existingWorkloads, func(e *kueue.Workload) string {
			return e.Name
		})
	)

	_, isMultiKueueRemote := lws.Labels[kueue.MultiKueueOriginLabel]

	ownerUID := GetOwnerUID(lws)
	for i := range groups {
		workloadName := GetWorkloadName(ownerUID, lws.Name, fmt.Sprint(i))
		if wl, ok := toDelete[workloadName]; ok {
			toUpdate = append(toUpdate, wl)
			delete(toDelete, workloadName)
		} else if !isMultiKueueRemote {
			toCreate = append(toCreate, workloadToCreate{name: workloadName, index: int(i)})
		}
	}

	return toCreate, toUpdate, slices.Collect(maps.Values(toDelete))
}

// groupCount returns how many groups need a Workload. It can exceed spec.replicas,
// because the LeaderWorkerSet controller adds surge groups for a rolling update, and
// removes them, or the groups above a lowered spec.replicas, only once enough of the
// remaining groups are updated and Ready.
func (r *Reconciler) groupCount(ctx context.Context, lws *leaderworkersetv1.LeaderWorkerSet, statefulSets []appsv1.StatefulSet, workloads []kueue.Workload) (int32, error) {
	replicas := ptr.Deref(lws.Spec.Replicas, defaultLeaderWorkerSetReplicas)

	multiKueue, err := r.isDispatchedByMultiKueue(ctx, workloads)
	if err != nil {
		return 0, err
	}
	if multiKueue {
		// On a manager cluster the Pods stay gated and never become Ready, so the leader
		// StatefulSet can keep its surge groups forever. Count them only until
		// status.updatedReplicas reaches spec.replicas. After a scale-down, status.replicas
		// lags behind spec.replicas, so it counts only during a rolling update.
		// TODO(#21724): follow the rolling update on the worker cluster instead, and remove
		// isRollingUpdateWithSurge.
		if lws.Status.Replicas > replicas {
			surging, err := isRollingUpdateWithSurge(lws)
			if err != nil {
				return 0, err
			}
			if surging {
				return lws.Status.Replicas, nil
			}
		}
		return replicas, nil
	}

	// The worker StatefulSets have the same label, but leader Pods control them.
	i := slices.IndexFunc(statefulSets, func(sts appsv1.StatefulSet) bool { return metav1.IsControlledBy(&sts, lws) })
	// A LeaderWorkerSet with zero replicas keeps no extra groups.
	if replicas == 0 || i < 0 {
		return replicas, nil
	}
	leaderSts := &statefulSets[i]
	// While the LeaderWorkerSet controller still lowers the partition, it can need the extra
	// groups to be Ready. After that, it only keeps them until enough of the remaining
	// groups are Ready. If one of those has no quota, release all extra groups: it may be
	// waiting for their quota or, after a waitForPodsReady eviction, need their nodes.
	if leaderStatefulSetPartition(leaderSts) <= rollingUpdatePartition((*LeaderWorkerSet)(lws)) && !allGroupsHaveQuota(lws, replicas, workloads) {
		return replicas, nil
	}
	// The webhook limits only the replicas of the LeaderWorkerSet.
	stsReplicas := min(ptr.Deref(leaderSts.Spec.Replicas, 1), maxLeaderWorkerSetReplicas)
	return max(replicas, stsReplicas), nil
}

// leaderStatefulSetPartition returns the partition that the LeaderWorkerSet controller
// lowers step by step during a rolling update, down to the one of the LeaderWorkerSet.
func leaderStatefulSetPartition(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.UpdateStrategy.RollingUpdate == nil {
		return 0
	}
	return ptr.Deref(sts.Spec.UpdateStrategy.RollingUpdate.Partition, 0)
}

// allGroupsHaveQuota reports whether each of the first replicas groups has a quota reservation.
func allGroupsHaveQuota(lws *leaderworkersetv1.LeaderWorkerSet, replicas int32, workloads []kueue.Workload) bool {
	workloadsByName := utilslices.ToRefMap(workloads, func(wl *kueue.Workload) string { return wl.Name })
	for i := range replicas {
		wl, found := workloadsByName[GetWorkloadName(GetOwnerUID(lws), lws.Name, fmt.Sprint(i))]
		if !found || !workload.HasQuotaReservation(wl) {
			return false
		}
	}
	return true
}

// isDispatchedByMultiKueue reports whether MultiKueue runs the groups on a worker cluster.
func (r *Reconciler) isDispatchedByMultiKueue(ctx context.Context, workloads []kueue.Workload) (bool, error) {
	for i := range workloads {
		skip, err := admissioncheck.ShouldSkipLocalExecution(ctx, r.client, &workloads[i])
		if err != nil {
			return false, fmt.Errorf("checking MultiKueue admission check for Workload %s: %w", klog.KObj(&workloads[i]), err)
		}
		if skip {
			return true, nil
		}
	}
	return false, nil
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
	if client.IgnoreNotFound(err) != nil {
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
		// LWS created before v0.18 (#4932) and not updated since have pod templates
		// without queue-name: the webhook sets it only on LWS create/update, and
		// patching the templates from Kueue would start a rolling update.
		// So backfill it on the pods instead.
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
	// Same backfill as above, set here to save a second reconcile of the pod.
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

func (r *Reconciler) Delete(event.DeleteEvent) bool {
	return false
}

func (r *Reconciler) handle(obj client.Object) bool {
	return r.isManaged(context.Background(), obj)
}

func (r *Reconciler) isManaged(ctx context.Context, obj client.Object) bool {
	lws, isLws := obj.(*leaderworkersetv1.LeaderWorkerSet)
	if !isLws {
		return false
	}

	log := r.logger().WithValues("leaderWorkerSet", klog.KObj(lws))
	ctx = ctrl.LoggerInto(ctx, log)

	// Handle only leaderworkerset managed by kueue.
	suspend, err := r.integrationManager.WorkloadShouldBeSuspended(ctx, lws, r.client, r.manageJobsWithoutQueueName, r.managedJobsNamespaceSelector)
	if err != nil {
		log.Error(err, "Failed to determine if the LeaderWorkerSet should be managed by Kueue")
	}

	return suspend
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
