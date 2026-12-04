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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestScheduleTASSpreadingAcrossJobUIDs(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const spread = `{"rules":[{"topologyKey":"kubernetes.io/hostname","maxShareAllowingPlacement":"0.5"}]}`
	base := utiltestingapi.MakeWorkload("a-1", "default").Queue("cq").JobUID("job-a").
		PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(corev1.LabelHostname).
			Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: spread}).Obj())
	admission := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "tas", "1").Count(1).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node"}, 1).Obj()).Obj()).Obj(),
	).Obj()

	for name, hashing := range map[string]bool{"hashing enabled": true, "hashing disabled": false} {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.TopologyAwareScheduling:                      true,
				features.TASTopologySpreading:                         true,
				features.SchedulingEquivalenceHashing:                 hashing,
				features.SchedulingEquivalenceHashingIgnorePodSetName: hashing,
			})
			runScheduleForTASCases(t,
				[]kueue.LocalQueue{*utiltestingapi.MakeLocalQueue("cq", "default").ClusterQueue("cq").Obj()}, now,
				map[string]tasScheduleForTASCase{
					"blocked spreading group leaves another group eligible": {
						nodes: []corev1.Node{*testingnode.MakeNode("node").Label(corev1.LabelHostname, "node").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:  resource.MustParse("4"),
								corev1.ResourcePods: resource.MustParse("10"),
							}).Ready().Obj()},
						topologies:      []kueue.Topology{*utiltestingapi.MakeDefaultOneLevelTopology("hosts")},
						resourceFlavors: []kueue.ResourceFlavor{*utiltestingapi.MakeResourceFlavor("tas").TopologyName("hosts").Obj()},
						clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas").Resource(corev1.ResourceCPU, "4").Obj()).Obj()},
						workloads: []kueue.Workload{
							*base.Clone().Creation(now.Add(-3*time.Minute)).ReserveQuotaAt(admission.DeepCopy(), now).
								AdmittedAt(true, now).Obj(),
							*base.Clone().Name("a-2").Creation(now.Add(-2 * time.Minute)).Obj(),
							*base.Clone().Name("b-1").JobUID("job-b").Creation(now.Add(-time.Minute)).Obj(),
						},
						scheduleCycles: 2,
						wantNewAssignments: map[workload.Reference]kueue.Admission{
							"default/b-1": *admission.DeepCopy(),
						},
						wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
							"cq": {"default/a-2"},
						},
						wantEvents: []utiltesting.EventRecord{
							utiltesting.MakeEventRecord("default", "a-2", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
							utiltesting.MakeEventRecord("default", "b-1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "b-1", "Admitted", corev1.EventTypeNormal).Obj(),
						},
						eventCmpOpts: cmp.Options{cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")},
					},
				})
		})
	}
}
