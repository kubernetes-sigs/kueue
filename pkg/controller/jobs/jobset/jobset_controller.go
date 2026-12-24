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

package jobset

import (
	"context"
	"fmt"
	"slices"

	batchv1 "k8s.io/api/batch/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
)

var (
	gvk           = jobsetapi.GroupVersion.WithKind("JobSet")
	FrameworkName = "jobset.x-k8s.io/jobset"
)

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:      SetupIndexes,
		NewJob:            NewJob,
		NewReconciler:     NewReconciler,
		SetupWebhook:      SetupJobSetWebhook,
		JobType:           &jobsetapi.JobSet{},
		AddToScheme:       jobsetapi.AddToScheme,
		MultiKueueAdapter: &multiKueueAdapter{},
	})
}

// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=list;get;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups=jobset.x-k8s.io,resources=jobsets,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=jobset.x-k8s.io,resources=jobsets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=jobset.x-k8s.io,resources=jobsets/finalizers,verbs=get;update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloadpriorityclasses,verbs=get;list;watch

func NewJob() jobframework.GenericJob {
	return &JobSet{}
}

var NewReconciler = jobframework.NewGenericReconcilerFactory(NewJob)

type JobSet jobsetapi.JobSet

var _ jobframework.GenericJob = (*JobSet)(nil)
var _ jobframework.JobWithReclaimablePods = (*JobSet)(nil)
var _ jobframework.JobWithManagedBy = (*JobSet)(nil)

func fromObject(obj runtime.Object) *JobSet {
	return (*JobSet)(obj.(*jobsetapi.JobSet))
}

func (j *JobSet) Object() client.Object {
	return (*jobsetapi.JobSet)(j)
}

func (j *JobSet) IsSuspended() bool {
	return ptr.Deref(j.Spec.Suspend, false)
}

func (j *JobSet) IsActive() bool {
	for i := range j.Status.ReplicatedJobsStatus {
		if j.Status.ReplicatedJobsStatus[i].Active > 0 {
			return true
		}
	}
	return false
}

func (j *JobSet) Suspend() {
	j.Spec.Suspend = new(true)
}

func (j *JobSet) GVK() schema.GroupVersionKind {
	return gvk
}

func (j *JobSet) PodLabelSelector() string {
	return fmt.Sprintf("%s=%s", jobsetapi.JobSetNameKey, j.Name)
}

func (j *JobSet) PodSets(ctx context.Context, _ client.Client) ([]kueue.PodSet, error) {
	podSets := make([]kueue.PodSet, len(j.Spec.ReplicatedJobs))
	for index, replicatedJob := range j.Spec.ReplicatedJobs {
		podSets[index] = kueue.PodSet{
			Name:     kueue.NewPodSetReference(replicatedJob.Name),
			Template: *replicatedJob.Template.Spec.Template.DeepCopy(),
			Count:    podsCount(&replicatedJob),
		}
		if features.Enabled(features.TopologyAwareScheduling) {
			topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(
				&replicatedJob.Template.Spec.Template.ObjectMeta).PodIndexLabel(
				new(batchv1.JobCompletionIndexAnnotation)).SubGroup(
				new(jobsetapi.JobIndexKey),
				new(replicatedJob.Replicas)).Build()
			if err != nil {
				return nil, err
			}
			podSets[index].TopologyRequest = topologyRequest
		}
	}
	return podSets, nil
}

// NeverReplacesSucceededPods reports whether no Pod of the replicated job runs in
// the place of a succeeded one.
func (j *JobSet) NeverReplacesSucceededPods(replicatedJob *jobsetapi.ReplicatedJob) bool {
	return j.neverRestarts() && jobframeworktas.RunsAllCompletionsAtOnce(&replicatedJob.Template.Spec)
}

// neverRestarts reports whether the JobSet controller never recreates a Job of
// the JobSet, so it never runs a succeeded Pod again. A restart action that
// counts toward maxRestarts fails the JobSet instead when maxRestarts is 0.
func (j *JobSet) neverRestarts() bool {
	policy := j.Spec.FailurePolicy
	if policy == nil {
		return true
	}
	if policy.MaxRestarts > 0 {
		return false
	}
	for _, rule := range policy.Rules {
		if rule.Action == jobsetapi.RestartJobSetAndIgnoreMaxRestarts || rule.Action == jobsetapi.RestartJobAndIgnoreMaxRestarts {
			return false
		}
	}
	return true
}

func (j *JobSet) RunWithPodSetsInfo(ctx context.Context, _ client.Client, podSetsInfo []podset.PodSetInfo) error {
	j.Spec.Suspend = new(false)
	if len(podSetsInfo) != len(j.Spec.ReplicatedJobs) {
		return podset.BadPodSetsInfoLenError(len(j.Spec.ReplicatedJobs), len(podSetsInfo))
	}

	// If there are Jobs already created by the JobSet, their node selectors will be updated by the JobSet controller
	// before unsuspending the individual Jobs.
	log := ctrl.LoggerFrom(ctx)
	for index := range j.Spec.ReplicatedJobs {
		template := &j.Spec.ReplicatedJobs[index].Template.Spec.Template
		info := podSetsInfo[index]
		if err := podset.Merge(log, &template.ObjectMeta, &template.Spec, info); err != nil {
			return err
		}
		jobframeworktas.DefaultPodIndexOffsetForPodSetGroup(&template.ObjectMeta)
		jobframeworktas.DefaultFailedNodeWithSucceededPods(&template.ObjectMeta, info.SchedulingGates, j.NeverReplacesSucceededPods(&j.Spec.ReplicatedJobs[index]))
	}
	return nil
}

func (j *JobSet) RestorePodSetsInfo(ctx context.Context, podSetsInfo []podset.PodSetInfo) bool {
	if len(podSetsInfo) != len(j.Spec.ReplicatedJobs) {
		ctrl.LoggerFrom(ctx).V(1).Info(
			"Skipping pod set info restore because the pod set count does not match the admitted workload",
			"expectedCount", len(j.Spec.ReplicatedJobs),
			"gotCount", len(podSetsInfo),
		)
		return false
	}
	changed := false
	for index := range j.Spec.ReplicatedJobs {
		replica := &j.Spec.ReplicatedJobs[index].Template.Spec.Template
		info := podSetsInfo[index]
		changed = podset.RestorePodSpec(&replica.ObjectMeta, &replica.Spec, info) || changed
	}
	return changed
}

func (j *JobSet) Finished(ctx context.Context) (message string, success, finished bool) {
	if c := apimeta.FindStatusCondition(j.Status.Conditions, string(jobsetapi.JobSetCompleted)); c != nil && c.Status == metav1.ConditionTrue {
		return c.Message, true, true
	}
	if c := apimeta.FindStatusCondition(j.Status.Conditions, string(jobsetapi.JobSetFailed)); c != nil && c.Status == metav1.ConditionTrue {
		return c.Message, false, true
	}
	return message, success, false
}

func (j *JobSet) PodsReady(ctx context.Context, _ client.Client, _ ...jobframework.PodsReadyOption) bool {
	var replicas int32
	for _, replicatedJob := range j.Spec.ReplicatedJobs {
		replicas += replicatedJob.Replicas
	}
	var readyReplicas int32
	for _, replicatedJobStatus := range j.Status.ReplicatedJobsStatus {
		readyReplicas += replicatedJobStatus.Ready + replicatedJobStatus.Succeeded
	}
	return replicas == readyReplicas
}

// ReclaimablePods returns the pods of completed ReplicatedJobs that will not be recreated.
func (j *JobSet) ReclaimablePods(ctx context.Context, _ client.Client) ([]kueue.ReclaimablePod, error) {
	if len(j.Status.ReplicatedJobsStatus) == 0 {
		return nil, nil
	}

	ret := make([]kueue.ReclaimablePod, 0, len(j.Spec.ReplicatedJobs))
	statuses := utilslices.ToRefMap(j.Status.ReplicatedJobsStatus, func(js *jobsetapi.ReplicatedJobStatus) string { return js.Name })

	allSucceeded := true
	for i := range j.Spec.ReplicatedJobs {
		spec := &j.Spec.ReplicatedJobs[i]
		status, found := statuses[spec.Name]
		if !found || status.Succeeded < spec.Replicas {
			allSucceeded = false
		}
		if found && status.Succeeded > 0 && status.Succeeded <= spec.Replicas {
			ret = append(ret, kueue.ReclaimablePod{
				Name:  kueue.NewPodSetReference(spec.Name),
				Count: status.Succeeded * PodsCountPerReplica(spec),
			})
		}
	}
	// RestartJobSet recreates already-succeeded child Jobs, violating monotonic ReclaimablePods.
	if _, _, finished := j.Finished(ctx); !finished && !allSucceeded && j.canRestartJobSet(statuses) {
		return nil, nil
	}
	return ret, nil
}

// canRestartJobSet reports whether a global JobSet restart is in progress or can still be
// triggered by any incomplete ReplicatedJob.
func (j *JobSet) canRestartJobSet(statuses map[string]*jobsetapi.ReplicatedJobStatus) bool {
	if apimeta.IsStatusConditionTrue(j.Status.Conditions, string(jobsetapi.JobSetRestarting)) {
		return true
	}
	fp := j.Spec.FailurePolicy
	if fp == nil {
		return false
	}
	restartsTowardsMax := j.Status.RestartsCountTowardsMax
	for i := range j.Status.ReplicatedJobsStatus {
		for _, r := range j.Status.ReplicatedJobsStatus[i].JobRestartsCountTowardsMax {
			restartsTowardsMax += r
		}
	}
	budgetRemaining := restartsTowardsMax < fp.MaxRestarts
	for i := range j.Spec.ReplicatedJobs {
		spec := &j.Spec.ReplicatedJobs[i]
		if status, found := statuses[spec.Name]; found && status.Succeeded >= spec.Replicas {
			continue
		}
		if canJobTriggerRestartJobSet(fp, spec.Name, budgetRemaining) {
			return true
		}
	}
	return false
}

// canJobTriggerRestartJobSet reports whether a failure in jobName can trigger RestartJobSet
// or RestartJobSetAndIgnoreMaxRestarts under fp.
func canJobTriggerRestartJobSet(fp *jobsetapi.FailurePolicy, jobName string, budgetRemaining bool) bool {
	for i := range fp.Rules {
		rule := &fp.Rules[i]
		if len(rule.TargetReplicatedJobs) > 0 && !slices.Contains(rule.TargetReplicatedJobs, jobName) {
			continue
		}
		switch rule.Action {
		case jobsetapi.RestartJobSetAndIgnoreMaxRestarts:
			return true
		case jobsetapi.RestartJobSet:
			if budgetRemaining {
				return true
			}
		}
		// An unconditional rule targeting jobName catches every failure, shadowing later rules and default RestartJobSet.
		if len(rule.OnJobFailureReasons) == 0 &&
			(len(rule.OnJobFailureMessagePatterns) == 0 || slices.Contains(rule.OnJobFailureMessagePatterns, ".*")) {
			return false
		}
	}
	return budgetRemaining
}

func (j *JobSet) CanDefaultManagedBy() bool {
	jobSpecManagedBy := j.Spec.ManagedBy
	return features.Enabled(features.MultiKueue) &&
		(jobSpecManagedBy == nil || *jobSpecManagedBy == jobsetapi.JobSetControllerName)
}

func (j *JobSet) ManagedBy() *string {
	return j.Spec.ManagedBy
}

func (j *JobSet) SetManagedBy(managedBy *string) {
	j.Spec.ManagedBy = managedBy
}

func PodsCountPerReplica(rj *jobsetapi.ReplicatedJob) int32 {
	spec := &rj.Template.Spec
	// parallelism is always set as it is otherwise defaulted by k8s to 1
	jobPodsCount := ptr.Deref(spec.Parallelism, 1)
	if comp := ptr.Deref(spec.Completions, jobPodsCount); comp < jobPodsCount {
		jobPodsCount = comp
	}
	return jobPodsCount
}

func podsCount(rj *jobsetapi.ReplicatedJob) int32 {
	// The JobSet's operator validates that this will not overflow.
	return rj.Replicas * PodsCountPerReplica(rj)
}

func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return jobframework.SetupWorkloadOwnerIndex(ctx, indexer, gvk)
}

func GetWorkloadNameForJobSet(jobSetName string, jobSetUID types.UID) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(jobSetName, jobSetUID, gvk)
}
