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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"
	jobsetutil "sigs.k8s.io/jobset/pkg/util/testing"

	"sigs.k8s.io/kueue/pkg/controller/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
)

// JobSetWrapper wraps a JobSet.
type JobSetWrapper struct{ jobsetapi.JobSet }

// TestPodSpec is the default pod spec used for testing.
var TestPodSpec = corev1.PodSpec{
	RestartPolicy: corev1.RestartPolicyNever,
	Containers: []corev1.Container{
		{
			Name:  "test-container",
			Image: "busybox:latest",
		},
	},
}

type ReplicatedJobRequirements struct {
	Name            string
	Replicas        int32
	Parallelism     int32
	Completions     int32
	BackoffLimit    *int32
	Labels          map[string]string
	Annotations     map[string]string
	PodAnnotations  map[string]string
	PodLabels       map[string]string
	NodeSelector    map[string]string
	SchedulingGates []corev1.PodSchedulingGate
	Image           string
	Args            []string
	SuccessPolicy   *batchv1.SuccessPolicy
}

// MakeJobSet creates a wrapper for a suspended JobSet
func MakeJobSet(name, ns string) *JobSetWrapper {
	jobSetWrapper := *jobsetutil.MakeJobSet(name, ns)
	return &JobSetWrapper{*jobSetWrapper.Suspend(true).Obj()}
}

// Obj returns the inner JobSet.
func (j *JobSetWrapper) Obj() *jobsetapi.JobSet {
	return &j.JobSet
}

// Clone returns a DeepCopy of j.
func (j *JobSetWrapper) Clone() *JobSetWrapper {
	return &JobSetWrapper{JobSet: *j.DeepCopy()}
}

// ReplicatedJobs sets a new set of ReplicatedJobs in the inner JobSet.
func (j *JobSetWrapper) ReplicatedJobs(replicatedJobs ...ReplicatedJobRequirements) *JobSetWrapper {
	j.Spec.ReplicatedJobs = make([]jobsetapi.ReplicatedJob, len(replicatedJobs))
	for index, req := range replicatedJobs {
		jt := jobsetutil.MakeJobTemplate("", "").PodSpec(TestPodSpec).Obj()
		jt.Labels = req.Labels
		jt.Annotations = req.Annotations
		jt.Spec.Parallelism = new(req.Parallelism)
		jt.Spec.Completions = new(req.Completions)
		jt.Spec.Template.Annotations = req.PodAnnotations
		jt.Spec.Template.Labels = req.PodLabels
		jt.Spec.Template.Spec.NodeSelector = req.NodeSelector
		jt.Spec.Template.Spec.SchedulingGates = req.SchedulingGates
		jt.Spec.SuccessPolicy = req.SuccessPolicy
		if jt.Spec.SuccessPolicy != nil {
			jt.Spec.CompletionMode = new(batchv1.IndexedCompletion)
		}
		if req.BackoffLimit != nil {
			jt.Spec.BackoffLimit = req.BackoffLimit
		} else if len(req.Image) > 0 {
			jt.Spec.BackoffLimit = new(int32(0))
		}
		if len(req.Image) > 0 {
			spec := &jt.Spec.Template.Spec
			spec.RestartPolicy = corev1.RestartPolicyNever
			spec.TerminationGracePeriodSeconds = new(int64(0))
			spec.Containers = []corev1.Container{
				{
					Name:  "c",
					Image: req.Image,
					Args:  req.Args,
				},
			}
		}
		j.Spec.ReplicatedJobs[index] = jobsetutil.MakeReplicatedJob(req.Name).Job(jt).Replicas(req.Replicas).Obj()
	}
	return j
}

func (j *JobSetWrapper) UID(uid string) *JobSetWrapper {
	j.ObjectMeta.UID = types.UID(uid)
	return j
}

// Suspend updates the suspend status of the JobSet.
func (j *JobSetWrapper) Suspend(s bool) *JobSetWrapper {
	j.Spec.Suspend = new(s)
	return j
}

// Scheduling sets the scheduling configuration on the JobSet.
func (j *JobSetWrapper) Scheduling(s *jobsetapi.JobSetScheduling) *JobSetWrapper {
	j.Spec.Scheduling = s
	return j
}

// Label sets a label to the JobSet.
func (j *JobSetWrapper) Label(k, v string) *JobSetWrapper {
	if j.Labels == nil {
		j.Labels = make(map[string]string)
	}
	j.Labels[k] = v
	return j
}

// Annotation sets an annotation to the JobSet.
func (j *JobSetWrapper) Annotation(k, v string) *JobSetWrapper {
	if j.ObjectMeta.Annotations == nil {
		j.ObjectMeta.Annotations = make(map[string]string, 1)
	}
	j.ObjectMeta.Annotations[k] = v
	return j
}

// Annotations sets annotations to the JobSet.
func (j *JobSetWrapper) Annotations(annotations map[string]string) *JobSetWrapper {
	j.ObjectMeta.Annotations = annotations
	return j
}

func (j *JobSetWrapper) SetTypeMeta() *JobSetWrapper {
	j.APIVersion = jobsetapi.SchemeGroupVersion.String()
	j.Kind = "JobSet"
	return j
}

// Queue updates the queue name of the JobSet.
func (j *JobSetWrapper) Queue(queue string) *JobSetWrapper {
	return j.Label(constants.QueueLabel, queue)
}

// PrebuiltWorkloadLabel updates PrebuiltWorkloadLabel of the JobSet.
func (j *JobSetWrapper) PrebuiltWorkloadLabel(prebuiltWorkload string) *JobSetWrapper {
	return j.Label(constants.PrebuiltWorkloadLabel, prebuiltWorkload)
}

// PrebuiltWorkloadAnnotation updates PrebuiltWorkloadAnnotation of the JobSet.
func (j *JobSetWrapper) PrebuiltWorkloadAnnotation(prebuiltWorkload string) *JobSetWrapper {
	return j.Annotation(constants.PrebuiltWorkloadAnnotation, prebuiltWorkload)
}

// Request adds a resource request to the first container of the target replicatedJob.
func (j *JobSetWrapper) Request(replicatedJobName string, r corev1.ResourceName, v string) *JobSetWrapper {
	for i, replicatedJob := range j.Spec.ReplicatedJobs {
		if replicatedJob.Name == replicatedJobName {
			if j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers[0].Resources.Requests == nil {
				j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers[0].Resources.Requests = map[corev1.ResourceName]resource.Quantity{}
			}
			j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers[0].Resources.Requests[r] = resource.MustParse(v)
		}
	}
	return j
}

// Limit adds a resource limit to the first container of the target replicatedJob.
func (j *JobSetWrapper) Limit(replicatedJobName string, r corev1.ResourceName, v string) *JobSetWrapper {
	for i, replicatedJob := range j.Spec.ReplicatedJobs {
		if replicatedJob.Name == replicatedJobName {
			if j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers[0].Resources.Limits == nil {
				j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers[0].Resources.Limits = map[corev1.ResourceName]resource.Quantity{}
			}
			j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers[0].Resources.Limits[r] = resource.MustParse(v)
		}
	}
	return j
}

// RequestAndLimit adds a resource request and limit to the first container of the target replicatedJob.
func (j *JobSetWrapper) RequestAndLimit(replicatedJobName string, r corev1.ResourceName, v string) *JobSetWrapper {
	return j.Request(replicatedJobName, r, v).Limit(replicatedJobName, r, v)
}

// PriorityClass updates JobSet priorityclass.
func (j *JobSetWrapper) PriorityClass(pc string) *JobSetWrapper {
	for i := range j.Spec.ReplicatedJobs {
		j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.PriorityClassName = pc
	}
	return j
}

// WorkloadPriorityClass updates JobSet workloadpriorityclass.
func (j *JobSetWrapper) WorkloadPriorityClass(wpc string) *JobSetWrapper {
	if j.Labels == nil {
		j.Labels = make(map[string]string)
	}
	j.Labels[constants.WorkloadPriorityClassLabel] = wpc
	return j
}

// JobsStatus updates JobSet status.
func (j *JobSetWrapper) JobsStatus(statuses ...jobsetapi.ReplicatedJobStatus) *JobSetWrapper {
	j.Status.ReplicatedJobsStatus = statuses
	return j
}

// Condition adds a condition
func (j *JobSetWrapper) Condition(c metav1.Condition) *JobSetWrapper {
	apimeta.SetStatusCondition(&j.Status.Conditions, c)
	return j
}

// ManagedBy adds a managedby.
func (j *JobSetWrapper) ManagedBy(c string) *JobSetWrapper {
	j.Spec.ManagedBy = &c
	return j
}

// TerminationGracePeriod sets the termination grace period for all replicated jobs.
func (j *JobSetWrapper) TerminationGracePeriod(seconds int64) *JobSetWrapper {
	for i := range j.Spec.ReplicatedJobs {
		j.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.TerminationGracePeriodSeconds = &seconds
	}
	return j
}

// BackoffLimit sets the backoffLimit for all replicated jobs.
func (j *JobSetWrapper) BackoffLimit(limit int32) *JobSetWrapper {
	for i := range j.Spec.ReplicatedJobs {
		j.Spec.ReplicatedJobs[i].Template.Spec.BackoffLimit = new(limit)
	}
	return j
}

// OwnerReference adds a ownerReference to the default container.
func (j *JobSetWrapper) OwnerReference(ownerName string, ownerGVK schema.GroupVersionKind) *JobSetWrapper {
	utiltesting.AppendOwnerReference(j, ownerGVK, ownerName, ownerName, new(true), new(true))
	return j
}
