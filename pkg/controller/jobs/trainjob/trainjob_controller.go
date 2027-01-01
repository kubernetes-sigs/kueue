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

package trainjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"

	kftrainer "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	kftrainerruntime "github.com/kubeflow/trainer/v2/pkg/runtime"
	kftrainerruntimecore "github.com/kubeflow/trainer/v2/pkg/runtime/core"
	kftrainerjobset "github.com/kubeflow/trainer/v2/pkg/runtime/framework/plugins/jobset"
	trainjobutil "github.com/kubeflow/trainer/v2/pkg/util/trainjob"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"
	jobsetapplyapi "sigs.k8s.io/jobset/client-go/applyconfiguration/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	workloadjobset "sigs.k8s.io/kueue/pkg/controller/jobs/jobset"
	"sigs.k8s.io/kueue/pkg/controller/jobs/trainjob/runtimepatch"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/util/equality"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltolerations "sigs.k8s.io/kueue/pkg/util/tolerations"
)

var (
	gvk                    = kftrainer.GroupVersion.WithKind("TrainJob")
	FrameworkName          = "trainer.kubeflow.org/trainjob"
	TrainJobControllerName = "trainer.kubeflow.org/trainjob-controller"
)

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:      SetupIndexes,
		NewJob:            NewJob,
		NewReconciler:     NewReconciler,
		SetupWebhook:      SetupTrainJobWebhook,
		JobType:           &kftrainer.TrainJob{},
		AddToScheme:       kftrainer.AddToScheme,
		MultiKueueAdapter: &multiKueueAdapter{},
	})
}

// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainjobs/finalizers,verbs=get;update
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=trainingruntimes,verbs=get;list;watch
// +kubebuilder:rbac:groups=trainer.kubeflow.org,resources=clustertrainingruntimes,verbs=get;list;watch

var (
	errJobsStillActive           = errors.New("jobs are still active")
	errKueueRuntimePatchNotFound = errors.New("error restoring info to the trainjob")
	errGetRuntime                = errors.New("failed to get TrainingRuntime underlying JobSet")
)

var newReconciler = jobframework.NewGenericReconcilerFactory(NewJob,
	func(b *builder.Builder, _ client.Client) *builder.Builder {
		return b.Owns(&jobsetapi.JobSet{})
	},
)

// trainerRuntimeMu serializes kftrainerruntimecore.New against concurrent calls
// and against kftrainerruntimecore.Runtimes, because upstream writes to
// package-level globals (trainingRuntimeFactory and runtimes) without locking.
// Multiple managers in one process (e.g., MultiKueue integration tests) can
// otherwise race during setup and reconciliation.
// TODO(https://github.com/kubeflow/trainer/issues/4637): Remove once upstream kubeflow/trainer removes global state in pkg/runtime/core.
var trainerRuntimeMu sync.RWMutex

func newRuntime(ctx context.Context, c client.Client, indexer client.FieldIndexer) error {
	trainerRuntimeMu.Lock()
	defer trainerRuntimeMu.Unlock()
	_, err := kftrainerruntimecore.New(ctx, c, indexer, nil)
	return err
}

func NewReconciler(
	ctx context.Context,
	c client.Client,
	indexer client.FieldIndexer,
	eventRecorder events.EventRecorder,
	opts ...jobframework.Option,
) (jobframework.JobReconcilerInterface, error) {
	if err := newRuntime(ctx, c, indexer); err != nil {
		return nil, err
	}
	return newReconciler(ctx, c, indexer, eventRecorder, opts...)
}

type TrainJob kftrainer.TrainJob

var _ jobframework.GenericJob = (*TrainJob)(nil)
var _ jobframework.JobWithCustomStop = (*TrainJob)(nil)
var _ jobframework.JobWithReclaimablePods = (*TrainJob)(nil)
var _ jobframework.JobWithManagedBy = (*TrainJob)(nil)
var _ jobframework.JobWithCustomEquivalenceOptions = (*TrainJob)(nil)

func NewJob() jobframework.GenericJob {
	return &TrainJob{}
}

func fromObject(obj runtime.Object) *TrainJob {
	return (*TrainJob)(obj.(*kftrainer.TrainJob))
}

func (t *TrainJob) Object() client.Object {
	return (*kftrainer.TrainJob)(t)
}

// CustomEquivalenceOptions ignores container images, because Trainer v2.4.0 also applies
// the .spec.trainer.image override to the MPI nodes, not only to the launcher
// (kubeflow/trainer#4301). Without this, Workloads of MPI TrainJobs created by earlier
// Kueue versions no longer match their TrainJobs, and running TrainJobs are suspended
// and requeued after a Kueue upgrade.
func (t *TrainJob) CustomEquivalenceOptions(_ context.Context, _ client.Client, _ *kueue.Workload) ([]equality.ComparePodSetsOption, error) {
	return []equality.ComparePodSetsOption{equality.WithIgnoreContainerImages()}, nil
}

func (t *TrainJob) IsSuspended() bool {
	return ptr.Deref(t.Spec.Suspend, false)
}

func (t *TrainJob) IsActive() bool {
	for i := range t.Status.JobsStatus {
		active := ptr.Deref(t.Status.JobsStatus[i].Active, 0)
		if active > 0 {
			return true
		}
	}
	return false
}

func (t *TrainJob) Suspend() {
	t.Spec.Suspend = new(true)
}

func (t *TrainJob) Unsuspend() {
	t.Spec.Suspend = new(false)
}

func (t *TrainJob) GVK() schema.GroupVersionKind {
	return gvk
}

func (t *TrainJob) PodLabelSelector() string {
	return fmt.Sprintf("%s=%s", jobsetapi.JobSetNameKey, t.Name)
}

func getAvailableRuntimes() map[string]kftrainerruntime.Runtime {
	trainerRuntimeMu.RLock()
	defer trainerRuntimeMu.RUnlock()
	return kftrainerruntimecore.Runtimes()
}

func getChildJobSet(ctx context.Context, c client.Client, t *TrainJob) (*jobsetapi.JobSet, error) {
	availableRuntimes := getAvailableRuntimes()
	runtimeRefGK := kftrainerruntime.RuntimeRefToRuntimeRegistryKey(t.Spec.RuntimeRef)
	runtime, ok := availableRuntimes[runtimeRefGK]
	if !ok {
		return nil, fmt.Errorf("unsupported runtime: %s", runtimeRefGK)
	}

	trainJob := (*kftrainer.TrainJob)(t)
	trSpec, err := getRuntimeSpec(ctx, c, trainJob)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errGetRuntime, err)
	}
	info, err := runtime.RuntimeInfo(trainJob, trSpec.Template, trSpec.MLPolicy, trSpec.PodGroupPolicy, trSpec.Scheduling)
	if err != nil {
		return nil, err
	}

	// Get the jobsetSpecApply and apply the TrainJob object overrides for the trainer and initializer jobs
	jobSetSpec, ok := kftrainerruntime.TemplateSpecApply[jobsetapplyapi.JobSetSpecApplyConfiguration](info)
	if !ok {
		return nil, err
	}
	syncPodSetImages(jobSetSpec, info.TemplateSpec.PodSets)

	jobsetApply := kftrainerjobset.NewBuilder(jobsetapplyapi.JobSet(t.Name, t.Namespace).
		WithSpec(jobSetSpec)).Initializer(trainJob).Trainer(info, trainJob).PodLabels(info.Scheduler.PodLabels).Build()

	// convert to jobset with the defaults set
	return jobsetApplyToJobset(jobsetApply)
}

// syncPodSetImages copies the container images resolved by the Trainer runtime plugins,
// such as the .spec.trainer.image override, into the JobSet spec. The Trainer JobSet
// builder no longer sets them, so we mirror the image sync of the Trainer JobSet plugin's Build.
func syncPodSetImages(jobSetSpec *jobsetapplyapi.JobSetSpecApplyConfiguration, podSets []kftrainerruntime.PodSet) {
	for psIdx, ps := range podSets {
		if psIdx >= len(jobSetSpec.ReplicatedJobs) {
			return
		}
		podSpec := jobSetSpec.ReplicatedJobs[psIdx].Template.Spec.Template.Spec
		for containerIdx, container := range ps.Containers {
			if container.Image != "" && containerIdx < len(podSpec.Containers) {
				podSpec.Containers[containerIdx].Image = new(container.Image)
			}
		}
		for containerIdx, container := range ps.InitContainers {
			if container.Image != "" && containerIdx < len(podSpec.InitContainers) {
				podSpec.InitContainers[containerIdx].Image = new(container.Image)
			}
		}
	}
}

func jobsetApplyToJobset(jobsetApply *jobsetapplyapi.JobSetApplyConfiguration) (*jobsetapi.JobSet, error) {
	jsonData, err := json.Marshal(jobsetApply)
	if err != nil {
		return nil, err
	}

	jobset := &jobsetapi.JobSet{}
	if err := json.Unmarshal(jsonData, jobset); err != nil {
		return nil, err
	}

	return jobset, nil
}

func getRuntimeSpec(ctx context.Context, c client.Client, trainJob *kftrainer.TrainJob) (*kftrainer.TrainingRuntimeSpec, error) {
	if trainjobutil.RuntimeRefIsClusterTrainingRuntime(trainJob.Spec.RuntimeRef) {
		var ctr kftrainer.ClusterTrainingRuntime
		err := c.Get(ctx, client.ObjectKey{Name: trainJob.Spec.RuntimeRef.Name}, &ctr)
		if err != nil {
			return nil, err
		}
		return &ctr.Spec, nil
	} else {
		var tr kftrainer.TrainingRuntime
		err := c.Get(ctx, client.ObjectKey{Namespace: trainJob.Namespace, Name: trainJob.Spec.RuntimeRef.Name}, &tr)
		if err != nil {
			return nil, err
		}
		return &tr.Spec, nil
	}
}

func podSets(ctx context.Context, c client.Client, t *TrainJob) ([]kueue.PodSet, error) {
	jobset, err := getChildJobSet(ctx, c, t)
	if err != nil {
		return nil, err
	}

	return (*workloadjobset.JobSet)(jobset).PodSets(ctx, c)
}

func (t *TrainJob) PodSets(ctx context.Context, c client.Client) ([]kueue.PodSet, error) {
	podsets, err := podSets(ctx, c, t)
	if err != nil {
		return nil, err
	}

	// Run a dry-run create of a throwaway workload to set the podset defaults
	// Podsets must be defaulted because Kueue later uses them to match workloads.
	// Workloads coming from the API server are already defaulted, so without defaulting these podsets, matching would fail.
	// Use a generated name, because a dry-run create still fails if a Workload with the same name exists.
	wl := jobframework.NewWorkload("", t.Object(), podsets, nil, nil)
	wl.GenerateName = t.Name + "-"
	if err := c.Create(ctx, wl, &client.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
		return nil, err
	}

	return wl.Spec.PodSets, nil
}

// RunWithPodSetsInfo applies admission assignments to the Kueue-owned Trainer
// RuntimePatch while preserving tolerations resolved from the runtime.
func (t *TrainJob) RunWithPodSetsInfo(ctx context.Context, c client.Client, podSetsInfo []podset.PodSetInfo) error {
	jobset, err := getChildJobSetWithoutKueuePatch(ctx, c, t)
	if err != nil {
		return err
	}

	if len(podSetsInfo) != len(jobset.Spec.ReplicatedJobs) {
		return podset.BadPodSetsInfoLenError(len(jobset.Spec.ReplicatedJobs), len(podSetsInfo))
	}

	// Match admission assignments by name rather than relying on their order.
	replicatedJobsByName := make(map[string]*jobsetapi.ReplicatedJob, len(jobset.Spec.ReplicatedJobs))
	for i := range jobset.Spec.ReplicatedJobs {
		replicatedJobsByName[jobset.Spec.ReplicatedJobs[i].Name] = &jobset.Spec.ReplicatedJobs[i]
	}

	// Keep the admission-to-replicated-job mapping one-to-one.
	seenPodSets := make(map[string]struct{}, len(podSetsInfo))
	var replicatedJobPatches []kftrainer.ReplicatedJobPatch
	for _, info := range podSetsInfo {
		name := string(info.Name)
		if _, seen := seenPodSets[name]; seen {
			return fmt.Errorf("%w: podset %q appears more than once", podset.ErrInvalidPodsetInfo, info.Name)
		}
		seenPodSets[name] = struct{}{}

		replicatedJob, found := replicatedJobsByName[name]
		if !found {
			return fmt.Errorf("%w: podset %q does not match a replicated job", podset.ErrInvalidPodsetInfo, info.Name)
		}

		var tolerations []corev1.Toleration
		if len(info.Tolerations) > 0 {
			// Trainer treats PodSpecPatch.tolerations as an atomic list, so write
			// the complete resolved list instead of replacing user tolerations
			// with the admission additions.
			tolerations = utiltolerations.Merge(replicatedJob.Template.Spec.Template.Spec.Tolerations, info.Tolerations)
		}
		annotations := info.Annotations
		// Pod indexes start from 0 in each replicated job of the JobSet. The PodSet
		// group comes from the runtime or a user RuntimePatch, so check it on the
		// resolved Pod template and add the offset to the Kueue RuntimePatch.
		if jobframeworktas.NeedsDefaultPodIndexOffset(&replicatedJob.Template.Spec.Template.ObjectMeta) {
			annotations = map[string]string{kueue.PodIndexOffsetAnnotation: "0"}
			maps.Copy(annotations, info.Annotations)
		}
		// A TrainJob runs as the resolved JobSet, so the JobSet decides whether a
		// Pod can run in the place of a succeeded one.
		if jobframeworktas.NeedsDefaultFailedNodeWithSucceededPods(
			&replicatedJob.Template.Spec.Template.ObjectMeta,
			info.SchedulingGates,
			(*workloadjobset.JobSet)(jobset).NeverReplacesSucceededPods(replicatedJob),
		) {
			keep := map[string]string{kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep}
			maps.Copy(keep, annotations)
			annotations = keep
		}
		replicatedJobPatches = append(replicatedJobPatches,
			kftrainer.ReplicatedJobPatch{
				Name: string(info.Name),
				Template: &kftrainer.JobTemplatePatch{
					Spec: &kftrainer.JobSpecPatch{
						Template: &kftrainer.PodTemplatePatch{
							Metadata: &metav1.ObjectMeta{
								Annotations: annotations,
								Labels:      info.Labels,
							},
							Spec: &kftrainer.PodSpecPatch{
								NodeSelector:    info.NodeSelector,
								Tolerations:     tolerations,
								SchedulingGates: info.SchedulingGates,
							},
						},
					},
				},
			},
		)
	}

	// Update the runtimePatches while the job is suspended, since is a requirement from the trainjob admission webhook.
	// Use merge patch to only update the kueue-managed fields.
	err = clientutil.Patch(ctx, c, t.Object(), func() (bool, error) {
		kueueRuntimePatch := runtimepatch.KueueManaged((*kftrainer.TrainJob)(t))
		if kueueRuntimePatch == nil {
			return false, errors.New("kueue runtime patch not found")
		}
		kueueRuntimePatch.TrainingRuntimeSpec.Template.Spec.ReplicatedJobs = replicatedJobPatches
		return true, nil
	})
	if err != nil {
		return err
	}

	t.Unsuspend()
	return nil
}

// getChildJobSetWithoutKueuePatch resolves the JobSet from the runtime and
// user-owned patches. Kueue's previous patch is excluded so stale admission
// tolerations cannot be mistaken for user configuration on a re-admission.
func getChildJobSetWithoutKueuePatch(ctx context.Context, c client.Client, t *TrainJob) (*jobsetapi.JobSet, error) {
	trainJob := (*kftrainer.TrainJob)(t).DeepCopy()
	userPatches := make([]kftrainer.RuntimePatch, 0, len(trainJob.Spec.RuntimePatches))
	for _, patch := range trainJob.Spec.RuntimePatches {
		if patch.Manager != runtimepatch.KueueManagerName {
			userPatches = append(userPatches, patch)
		}
	}
	trainJob.Spec.RuntimePatches = userPatches
	return getChildJobSet(ctx, c, (*TrainJob)(trainJob))
}

func (t *TrainJob) Stop(ctx context.Context, c client.Client, podSetsInfo []podset.PodSetInfo, _ jobframework.StopReason, _ string) (bool, error) {
	stoppedNow := false
	if !t.IsSuspended() {
		if err := clientutil.Patch(ctx, c, t.Object(), func() (bool, error) {
			t.Suspend()
			return true, nil
		}); err != nil {
			return false, fmt.Errorf("error suspending trainjob: %w", err)
		}
		stoppedNow = true
	}

	if t.IsActive() {
		return stoppedNow, errJobsStillActive
	}

	if runtimepatch.KueueManaged((*kftrainer.TrainJob)(t)) == nil {
		return stoppedNow, errKueueRuntimePatchNotFound
	}
	// RestorePodSetsInfo reports whether it changed anything, so clientutil.Patch
	// issues no request for a TrainJob that was already restored by an earlier
	// reconcile.
	if err := clientutil.Patch(ctx, c, t.Object(), func() (bool, error) {
		return t.RestorePodSetsInfo(ctx, podSetsInfo), nil
	}); err != nil {
		return stoppedNow, err
	}
	return stoppedNow, nil
}

func (t *TrainJob) RestorePodSetsInfo(_ context.Context, _ []podset.PodSetInfo) bool {
	kueueRuntimePatch := runtimepatch.KueueManaged((*kftrainer.TrainJob)(t))
	if kueueRuntimePatch == nil || kueueRuntimePatch.TrainingRuntimeSpec.Template.Spec.ReplicatedJobs == nil {
		return false
	}
	kueueRuntimePatch.TrainingRuntimeSpec.Template.Spec.ReplicatedJobs = nil
	return true
}

func (t *TrainJob) Finished(ctx context.Context) (message string, success, finished bool) {
	if c := apimeta.FindStatusCondition(t.Status.Conditions, kftrainer.TrainJobComplete); c != nil && c.Status == metav1.ConditionTrue {
		return c.Message, true, true
	}
	if c := apimeta.FindStatusCondition(t.Status.Conditions, kftrainer.TrainJobFailed); c != nil && c.Status == metav1.ConditionTrue {
		return c.Message, false, true
	}
	return message, success, false
}

func (t *TrainJob) PodsReady(ctx context.Context, c client.Client, _ ...jobframework.PodsReadyOption) bool {
	jobset, err := getChildJobSet(ctx, c, t)
	if err != nil {
		return false
	}

	var replicas int32
	for _, replicatedJob := range jobset.Spec.ReplicatedJobs {
		replicas += replicatedJob.Replicas
	}
	var readyReplicas int32
	for _, jobStatus := range t.Status.JobsStatus {
		readyReplicas += ptr.Deref(jobStatus.Ready, 0) + ptr.Deref(jobStatus.Succeeded, 0)
	}
	return replicas == readyReplicas
}

func (t *TrainJob) ReclaimablePods(ctx context.Context, c client.Client) ([]kueue.ReclaimablePod, error) {
	if len(t.Status.JobsStatus) == 0 {
		return nil, nil
	}
	jobset, err := getChildJobSet(ctx, c, t)
	if err != nil {
		return nil, err
	}

	ret := make([]kueue.ReclaimablePod, 0, len(jobset.Spec.ReplicatedJobs))
	statuses := slices.ToRefMap(t.Status.JobsStatus, func(js *kftrainer.JobStatus) string { return js.Name })

	for i := range jobset.Spec.ReplicatedJobs {
		spec := &jobset.Spec.ReplicatedJobs[i]
		if status, found := statuses[spec.Name]; found {
			succeeded := ptr.Deref(status.Succeeded, 0)
			if succeeded > 0 && succeeded <= spec.Replicas {
				ret = append(ret, kueue.ReclaimablePod{
					Name:  kueue.NewPodSetReference(spec.Name),
					Count: succeeded * workloadjobset.PodsCountPerReplica(spec),
				})
			}
		}
	}
	return ret, nil
}

func (t *TrainJob) CanDefaultManagedBy() bool {
	trainJobSpecManagedBy := t.Spec.ManagedBy
	return features.Enabled(features.MultiKueue) &&
		(trainJobSpecManagedBy == nil || *trainJobSpecManagedBy == TrainJobControllerName)
}

func (t *TrainJob) ManagedBy() *string {
	return t.Spec.ManagedBy
}

func (t *TrainJob) SetManagedBy(managedBy *string) {
	t.Spec.ManagedBy = managedBy
}

func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return jobframework.SetupWorkloadOwnerIndex(ctx, indexer, gvk)
}

func GetWorkloadNameForTrainJob(trainJobName string, trainJobUID types.UID) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(trainJobName, trainJobUID, gvk)
}
