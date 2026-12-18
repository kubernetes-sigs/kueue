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

package tas

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func BenchmarkAssignGatedPodsToDomains(b *testing.B) {
	const podsPerDomain = 100
	log := logr.Discard()
	for name, tc := range map[string]struct {
		levels            []string
		podIndexLabel     *string
		missingIndexLabel bool
	}{
		"no-index": {levels: defaultTestLevels},
		"indexed-two-level": {
			levels:        defaultTestLevels,
			podIndexLabel: new(batchv1.JobCompletionIndexAnnotation),
		},
		"missing-index-label": {
			levels:            defaultTestLevels,
			podIndexLabel:     new(batchv1.JobCompletionIndexAnnotation),
			missingIndexLabel: true,
		},
		"indexed-hostname": {
			levels:        []string{corev1.LabelHostname},
			podIndexLabel: new(batchv1.JobCompletionIndexAnnotation),
		},
	} {
		for _, podCount := range []int{1_000, 10_000} {
			b.Run(fmt.Sprintf("%s/pods=%d", name, podCount), func(b *testing.B) {
				assignment := utiltestingapi.MakeTopologyAssignment(tc.levels)
				for i := range podCount / podsPerDomain {
					values := []string{"node-" + strconv.Itoa(i)}
					if len(tc.levels) == 2 {
						values = []string{"block-0", "rack-" + strconv.Itoa(i)}
					}
					assignment.Domain(utiltestingapi.MakeTopologyDomainAssignment(values, podsPerDomain).Obj())
				}
				psa := utiltestingapi.MakePodSetAssignment("worker").Count(int32(podCount)).
					TopologyAssignment(assignment.Obj()).Obj()
				psReq := utiltestingapi.MakePodSet("worker", podCount).PodIndexLabel(tc.podIndexLabel).Obj().TopologyRequest
				pods := make([]*corev1.Pod, podCount)
				for i := range pods {
					index := strconv.Itoa(i)
					pod := testingpod.MakePod("pod-"+index, "ns").TopologySchedulingGate()
					if tc.podIndexLabel != nil && (!tc.missingIndexLabel || i != 0) {
						pod.Label(*tc.podIndexLabel, index)
					}
					pods[i] = pod.Obj()
				}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := assignGatedPodsToDomains(log, &psa, pods, psReq, 0, false); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
