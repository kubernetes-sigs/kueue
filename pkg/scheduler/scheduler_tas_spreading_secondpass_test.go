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
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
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

func TestScheduleTASSpreadingSecondPass(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const (
		blockLabel     = "cloud.provider.com/topology-block"
		requiredSpread = `{"rules":[{"topologyKey":"cloud.provider.com/topology-block","maxShareAllowingPlacement":"0.5"}]}`
		prefSpread     = `{"rules":[{"topologyKey":"cloud.provider.com/topology-block","maxShareAllowingPlacement":"0.5","enforcementMode":"Preferred"}]}`
	)

	topology := *utiltestingapi.MakeTopology("block-hostname").
		Levels(blockLabel, corev1.LabelHostname).
		Obj()
	tasFlavor := *utiltestingapi.MakeResourceFlavor("tas").
		TopologyName("block-hostname").
		Obj()
	provCheck := *utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Active(metav1.ConditionTrue).
		Obj()
	cqWithProvCheck := *utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas").Resource(corev1.ResourceCPU, "8").Obj()).
		AdmissionChecks("prov-check").
		Obj()
	cqPlain := *utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas").Resource(corev1.ResourceCPU, "8").Obj()).
		Obj()
	localQueue := *utiltestingapi.MakeLocalQueue("cq", "default").ClusterQueue("cq").Obj()

	nodeB1 := *testingnode.MakeNode("b1-n1").
		Label(blockLabel, "b1").
		Label(corev1.LabelHostname, "b1-n1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodeB1NotReady := *testingnode.MakeNode("b1-n1").
		Label(blockLabel, "b1").
		Label(corev1.LabelHostname, "b1-n1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		NotReady().
		Obj()
	nodeB2 := *testingnode.MakeNode("b2-n1").
		Label(blockLabel, "b2").
		Label(corev1.LabelHostname, "b2-n1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodeB3 := *testingnode.MakeNode("b3-n1").
		Label(blockLabel, "b3").
		Label(corev1.LabelHostname, "b3-n1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()

	pendingDelayedAdmission := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
			Obj(),
	).Obj()
	readyAdmissionB1 := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1-n1"}, 1).Obj()).Obj()).
			Obj(),
	).Obj()
	readyAdmissionB2 := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b2-n1"}, 1).Obj()).Obj()).
			Obj(),
	).Obj()
	plainAdmissionB1 := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1-n1"}, 1).Obj()).Obj()).
			Obj(),
	).Obj()
	plainAdmissionB2 := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b2-n1"}, 1).Obj()).Obj()).
			Obj(),
	).Obj()
	plainAdmissionB3 := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b3-n1"}, 1).Obj()).Obj()).
			Obj(),
	).Obj()

	baseRequiredDelayed := utiltestingapi.MakeWorkload("wl-1", "default").
		Queue("cq").
		JobUID("job-a").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(blockLabel).
			Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: requiredSpread}).
			Obj()).
		ReserveQuotaAt(pendingDelayedAdmission.DeepCopy(), now).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		})

	basePreferredDelayed := utiltestingapi.MakeWorkload("wl-1", "default").
		Queue("cq").
		JobUID("job-a").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(blockLabel).
			Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: prefSpread}).
			Obj()).
		ReserveQuotaAt(pendingDelayedAdmission.DeepCopy(), now).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		})

	baseRequiredPlain := utiltestingapi.MakeWorkload("wl-1", "default").
		Queue("cq").
		JobUID("job-a").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(blockLabel).
			Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: requiredSpread}).
			Obj())

	eventCmpOpts := cmp.Options{
		cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message"),
		cmpopts.SortSlices(func(a, b utiltesting.EventRecord) bool {
			if a.Key.String() != b.Key.String() {
				return a.Key.String() < b.Key.String()
			}
			return a.Reason < b.Reason
		}),
	}

	cases := map[string]tasScheduleForTASCase{
		"two delayed-topology workloads spread across blocks; recompute enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1, nodeB2},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*baseRequiredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*baseRequiredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *readyAdmissionB2.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 2, Sum: 4}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 2, Sum: 4}},
		},
		"two delayed-topology workloads do not violate Required rule; recompute disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1, nodeB2},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*baseRequiredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*baseRequiredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *pendingDelayedAdmission.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 1, Sum: 2}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 1, Sum: 2}},
		},
		"two delayed-topology workloads spread across blocks with FairSharing and refill disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			fairSharing:     &config.FairSharing{},
			nodes:           []corev1.Node{nodeB1, nodeB2},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*baseRequiredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*baseRequiredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *readyAdmissionB2.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 2, Sum: 4}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 2, Sum: 4}},
		},
		"two delayed-topology workloads when only one block exists; second stays pending": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*baseRequiredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*baseRequiredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *pendingDelayedAdmission.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 1, Sum: 2}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 1, Sum: 2}},
		},
		"two delayed-topology workloads with Preferred rule spread across blocks; recompute enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1, nodeB2},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*basePreferredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*basePreferredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *readyAdmissionB2.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 2, Sum: 4}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 2, Sum: 4}},
		},
		"two delayed-topology workloads with Preferred rule fall back to single block; recompute enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*basePreferredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*basePreferredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *readyAdmissionB1.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 2, Sum: 4}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 2, Sum: 4}},
		},
		"two delayed-topology workloads with Preferred rule admit without skipping; recompute disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1, nodeB2},
			admissionChecks: []kueue.AdmissionCheck{provCheck},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqWithProvCheck},
			workloads: []kueue.Workload{
				*basePreferredDelayed.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj(),
				*basePreferredDelayed.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *readyAdmissionB1.DeepCopy(),
				"default/wl-2": *readyAdmissionB1.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts:               eventCmpOpts,
			wantClusterQueueACWaitTime: map[string]histogramObservations{"cq": {Count: 2, Sum: 4}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/cq": {Count: 2, Sum: 4}},
		},
		"failed-node replacement moving onto regular head's nominated block triggers spreading recompute": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1NotReady, nodeB2, nodeB3},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqPlain},
			workloads: []kueue.Workload{
				*baseRequiredPlain.Clone().Name("wl-1").Creation(now.Add(-2*time.Minute)).
					UnhealthyNodes("b1-n1").
					ReserveQuotaAt(plainAdmissionB1.DeepCopy(), now).
					AdmittedAt(true, now).
					Obj(),
				*baseRequiredPlain.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *plainAdmissionB2.DeepCopy(),
				"default/wl-2": *plainAdmissionB3.DeepCopy(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts:            eventCmpOpts,
			wantTASNodeReplacements: map[string]map[string]int{"cq": {"replaced": 1}},
		},
		"failed-node replacement moving onto regular head's nominated block skips head when recompute disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1NotReady, nodeB2, nodeB3},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqPlain},
			workloads: []kueue.Workload{
				*baseRequiredPlain.Clone().Name("wl-1").Creation(now.Add(-2*time.Minute)).
					UnhealthyNodes("b1-n1").
					ReserveQuotaAt(plainAdmissionB1.DeepCopy(), now).
					AdmittedAt(true, now).
					Obj(),
				*baseRequiredPlain.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-1": *plainAdmissionB2.DeepCopy(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {"default/wl-2"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts:            eventCmpOpts,
			wantTASNodeReplacements: map[string]map[string]int{"cq": {"replaced": 1}},
		},
		"failed-node replacement itself is not blocked by spreading": {
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading:                        true,
				features.TASRecomputeAssignmentWithinSchedulingCycle: true,
				features.FairSharingRefill:                           false,
			},
			nodes:           []corev1.Node{nodeB1NotReady, nodeB2},
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{tasFlavor},
			clusterQueues:   []kueue.ClusterQueue{cqPlain},
			workloads: []kueue.Workload{
				*baseRequiredPlain.Clone().Name("wl-existing").Creation(now.Add(-3*time.Minute)).
					ReserveQuotaAt(plainAdmissionB2.DeepCopy(), now).
					AdmittedAt(true, now).
					Obj(),
				*baseRequiredPlain.Clone().Name("wl-replace").Creation(now.Add(-2*time.Minute)).
					UnhealthyNodes("b1-n1").
					ReserveQuotaAt(plainAdmissionB1.DeepCopy(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/wl-replace": *plainAdmissionB2.DeepCopy(),
			},
			eventCmpOpts:            eventCmpOpts,
			wantTASNodeReplacements: map[string]map[string]int{"cq": {"replaced": 1}},
		},
	}

	runScheduleForTASCases(t, []kueue.LocalQueue{localQueue}, now, cases)
}

// TestScheduleTASSpreadingSecondPassNextCycleWhenRecomputeDisabled verifies that
// when TASRecomputeAssignmentWithinSchedulingCycle is disabled, a second-pass
// workload skipped due to a same-cycle Required spreading conflict completes in
// the other block on the next scheduling cycle once its backoff elapses.
func TestScheduleTASSpreadingSecondPassNextCycleWhenRecomputeDisabled(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.TASTopologySpreading:                        true,
		features.TASRecomputeAssignmentWithinSchedulingCycle: false,
		features.FairSharingRefill:                           false,
	})

	now := time.Now().Truncate(time.Second)
	const (
		blockLabel     = "cloud.provider.com/topology-block"
		requiredSpread = `{"rules":[{"topologyKey":"cloud.provider.com/topology-block","maxShareAllowingPlacement":"0.5"}]}`
	)

	topology := utiltestingapi.MakeTopology("block-hostname").
		Levels(blockLabel, corev1.LabelHostname).
		Obj()
	tasFlavor := utiltestingapi.MakeResourceFlavor("tas").
		TopologyName("block-hostname").
		Obj()
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Active(metav1.ConditionTrue).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas").Resource(corev1.ResourceCPU, "8").Obj()).
		AdmissionChecks("prov-check").
		Obj()
	lq := utiltestingapi.MakeLocalQueue("cq", "default").ClusterQueue("cq").Obj()
	nodes := []corev1.Node{
		*testingnode.MakeNode("b1-n1").
			Label(blockLabel, "b1").
			Label(corev1.LabelHostname, "b1-n1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-n1").
			Label(blockLabel, "b2").
			Label(corev1.LabelHostname, "b2-n1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}
	pendingAdmission := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("main").
			Assignment(corev1.ResourceCPU, "tas", "1").
			Count(1).
			DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
			Obj(),
	).Obj()
	base := utiltestingapi.MakeWorkload("wl-1", "default").
		Queue("cq").
		JobUID("job-a").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(blockLabel).
			Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: requiredSpread}).
			Obj()).
		ReserveQuotaAt(pendingAdmission.DeepCopy(), now).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		})
	wl1 := *base.Clone().Name("wl-1").Creation(now.Add(-2 * time.Minute)).Obj()
	wl2 := *base.Clone().Name("wl-2").Creation(now.Add(-time.Minute)).Obj()

	clientBuilder := utiltesting.NewClientBuilder().
		WithLists(
			&kueue.WorkloadList{Items: []kueue.Workload{wl1, wl2}},
			&corev1.NodeList{Items: nodes},
			&kueue.TopologyList{Items: []kueue.Topology{*topology}},
			&kueue.LocalQueueList{Items: []kueue.LocalQueue{*lq}}).
		WithObjects(utiltesting.MakeNamespace("default")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithStatusSubresource(&kueue.Workload{}, &kueue.ClusterQueue{}, &kueue.LocalQueue{})
	_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
	cl := clientBuilder.Build()

	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl)
	fakeClock := testingclock.NewFakeClock(now)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}
	cqCache.AddOrUpdateAdmissionCheck(log, provCheck.DeepCopy())
	cqCache.AddOrUpdateResourceFlavor(log, tasFlavor.DeepCopy())
	cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
	if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
	}
	if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
		t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
		t.Fatalf("Inserting localQueue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
	}

	for _, key := range []client.ObjectKey{client.ObjectKeyFromObject(&wl1), client.ObjectKeyFromObject(&wl2)} {
		var stored kueue.Workload
		if err := cl.Get(ctx, key, &stored); err != nil {
			t.Fatalf("Getting workload %s: %v", key, err)
		}
		cqCache.AddOrUpdateWorkload(ctx, log, &stored)
		if !qManager.QueueSecondPassIfNeeded(ctx, &stored, 0) {
			t.Fatalf("expected workload %s to be queued for a second pass", key)
		}
	}
	fakeClock.Step(time.Second)

	scheduler := New(qManager, cqCache, cl, recorder,
		WithClock(t, fakeClock),
		WithPreemptionExpectations(preemptexpectations.New()))
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
	defer cancel()
	go cqCache.CleanUpOnContext(ctx)
	go qManager.CleanUpOnContext(ctx)

	// Cycle 1: wl-1 completes in b1; wl-2 is skipped instead of violating Required spreading.
	scheduler.schedule(ctx)
	wg.Wait()

	// Step past the 2s exponential backoff for iteration 2 so wl-2 re-enters the queue.
	fakeClock.Step(2 * time.Second)

	// Cycle 2: wl-2 sees wl-1 in b1 and completes in b2.
	scheduler.schedule(ctx)
	wg.Wait()

	wantAssignments := map[workload.Reference]kueue.Admission{
		"default/wl-1": *utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "tas", "1").
				Count(1).
				DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1-n1"}, 1).Obj()).Obj()).
				Obj(),
		).Obj(),
		"default/wl-2": *utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "tas", "1").
				Count(1).
				DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b2-n1"}, 1).Obj()).Obj()).
				Obj(),
		).Obj(),
	}

	gotAssignments := make(map[workload.Reference]kueue.Admission, 2)
	for _, key := range []client.ObjectKey{client.ObjectKeyFromObject(&wl1), client.ObjectKeyFromObject(&wl2)} {
		var got kueue.Workload
		if err := cl.Get(ctx, key, &got); err != nil {
			t.Fatalf("Getting workload %s: %v", key, err)
		}
		if got.Status.Admission == nil {
			t.Fatalf("Workload %s has nil admission", key)
		}
		gotAssignments[workload.Key(&got)] = *got.Status.Admission
	}
	if diff := cmp.Diff(wantAssignments, gotAssignments); diff != "" {
		t.Errorf("Unexpected assignments after two cycles (-want,+got):\n%s", diff)
	}
}
