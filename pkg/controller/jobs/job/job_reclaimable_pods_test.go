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
	"testing"

	"github.com/google/go-cmp/cmp"
	batchv1 "k8s.io/api/batch/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	utiltestingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestReclaimablePodsForWorkload(t *testing.T) {
	baseJob := utiltestingjob.MakeJob("job", "ns").Parallelism(6).Completions(9).
		SetAnnotation(JobMinParallelismAnnotation, "3")
	baseWorkload := utiltestingapi.MakeWorkload("wl", "ns").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 9).SetMinimumCount(3).Obj())
	cases := map[string]struct {
		job      *batchv1.Job
		workload *kueue.Workload
		want     []kueue.ReclaimablePod
	}{
		"no terminal work holds the admitted quota": {
			job: baseJob.Clone().Obj(), workload: baseWorkload.Clone().Obj(),
		},
		"work queue jobs keep their existing calculation": {
			job: utiltestingjob.MakeJob("job", "ns").Parallelism(6).Succeeded(1).
				SetAnnotation(JobMinParallelismAnnotation, "3").Obj(),
			workload: baseWorkload.Clone().Obj(),
			want:     []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}},
		},
		"retryable failures do not release quota": {
			job: baseJob.Clone().Failed(4).Obj(), workload: baseWorkload.Clone().Obj(),
		},
		"completed work reduces the original request before the admitted concurrency": {
			job: baseJob.Clone().Succeeded(1).Obj(), workload: baseWorkload.Clone().Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}},
		},
		"remaining work below the admitted concurrency releases quota promptly": {
			job: baseJob.Clone().Succeeded(4).Obj(), workload: baseWorkload.Clone().Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 4}},
		},
		"a single admitted slot still uses the original request": {
			job: baseJob.Clone().Parallelism(1).Succeeded(8).
				SetAnnotation(JobMinParallelismAnnotation, "1").Obj(),
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 9).SetMinimumCount(1).Obj()).Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 8}},
		},
		"readmission with restored parallelism preserves the reclaimable count": {
			job: baseJob.Clone().Parallelism(9).Succeeded(4).Obj(), workload: baseWorkload.Clone().Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 4}},
		},
		"readmission with a different grant preserves the reclaimable count": {
			job: baseJob.Clone().Parallelism(5).Succeeded(4).Obj(), workload: baseWorkload.Clone().Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 4}},
		},
		"more completions than original slots still require full concurrency": {
			job: baseJob.Clone().Completions(20).Succeeded(10).Obj(), workload: baseWorkload.Clone().Obj(),
		},
		"more completions than original slots eventually release quota": {
			job: baseJob.Clone().Completions(20).Succeeded(15).Obj(), workload: baseWorkload.Clone().Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 4}},
		},
		"indexed completed work uses the original request": {
			job:      baseJob.Clone().Indexed(true).Succeeded(4).CompletedIndexes("0-3").Obj(),
			workload: baseWorkload.Clone().Obj(),
			want:     []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 4}},
		},
		"ordinary jobs keep their existing calculation": {
			job: utiltestingjob.MakeJob("job", "ns").Parallelism(10).Completions(5).Succeeded(1).Obj(),
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj()).Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}},
		},
		"synchronized completions keep their existing calculation": {
			job: baseJob.Clone().Indexed(true).Completions(6).Succeeded(1).CompletedIndexes("0").
				SetAnnotation(JobCompletionsEqualParallelismAnnotation, "true").Obj(),
			workload: baseWorkload.Clone().Obj(),
			want:     []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}},
		},
		"elastic jobs keep their existing calculation": {
			// The webhook rejects combining elastic Jobs with partial admission.
			job: utiltestingjob.MakeJob("job", "ns").Parallelism(6).Completions(9).Succeeded(4).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 9).Obj()).Obj(),
			want: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := (*Job)(tc.job).ReclaimablePodsForWorkload(t.Context(), nil, tc.workload)
			if err != nil {
				t.Fatalf("ReclaimablePodsForWorkload() returned error: %v", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ReclaimablePodsForWorkload() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
