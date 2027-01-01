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
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	jobset "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconsts "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjobset "sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

func TestPodsReady(t *testing.T) {
	testcases := map[string]struct {
		jobSet jobset.JobSet
		want   bool
	}{
		"all jobs are ready": {
			jobSet: *testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    2,
					Parallelism: 1,
					Completions: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-2",
					Replicas:    3,
					Parallelism: 1,
					Completions: 1,
				},
			).JobsStatus(
				jobset.ReplicatedJobStatus{
					Name:      "replicated-job-1",
					Ready:     1,
					Succeeded: 1,
				},
				jobset.ReplicatedJobStatus{
					Name:      "replicated-job-2",
					Ready:     3,
					Succeeded: 0,
				},
			).Obj(),
			want: true,
		},
		"not all jobs are ready": {
			jobSet: *testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    2,
					Parallelism: 1,
					Completions: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-2",
					Replicas:    3,
					Parallelism: 1,
					Completions: 1,
				},
			).JobsStatus(
				jobset.ReplicatedJobStatus{
					Name:      "replicated-job-1",
					Ready:     1,
					Succeeded: 0,
				},
				jobset.ReplicatedJobStatus{
					Name:      "replicated-job-2",
					Ready:     1,
					Succeeded: 2,
				},
			).Obj(),
			want: false,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			jobSet := (JobSet)(tc.jobSet)
			ctx, _ := utiltesting.ContextWithLog(t)
			got := jobSet.PodsReady(ctx, nil)
			if tc.want != got {
				t.Errorf("Unexpected response (want: %v, got: %v)", tc.want, got)
			}
		})
	}
}

func TestReclaimablePods(t *testing.T) {
	baseWrapper := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{
			Name:        "replicated-job-1",
			Replicas:    1,
			Parallelism: 2,
			Completions: 2,
		},
		testingjobset.ReplicatedJobRequirements{
			Name:        "replicated-job-2",
			Replicas:    2,
			Parallelism: 3,
			Completions: 6,
		},
	)

	testcases := map[string]struct {
		jobSet *jobset.JobSet
		want   []kueue.ReclaimablePod
	}{
		"no status": {
			jobSet: baseWrapper.DeepCopy(),
			want:   nil,
		},
		"empty jobs status": {
			jobSet: baseWrapper.Clone().JobsStatus().Obj(),
			want:   nil,
		},
		"single job done": {
			jobSet: baseWrapper.Clone().JobsStatus(jobset.ReplicatedJobStatus{
				Name:      "replicated-job-1",
				Succeeded: 1,
			}).Obj(),
			want: []kueue.ReclaimablePod{{
				Name:  "replicated-job-1",
				Count: 2,
			}},
		},
		"single job partial done": {
			jobSet: baseWrapper.Clone().JobsStatus(jobset.ReplicatedJobStatus{
				Name:      "replicated-job-2",
				Succeeded: 1,
			}).Obj(),
			want: []kueue.ReclaimablePod{{
				Name:  "replicated-job-2",
				Count: 3,
			}},
		},
		"all done": {
			jobSet: baseWrapper.Clone().JobsStatus(
				jobset.ReplicatedJobStatus{
					Name:      "replicated-job-1",
					Succeeded: 1,
				},
				jobset.ReplicatedJobStatus{
					Name:      "replicated-job-2",
					Succeeded: 2,
				},
			).Obj(),
			want: []kueue.ReclaimablePod{
				{
					Name:  "replicated-job-1",
					Count: 2,
				},
				{
					Name:  "replicated-job-2",
					Count: 6,
				},
			},
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			jobSet := (*JobSet)(tc.jobSet)
			got, err := jobSet.ReclaimablePods(ctx, nil)
			if err != nil {
				t.Fatalf("Unexpected error: %s", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected Reclaimable pods (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPodSets(t *testing.T) {
	jobSetTemplate := testingjobset.MakeJobSet("jobset", "ns")

	testCases := map[string]struct {
		jobSet       *JobSet
		wantPodSets  func(jobSet *JobSet) []kueue.PodSet
		featureGates map[featuregate.Feature]bool
	}{
		"no annotations": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "job1", Replicas: 2, Parallelism: 1, Completions: 1},
					testingjobset.ReplicatedJobRequirements{Name: "job2", Replicas: 3, Parallelism: 2, Completions: 3},
				).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 2).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[1].Name), 6).
						PodSpec(*jobSet.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with required topology annotation": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{
						Name:        "job1",
						Replicas:    2,
						Parallelism: 1,
						Completions: 1,
						PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
						},
					},
					testingjobset.ReplicatedJobRequirements{Name: "job2", Replicas: 3, Parallelism: 2, Completions: 3},
				).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 2).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						Annotations(map[string]string{kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block"}).
						RequiredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(2))).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[1].Name), 6).
						PodSpec(*jobSet.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.DeepCopy()).
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(3))).
						Obj(),
				}
			},
		},
		"with preferred topology annotation": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "job1", Replicas: 2, Parallelism: 1, Completions: 1},
					testingjobset.ReplicatedJobRequirements{
						Name:        "job2",
						Replicas:    3,
						Parallelism: 2,
						Completions: 3,
						PodAnnotations: map[string]string{
							kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
						},
					},
				).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 2).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(2))).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[1].Name), 6).
						PodSpec(*jobSet.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.DeepCopy()).
						Annotations(map[string]string{kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block"}).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(3))).
						Obj(),
				}
			},
		},
		"without required and preferred topology annotation if TAS is disabled": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "job1", Replicas: 2, Parallelism: 1, Completions: 1},
					testingjobset.ReplicatedJobRequirements{
						Name:        "job2",
						Replicas:    2,
						Parallelism: 1,
						Completions: 1,
						PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
						},
					},
					testingjobset.ReplicatedJobRequirements{
						Name:        "job3",
						Replicas:    3,
						Parallelism: 2,
						Completions: 3,
						PodAnnotations: map[string]string{
							kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
						},
					},
				).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 2).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[1].Name), 2).
						PodSpec(*jobSet.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.DeepCopy()).
						Annotations(map[string]string{kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block"}).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[2].Name), 6).
						PodSpec(*jobSet.Spec.ReplicatedJobs[2].Template.Spec.Template.Spec.DeepCopy()).
						Annotations(map[string]string{kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block"}).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with top-level native scheduling topology on single replicatedJob": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 4).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						RequiredTopologyRequest("topology.kubernetes.io/rack").
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(2))).
						Obj(),
				}
			},
		},
		"with per-replicatedJob native scheduling topology on single target": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 1, Completions: 1},
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 1).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(1))).
						Obj(),
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[1].Name), 4).
						PodSpec(*jobSet.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.DeepCopy()).
						RequiredTopologyRequest("topology.kubernetes.io/rack").
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						SubGroupIndexLabel(new(jobset.JobIndexKey)).
						SubGroupCount(new(int32(2))).
						Obj(),
				}
			},
		},
		"without native scheduling topology if TAS is disabled": {
			jobSet: (*JobSet)(jobSetTemplate.Clone().
				ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).
				Obj()),
			wantPodSets: func(jobSet *JobSet) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.NewPodSetReference(jobSet.Spec.ReplicatedJobs[0].Name), 4).
						PodSpec(*jobSet.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			gotPodSets, err := tc.jobSet.PodSets(ctx, nil)
			if err != nil {
				t.Fatalf("unexpected error: %s", err)
			}
			if diff := cmp.Diff(tc.wantPodSets(tc.jobSet), gotPodSets); diff != "" {
				t.Errorf("pod sets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRunWithPodSetsInfoFailedNodeWithSucceededPods(t *testing.T) {
	keep := map[string]string{
		kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep,
	}
	replace := map[string]string{
		kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsReplace,
	}
	testCases := map[string]struct {
		gateDisabled       bool
		notTAS             bool
		maxRestarts        int32
		completions        int32
		templateAnnotation map[string]string
		wantAnnotations    map[string]string
	}{
		"sets Keep when the JobSet never restarts": {
			wantAnnotations: keep,
		},
		"does not set Keep when the JobSet can restart": {
			maxRestarts: 1,
		},
		"does not set Keep when completions exceed parallelism": {
			completions: 2,
		},
		"preserves Replace set by the user": {
			templateAnnotation: replace,
			wantAnnotations:    replace,
		},
		"preserves Keep set by the user when the JobSet can restart": {
			maxRestarts:        1,
			templateAnnotation: keep,
			wantAnnotations:    keep,
		},
		"does not set Keep when the feature gate is disabled": {
			gateDisabled: true,
		},
		"does not set Keep when the PodSet does not use TAS": {
			notTAS: true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASKeepNodeWithSucceededPods, !tc.gateDisabled)
			ctx, _ := utiltesting.ContextWithLog(t)
			js := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name: "job1", Replicas: 1, Parallelism: 1, Completions: max(tc.completions, 1),
					PodAnnotations: maps.Clone(tc.templateAnnotation),
				},
			).Obj()
			js.Spec.FailurePolicy = &jobset.FailurePolicy{MaxRestarts: tc.maxRestarts}
			kJobSet := (*JobSet)(js)
			podSets, err := kJobSet.PodSets(ctx, nil)
			if err != nil {
				t.Fatalf("PodSets() unexpected error: %v", err)
			}
			original := podset.FromPodSet(&podSets[0])
			runInfo := podset.PodSetInfo{Name: "job1"}
			if !tc.notTAS {
				runInfo.SchedulingGates = []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}}
			}

			// The second round covers an eviction followed by a re-admission.
			for range 2 {
				if err := kJobSet.RunWithPodSetsInfo(ctx, nil, []podset.PodSetInfo{runInfo}); err != nil {
					t.Fatalf("RunWithPodSetsInfo() unexpected error: %v", err)
				}
				template := &js.Spec.ReplicatedJobs[0].Template.Spec.Template
				if diff := cmp.Diff(tc.wantAnnotations, template.Annotations, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("unexpected annotations after start (-want,+got):\n%s", diff)
				}
				kJobSet.RestorePodSetsInfo(ctx, []podset.PodSetInfo{original})
				if diff := cmp.Diff(tc.templateAnnotation, template.Annotations, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("unexpected annotations after stop (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

func TestNeverRestarts(t *testing.T) {
	testCases := map[string]struct {
		failurePolicy *jobset.FailurePolicy
		want          bool
	}{
		"no failurePolicy": {
			want: true,
		},
		"maxRestarts 0": {
			failurePolicy: &jobset.FailurePolicy{},
			want:          true,
		},
		"maxRestarts 0 with restart actions that count toward maxRestarts": {
			failurePolicy: &jobset.FailurePolicy{
				Rules: []jobset.FailurePolicyRule{
					{Name: "restart-jobset", Action: jobset.RestartJobSet},
					{Name: "restart-job", Action: jobset.RestartJob},
				},
			},
			want: true,
		},
		"maxRestarts above 0": {
			failurePolicy: &jobset.FailurePolicy{MaxRestarts: 1},
			want:          false,
		},
		"maxRestarts 0 with RestartJobSetAndIgnoreMaxRestarts": {
			failurePolicy: &jobset.FailurePolicy{
				Rules: []jobset.FailurePolicyRule{
					{Name: "fail", Action: jobset.FailJobSet},
					{Name: "restart", Action: jobset.RestartJobSetAndIgnoreMaxRestarts},
				},
			},
			want: false,
		},
		"maxRestarts 0 with RestartJobAndIgnoreMaxRestarts": {
			failurePolicy: &jobset.FailurePolicy{
				Rules: []jobset.FailurePolicyRule{
					{Name: "restart", Action: jobset.RestartJobAndIgnoreMaxRestarts},
				},
			},
			want: false,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			js := testingjobset.MakeJobSet("jobset", "ns").Obj()
			js.Spec.FailurePolicy = tc.failurePolicy
			if got := (*JobSet)(js).neverRestarts(); got != tc.want {
				t.Errorf("neverRestarts() = %v, want %v", got, tc.want)
			}
		})
	}
}

var (
	jobCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(jobset.JobSet{}, "TypeMeta", "ObjectMeta"),
	}
	workloadCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(kueue.Workload{}, "TypeMeta"),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Name", "Labels", "ResourceVersion", "OwnerReferences", "Finalizers"),
		cmpopts.IgnoreFields(kueue.WorkloadSpec{}, "Priority"),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.PodSet{}, "Template"),
	}
)

func TestRestorePodSetsInfo(t *testing.T) {
	baseJobSet := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{Name: "job1", Replicas: 1, Parallelism: 1, Completions: 1},
		testingjobset.ReplicatedJobRequirements{Name: "job2", Replicas: 1, Parallelism: 1, Completions: 1},
	)

	testCases := map[string]struct {
		jobSet      *JobSet
		podSetsInfo []podset.PodSetInfo
		wantChanged bool
	}{
		"fewer podSetsInfo than replicated jobs is a no-op": {
			jobSet:      (*JobSet)(baseJobSet.Clone().Obj()),
			podSetsInfo: []podset.PodSetInfo{{}},
			wantChanged: false,
		},
		"more podSetsInfo than replicated jobs is a no-op": {
			jobSet:      (*JobSet)(baseJobSet.Clone().Obj()),
			podSetsInfo: []podset.PodSetInfo{{}, {}, {}},
			wantChanged: false,
		},
		"matching length restores pod sets": {
			jobSet: (*JobSet)(baseJobSet.Clone().Obj()),
			podSetsInfo: []podset.PodSetInfo{
				{NodeSelector: map[string]string{"restored": "true"}},
				{NodeSelector: map[string]string{"restored": "true"}},
			},
			wantChanged: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if gotChanged := tc.jobSet.RestorePodSetsInfo(t.Context(), tc.podSetsInfo); gotChanged != tc.wantChanged {
				t.Errorf("RestorePodSetsInfo() = %v, want %v", gotChanged, tc.wantChanged)
			}
		})
	}
}

func TestReconciler(t *testing.T) {
	baseWPCWrapper := utiltestingapi.MakeWorkloadPriorityClass("test-wpc").
		PriorityValue(100)
	basePCWrapper := utiltesting.MakePriorityClass("test-pc").
		PriorityValue(200)

	testNamespace := utiltesting.MakeNamespaceWrapper("ns").Label(corev1.LabelMetadataName, "ns").Obj()

	now := time.Now()

	cases := map[string]struct {
		reconcilerOptions []jobframework.Option
		job               *jobset.JobSet
		priorityClasses   []client.Object
		initObjects       []client.Object
		workloads         []kueue.Workload
		wantJob           *jobset.JobSet
		wantWorkloads     []kueue.Workload
		wantErr           error
	}{
		"workload is created with podsets and a ProvReq annotation": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-2",
					Replicas:    2,
					Completions: 2,
					Parallelism: 2,
				}).
				Annotations(map[string]string{
					controllerconsts.ProvReqAnnotationPrefix + "test-annotation": "test-val",
					"invalid-provreq-prefix/test-annotation-2":                   "test-val-2",
				}).
				Obj(),
			wantJob: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-2",
					Replicas:    2,
					Completions: 2,
					Parallelism: 2,
				}).
				Annotations(map[string]string{
					controllerconsts.ProvReqAnnotationPrefix + "test-annotation": "test-val",
					"invalid-provreq-prefix/test-annotation-2":                   "test-val-2",
				}).
				Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("jobset", "ns").
					Annotations(map[string]string{controllerconsts.ProvReqAnnotationPrefix + "test-annotation": "test-val"}).
					PodSets(
						*utiltestingapi.MakePodSet("replicated-job-1", 1).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
						*utiltestingapi.MakePodSet("replicated-job-2", 4).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(2))).
							Obj(),
					).
					Obj(),
			},
		},
		"workload is created with podsets and workloadPriorityClass": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
			).WorkloadPriorityClass("test-wpc").Obj(),
			priorityClasses: []client.Object{
				baseWPCWrapper.Obj(),
			},
			wantJob: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
			).WorkloadPriorityClass("test-wpc").Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("jobset", "ns").
					WorkloadPriorityClassRef("test-wpc").
					Priority(100).
					PodSets(
						*utiltestingapi.MakePodSet("replicated-job-1", 1).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
					).
					Obj(),
			},
		},
		"workload is created with podsets and PriorityClass": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
			).PriorityClass("test-pc").Obj(),
			priorityClasses: []client.Object{
				basePCWrapper.Obj(),
			},
			wantJob: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
			).PriorityClass("test-pc").Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("jobset", "ns").
					PodPriorityClassRef("test-pc").
					Priority(200).
					PodSets(
						*utiltestingapi.MakePodSet("replicated-job-1", 1).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
					).
					Obj(),
			},
		},
		"job is started with PodSet info matched by name when admission order differs from spec": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name: "leader", Replicas: 1, Completions: 1, Parallelism: 1,
					PodAnnotations: map[string]string{
						kueue.PodSetGroupName:                  "g",
						kueue.PodSetRequiredTopologyAnnotation: "cloud.provider.com/topology-block",
					},
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "other", Replicas: 1, Completions: 1, Parallelism: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "worker", Replicas: 1, Completions: 2, Parallelism: 2,
					PodAnnotations: map[string]string{
						kueue.PodSetGroupName:                  "g",
						kueue.PodSetRequiredTopologyAnnotation: "cloud.provider.com/topology-block",
					},
				},
			).Obj(),
			initObjects: []client.Object{
				utiltestingapi.MakeResourceFlavor("flavor-a").NodeLabel("pool", "a").Obj(),
				utiltestingapi.MakeResourceFlavor("flavor-b").NodeLabel("pool", "b").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("other", 1).PodSpec(testingjobset.TestPodSpec).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("worker", 2).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
					).
					// The scheduler admits the members of PodSet group g together.
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment("leader").Flavor(corev1.ResourceCPU, "flavor-a").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.provider.com/topology-block"}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").Flavor(corev1.ResourceCPU, "flavor-a").Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.provider.com/topology-block"}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 2).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("other").Flavor(corev1.ResourceCPU, "flavor-b").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
								Obj()).
							Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("other", 1).PodSpec(testingjobset.TestPodSpec).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("worker", 2).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment("leader").Flavor(corev1.ResourceCPU, "flavor-a").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.provider.com/topology-block"}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").Flavor(corev1.ResourceCPU, "flavor-a").Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.provider.com/topology-block"}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 2).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("other").Flavor(corev1.ResourceCPU, "flavor-b").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
								Obj()).
							Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantJob: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name: "leader", Replicas: 1, Completions: 1, Parallelism: 1,
					PodLabels: map[string]string{
						constants.PodSetLabel:       "leader",
						constants.LocalQueueLabel:   "lq",
						constants.ClusterQueueLabel: "cq",
					},
					PodAnnotations: map[string]string{
						kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep,
						kueue.PodSetGroupName:                             "g",
						kueue.PodSetRequiredTopologyAnnotation:            "cloud.provider.com/topology-block",
						kueue.WorkloadAnnotation:                          "wl",
						kueue.PodIndexOffsetAnnotation:                    "0",
					},
					NodeSelector:    map[string]string{"pool": "a"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "other", Replicas: 1, Completions: 1, Parallelism: 1,
					PodLabels: map[string]string{
						constants.PodSetLabel:       "other",
						constants.LocalQueueLabel:   "lq",
						constants.ClusterQueueLabel: "cq",
					},
					PodAnnotations: map[string]string{
						kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep,
						kueue.WorkloadAnnotation:                          "wl",
						kueue.PodSetUnconstrainedTopologyAnnotation:       "true",
					},
					NodeSelector:    map[string]string{"pool": "b"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "worker", Replicas: 1, Completions: 2, Parallelism: 2,
					PodLabels: map[string]string{
						constants.PodSetLabel:       "worker",
						constants.LocalQueueLabel:   "lq",
						constants.ClusterQueueLabel: "cq",
					},
					PodAnnotations: map[string]string{
						kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep,
						kueue.PodSetGroupName:                             "g",
						kueue.PodSetRequiredTopologyAnnotation:            "cloud.provider.com/topology-block",
						kueue.WorkloadAnnotation:                          "wl",
						kueue.PodIndexOffsetAnnotation:                    "0",
					},
					NodeSelector:    map[string]string{"pool": "a"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			).Suspend(false).Obj(),
		},
		"workload is finished when the admission has no assignment for a PodSet": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name: "leader", Replicas: 1, Completions: 1, Parallelism: 1,
					PodAnnotations: map[string]string{
						kueue.PodSetGroupName:                  "g",
						kueue.PodSetRequiredTopologyAnnotation: "cloud.provider.com/topology-block",
					},
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "other", Replicas: 1, Completions: 1, Parallelism: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "worker", Replicas: 1, Completions: 2, Parallelism: 2,
					PodAnnotations: map[string]string{
						kueue.PodSetGroupName:                  "g",
						kueue.PodSetRequiredTopologyAnnotation: "cloud.provider.com/topology-block",
					},
				},
			).Obj(),
			initObjects: []client.Object{
				utiltestingapi.MakeResourceFlavor("flavor-a").NodeLabel("pool", "a").Obj(),
				utiltestingapi.MakeResourceFlavor("flavor-b").NodeLabel("pool", "b").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("other", 1).PodSpec(testingjobset.TestPodSpec).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("worker", 2).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment("leader").Flavor(corev1.ResourceCPU, "flavor-a").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.provider.com/topology-block"}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("other").Flavor(corev1.ResourceCPU, "flavor-b").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
								Obj()).
							Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("other", 1).PodSpec(testingjobset.TestPodSpec).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
						*utiltestingapi.MakePodSet("worker", 2).PodSpec(testingjobset.TestPodSpec).
							RequiredTopologyRequest("cloud.provider.com/topology-block").PodSetGroup("g").
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).SubGroupCount(new(int32(1))).Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment("leader").Flavor(corev1.ResourceCPU, "flavor-a").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.provider.com/topology-block"}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("other").Flavor(corev1.ResourceCPU, "flavor-b").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
								Obj()).
							Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  jobframework.FailedToStartFinishedReason,
						Message: `invalid podset infos: admission has no assignment for PodSet "worker"`,
					}).
					Obj(),
			},
			wantJob: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name: "leader", Replicas: 1, Completions: 1, Parallelism: 1,
					PodAnnotations: map[string]string{
						kueue.PodSetGroupName:                  "g",
						kueue.PodSetRequiredTopologyAnnotation: "cloud.provider.com/topology-block",
					},
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "other", Replicas: 1, Completions: 1, Parallelism: 1,
				},
				testingjobset.ReplicatedJobRequirements{
					Name: "worker", Replicas: 1, Completions: 2, Parallelism: 2,
					PodAnnotations: map[string]string{
						kueue.PodSetGroupName:                  "g",
						kueue.PodSetRequiredTopologyAnnotation: "cloud.provider.com/topology-block",
					},
				},
			).Obj(),
		},
		"workload is created with podsets, workloadPriorityClass and PriorityClass": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
			).PriorityClass("test-pc").WorkloadPriorityClass("test-wpc").Obj(),
			priorityClasses: []client.Object{
				basePCWrapper.Obj(), baseWPCWrapper.Obj(),
			},
			wantJob: testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
				testingjobset.ReplicatedJobRequirements{
					Name:        "replicated-job-1",
					Replicas:    1,
					Completions: 1,
					Parallelism: 1,
				},
			).PriorityClass("test-pc").WorkloadPriorityClass("test-wpc").Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("jobset", "ns").
					WorkloadPriorityClassRef("test-wpc").
					Priority(100).
					PodSets(
						*utiltestingapi.MakePodSet("replicated-job-1", 1).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
					).
					Obj(),
			},
		},
		"preserves compatible pre-upgrade reserved legacy workload with native topology": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			workloads: []kueue.Workload{
				func() kueue.Workload {
					js := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
						testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
					).Obj()
					return *utiltestingapi.MakeWorkload("legacy-wl", "ns").
						Queue("lq").
						PodSets(
							*utiltestingapi.MakePodSet("worker", 4).
								PodSpec(*js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								SubGroupIndexLabel(new(jobset.JobIndexKey)).
								SubGroupCount(new(int32(2))).
								Obj(),
						).
						ReserveQuotaAt(
							utiltestingapi.MakeAdmission("cq").PodSets(
								kueue.PodSetAssignment{
									Name: "worker",
									TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
										Levels:  []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
										Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 4}},
									}),
								},
							).Obj(),
							time.Now(),
						).
						AdmissionCheck(kueue.AdmissionCheckState{Name: "ac", State: kueue.CheckStatePending}).
						Obj()
				}(),
			},
			wantJob: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("legacy-wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("worker", 4).
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(2))).
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").PodSets(
							kueue.PodSetAssignment{
								Name: "worker",
								TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels:  []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 4}},
								}),
							},
						).Obj(),
						time.Now(),
					).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac", State: kueue.CheckStatePending}).
					Obj(),
			},
		},
		"replaces incompatible pre-upgrade cross-rack reserved legacy workload": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			workloads: []kueue.Workload{
				func() kueue.Workload {
					js := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
						testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
					).Obj()
					return *utiltestingapi.MakeWorkload("legacy-wl", "ns").
						Queue("lq").
						PodSets(
							*utiltestingapi.MakePodSet("worker", 4).
								PodSpec(*js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								SubGroupIndexLabel(new(jobset.JobIndexKey)).
								SubGroupCount(new(int32(2))).
								Obj(),
						).
						ReserveQuotaAt(
							utiltestingapi.MakeAdmission("cq").PodSets(
								kueue.PodSetAssignment{
									Name: "worker",
									TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
										Levels: []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
										Domains: []utiltas.TopologyDomainAssignment{
											{Values: []string{"rack-1", "node-1"}, Count: 2},
											{Values: []string{"rack-2", "node-2"}, Count: 2},
										},
									}),
								},
							).Obj(),
							time.Now(),
						).
						AdmissionCheck(kueue.AdmissionCheckState{Name: "ac", State: kueue.CheckStatePending}).
						Obj()
				}(),
			},
			wantErr: jobframework.ErrNoMatchingWorkloads,
			wantJob: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			wantWorkloads: nil,
		},
		"updates unreserved legacy workload in-place with derived native topology": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("legacy-wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("worker", 4).
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(2))).
							Obj(),
					).
					Obj(),
			},
			wantJob: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("legacy-wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("worker", 4).
							RequiredTopologyRequest("topology.kubernetes.io/rack").
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(2))).
							Obj(),
					).
					Obj(),
			},
		},
		"replaces pre-upgrade reserved legacy workload when sibling podset topology changes": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "a", Replicas: 2, Completions: 1, Parallelism: 1},
					testingjobset.ReplicatedJobRequirements{
						Name: "b", Replicas: 1, Completions: 1, Parallelism: 1,
						PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
					},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"a"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}
				return js
			}(),
			workloads: []kueue.Workload{
				func() kueue.Workload {
					js := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
						testingjobset.ReplicatedJobRequirements{Name: "a", Replicas: 2, Completions: 1, Parallelism: 1},
						testingjobset.ReplicatedJobRequirements{Name: "b", Replicas: 1, Completions: 1, Parallelism: 1},
					).Obj()
					return *utiltestingapi.MakeWorkload("legacy-wl", "ns").
						Queue("lq").
						PodSets(
							*utiltestingapi.MakePodSet("a", 2).
								PodSpec(*js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								SubGroupIndexLabel(new(jobset.JobIndexKey)).
								SubGroupCount(new(int32(2))).
								Obj(),
							*utiltestingapi.MakePodSet("b", 1).
								PodSpec(*js.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.DeepCopy()).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								SubGroupIndexLabel(new(jobset.JobIndexKey)).
								SubGroupCount(new(int32(1))).
								Obj(),
						).
						ReserveQuotaAt(
							utiltestingapi.MakeAdmission("cq").PodSets(
								kueue.PodSetAssignment{
									Name: "a",
									TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
										Levels:  []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
										Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 2}},
									}),
								},
								kueue.PodSetAssignment{
									Name: "b",
									TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
										Levels:  []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
										Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 1}},
									}),
								},
							).Obj(),
							time.Now(),
						).
						AdmissionCheck(kueue.AdmissionCheckState{Name: "ac", State: kueue.CheckStatePending}).
						Obj()
				}(),
			},
			wantJob: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "a", Replicas: 2, Completions: 1, Parallelism: 1},
					testingjobset.ReplicatedJobRequirements{
						Name: "b", Replicas: 1, Completions: 1, Parallelism: 1,
						PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
					},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"a"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}
				return js
			}(),
			wantWorkloads: nil,
			wantErr:       jobframework.ErrNoMatchingWorkloads,
		},
		"admits preserved pre-upgrade reserved legacy workload with native required topology": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			job: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
				).Obj()
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			workloads: []kueue.Workload{
				func() kueue.Workload {
					js := testingjobset.MakeJobSet("jobset", "ns").ReplicatedJobs(
						testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2},
					).Obj()
					return *utiltestingapi.MakeWorkload("legacy-wl", "ns").
						Queue("lq").
						PodSets(
							*utiltestingapi.MakePodSet("worker", 4).
								PodSpec(*js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.DeepCopy()).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								SubGroupIndexLabel(new(jobset.JobIndexKey)).
								SubGroupCount(new(int32(2))).
								Obj(),
						).
						ReserveQuotaAt(
							utiltestingapi.MakeAdmission("cq").PodSets(
								kueue.PodSetAssignment{
									Name: "worker",
									TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
										Levels:  []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
										Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 4}},
									}),
								},
							).Obj(),
							time.Now(),
						).
						AdmissionCheck(kueue.AdmissionCheckState{Name: "ac", State: kueue.CheckStateReady}).
						AdmittedAt(true, time.Now()).
						Obj()
				}(),
			},
			wantJob: func() *jobset.JobSet {
				js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(false).ReplicatedJobs(
					testingjobset.ReplicatedJobRequirements{
						Name: "worker", Replicas: 2, Completions: 2, Parallelism: 2,
						PodAnnotations: map[string]string{
							kueue.WorkloadAnnotation:                          "legacy-wl",
							kueue.PodSetRequiredTopologyAnnotation:            "topology.kubernetes.io/rack",
							kueue.PodSetFailedNodeWithSucceededPodsAnnotation: "Keep",
						},
						PodLabels: map[string]string{
							constants.PodSetLabel:       "worker",
							constants.LocalQueueLabel:   "lq",
							constants.ClusterQueueLabel: "cq",
						},
					},
				).Obj()
				js.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}}
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}
				return js
			}(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("legacy-wl", "ns").
					Queue("lq").
					PodSets(
						*utiltestingapi.MakePodSet("worker", 4).
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
							SubGroupIndexLabel(new(jobset.JobIndexKey)).
							SubGroupCount(new(int32(2))).
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").PodSets(
							kueue.PodSetAssignment{
								Name: "worker",
								TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels:  []string{"topology.kubernetes.io/rack", corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 4}},
								}),
							},
						).Obj(),
						time.Now(),
					).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "ac", State: kueue.CheckStateReady}).
					AdmittedAt(true, time.Now()).
					Obj(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder(jobset.AddToScheme).WithInterceptorFuncs(
				interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})
			indexer := utiltesting.AsIndexer(clientBuilder)
			if err := SetupIndexes(ctx, indexer); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}
			objs := append(tc.priorityClasses, tc.job, testNamespace)
			objs = append(objs, tc.initObjects...)
			kClient := clientBuilder.WithObjects(objs...).WithStatusSubresource(&kueue.Workload{}).Build()
			for i := range tc.workloads {
				wl := tc.workloads[i].DeepCopy()
				if err := ctrl.SetControllerReference(tc.job, wl, kClient.Scheme()); err != nil {
					t.Fatalf("Could not setup owner reference in Workloads: %v", err)
				}
				if err := kClient.Create(ctx, wl); err != nil {
					t.Fatalf("Could not create workload: %v", err)
				}
			}
			recorder := &utiltesting.EventRecorder{}
			reconciler, err := NewReconciler(ctx, kClient, indexer, recorder, tc.reconcilerOptions...)
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			jobKey := client.ObjectKeyFromObject(tc.job)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: jobKey,
			})
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
			}

			var gotJobSet jobset.JobSet
			if err := kClient.Get(ctx, jobKey, &gotJobSet); err != nil {
				t.Fatalf("Could not get Job after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantJob, &gotJobSet, jobCmpOpts...); diff != "" {
				t.Errorf("Job after reconcile (-want,+got):\n%s", diff)
			}
			var gotWorkloads kueue.WorkloadList
			if err := kClient.List(ctx, &gotWorkloads); err != nil {
				t.Fatalf("Could not get Workloads after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items, workloadCmpOpts...); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestAssignmentSatisfiesTopology(t *testing.T) {
	const rackKey = "topology.kubernetes.io/rack"
	const zoneKey = "topology.kubernetes.io/zone"
	listErr := errors.New("transient node list error")
	cases := map[string]struct {
		assignment *utiltas.TopologyAssignment
		listErr    error
		want       bool
		wantErr    error
	}{
		"hostname resolves to a node with the required label": {
			assignment: &utiltas.TopologyAssignment{Levels: []string{corev1.LabelHostname}, Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"host"}, Count: 4}}},
			want:       true,
		},
		"multiple hostnames in the same rack": {
			assignment: &utiltas.TopologyAssignment{
				Levels: []string{corev1.LabelHostname},
				Domains: []utiltas.TopologyDomainAssignment{
					{Values: []string{"host"}, Count: 2},
					{Values: []string{"host-2"}, Count: 2},
				},
			},
			want: true,
		},
		"multiple hostnames across different racks": {
			assignment: &utiltas.TopologyAssignment{
				Levels: []string{corev1.LabelHostname},
				Domains: []utiltas.TopologyDomainAssignment{
					{Values: []string{"host"}, Count: 2},
					{Values: []string{"host-r2"}, Count: 2},
				},
			},
			want: false,
		},
		"unknown hostname": {
			assignment: &utiltas.TopologyAssignment{Levels: []string{corev1.LabelHostname}, Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"missing"}, Count: 4}}},
		},
		"node list error propagates": {
			assignment: &utiltas.TopologyAssignment{Levels: []string{corev1.LabelHostname}, Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"host"}, Count: 4}}},
			listErr:    listErr,
			wantErr:    listErr,
		},
		"single rack domain": {
			assignment: &utiltas.TopologyAssignment{
				Levels:  []string{rackKey, corev1.LabelHostname},
				Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"rack-1", "node-1"}, Count: 4}},
			},
			want: true,
		},
		"multiple racks": {
			assignment: &utiltas.TopologyAssignment{
				Levels: []string{rackKey, corev1.LabelHostname},
				Domains: []utiltas.TopologyDomainAssignment{
					{Values: []string{"rack-1", "node-1"}, Count: 2},
					{Values: []string{"rack-2", "node-2"}, Count: 2},
				},
			},
			want: false,
		},
		"zone only single domain does not prove rack compatibility": {
			assignment: &utiltas.TopologyAssignment{
				Levels:  []string{zoneKey},
				Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"zone-1"}, Count: 4}},
			},
			want: false,
		},
		"same rack name across different parent zones": {
			assignment: &utiltas.TopologyAssignment{
				Levels: []string{zoneKey, rackKey},
				Domains: []utiltas.TopologyDomainAssignment{
					{Values: []string{"zone-1", "rack-1"}, Count: 2},
					{Values: []string{"zone-2", "rack-1"}, Count: 2},
				},
			},
			want: false,
		},
		"nil assignment": {
			assignment: nil,
			want:       false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var assignments []kueue.PodSetAssignment
			if tc.assignment != nil {
				assignments = []kueue.PodSetAssignment{{
					Name:               "worker",
					TopologyAssignment: utiltas.V1Beta2From(tc.assignment),
				}}
			}
			ctx, _ := utiltesting.ContextWithLog(t)
			nodes := []client.Object{
				testingnode.MakeNode("node").Label(corev1.LabelHostname, "host").Label(rackKey, "r1").Obj(),
				testingnode.MakeNode("node-2").Label(corev1.LabelHostname, "host-2").Label(rackKey, "r1").Obj(),
				testingnode.MakeNode("node-r2").Label(corev1.LabelHostname, "host-r2").Label(rackKey, "r2").Obj(),
			}
			builder := utiltesting.NewClientBuilder().WithObjects(nodes...)
			if tc.listErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						return tc.listErr
					},
				})
			}
			cl := builder.Build()
			got, err := assignmentSatisfiesTopology(ctx, cl, assignments, "worker", rackKey)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("assignmentSatisfiesTopology() error mismatch (-want,+got):\n%s", diff)
			}
			if got != tc.want {
				t.Errorf("assignmentSatisfiesTopology() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLegacyJobSetImplicitSibling(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	const rack = "example.com/rack"
	js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{Name: "master", Replicas: 1, Completions: 1, Parallelism: 1},
		testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 1, Parallelism: 1},
	).Obj()
	j := fromObject(js)
	sets, err := j.PodSets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	js.Spec.Scheduling = &jobset.JobSetScheduling{ReplicatedJobs: []jobset.ReplicatedJobScheduling{
		{TargetReplicatedJobs: []string{"master"}},
		{
			TargetReplicatedJobs: []string{"worker"},
			SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
				Topology: []schedulingv1alpha3.TopologyConstraint{{Key: rack}},
			},
		},
	}}
	var assignments []kueue.PodSetAssignment
	var infos []podset.PodSetInfo
	for i := range sets {
		ps := &sets[i]
		assignment := kueue.PodSetAssignment{Name: ps.Name, TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
			Levels: []string{rack}, Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"r1"}, Count: ps.Count}},
		})}
		assignments = append(assignments, assignment)
		info, err := podset.FromAssignment(ctx, nil, &assignment, ps)
		if err != nil {
			t.Fatal(err)
		}
		infos = append(infos, info)
	}
	wl := utiltestingapi.MakeWorkload("legacy", "ns").Queue("lq").
		ControllerReference(j.GVK(), js.Name, string(js.UID)).PodSets(sets...).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(assignments...).Obj(), time.Now()).
		AdmittedAt(true, time.Now()).Obj()
	// A manually suspended legacy worker can retain the old injected annotation.
	worker := &js.Spec.ReplicatedJobs[1].Template.Spec.Template
	worker.Annotations = map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "true"}
	if ok, err := jobframework.EquivalentToWorkload(ctx, nil, j, wl); err != nil || !ok {
		t.Fatalf("suspended JobSet lost its legacy reservation: equivalent=%v, err=%v", ok, err)
	}
	if err := j.RunWithPodSetsInfo(ctx, nil, infos); err != nil {
		t.Fatal(err)
	}
	master := &js.Spec.ReplicatedJobs[0].Template.Spec.Template
	if master.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation] != "true" {
		t.Fatalf("missing implicit TAS marker: %v", master.Annotations)
	}
	if _, found := worker.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation]; found || worker.Annotations[kueue.PodSetRequiredTopologyAnnotation] != rack {
		t.Fatalf("unexpected worker topology annotations: %v", worker.Annotations)
	}
	if ok, err := jobframework.EquivalentToWorkload(ctx, nil, j, wl); err != nil || !ok {
		t.Fatalf("running JobSet lost its legacy reservation: equivalent=%v, err=%v", ok, err)
	}
	delete(master.Annotations, kueue.PodSetUnconstrainedTopologyAnnotation)
	master.Annotations[kueue.PodSetRequiredTopologyAnnotation] = "example.com/zone"
	if ok, err := jobframework.EquivalentToWorkload(ctx, nil, j, wl); err != nil || ok {
		t.Fatalf("changed sibling topology: equivalent=%v, err=%v", ok, err)
	}
}

func TestLegacyOversizedTopologyKey(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	j := fromObject(testingjobset.MakeJobSet("job", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Completions: 1, Parallelism: 1},
	).Obj())
	legacy, err := j.PodSets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	j.Spec.Scheduling = &jobset.JobSetScheduling{SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
		Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/this-is-a-valid-label-key-but-too-long-for-the-workload"}},
	}}
	old := fromObject((*jobset.JobSet)(j).DeepCopy())
	if errs := validateNativeSchedulingTopology(old, j); len(errs) != 0 {
		t.Fatal(errs)
	}
	wl := utiltestingapi.MakeWorkload("legacy", "ns").Queue("lq").
		ControllerReference(j.GVK(), j.Name, string(j.UID)).PodSets(legacy...).Obj()
	if ok, err := jobframework.EquivalentToWorkload(ctx, nil, j, wl); err != nil || !ok {
		t.Fatalf("pending legacy Workload: equivalent=%v, err=%v", ok, err)
	}
	if err := j.RunWithPodSetsInfo(ctx, nil, []podset.PodSetInfo{{Annotations: map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "true"}}}); err != nil {
		t.Fatal(err)
	}
	if errs := validateNativeSchedulingTopology(old, j); len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := j.Spec.ReplicatedJobs[0].Template.Spec.Template.Annotations[kueue.PodSetRequiredTopologyAnnotation]; got != "" {
		t.Fatalf("unexpected derived requirement %q", got)
	}
	j.Spec.Scheduling.SchedulingConstraints.Topology[0].Key += "x"
	if errs := validateNativeSchedulingTopology(old, j); len(errs) == 0 || errs[0].Type != field.ErrorTypeTooLong {
		t.Fatalf("expected changed key to be rejected, got %v", errs)
	}
}

func TestLegacySuspendedUnconstrainedCrossRackAndNodeListError(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	const rack = "example.com/rack"
	js := testingjobset.MakeJobSet("jobset", "ns").Queue("lq").Suspend(true).ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Completions: 1, Parallelism: 1},
	).Obj()
	j := fromObject(js)
	sets, err := j.PodSets(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	js.Spec.Scheduling = &jobset.JobSetScheduling{
		SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
			Topology: []schedulingv1alpha3.TopologyConstraint{{Key: rack}},
		},
	}

	// Cross-rack assignment on a suspended JobSet with unconstrained=true must not be treated as equivalent.
	crossRackAssignment := kueue.PodSetAssignment{
		Name: sets[0].Name,
		TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
			Levels: []string{rack, corev1.LabelHostname},
			Domains: []utiltas.TopologyDomainAssignment{
				{Values: []string{"r1", "node-1"}, Count: 1},
				{Values: []string{"r2", "node-2"}, Count: 1},
			},
		}),
	}
	crossRackWl := utiltestingapi.MakeWorkload("legacy-cross-rack", "ns").Queue("lq").
		ControllerReference(j.GVK(), js.Name, string(js.UID)).PodSets(sets...).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(crossRackAssignment).Obj(), time.Now()).
		AdmittedAt(true, time.Now()).Obj()
	js.Spec.ReplicatedJobs[0].Template.Spec.Template.Annotations = map[string]string{
		kueue.PodSetUnconstrainedTopologyAnnotation: "true",
	}
	if ok, err := jobframework.EquivalentToWorkload(ctx, nil, j, crossRackWl); err != nil || ok {
		t.Fatalf("suspended cross-rack JobSet with unconstrained=true should not be equivalent: equivalent=%v, err=%v", ok, err)
	}
	// Resuming with a replacement Workload that injects PodSetRequiredTopologyAnnotation must clear the stale unconstrained=true.
	if err := j.RunWithPodSetsInfo(ctx, nil, []podset.PodSetInfo{{Annotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: rack}}}); err != nil {
		t.Fatal(err)
	}
	annotations := js.Spec.ReplicatedJobs[0].Template.Spec.Template.Annotations
	if _, found := annotations[kueue.PodSetUnconstrainedTopologyAnnotation]; found || annotations[kueue.PodSetRequiredTopologyAnnotation] != rack {
		t.Fatalf("unexpected annotations after resuming with replacement workload: %v", annotations)
	}
	if errs := validateNativeSchedulingTopology(j, j); len(errs) != 0 {
		t.Fatalf("resumed jobset failed native topology validation: %v", errs)
	}

	// Transient Node List error during hostname-compacted assignment check must propagate the error.
	hostnameAssignment := kueue.PodSetAssignment{
		Name: sets[0].Name,
		TopologyAssignment: utiltas.V1Beta2From(&utiltas.TopologyAssignment{
			Levels:  []string{corev1.LabelHostname},
			Domains: []utiltas.TopologyDomainAssignment{{Values: []string{"node-1"}, Count: 2}},
		}),
	}
	hostnameWl := utiltestingapi.MakeWorkload("legacy-hostname", "ns").Queue("lq").
		ControllerReference(j.GVK(), js.Name, string(js.UID)).PodSets(sets...).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(hostnameAssignment).Obj(), time.Now()).
		AdmittedAt(true, time.Now()).Obj()
	listErr := errors.New("transient node list failure")
	errClient := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return listErr
		},
	}).Build()
	if ok, err := jobframework.EquivalentToWorkload(ctx, errClient, j, hostnameWl); !errors.Is(err, listErr) || ok {
		t.Fatalf("expected transient list error to propagate, got equivalent=%v, err=%v", ok, err)
	}
}
