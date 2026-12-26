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
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

// The flavor scan records the flavors it already tried, and the topology pass can reject a
// flavor the scan stopped on: FlavorFungibility.MayStopSearch ends the scan at the first flavor
// that has quota, so a PodSet the flavor cannot place never reaches the flavors behind it. The
// scheduler answers that with a retry inside the same cycle (retryPastRejectedFlavors), and
// these cases drive real scheduling cycles to pin what the retry does to the scan state.
//
// The cases share one harness and differ in their fixtures:
//
//   - which flavor has quota and which has a node large enough, which is what decides whether
//     the retry has to advance once, twice, or not at all;
//   - the flavor fungibility and fair sharing gates, so each behaviour is measured against its
//     own absence;
//   - the queueing strategy, because an entry that keeps a scan state with pending flavors is
//     pushed back to the active heap instead of the inadmissible set, which starves the
//     Workloads behind it only under BestEffortFIFO.
//
// Every case compares the flavor each PodSet was admitted on, not the flavor the scan preferred,
// and the QuotaReserved reason and message of a Workload that was not admitted.
func TestScheduleFlavorScanAfterFailedPlacement(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	singleFlavorQuota := func(cpu string) kueue.FlavorQuotas { return tasFlavorQuotas("a", cpu) }

	cases := map[string]flavorScanCase{
		// The attempt fails on the flavor that has the only quota, and the Workload has to try
		// that same flavor again once it can host the PodSet. An attempt that leaves the flavor
		// marked as tried skips it, NoFits on the flavor without quota, and leaves the Workload
		// pending with a message that never mentions the flavor it needs.
		"first flavor retried once it can host the PodSet": {
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{singleFlavorQuota("1020m"), tasFlavorQuotas("b", "0")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"))},
			steps: []flavorScanStep{
				{cycles: 3},
				// The node grows, so the first flavor can host the PodSet now. The cycle after
				// that is the first one in which the flavor is usable again, so the Workload has
				// to be admitted there and not one or more cycles later.
				{after: func(t *testing.T, h *flavorScanHarness) { h.syncNode(tasNode("a", "2")) }},
				{cycles: 1},
			},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-a"},
					}},
				},
			},
		},
		// Both flavors have quota, so the scan stops on the first one before it ever evaluates
		// the second, and only the second has a node large enough. The retry has to move past the
		// rejected flavor and reach the second one.
		"second flavor when the first cannot be placed": {
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{singleFlavorQuota("1020m"), tasFlavorQuotas("b", "1020m")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1"), tasNode("b", "4")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
					}},
				},
			},
		},
		// The same ClusterQueue with the unadmitted-Workloads observability gate on, which adds a
		// second pass over the entries: the retry has to reach the second flavor there as well.
		"second flavor when the first cannot be placed, with observability": {
			featureGates: map[featuregate.Feature]bool{features.UnadmittedWorkloadsObservability: true},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{singleFlavorQuota("1020m"), tasFlavorQuotas("b", "1020m")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1"), tasNode("b", "4")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
					}},
				},
			},
		},
		// The retry finds nothing: the first flavor has quota but cannot place the PodSet, and the
		// second has no quota at all. The Workload has to keep the reason and the message the
		// cycle started with, not the next flavor's quota NoFit, which does not explain why it
		// cannot run.
		"keeps the topology failure when no alternative fits": {
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{singleFlavorQuota("1020m"), tasFlavorQuotas("b", "0")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Reason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed},
				},
				messageContains: map[string]string{"pending": "doesn't allow to fit"},
				messageExcludes: map[string]string{"pending": "insufficient quota"},
			},
		},
		// A scan that has to advance twice: the first and the second flavor have quota but no node
		// large enough, and only the third can host the PodSet. The two-flavor case needs a single
		// recompute, so it cannot tell whether the rejection history survives one retry into the
		// next.
		"retries past two rejected flavors with fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: true},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO, []kueue.FlavorQuotas{
					singleFlavorQuota("1020m"), tasFlavorQuotas("b", "1020m"), tasFlavorQuotas("c", "1020m"),
				}),
			},
			nodes:     []corev1.Node{tasNode("a", "1"), tasNode("b", "1"), tasNode("c", "2")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-c"},
					}},
				},
			},
		},
		"retries past two rejected flavors without fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: false},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO, []kueue.FlavorQuotas{
					singleFlavorQuota("1020m"), tasFlavorQuotas("b", "1020m"), tasFlavorQuotas("c", "1020m"),
				}),
			},
			nodes:     []corev1.Node{tasNode("a", "1"), tasNode("b", "1"), tasNode("c", "2")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-c"},
					}},
				},
			},
		},
		// Both PodSets fail placement on the same flavor, and only the second flavor has a node
		// large enough for them. The retry counts (PodSet, flavor) pairs, so it reaches the second
		// flavor with the fungibility gate on and off.
		"two PodSets rejected on one flavor with fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: true},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{tasFlavorQuotas("a", "2040m"), tasFlavorQuotas("b", "2040m")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1"), tasNode("b", "4")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"), tasPodSet("two", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
						"two": {corev1.ResourceCPU: "tas-flavor-b"},
					}},
				},
			},
		},
		"two PodSets rejected on one flavor without fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: false},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{tasFlavorQuotas("a", "2040m"), tasFlavorQuotas("b", "2040m")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1"), tasNode("b", "4")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"), tasPodSet("two", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
						"two": {corev1.ResourceCPU: "tas-flavor-b"},
					}},
				},
			},
		},
		// The group whose only flavor cannot place the PodSets: the retry rejects that flavor and
		// recomputes, and a recompute that skipped every flavor of the group would leave it with
		// no flavor and no status. AssignFlavors would stop at that group, leaving the later
		// PodSet out of the assignment. The ClusterQueue has a single flavor but the cluster has
		// two, so the retry budget still allows one recompute.
		"reports the placement failure when every flavor of the group is rejected with fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: true},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{tasFlavorQuotas("a", "2040m")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"), tasPodSet("two", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Reason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed},
				},
				messageContains: map[string]string{"pending": "doesn't allow to fit"},
			},
		},
		"reports the placement failure when every flavor of the group is rejected without fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: false},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{tasFlavorQuotas("a", "2040m")}),
			},
			nodes:     []corev1.Node{tasNode("a", "1")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority, tasPodSet("one", "1020m"), tasPodSet("two", "1020m"))},
			steps:     []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Reason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed},
				},
				messageContains: map[string]string{"pending": "doesn't allow to fit"},
			},
		},
		// A Workload the retry moves from a nominal flavor to a borrowing one has to be ranked on
		// the borrowing assignment: entries are ranked by the flavors they borrow on before
		// priority, so otherwise it is picked first, takes the lendable quota from the Cohort, and
		// a higher-priority Workload that borrows is left out.
		"orders the retried assignment before priority with fair sharing": {
			clusterQueues: priorityOrderingClusterQueues(),
			queues:        priorityOrderingLocalQueues(),
			nodes:         []corev1.Node{tasNode("a", "1"), tasNode("b", "2")},
			workloads:     priorityOrderingWorkloads(now),
			steps:         []flavorScanStep{{cycles: 1}},
			want:          priorityOrderingWant(),
		},
		"orders the retried assignment before priority without fair sharing": {
			noFairSharing: true,
			clusterQueues: priorityOrderingClusterQueues(),
			queues:        priorityOrderingLocalQueues(),
			nodes:         []corev1.Node{tasNode("a", "1"), tasNode("b", "2")},
			workloads:     priorityOrderingWorkloads(now),
			steps:         []flavorScanStep{{cycles: 1}},
			want:          priorityOrderingWant(),
		},
		// A BestEffortFIFO ClusterQueue whose head cannot place its PodSet on any flavor of its
		// group. A scan state that still reports pending flavors keeps the head out of the
		// inadmissible set, so it is pushed back to the active heap every cycle and the smaller
		// Workload behind it is never nominated. Once the retry's progress does not survive the
		// give-up, the head goes inadmissible and the queue moves on to the Workload behind it.
		"moves the queue past a head that cannot place its PodSet": {
			noInadmissibleRequeue: true,
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.BestEffortFIFO,
					[]kueue.FlavorQuotas{tasFlavorQuotas("a", "2040m"), tasFlavorQuotas("b", "2040m")}),
			},
			// Neither node can host the head's 2040m PodSet; the first can host the smaller one.
			nodes: []corev1.Node{tasNode("a", "2"), tasNode("b", "1")},
			workloads: []kueue.Workload{
				tasWorkload("head", "tas-lq", now, equalTestPriority, tasPodSet("one", "2040m")),
				tasWorkload("behind", "tas-lq", now.Add(time.Second), equalTestPriority, tasPodSet("one", "1020m")),
			},
			steps: []flavorScanStep{{cycles: 2}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"head": {Reason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed},
					"behind": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-a"},
					}},
				},
			},
		},
		// A resource group picks one flavor for every PodSet it covers, and TAS refuses a PodSet
		// that ends up with two flavors, so a split is only ever across resource groups: the first
		// PodSet takes its CPU from the first group and the second takes its memory from the
		// second, and each group scans past its own rejected flavor independently.
		"splits across separate resource groups": {
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{
						tasFlavorQuotas("a", "1020m"), tasFlavorQuotas("b", "1020m"),
					},
					[]kueue.FlavorQuotas{
						tasMemoryFlavorQuotas("c", "1Gi"), tasMemoryFlavorQuotas("d", "1Gi"),
					}),
			},
			// The nodes under the first flavor of each group are too small for the PodSet that
			// group covers; the ones under the second flavor can host it.
			nodes: []corev1.Node{
				tasNodeWith("a", "1", "2Gi"), tasNodeWith("b", "2", "2Gi"),
				tasNodeWith("c", "2", "512Mi"), tasNodeWith("d", "2", "2Gi"),
			},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority,
				tasPodSet("one", "1020m"), tasMemoryPodSet("two", "1Gi"))},
			steps: []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
						"two": {corev1.ResourceMemory: "tas-flavor-d"},
					}},
				},
			},
		},
		// The same split with the fungibility gate off, where the scan has no tried-flavor
		// bookkeeping of its own and the rejections are the only thing moving it past a flavor.
		"splits across separate resource groups without fungibility": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: false},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{
						tasFlavorQuotas("a", "1020m"), tasFlavorQuotas("b", "1020m"),
					},
					[]kueue.FlavorQuotas{
						tasMemoryFlavorQuotas("c", "1Gi"), tasMemoryFlavorQuotas("d", "1Gi"),
					}),
			},
			nodes: []corev1.Node{
				tasNodeWith("a", "1", "2Gi"), tasNodeWith("b", "2", "2Gi"),
				tasNodeWith("c", "2", "512Mi"), tasNodeWith("d", "2", "2Gi"),
			},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority,
				tasPodSet("one", "1020m"), tasMemoryPodSet("two", "1Gi"))},
			steps: []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
						"two": {corev1.ResourceMemory: "tas-flavor-d"},
					}},
				},
			},
		},
		// Two PodSets of the same resource group, so one flavor has to host both. The first
		// PodSet is rejected on the flavor the group starts with, and the second fits that
		// flavor: a rejection recorded for the first PodSet must not advance the scan for the
		// second, and the group still has to reach the flavor that hosts both.
		"two PodSets of one group past the flavor the first one was rejected on": {
			featureGates: map[featuregate.Feature]bool{features.FlavorFungibility: true},
			clusterQueues: []kueue.ClusterQueue{
				tasClusterQueue("tas-cq", kueue.StrictFIFO,
					[]kueue.FlavorQuotas{tasFlavorQuotas("a", "2040m"), tasFlavorQuotas("b", "2040m")}),
			},
			// Node a hosts the second PodSet on its own but not both; node b hosts both.
			nodes: []corev1.Node{tasNode("a", "1"), tasNode("b", "3")},
			workloads: []kueue.Workload{tasWorkload("pending", "tas-lq", now, equalTestPriority,
				tasPodSet("one", "1020m"), tasPodSet("two", "1020m"))},
			steps: []flavorScanStep{{cycles: 1}},
			want: wantFlavorScanState{
				workloads: map[string]wantWorkloadState{
					"pending": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"one": {corev1.ResourceCPU: "tas-flavor-b"},
						"two": {corev1.ResourceCPU: "tas-flavor-b"},
					}},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for gate, enabled := range tc.featureGates {
				featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, gate, enabled)
			}
			h := buildFlavorScanHarness(t, tc)
			for _, step := range tc.steps {
				h.runCycles(step.cycles)
				if step.after != nil {
					step.after(t, h)
				}
			}
			h.expect(t, tc)
		})
	}
}

// flavorScanCase is one scheduling situation: the fixtures, the feature gates it runs under, the
// cycles it runs, and the state the Workloads have to end up in.
type flavorScanCase struct {
	featureGates map[featuregate.Feature]bool
	// noFairSharing builds both the cache and the scheduler with fair sharing off, so the
	// entries are ordered by the classical iterator instead of the cohort tournament.
	noFairSharing bool
	// noInadmissibleRequeue leaves the inadmissible set alone between cycles. In a running
	// scheduler the inadmissible workloads are moved back on an event or on the requeuer's
	// period, not after every cycle, so a case that pins what a Workload going inadmissible
	// unblocks has to stop the requeuer from undoing it.
	noInadmissibleRequeue bool
	nodes                 []corev1.Node
	clusterQueues         []kueue.ClusterQueue
	workloads             []kueue.Workload
	queues                []kueue.LocalQueue
	steps                 []flavorScanStep
	want                  wantFlavorScanState
}

// flavorScanStep is a run of scheduling cycles, optionally followed by a change to the cluster
// that the next step has to react to.
type flavorScanStep struct {
	cycles int
	after  func(t *testing.T, h *flavorScanHarness)
}

// wantFlavorScanState is what the Workloads have to end up with. admitted is keyed by Workload
// and then by PodSet; an empty map means the Workload has no quota reservation.
type wantFlavorScanState struct {
	workloads       map[string]wantWorkloadState
	messageContains map[string]string
	messageExcludes map[string]string
}

type wantWorkloadState struct {
	Admitted map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference
	Reason   string
}

// flavorScanHarness is one ClusterQueue running real scheduling cycles against a fake client.
type flavorScanHarness struct {
	ctx     context.Context
	cl      client.Client
	cqCache *schdcache.Cache
	cycle   func()
}

func (h *flavorScanHarness) runCycles(n int) {
	for range n {
		h.cycle()
	}
}

// syncNode resizes or adds the node a flavor places its PodSets on.
func (h *flavorScanHarness) syncNode(node corev1.Node) {
	h.cqCache.TASCache().SyncNode(&node)
}

func (h *flavorScanHarness) expect(t *testing.T, tc flavorScanCase) {
	t.Helper()
	got := h.workloadStates(t, tc.workloads)
	if diff := cmp.Diff(tc.want.workloads, got); diff != "" {
		t.Errorf("unexpected admission state (-want,+got):\n%s", diff)
	}
	for name, want := range tc.want.messageContains {
		msg := h.quotaReservedMessage(t, name)
		if !strings.Contains(msg, want) {
			t.Errorf("Workload %q QuotaReserved message = %q, want it to contain %q", name, msg, want)
		}
	}
	for name, unwanted := range tc.want.messageExcludes {
		msg := h.quotaReservedMessage(t, name)
		if strings.Contains(msg, unwanted) {
			t.Errorf("Workload %q QuotaReserved message = %q, want it not to contain %q", name, msg, unwanted)
		}
	}
}

// workloadStates reads what each Workload was admitted on and, for the ones that were not
// admitted, why.
func (h *flavorScanHarness) workloadStates(t *testing.T, workloads []kueue.Workload) map[string]wantWorkloadState {
	t.Helper()
	states := make(map[string]wantWorkloadState, len(workloads))
	for _, wl := range workloads {
		var got kueue.Workload
		if err := h.cl.Get(h.ctx, client.ObjectKeyFromObject(&wl), &got); err != nil {
			t.Fatalf("Getting Workload %q: %v", wl.Name, err)
		}
		state := wantWorkloadState{}
		if workload.HasQuotaReservation(&got) {
			state.Admitted = make(map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference, len(got.Status.Admission.PodSetAssignments))
			for _, psa := range got.Status.Admission.PodSetAssignments {
				state.Admitted[string(psa.Name)] = psa.Flavors
			}
		} else if cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadQuotaReserved); cond != nil {
			state.Reason = cond.Reason
		}
		states[wl.Name] = state
	}
	return states
}

func (h *flavorScanHarness) quotaReservedMessage(t *testing.T, name string) string {
	t.Helper()
	var wl kueue.Workload
	if err := h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: name}, &wl); err != nil {
		t.Fatalf("Getting Workload %q: %v", name, err)
	}
	cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
	if cond == nil {
		t.Fatalf("Workload %q has no %s condition: %v", name, kueue.WorkloadQuotaReserved, wl.Status.Conditions)
	}
	return cond.Message
}

// buildFlavorScanHarness wires the fixtures of a case into one ClusterQueue of the scheduler.
func buildFlavorScanHarness(t *testing.T, tc flavorScanCase) *flavorScanHarness {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	queues := tc.queues
	if len(queues) == 0 {
		queues = []kueue.LocalQueue{*utiltestingapi.MakeLocalQueue("tas-lq", "default").ClusterQueue("tas-cq").Obj()}
	}
	nodes := tc.nodes
	flavors := flavorScanResourceFlavors(tc)

	ctx, log := utiltesting.ContextWithLog(t)
	clientBuilder := utiltesting.NewClientBuilder().
		WithLists(
			&kueue.WorkloadList{Items: tc.workloads},
			&kueue.TopologyList{Items: []kueue.Topology{topology}},
			&corev1.NodeList{Items: nodes},
			&kueue.LocalQueueList{Items: queues}).
		WithObjects(utiltesting.MakeNamespace("default")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithStatusSubresource(&kueue.Workload{})
	_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
	cl := clientBuilder.Build()
	recorder := &utiltesting.EventRecorder{}

	// The cache and the scheduler are built from the same fair-sharing setting: the entries are
	// ranked by the cache's fair-sharing view, so a scheduler told to rank without it against a
	// cache told otherwise ranks on a snapshot the scheduler does not use.
	var cacheOpts []schdcache.Option
	if !tc.noFairSharing {
		cacheOpts = append(cacheOpts, schdcache.WithFairSharing(true))
	}
	cqCache := schdcache.New(cl, cacheOpts...)
	qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache)

	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}
	for i := range flavors {
		cqCache.AddOrUpdateResourceFlavor(log, &flavors[i])
	}
	cqCache.AddOrUpdateTopology(log, &topology)
	clusterQueues := tc.clusterQueues
	for i := range clusterQueues {
		cq := &clusterQueues[i]
		if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Inserting ClusterQueue %q in cache: %v", cq.Name, err)
		}
		if err := qManager.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Inserting ClusterQueue %q in manager: %v", cq.Name, err)
		}
		cqCopy := cq.DeepCopy()
		cqCopy.ResourceVersion = ""
		if err := cl.Create(ctx, cqCopy); err != nil {
			t.Fatalf("Creating ClusterQueue %q: %v", cq.Name, err)
		}
	}
	for i := range queues {
		if err := qManager.AddLocalQueue(ctx, &queues[i]); err != nil {
			t.Fatalf("Inserting localQueue %q in manager: %v", queues[i].Name, err)
		}
	}

	schedulerOpts := []Option{
		WithClock(t, testingclock.NewFakeClock(now)),
		WithPreemptionExpectations(preemptexpectations.New()),
	}
	if !tc.noFairSharing {
		schedulerOpts = append(schedulerOpts, WithFairSharing(&config.FairSharing{}))
	}
	scheduler := New(qManager, cqCache, cl, recorder, schedulerOpts...)
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	schedCtx, cancel := context.WithTimeout(ctx, queueingTimeout)
	t.Cleanup(cancel)
	go qManager.CleanUpOnContext(schedCtx)

	return &flavorScanHarness{
		ctx:     schedCtx,
		cl:      cl,
		cqCache: cqCache,
		cycle: func() {
			scheduler.schedule(schedCtx)
			wg.Wait()
			if !tc.noInadmissibleRequeue {
				requeuer.ProcessRequeues(schedCtx)
			}
		},
	}
}

// flavorScanResourceFlavors is the set of ResourceFlavors a case needs: every flavor named in a
// ClusterQueue's resource groups, whether it is a CPU or a memory flavor.
func flavorScanResourceFlavors(tc flavorScanCase) []kueue.ResourceFlavor {
	seen := make(map[kueue.ResourceFlavorReference]struct{})
	var flavors []kueue.ResourceFlavor
	for _, cq := range tc.clusterQueues {
		for _, group := range cq.Spec.ResourceGroups {
			for _, fq := range group.Flavors {
				if _, ok := seen[fq.Name]; ok {
					continue
				}
				seen[fq.Name] = struct{}{}
				flavors = append(flavors, *utiltestingapi.MakeResourceFlavor(string(fq.Name)).
					NodeLabel("tas-flavor", strings.TrimPrefix(string(fq.Name), "tas-flavor-")).
					TopologyName("tas-single-level").
					Obj())
			}
		}
	}
	return flavors
}

// tasNode is the single node behind a TAS flavor: it carries the flavor's node label and the
// hostname domain the PodSets ask for.
func tasNode(flavor, cpu string) corev1.Node {
	return tasNodeWith(flavor, cpu, "2Gi")
}

func tasNodeWith(flavor, cpu, memory string) corev1.Node {
	return *testingnode.MakeNode("node-"+flavor).
		Label("tas-flavor", flavor).
		Label(corev1.LabelHostname, "node-"+flavor).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse(memory),
			corev1.ResourcePods:   resource.MustParse("10"),
		}).
		Ready().
		Obj()
}

func tasFlavorQuotas(flavor, cpu string) kueue.FlavorQuotas {
	return *utiltestingapi.MakeFlavorQuotas("tas-flavor-"+flavor).Resource(corev1.ResourceCPU, cpu).Obj()
}

func tasMemoryFlavorQuotas(flavor, memory string) kueue.FlavorQuotas {
	return *utiltestingapi.MakeFlavorQuotas("tas-flavor-"+flavor).Resource(corev1.ResourceMemory, memory).Obj()
}

// tasClusterQueue is the ClusterQueue shape the cases share: a cohort of its own, no
// preemption, and a flavor scan that stops on the first flavor that has quota. Each argument is
// one resource group.
func tasClusterQueue(name string, strategy kueue.QueueingStrategy, groups ...[]kueue.FlavorQuotas) kueue.ClusterQueue {
	w := utiltestingapi.MakeClusterQueue(name).
		Cohort("tas-cohort").
		QueueingStrategy(strategy).
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue:  kueue.PreemptionPolicyNever,
			ReclaimWithinCohort: kueue.PreemptionPolicyNever,
		}).
		FlavorFungibility(kueue.FlavorFungibility{
			WhenCanBorrow:  kueue.MayStopSearch,
			WhenCanPreempt: kueue.TryNextFlavor,
		})
	for _, group := range groups {
		w = w.ResourceGroup(group...)
	}
	return *w.Obj()
}

func tasPodSet(name, cpu string) kueue.PodSet {
	return *utiltestingapi.MakePodSet(kueue.PodSetReference(name), 1).
		RequiredTopologyRequest(corev1.LabelHostname).
		Request(corev1.ResourceCPU, cpu).
		Obj()
}

func tasMemoryPodSet(name, memory string) kueue.PodSet {
	return *utiltestingapi.MakePodSet(kueue.PodSetReference(name), 1).
		RequiredTopologyRequest(corev1.LabelHostname).
		Request(corev1.ResourceMemory, memory).
		Obj()
}

func tasWorkload(name, lq string, created time.Time, priority int32, podSets ...kueue.PodSet) kueue.Workload {
	return *utiltestingapi.MakeWorkload(name, "default").
		Queue(kueue.LocalQueueName(lq)).
		Creation(created).
		Priority(priority).
		PodSets(podSets...).
		Obj()
}

// The ordering case: one ClusterQueue that only lends, one whose nominal flavor cannot place its
// PodSet and which borrows to place it, and one that has no quota of its own.
func priorityOrderingClusterQueues() []kueue.ClusterQueue {
	return []kueue.ClusterQueue{
		tasClusterQueue("cq-lender", kueue.StrictFIFO, []kueue.FlavorQuotas{tasFlavorQuotas("b", "2")}),
		tasClusterQueue("cq-low", kueue.StrictFIFO, []kueue.FlavorQuotas{tasFlavorQuotas("a", "1020m"), tasFlavorQuotas("b", "0")}),
		tasClusterQueue("cq-high", kueue.StrictFIFO, []kueue.FlavorQuotas{tasFlavorQuotas("b", "0")}),
	}
}

func priorityOrderingLocalQueues() []kueue.LocalQueue {
	return []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("lq-lender", "default").ClusterQueue("cq-lender").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-low", "default").ClusterQueue("cq-low").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-high", "default").ClusterQueue("cq-high").Obj(),
	}
}

// priorityOrderingWorkloads puts the lower-priority Workload first in the queue and gives both
// the same 1020m request, so only one of them can be placed on the 2-CPU node under the
// borrowing flavor.
func priorityOrderingWorkloads(now time.Time) []kueue.Workload {
	return []kueue.Workload{
		tasWorkload("low", "lq-low", now, 10, tasPodSet("main", "1020m")),
		tasWorkload("high", "lq-high", now, 100, tasPodSet("main", "1020m")),
	}
}

func priorityOrderingWant() wantFlavorScanState {
	return wantFlavorScanState{
		workloads: map[string]wantWorkloadState{
			"high": {Admitted: map[string]map[corev1.ResourceName]kueue.ResourceFlavorReference{
				"main": {corev1.ResourceCPU: "tas-flavor-b"},
			}},
			// The higher-priority Workload takes the borrowing quota first, so the retried
			// assignment of the lower-priority one no longer fits and it waits for quota.
			"low": {Reason: kueue.WorkloadQuotaReservedReasonWaitingForQuota},
		},
	}
}
