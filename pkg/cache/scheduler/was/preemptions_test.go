//go:build !exclude_scheduler_library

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

package was

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestConcurrentAdmissionPreemptionVictims(t *testing.T) {
	parentKey := workload.NewReference("default", "wl1")
	variantKey := workload.NewReference("default", "wl1-h100")

	pod := &corev1.Pod{}
	pod.Name = "existing-pod"
	pod.Namespace = "default"
	pod.UID = "pod-uid"
	pod.Spec.NodeName = "node1"
	pod.Status.Phase = corev1.PodRunning
	pod.Annotations = map[string]string{
		kueue.WorkloadAnnotation: "wl1",
	}

	tracker := &podtracker.Tracker{}
	tracker.Track(pod)

	s := &wasSimulator{
		pods: tracker,
		variantParents: map[workload.Reference]workload.Reference{
			variantKey: parentKey,
		},
	}

	t.Run("potential victims", func(t *testing.T) {
		count := 0

		for victim := range s.potentialVictims(
			slices.Values([]workload.Reference{variantKey}),
			nil,
		) {
			count++

			if diff := cmp.Diff([]*corev1.Pod{pod}, victim.Pods()); diff != "" {
				t.Errorf("Unexpected potential victim Pods (-want,+got):\n%s", diff)
			}

			if got := victim.(*preemptionVictim).wlKey; got != variantKey {
				t.Errorf("victim key = %v, want %v", got, variantKey)
			}
		}

		if count != 1 {
			t.Errorf("victim count = %d, want 1", count)
		}
	})

	t.Run("committed victims", func(t *testing.T) {
		victims := s.committedVictims(
			[]workload.Reference{variantKey},
		)

		if len(victims) != 1 {
			t.Fatalf("victim count = %d, want 1", len(victims))
		}

		if diff := cmp.Diff([]*corev1.Pod{pod}, victims[0].Pods()); diff != "" {
			t.Errorf("Unexpected committed victim Pods (-want,+got):\n%s", diff)
		}

		if diff := cmp.Diff(
			[]workload.Reference{variantKey},
			toPreemptionVictims(victims),
		); diff != "" {
			t.Errorf("Unexpected preemption victim keys (-want,+got):\n%s", diff)
		}
	})
}
