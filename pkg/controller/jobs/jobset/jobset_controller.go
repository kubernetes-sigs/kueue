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
	"maps"
	stdslices "slices"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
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
	"sigs.k8s.io/kueue/pkg/util/equality"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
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
var _ jobframework.JobWithCustomEquivalenceOptions = (*JobSet)(nil)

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
			topologyRequest, err := podSetTopologyRequest(j.Spec.Scheduling, j.Spec.ReplicatedJobs, &replicatedJob, j.IsSuspended())
			if err != nil {
				return nil, err
			}
			podSets[index].TopologyRequest = topologyRequest
		}
	}
	return podSets, nil
}

func podSetTopologyRequest(
	scheduling *jobsetapi.JobSetScheduling,
	replicatedJobs []jobsetapi.ReplicatedJob,
	replicatedJob *jobsetapi.ReplicatedJob,
	suspended bool,
) (*kueue.PodSetTopologyRequest, error) {
	topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(
		&replicatedJob.Template.Spec.Template.ObjectMeta).PodIndexLabel(
		new(batchv1.JobCompletionIndexAnnotation)).SubGroup(
		new(jobsetapi.JobIndexKey),
		new(replicatedJob.Replicas)).Build()
	if err != nil {
		return nil, err
	}
	if topologyRequest != nil && topologyRequest.Required == nil && topologyRequest.Preferred == nil {
		if topologyRequest.Unconstrained == nil {
			if key := representableNativeTopology(scheduling, replicatedJobs, replicatedJob.Name); key != "" {
				topologyRequest.Required = new(key)
			}
		} else if suspended && *topologyRequest.Unconstrained {
			// A suspended pre-upgrade JobSet may retain unconstrained=true on its
			// template; derive Required so it cannot resume across domains.
			if key := representableNativeTopology(scheduling, replicatedJobs, replicatedJob.Name); key != "" {
				topologyRequest.Unconstrained = nil
				topologyRequest.Required = new(key)
			}
		}
	}
	return topologyRequest, nil
}

// PodSetTopologyRequest.Required is limited to 63 characters.
const maxRequiredTopologyKeyLength = 63

// Keep the pre-upgrade PodSet representation for native keys that the
// Workload API cannot store. The webhook validates new keys before admission.
func representableNativeTopology(scheduling *jobsetapi.JobSetScheduling, replicatedJobs []jobsetapi.ReplicatedJob, name string) string {
	key := nativeRequiredTopologyForReplicatedJob(scheduling, replicatedJobs, name)
	if len(key) > maxRequiredTopologyKeyLength {
		return ""
	}
	return key
}

func nativeRequiredTopologyForReplicatedJob(scheduling *jobsetapi.JobSetScheduling, replicatedJobs []jobsetapi.ReplicatedJob, name string) string {
	if scheduling == nil {
		return ""
	}
	if len(scheduling.ReplicatedJobs) == 0 {
		if scheduling.SchedulingConstraints != nil && len(scheduling.SchedulingConstraints.Topology) > 0 && len(replicatedJobs) == 1 && replicatedJobs[0].Name == name {
			return scheduling.SchedulingConstraints.Topology[0].Key
		}
		return ""
	}
	for i := range scheduling.ReplicatedJobs {
		rjSched := &scheduling.ReplicatedJobs[i]
		if len(rjSched.TargetReplicatedJobs) == 1 && rjSched.TargetReplicatedJobs[0] == name && rjSched.SchedulingConstraints != nil && len(rjSched.SchedulingConstraints.Topology) > 0 {
			return rjSched.SchedulingConstraints.Topology[0].Key
		}
	}
	return ""
}

// CustomEquivalenceOptions preserves a pre-upgrade reserved Workload whose
// legacy PodSet lacked a derived native TopologyRequest.Required, provided its
// TopologyAssignment already satisfies the native constraint and no other
// PodSet's TopologyRequest changed.
func (j *JobSet) CustomEquivalenceOptions(ctx context.Context, c client.Client, wl *kueue.Workload) ([]equality.ComparePodSetsOption, error) {
	if j.Spec.Scheduling == nil || !features.Enabled(features.TopologyAwareScheduling) || !workload.HasQuotaReservation(wl) || wl.Status.Admission == nil {
		return nil, nil
	}
	if len(wl.Spec.PodSets) != len(j.Spec.ReplicatedJobs) {
		return nil, nil
	}
	hasLegacyCompatible := false
	for i := range j.Spec.ReplicatedJobs {
		rj := &j.Spec.ReplicatedJobs[i]
		currentTR, err := podSetTopologyRequest(j.Spec.Scheduling, j.Spec.ReplicatedJobs, rj, j.IsSuspended())
		if err != nil {
			return nil, err
		}
		stored := &wl.Spec.PodSets[i]
		if apiequality.Semantic.DeepEqual(currentTR, stored.TopologyRequest) {
			continue
		}
		nativeKey := representableNativeTopology(j.Spec.Scheduling, j.Spec.ReplicatedJobs, rj.Name)
		// FromAssignment adds unconstrained=true to implicit TAS PodSets on admission.
		// Compare the rest of the request so genuine sibling changes still invalidate it.
		if workload.IsAdmitted(wl) && utiltas.IsUnconstrainedByDefault(stored.TopologyRequest) &&
			currentTR != nil && ptr.Deref(currentTR.Unconstrained, false) {
			if stdslices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(a kueue.PodSetAssignment) bool {
				return a.Name == stored.Name && a.TopologyAssignment != nil
			}) {
				currentTR.Unconstrained = nil
				if nativeKey != "" {
					currentTR.Required = new(nativeKey)
				}
			}
			if apiequality.Semantic.DeepEqual(currentTR, stored.TopologyRequest) {
				continue
			}
		}
		if nativeKey == "" || utiltas.HasTopologyConstraint(stored.TopologyRequest) || currentTR == nil || currentTR.Required == nil || *currentTR.Required != nativeKey {
			return nil, nil
		}
		if stored.TopologyRequest == nil {
			return nil, nil
		}
		expectedTR := stored.TopologyRequest.DeepCopy()
		expectedTR.Required = new(nativeKey)
		if !apiequality.Semantic.DeepEqual(expectedTR, currentTR) {
			return nil, nil
		}
		ok, err := assignmentSatisfiesTopology(ctx, c, wl.Status.Admission.PodSetAssignments, stored.Name, nativeKey)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		hasLegacyCompatible = true
	}
	if !hasLegacyCompatible {
		return nil, nil
	}
	return []equality.ComparePodSetsOption{equality.WithIgnoreTopologyRequest()}, nil
}

func assignmentSatisfiesTopology(ctx context.Context, c client.Client, assignments []kueue.PodSetAssignment, podSetName kueue.PodSetReference, requiredKey string) (bool, error) {
	for i := range assignments {
		if assignments[i].Name != podSetName {
			continue
		}
		ta := assignments[i].TopologyAssignment
		if ta == nil {
			return false, nil
		}
		levelIdx := stdslices.Index(ta.Levels, requiredKey)
		if levelIdx < 0 {
			// TAS can compact an assignment to just the hostname. Resolve each
			// assigned node and verify all share the same non-empty domain value.
			if c != nil && len(ta.Levels) == 1 && ta.Levels[0] == corev1.LabelHostname {
				var firstVal string
				for hostname := range utiltas.LowestLevelValues(ta) {
					if hostname == "" {
						return false, nil
					}
					var nodes corev1.NodeList
					if err := c.List(ctx, &nodes, client.MatchingLabels{corev1.LabelHostname: hostname}); err != nil {
						return false, err
					}
					if len(nodes.Items) != 1 {
						return false, nil
					}
					val := nodes.Items[0].Labels[requiredKey]
					if val == "" {
						return false, nil
					}
					if firstVal == "" {
						firstVal = val
					} else if val != firstVal {
						return false, nil
					}
				}
				return firstVal != "", nil
			}
			return false, nil
		}
		var firstPrefix []string
		for d := range utiltas.InternalSeqFrom(ta) {
			if len(d.Values) <= levelIdx || d.Values[levelIdx] == "" {
				return false, nil
			}
			prefix := d.Values[:levelIdx+1]
			if firstPrefix == nil {
				firstPrefix = stdslices.Clone(prefix)
			} else if !stdslices.Equal(firstPrefix, prefix) {
				return false, nil
			}
		}
		return firstPrefix != nil, nil
	}
	return false, nil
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
		if features.Enabled(features.TopologyAwareScheduling) {
			if nativeKey := representableNativeTopology(j.Spec.Scheduling, j.Spec.ReplicatedJobs, j.Spec.ReplicatedJobs[index].Name); nativeKey != "" {
				if template.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation] == "true" {
					delete(template.Annotations, kueue.PodSetUnconstrainedTopologyAnnotation)
				}
				if info.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation] == "true" {
					// Preserved pre-upgrade Workloads lacked derived TopologyRequest.Required, so
					// FromAssignment injected unconstrained=true. Replace it with the native required
					// topology so the webhook accepts the update and TAS ungating recognizes the Pods.
					info.Annotations = maps.Clone(info.Annotations)
					delete(info.Annotations, kueue.PodSetUnconstrainedTopologyAnnotation)
					if _, ok := template.Annotations[kueue.PodSetRequiredTopologyAnnotation]; !ok {
						info.Annotations[kueue.PodSetRequiredTopologyAnnotation] = nativeKey
					}
				}
			}
		}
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

func (j *JobSet) ReclaimablePods(ctx context.Context, _ client.Client) ([]kueue.ReclaimablePod, error) {
	if len(j.Status.ReplicatedJobsStatus) == 0 {
		return nil, nil
	}

	ret := make([]kueue.ReclaimablePod, 0, len(j.Spec.ReplicatedJobs))
	statuses := slices.ToRefMap(j.Status.ReplicatedJobsStatus, func(js *jobsetapi.ReplicatedJobStatus) string { return js.Name })

	for i := range j.Spec.ReplicatedJobs {
		spec := &j.Spec.ReplicatedJobs[i]
		if status, found := statuses[spec.Name]; found && status.Succeeded > 0 && status.Succeeded <= spec.Replicas {
			ret = append(ret, kueue.ReclaimablePod{
				Name:  kueue.NewPodSetReference(spec.Name),
				Count: status.Succeeded * PodsCountPerReplica(spec),
			})
		}
	}
	return ret, nil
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
