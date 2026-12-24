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

package scheduler

import (
	"fmt"
	"testing"

	batchv1 "k8s.io/api/batch/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestCoveredSliceKeyReuse(t *testing.T) {
	base := utiltestingapi.MakeWorkload("reused", "ns").Annotation(kueue.WorkloadSliceNameAnnotation, "slice")
	job := batchv1.SchemeGroupVersion.WithKind("Job")
	old := &workload.Info{Obj: base.Clone().ControllerReference(job, "first", "first").UID("old").Obj()}
	replacement := &workload.Info{Obj: base.Clone().ControllerReference(job, "second", "second").UID("replacement").Obj()}
	key := workload.Key(old.Obj)
	oldChain, _ := sliceChainOf(old)
	newChain, _ := sliceChainOf(replacement)

	tracker := newWorkloadSliceTracker()
	tracker.cover(key, old)
	snapshot := tracker.coveredSlicesOf(oldChain)
	tracker.cover(key, replacement)
	if got := tracker.coveredSlicesOf(oldChain); len(got) != 0 {
		t.Errorf("old chain contains %d covered slices after key reuse, want 0", len(got))
	}
	if got := tracker.coveredSlicesOf(newChain); len(got) != 1 || got[0] != replacement {
		t.Error("new chain should contain only the replacement")
	}
	if got, found := tracker.coveredSlice(key); !found || got != replacement {
		t.Error("lookup by workload key should return the replacement")
	}

	tracker.forget(key)
	if got := tracker.coveredSlicesOf(newChain); len(got) != 0 {
		t.Errorf("new chain contains %d covered slices after deletion, want 0", len(got))
	}
	if _, found := tracker.coveredSlice(key); found {
		t.Error("deleted workload key is still covered")
	}
	if len(snapshot) != 1 || snapshot[0] != old {
		t.Error("the snapshot taken before key reuse should still contain the original slice")
	}
}

func BenchmarkCoveredSlicesOf(b *testing.B) {
	for _, chains := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("chains=%d", chains), func(b *testing.B) {
			tracker := newWorkloadSliceTracker()
			var target sliceChainKey
			for i := range chains {
				name := fmt.Sprintf("job-%d", i)
				wl := utiltestingapi.MakeWorkload(name, "ns").
					Annotation(kueue.WorkloadSliceNameAnnotation, "slice").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), name, name).Obj()
				wi := &workload.Info{Obj: wl}
				tracker.cover(workload.Key(wl), wi)
				if i == 0 {
					target, _ = sliceChainOf(wi)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				if got := len(tracker.coveredSlicesOf(target)); got != 1 {
					b.Fatalf("got %d covered slices, want 1", got)
				}
			}
		})
	}
}
