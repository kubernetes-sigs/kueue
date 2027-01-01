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

package job

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	gvk = batchv1.SchemeGroupVersion.WithKind("Job")

	FrameworkName = "batch/job"
)

const (
	JobMinParallelismAnnotation              = "kueue.x-k8s.io/job-min-parallelism"
	JobCompletionsEqualParallelismAnnotation = "kueue.x-k8s.io/job-completions-equal-parallelism"
	StoppingAnnotation                       = "kueue.x-k8s.io/stopping"
)

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:      SetupIndexes,
		NewJob:            NewJob,
		NewReconciler:     NewReconciler,
		SetupWebhook:      SetupWebhook,
		JobType:           &batchv1.Job{},
		MultiKueueAdapter: &multiKueueAdapter{},
	})
}

// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=list;get;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs/finalizers,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloadpriorityclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create

func NewJob() jobframework.GenericJob {
	return &Job{}
}

var NewReconciler = jobframework.NewGenericReconcilerFactory(NewJob, func(b *builder.Builder, c client.Client) *builder.Builder {
	return b.Watches(&kueue.Workload{}, &parentWorkloadHandler{client: c})
})

type parentWorkloadHandler struct {
	client client.Client
}

func (h *parentWorkloadHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForChildJob(ctx, e.Object, q)
}

func (h *parentWorkloadHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForChildJob(ctx, e.ObjectNew, q)
}

func (h *parentWorkloadHandler) Delete(context.Context, event.DeleteEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *parentWorkloadHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// queueReconcileForChildJob queues reconciliation of the child jobs (jobs with the
// parent-workload annotation) in reaction to the parent-workload events.
func (h *parentWorkloadHandler) queueReconcileForChildJob(ctx context.Context, object client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	w, ok := object.(*kueue.Workload)
	if !ok {
		return
	}
	owner := metav1.GetControllerOf(w)
	if owner == nil {
		return
	}
	log := ctrl.LoggerFrom(ctx)
	if logV := log.V(5); logV.Enabled() {
		logV.Info("Queueing reconcile for child jobs", "workload", klog.KObj(w))
	}
	var childJobs batchv1.JobList
	if err := h.client.List(ctx, &childJobs, client.InNamespace(w.Namespace), client.MatchingFields{indexer.OwnerReferenceUID: string(owner.UID)}); err != nil {
		log.Error(err, "Unable to list child jobs", "workload", klog.KObj(w))
		return
	}
	for _, childJob := range childJobs.Items {
		if logV := log.V(5); logV.Enabled() {
			logV.Info("Queueing reconcile for child job", "workload", klog.KObj(w), "job", klog.KObj(&childJob))
		}
		q.Add(reconcile.Request{
			Name:      childJob.Name,
			Namespace: w.Namespace,
		})
	}
}

type Job batchv1.Job

var _ jobframework.GenericJob = (*Job)(nil)
var _ jobframework.JobWithReclaimablePods = (*Job)(nil)
var _ jobframework.JobWithCustomStop = (*Job)(nil)
var _ jobframework.JobWithManagedBy = (*Job)(nil)

func (j *Job) Object() client.Object {
	return (*batchv1.Job)(j)
}

func fromObject(o runtime.Object) *Job {
	return (*Job)(o.(*batchv1.Job))
}

func (j *Job) IsSuspended() bool {
	return j.Spec.Suspend != nil && *j.Spec.Suspend && j.Annotations[StoppingAnnotation] != "true"
}

func (j *Job) IsActive() bool {
	return j.Status.Active != 0 || j.Annotations[StoppingAnnotation] == "true"
}

func (j *Job) Suspend() {
	j.Spec.Suspend = new(true)
}

func (j *Job) Stop(ctx context.Context, c client.Client, podSetsInfo []podset.PodSetInfo, stopReason jobframework.StopReason, _ string) (bool, error) {
	object := j.Object()
	stoppedNow := false
	waitForSuspension := stopReason == jobframework.StopReasonWorkloadEvicted &&
		(j.Spec.ManagedBy == nil || *j.Spec.ManagedBy == batchv1.JobControllerName)

	alreadySuspended := ptr.Deref(j.Spec.Suspend, false)
	if !alreadySuspended || (waitForSuspension && j.Annotations[StoppingAnnotation] != "true" &&
		!isJobStatusConditionTrue(j.Status.Conditions, batchv1.JobSuspended)) {
		if waitForSuspension {
			// Clear an acknowledgement from an earlier suspension before requesting a new one.
			if err := clientutil.PatchStatus(ctx, c, object, func() (bool, error) {
				conditions := slices.DeleteFunc(j.Status.Conditions, func(c batchv1.JobCondition) bool {
					return c.Type == batchv1.JobSuspended
				})
				changed := len(conditions) != len(j.Status.Conditions)
				j.Status.Conditions = conditions
				return changed, nil
			}); err != nil {
				return false, fmt.Errorf("reset suspension acknowledgement: %w", err)
			}
		}
		if err := clientutil.Patch(ctx, c, object, func() (bool, error) {
			j.Suspend()
			if j.Annotations == nil {
				j.Annotations = map[string]string{}
			}
			// We are using annotation to be sure that all updates finished successfully.
			j.Annotations[StoppingAnnotation] = "true"
			return true, nil
		}); err != nil {
			return false, fmt.Errorf("suspend: %w", err)
		}
		stoppedNow = !alreadySuspended
	}

	// A zero active count can precede pod creation. Retain the stop marker
	// until the native controller has observed suspension and initiated pod deletion.
	if waitForSuspension && j.Annotations[StoppingAnnotation] == "true" &&
		!isJobStatusConditionTrue(j.Status.Conditions, batchv1.JobSuspended) {
		return stoppedNow, nil
	}

	// Reset start time if necessary, so we can update the scheduling directives.
	if j.Status.StartTime != nil {
		if err := clientutil.PatchStatus(ctx, c, object, func() (bool, error) {
			j.Status.StartTime = nil
			return true, nil
		}); err != nil {
			return stoppedNow, fmt.Errorf("reset status: %w", err)
		}
	}

	if err := clientutil.Patch(ctx, c, object, func() (bool, error) {
		j.RestorePodSetsInfo(ctx, podSetsInfo)
		delete(j.Annotations, StoppingAnnotation)
		return true, nil
	}); err != nil {
		return false, fmt.Errorf("restore info: %w", err)
	}

	return stoppedNow, nil
}

func (j *Job) GVK() schema.GroupVersionKind {
	return gvk
}

func (j *Job) PodLabelSelector() string {
	return fmt.Sprintf("%s=%s", batchv1.JobNameLabel, j.Name)
}

func (j *Job) ReclaimablePods(ctx context.Context, _ client.Client) ([]kueue.ReclaimablePod, error) {
	log := ctrl.LoggerFrom(ctx)
	parallelism := ptr.Deref(j.Spec.Parallelism, 1)
	completions := ptr.Deref(j.Spec.Completions, parallelism)

	terminalCount := j.Status.Succeeded
	if ptr.Deref(j.Spec.CompletionMode, batchv1.NonIndexedCompletion) == batchv1.IndexedCompletion {
		failedIndexes := ptr.Deref(j.Status.FailedIndexes, "")
		terminalCount = terminalIndexesCount(log, j.Status.CompletedIndexes, failedIndexes, completions)
		log.V(5).Info("Derived terminal pods from index status for Indexed Job",
			"completedIndexes", j.Status.CompletedIndexes,
			"failedIndexes", failedIndexes,
			"completions", completions,
			"derivedTerminal", terminalCount,
			"statusSucceeded", j.Status.Succeeded,
			"statusFailed", j.Status.Failed)
	}

	// A single-pod Job or one with no terminal pods has nothing to reclaim; so
	// does one whose remaining work still needs every Pod in the PodSet. Measure
	// against the PodSet count rather than parallelism, which can exceed it.
	count := j.podsCount()
	reclaimable := int32(0)
	if count > 1 && terminalCount > 0 {
		if remaining := max(completions-terminalCount, 0); remaining < count {
			reclaimable = count - remaining
		}
	}

	log.V(4).Info("Computed reclaimable pods for Job",
		"parallelism", parallelism,
		"completions", completions,
		"podSetCount", count,
		"terminalCount", terminalCount,
		"reclaimable", reclaimable)

	if reclaimable == 0 {
		return nil, nil
	}
	return []kueue.ReclaimablePod{{
		Name:  kueue.DefaultPodSetName,
		Count: reclaimable,
	}}, nil
}

type indexInterval struct {
	first int
	last  int
}

// terminalIndexesCount returns how many of an Indexed Job's indexes will never
// run again: completed ones, plus failed ones that exhausted backoffLimitPerIndex.
// Kueue can reclaim their quota. Indexes >= completions are ignored because an
// elastic scale-down removed them, even if stale status still lists them (kueue#13117).
func terminalIndexesCount(log logr.Logger, completedIndexes, failedIndexes string, completions int32) int32 {
	if completions <= 0 {
		return 0
	}

	limit := int(completions)
	var intervals []indexInterval
	for _, indexes := range []string{completedIndexes, failedIndexes} {
		if indexes == "" {
			continue
		}
		for interval := range strings.SplitSeq(indexes, ",") {
			first, last, ok := parseIndexRange(log, interval)
			if !ok {
				continue
			}
			last = min(last, limit-1)
			if first <= last {
				intervals = append(intervals, indexInterval{first: first, last: last})
			}
		}
	}
	// Older supported Kubernetes versions don't reject overlapping completed and
	// failed index sets, so count their union to avoid reclaiming quota twice.
	slices.SortFunc(intervals, func(a, b indexInterval) int {
		return cmp.Compare(a.first, b.first)
	})

	count := 0
	lastCounted := -1
	for _, interval := range intervals {
		firstUncounted := max(interval.first, lastCounted+1)
		if firstUncounted > interval.last {
			continue
		}
		count += interval.last - firstUncounted + 1
		lastCounted = interval.last
	}
	return int32(count)
}

// parseIndexRange parses a single index interval ("3" or "3-5") into
// its inclusive [first, last] bounds. It returns ok=false and logs when the
// interval is malformed or descending; the Job controller always writes
// well-formed, ascending indexes, so a failure here signals unexpected status
// content worth surfacing rather than silently skipping.
func parseIndexRange(log logr.Logger, interval string) (first, last int, ok bool) {
	firstStr, lastStr, isRange := strings.Cut(interval, "-")
	first, err := strconv.Atoi(firstStr)
	if err != nil {
		log.V(3).Info("Ignoring malformed index interval", "interval", interval, "error", err)
		return 0, 0, false
	}
	last = first
	if isRange {
		if last, err = strconv.Atoi(lastStr); err != nil {
			log.V(3).Info("Ignoring malformed index interval", "interval", interval, "error", err)
			return 0, 0, false
		}
	}
	// first is never negative, so only a descending range like "5-3" is invalid.
	if last < first {
		log.V(3).Info("Ignoring descending index interval", "interval", interval)
		return 0, 0, false
	}
	return first, last, true
}

// The following labels are managed internally by batch/job controller, we should not
// propagate them to the workload.
var (
	// the legacy names are no longer defined in the api, only in k/2/apis/batch
	legacyJobNameLabel       = "job-name"
	legacyControllerUIDLabel = "controller-uid"
	managedLabels            = []string{legacyJobNameLabel, legacyControllerUIDLabel, batchv1.JobNameLabel, batchv1.ControllerUidLabel}
)

// Clean labels that are managed by the job controller except job-name label.
func cleanLabels(pt *corev1.PodTemplateSpec) *corev1.PodTemplateSpec {
	for _, managedLabel := range managedLabels {
		if managedLabel == batchv1.JobNameLabel {
			continue
		}
		delete(pt.Labels, managedLabel)
	}
	return pt
}

func (j *Job) PodSets(ctx context.Context, _ client.Client) ([]kueue.PodSet, error) {
	podSet := kueue.PodSet{
		Name:     kueue.DefaultPodSetName,
		Template: *cleanLabels(j.Spec.Template.DeepCopy()),
		Count:    j.podsCount(),
		MinCount: j.podSetMinCount(),
	}
	if minCount := j.podSetPreemptionMinRetainedCount(); minCount != nil {
		podSet.PartialPreemption = &kueue.PodSetPartialPreemption{MinRetainedCount: minCount}
	}
	if features.Enabled(features.TopologyAwareScheduling) {
		topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(
			&j.Spec.Template.ObjectMeta).PodIndexLabel(
			new(batchv1.JobCompletionIndexAnnotation)).Build()
		if err != nil {
			return nil, err
		}
		podSet.TopologyRequest = topologyRequest
	}
	return []kueue.PodSet{
		podSet,
	}, nil
}

func (j *Job) RunWithPodSetsInfo(ctx context.Context, _ client.Client, podSetsInfo []podset.PodSetInfo) error {
	j.Spec.Suspend = new(false)
	if len(podSetsInfo) != 1 {
		return podset.BadPodSetsInfoLenError(1, len(podSetsInfo))
	}

	info := podSetsInfo[0]

	if j.partialAdmissionRequested() {
		j.Spec.Parallelism = new(info.Count)
		if j.syncCompletionWithParallelism() {
			j.Spec.Completions = j.Spec.Parallelism
		}
	}
	if err := podset.Merge(ctrl.LoggerFrom(ctx), &j.Spec.Template.ObjectMeta, &j.Spec.Template.Spec, info); err != nil {
		return err
	}
	// The Job controller never runs a succeeded Pod again, but it can run the next
	// completion in its place. Check it after partial admission set the parallelism.
	// An elastic Job can lower its parallelism later without being stopped, so the
	// check would not hold for it.
	keep := !jobframework.WorkloadSliceEnabled(j) && jobframeworktas.RunsAllCompletionsAtOnce(&j.Spec)
	jobframeworktas.DefaultFailedNodeWithSucceededPods(&j.Spec.Template.ObjectMeta, info.SchedulingGates, keep)
	return nil
}

func (j *Job) RestorePodSetsInfo(_ context.Context, podSetsInfo []podset.PodSetInfo) bool {
	if len(podSetsInfo) == 0 {
		return false
	}

	changed := false
	// if the job accepts partial admission
	if j.partialAdmissionRequested() && ptr.Deref(j.Spec.Parallelism, 0) != podSetsInfo[0].Count {
		changed = true
		j.Spec.Parallelism = new(podSetsInfo[0].Count)
		if j.syncCompletionWithParallelism() {
			j.Spec.Completions = j.Spec.Parallelism
		}
	}
	info := podSetsInfo[0]
	for _, managedLabel := range managedLabels {
		if v, found := j.Spec.Template.Labels[managedLabel]; found {
			info.AddOrUpdateLabel(managedLabel, v)
		}
	}
	changed = podset.RestorePodSpec(&j.Spec.Template.ObjectMeta, &j.Spec.Template.Spec, info) || changed
	return changed
}

func (j *Job) Finished(ctx context.Context) (message string, success, finished bool) {
	for _, c := range j.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return c.Message, c.Type != batchv1.JobFailed, true
		}
	}

	return "", true, false
}

func (j *Job) PodsReady(_ context.Context, _ client.Client, options ...jobframework.PodsReadyOption) bool {
	ready := ptr.Deref(j.Status.Ready, 0)
	uncountedTerminatedSucceeded := 0
	if j.Status.UncountedTerminatedPods != nil {
		uncountedTerminatedSucceeded = len(j.Status.UncountedTerminatedPods.Succeeded)
	}
	target := j.podsCount()
	wl := jobframework.PodsReadyWorkload(options...)
	if jobframework.WorkloadSliceEnabled(j) && wl != nil && workload.IsAdmitted(wl) {
		if granted, ok := workload.ExtractGrantedPodSetCounts(wl)[kueue.DefaultPodSetName]; ok && granted < target {
			target = granted
		}
		if features.Enabled(features.PartialPreemption) {
			if preemptionTarget, ok := workload.PreemptionRetainedCount(wl, kueue.DefaultPodSetName); ok {
				target = min(target, preemptionTarget)
			}
		}
	}
	return j.Status.Succeeded+ready+int32(uncountedTerminatedSucceeded) >= target
}

func (j *Job) CanDefaultManagedBy() bool {
	jobSpecManagedBy := j.Spec.ManagedBy
	return features.Enabled(features.MultiKueue) &&
		(jobSpecManagedBy == nil || *jobSpecManagedBy == batchv1.JobControllerName)
}

func (j *Job) ManagedBy() *string {
	return j.Spec.ManagedBy
}

func (j *Job) SetManagedBy(managedBy *string) {
	j.Spec.ManagedBy = managedBy
}

func (j *Job) podsCount() int32 {
	// parallelism is always set as it is otherwise defaulted by k8s to 1
	podsCount := *(j.Spec.Parallelism)
	if j.Spec.Completions != nil && *j.Spec.Completions < podsCount {
		podsCount = *j.Spec.Completions
	}
	return podsCount
}

func (j *Job) minPodsCount() *int32 {
	strVal, found := j.GetAnnotations()[JobMinParallelismAnnotation]
	if !found {
		return nil
	}
	minCount, err := strconv.ParseInt(strVal, 10, 32)
	if err != nil {
		return nil
	}
	return new(int32(minCount))
}

func (j *Job) podSetMinCount() *int32 {
	if jobframework.ElasticPartialScaleUpEnabled(j) {
		return new(j.podsCount())
	}
	return j.minPodsCount()
}

// podSetPreemptionMinRetainedCount returns the partial-preemption scale-down floor read from the
// kueue.x-k8s.io/podset-partial-preemption-min-retained-count annotation, or nil when the feature gate is off
// or the annotation is absent or malformed.
func (j *Job) podSetPreemptionMinRetainedCount() *int32 {
	if !features.Enabled(features.PartialPreemption) {
		return nil
	}
	strVal, found := j.Spec.Template.Annotations[constants.PodSetPartialPreemptionMinRetainedCountAnnotation]
	if !found {
		return nil
	}
	minCount, err := strconv.ParseInt(strVal, 10, 32)
	if err != nil || minCount < 0 {
		return nil
	}
	return new(int32(minCount))
}

func (j *Job) partialAdmissionRequested() bool {
	return j.minPodsCount() != nil
}

func (j *Job) syncCompletionWithParallelism() bool {
	if strVal, found := j.GetAnnotations()[JobCompletionsEqualParallelismAnnotation]; found {
		if bVal, err := strconv.ParseBool(strVal); err == nil {
			return bVal
		}
	}
	return false
}

func SetupIndexes(ctx context.Context, fieldIndexer client.FieldIndexer) error {
	if err := fieldIndexer.IndexField(ctx, &batchv1.Job{}, indexer.OwnerReferenceUID, indexer.IndexOwnerUID); err != nil {
		return err
	}
	return jobframework.SetupWorkloadOwnerIndex(ctx, fieldIndexer, gvk)
}

func GetWorkloadNameForJob(jobName string, jobUID types.UID) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(jobName, jobUID, gvk)
}

// PodsToReclaim implements jobframework.JobWithPartialPreemption. An Indexed Job keeps the lowest
// `target` completion indexes and evicts the highest; a non-Indexed Job evicts its youngest Pods.
// Terminating or gated Pods are skipped.
func (j *Job) PodsToReclaim(ctx context.Context, c client.Client, wl *kueue.Workload, targets map[kueue.PodSetReference]int32) ([]*corev1.Pod, error) {
	target, ok := targets[kueue.DefaultPodSetName]
	if !ok {
		return nil, nil
	}
	// List the Job's Pods through the WorkloadSliceName field index, not a namespace-wide scan.
	pods, err := workloadslicing.ListPodsForWorkloadSlice(ctx, c, wl.Namespace, workloadslicing.SliceName(wl))
	if err != nil {
		return nil, err
	}
	running := make([]*corev1.Pod, 0, len(pods))
	for _, p := range pods {
		if utilpod.IsTerminated(p) || p.DeletionTimestamp != nil || utilpod.HasGate(p, kueue.ElasticJobSchedulingGate) {
			continue
		}
		running = append(running, p)
	}
	if int32(len(running)) <= target {
		return nil, nil
	}
	completionIndex := make(map[*corev1.Pod]int, len(running))
	for _, p := range running {
		completionIndex[p] = jobCompletionIndex(p)
	}
	slices.SortFunc(running, func(a, b *corev1.Pod) int {
		// Keep the lowest completion indexes, evict the highest. Non-Indexed Pods (math.MaxInt) sort
		// last; break ties by evicting the youngest.
		if c := cmp.Compare(completionIndex[a], completionIndex[b]); c != 0 {
			return c
		}
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	return running[target:], nil
}

// jobCompletionIndex reads the completion-index annotation; an unparseable index sorts last.
func jobCompletionIndex(p *corev1.Pod) int {
	if v, ok := p.Annotations[batchv1.JobCompletionIndexAnnotation]; ok {
		if idx, err := strconv.Atoi(v); err == nil {
			return idx
		}
	}
	return math.MaxInt
}
