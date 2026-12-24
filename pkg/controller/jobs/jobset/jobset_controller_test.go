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
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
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
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjobset "sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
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
	job1Done := jobset.ReplicatedJobStatus{Name: "replicated-job-1", Succeeded: 1}
	job1Reclaim := []kueue.ReclaimablePod{{Name: "replicated-job-1", Count: 2}}
	partialWithPolicy := func(fp jobset.FailurePolicy, restarts int32) *testingjobset.JobSetWrapper {
		w := baseWrapper.Clone().JobsStatus(job1Done)
		w.Spec.FailurePolicy = &fp
		w.Status.Restarts = restarts
		w.Status.RestartsCountTowardsMax = restarts
		return w
	}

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
		"RestartJobSet with remaining budget blocks partial reclaim": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 2}, 0).Obj(),
			want:   nil,
		},
		"RestartJobSet with exhausted budget reclaims": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 2}, 2).Obj(),
			want:   job1Reclaim,
		},
		"ignored restart increments Restarts without exhausting RestartsCountTowardsMax": {
			jobSet: func() *jobset.JobSet {
				js := partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 1}, 0).Obj()
				js.Status.Restarts = 1
				js.Status.RestartsCountTowardsMax = 0
				return js
			}(),
			want: nil,
		},
		"JobRestartsCountTowardsMax exhausting MaxRestarts reclaims": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 2}, 1).JobsStatus(
				job1Done,
				jobset.ReplicatedJobStatus{
					Name:                       "replicated-job-2",
					JobRestartsCountTowardsMax: []int32{1, 0},
				},
			).Obj(),
			want: job1Reclaim,
		},
		"RestartingJobSet condition blocks stale partial reclaim at MaxRestarts": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 1}, 1).Condition(metav1.Condition{
				Type:   string(jobset.JobSetRestarting),
				Status: metav1.ConditionTrue,
			}).Obj(),
			want: nil,
		},
		"RestartJobSetAndIgnoreMaxRestarts blocks partial reclaim": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				Rules: []jobset.FailurePolicyRule{{Action: jobset.RestartJobSetAndIgnoreMaxRestarts}},
			}, 0).Obj(),
			want: nil,
		},
		"unconditional FailJobSet rule reclaims despite MaxRestarts>0": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules:       []jobset.FailurePolicyRule{{Action: jobset.FailJobSet}},
			}, 0).Obj(),
			want: job1Reclaim,
		},
		"FailJobSet rule with catch-all message pattern reclaims despite MaxRestarts>0": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules: []jobset.FailurePolicyRule{{
					Action:                      jobset.FailJobSet,
					OnJobFailureMessagePatterns: []string{".*"},
				}},
			}, 0).Obj(),
			want: job1Reclaim,
		},
		"unconditional RestartJob rule reclaims despite MaxRestarts>0": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules:       []jobset.FailurePolicyRule{{Action: jobset.RestartJob}},
			}, 0).Obj(),
			want: job1Reclaim,
		},
		"TargetReplicatedJobs FailJobSet on incomplete job reclaims completed stage": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules: []jobset.FailurePolicyRule{{
					Action:               jobset.FailJobSet,
					TargetReplicatedJobs: []string{"replicated-job-2"},
				}},
			}, 0).Obj(),
			want: job1Reclaim,
		},
		"TargetReplicatedJobs RestartJob on incomplete job reclaims completed stage": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules: []jobset.FailurePolicyRule{{
					Action:               jobset.RestartJob,
					TargetReplicatedJobs: []string{"replicated-job-2"},
				}},
			}, 0).Obj(),
			want: job1Reclaim,
		},
		"TargetReplicatedJobs FailJobSet only on completed job blocks when incomplete job can RestartJobSet": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules: []jobset.FailurePolicyRule{{
					Action:               jobset.FailJobSet,
					TargetReplicatedJobs: []string{"replicated-job-1"},
				}},
			}, 0).Obj(),
			want: nil,
		},
		"conditional FailJobSet rule falls back to RestartJobSet": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{
				MaxRestarts: 2,
				Rules: []jobset.FailurePolicyRule{{
					Action:              jobset.FailJobSet,
					OnJobFailureReasons: []string{batchv1.JobReasonPodFailurePolicy},
				}},
			}, 0).Obj(),
			want: nil,
		},
		"RestartJobSet with remaining budget reclaims once all jobs succeed": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 2}, 0).JobsStatus(
				job1Done,
				jobset.ReplicatedJobStatus{Name: "replicated-job-2", Succeeded: 2},
			).Obj(),
			want: []kueue.ReclaimablePod{
				{Name: "replicated-job-1", Count: 2},
				{Name: "replicated-job-2", Count: 6},
			},
		},
		"RestartJobSet with remaining budget reclaims once completed": {
			jobSet: partialWithPolicy(jobset.FailurePolicy{MaxRestarts: 2}, 0).Condition(metav1.Condition{
				Type:   string(jobset.JobSetCompleted),
				Status: metav1.ConditionTrue,
			}).Obj(),
			want: job1Reclaim,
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
