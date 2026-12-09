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
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

// TestResidualTASPodsMatchFullScan applies random Pod and reservation events,
// and checks after each one that the residual Pods and their usage per node
// match a full scan of the tracked Pods. Some steps take a snapshot, which
// applies the pending removals of reservations.
func TestResidualTASPodsMatchFullScan(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASResidualPodAccounting, true)
	jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")
	podGVK := corev1.SchemeGroupVersion.WithKind("Pod")
	// The empty value leaves a Pod without the annotation, node selector, or
	// node. An unbound Pod is dropped from the cache.
	workloadNames := []string{"", "wl-a", "wl-b", "wl-c"}
	hostnames := []string{"", "host-a", "host-b"}
	podSets := []kueue.PodSetReference{"main", "other"}
	jobs := []string{"job-a", "job-b"}
	for seed := range uint64(20) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 0))
			log := logr.Discard()
			cache := &nonTasUsageCache{}
			reserved := make(map[string]*workload.Info)
			for step := range 500 {
				podName := fmt.Sprintf("pod-%d", rng.IntN(8))
				podUID := fmt.Sprintf("%s-uid-%d", podName, rng.IntN(2))
				wlName := workloadNames[1+rng.IntN(len(workloadNames)-1)]
				var event string
				switch rng.IntN(5) {
				case 0:
					event = "update Pod " + podName
					pod := testingpod.MakePod(podName, "ns").
						UID(podUID).
						Annotation(kueue.WorkloadAnnotation, workloadNames[rng.IntN(len(workloadNames))]).
						Annotation(kueue.WorkloadSliceNameAnnotation, workloadNames[rng.IntN(len(workloadNames))]).
						Label(constants.PodSetLabel, string(podSets[rng.IntN(len(podSets))])).
						NodeSelector(corev1.LabelHostname, hostnames[rng.IntN(len(hostnames))]).
						NodeName(hostnames[rng.IntN(len(hostnames))]).
						Request(corev1.ResourceCPU, strconv.Itoa(1+rng.IntN(3)))
					if job := jobs[rng.IntN(len(jobs))]; rng.IntN(3) > 0 {
						pod.OwnerReferenceWithUID(job, jobGVK, job+"-uid")
					}
					cache.updateTAS(pod.Obj(), log)
				case 1:
					event = "delete Pod " + podName
					cache.deleteTAS(client.ObjectKey{Namespace: "ns", Name: podName}, log)
				case 2:
					event = "reserve " + wlName
					wl := utiltestingapi.MakeWorkload(wlName, "ns").
						Annotation(kueue.WorkloadSliceNameAnnotation, workloadNames[rng.IntN(len(workloadNames))])
					// The third choice leaves the Workload without owners.
					switch rng.IntN(3) {
					case 0:
						job := jobs[rng.IntN(len(jobs))]
						wl.OwnerReference(jobGVK, job, job+"-uid")
					case 1:
						wl.OwnerReference(podGVK, podName, podUID)
					}
					wi := &workload.Info{
						Obj: wl.Obj(),
						TotalRequests: []workload.PodSetResources{{
							Name: podSets[rng.IntN(len(podSets))],
							TopologyRequest: &workload.TopologyRequest{
								Levels: []string{corev1.LabelHostname},
								DomainRequests: []workload.TopologyDomainRequests{{
									Values: []string{hostnames[1+rng.IntN(len(hostnames)-1)]},
									Count:  1,
								}},
							},
						}},
					}
					reserved[wlName] = wi
					cache.addTASReservation(wi)
				case 3:
					event = "release " + wlName
					cache.removeTASReservation(workload.NewReference("ns", wlName))
				case 4:
					// An update of the Workload removes and adds its reservation.
					event = "update " + wlName
					cache.removeTASReservation(workload.NewReference("ns", wlName))
					if wi, found := reserved[wlName]; found {
						cache.addTASReservation(wi)
					}
				}

				var gotPods []tasPodUsageValue
				var gotUsage map[string]resources.Requests
				if rng.IntN(3) == 0 {
					event += ", snapshot"
					gotUsage, gotPods = cache.unreservedTASUsageAndPods()
				} else {
					gotPods = slices.Collect(maps.Values(cache.residualTASPods))
					gotUsage = cache.residualTASNodeUsage
				}
				// A snapshot applies the pending removals. Until then, the
				// reservations still cover their Pods.
				var wantPods []tasPodUsageValue
				wantUsage := make(map[string]resources.Requests)
				for _, pod := range cache.tasPodUsage {
					if cache.reservations.covers(pod) || cache.pendingRemovals.covers(pod) {
						continue
					}
					wantPods = append(wantPods, *pod)
					if wantUsage[pod.node] == nil {
						wantUsage[pod.node] = resources.NewRequests()
					}
					wantUsage[pod.node].Add(pod.usage)
					wantUsage[pod.node].Add(resources.OnePodRequest)
				}
				if diff := cmp.Diff(wantPods, gotPods, cmpopts.EquateEmpty(),
					cmp.AllowUnexported(tasPodUsageValue{}), cmp.Comparer(resources.Equal),
					cmpopts.SortSlices(func(a, b tasPodUsageValue) bool { return a.podKey.String() < b.podKey.String() })); diff != "" {
					t.Fatalf("Unexpected residual Pods after step %d (%s) (-want,+got):\n%s", step, event, diff)
				}
				if diff := cmp.Diff(wantUsage, gotUsage, cmpopts.EquateEmpty(), cmp.Comparer(resources.Equal)); diff != "" {
					t.Fatalf("Unexpected residual usage after step %d (%s) (-want,+got):\n%s", step, event, diff)
				}
			}
		})
	}
}
