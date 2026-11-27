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
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestDeviceTaintMarksCheckNodeStatus(t *testing.T) {
	const hostname = "x1"
	wl := utiltestingapi.MakeWorkload("wl", "ns").Obj()
	wl.UID = "wl-uid"
	listed := wl.DeepCopy()
	listed.Status.UnhealthyNodes = []kueue.UnhealthyNode{{Name: hostname}}
	recreated := listed.DeepCopy()
	recreated.UID = "recreated-uid"

	// Each step records an evicted Pod, reports the Node, records a Pod of the
	// workload progressing on the Node, or checks the status for the given workload.
	type step struct {
		evicted types.UID
		report  bool
		inUse   bool
		wl      *kueue.Workload
		want    workloadStatus
	}
	cases := map[string][]step{
		"no evicted pod -> healthy": {
			{wl: listed, want: workloadHealthy},
		},
		"evicted pod not reported -> unhealthy, listed or not": {
			{evicted: "p1"},
			{wl: wl, want: workloadUnhealthy},
			{wl: listed, want: workloadUnhealthy},
		},
		"reported, cache not updated yet -> unknown, then kept until the scheduler replaces the node": {
			{evicted: "p1"},
			{report: true},
			{wl: wl, want: workloadHealthUnknown},
			{wl: listed, want: workloadUnhealthy},
			{wl: wl, want: workloadHealthy},
			{wl: listed, want: workloadHealthy},
		},
		"late event for a reported pod after the replacement -> healthy": {
			{evicted: "p1"},
			{report: true},
			{wl: listed, want: workloadUnhealthy},
			{wl: wl, want: workloadHealthy},
			{evicted: "p1"},
			{wl: wl, want: workloadHealthy},
		},
		"another pod evicted after the replacement -> unhealthy again": {
			{evicted: "p1"},
			{report: true},
			{wl: listed, want: workloadUnhealthy},
			{wl: wl, want: workloadHealthy},
			{evicted: "p2"},
			{wl: wl, want: workloadUnhealthy},
			{report: true},
			{wl: wl, want: workloadHealthUnknown},
		},
		"pod progressing on the node keeps the evicted pods not reported yet": {
			{evicted: "p1"},
			{inUse: true},
			{wl: wl, want: workloadUnhealthy},
			{report: true},
			{evicted: "p2"},
			{inUse: true},
			{wl: listed, want: workloadUnhealthy},
		},
		"pod progressing on the node before the cache shows the report -> replaced, late event ignored": {
			{evicted: "p1"},
			{report: true},
			{inUse: true},
			{wl: wl, want: workloadHealthy},
			{evicted: "p1"},
			{wl: wl, want: workloadHealthy},
			{wl: listed, want: workloadHealthy},
		},
		"another pod evicted after a pod progressed on the node -> unhealthy again": {
			{evicted: "p1"},
			{report: true},
			{inUse: true},
			{evicted: "p2"},
			{wl: wl, want: workloadUnhealthy},
		},
		"workload recreated with the same name -> mark dropped": {
			{evicted: "p1"},
			{report: true},
			{wl: recreated, want: workloadHealthy},
			{wl: listed, want: workloadHealthy},
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			var marks deviceTaintMarks
			for i, s := range steps {
				switch {
				case s.evicted != "":
					marks.recordEvictedPod(hostname, wl, s.evicted)
				case s.report:
					marks.markNodeReported(hostname, client.ObjectKeyFromObject(wl))
				case s.inUse:
					marks.markNodeReplaced(hostname, wl)
				default:
					if got := marks.checkNodeStatus(hostname, s.wl); got != s.want {
						t.Errorf("step %d: checkNodeStatus() = %v, want %v", i, got, s.want)
					}
				}
			}
		})
	}
}
