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
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-base/featuregate"
	"k8s.io/component-base/metrics/testutil"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestNodeFailureReconciler(t *testing.T) {
	testStartTime := time.Now().Truncate(time.Second)
	nodeName := "test-node-name"
	nodeName2 := "test-node-name-2"
	nodeNameUnassigned := "unassigned-node"
	wlName := "test-workload"
	nsName := "default"
	fakeClock := testingclock.NewFakeClock(testStartTime)
	wlKey := types.NamespacedName{Name: wlName, Namespace: nsName}

	baseWorkload := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	baseResourceFlavor := utiltestingapi.MakeResourceFlavor("unit-test-flavor").Obj()

	workloadReassigned := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName2}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	workloadWithUnhealthyNode := baseWorkload.DeepCopy()
	workloadWithUnhealthyNode.Status.UnhealthyNodes = []kueue.UnhealthyNode{{Name: nodeName}}
	workloadWithUnhealthyNodeAndUID := workloadWithUnhealthyNode.DeepCopy()
	workloadWithUnhealthyNodeAndUID.UID = "current-uid"
	workloadWithTwoNodes := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					Count(2).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(
							utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj(),
							utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName2}, 1).Obj(),
						).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	workloadWithTwoExpectedPods := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
			PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
			Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 2).Obj()).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	// workloadWithParallelismOne is an Indexed Job with parallelism 1 and completions above 1:
	// its PodSet count is 1, but its pods have different completion indexes.
	workloadWithParallelismOne := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
			Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	// workloadReadmittedWithReclaimedPod was evicted after index 0 succeeded on nodeName and
	// admitted again for the remaining index only, which is again placed on nodeName.
	workloadReadmittedWithReclaimedPod := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
			PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
			Request(corev1.ResourceCPU, "1").Obj()).
		ReclaimablePods(kueue.ReclaimablePod{Name: kueue.DefaultPodSetName, Count: 1}).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					Count(1).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	now := metav1.NewTime(fakeClock.Now())

	basePod := testingpod.MakePod("test-pod", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		StatusPhase(corev1.PodRunning).
		NodeName(nodeName).
		Obj()

	// indexedPod returns a pod of workloadWithTwoExpectedPods for the given completion index.
	indexedPod := func(name, index string, phase corev1.PodPhase) *testingpod.PodWrapper {
		return testingpod.MakePod(name, nsName).
			Annotation(kueue.WorkloadAnnotation, wlName).
			Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
			Label(batchv1.JobCompletionIndexAnnotation, index).
			Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
			NodeSelector(corev1.LabelHostname, nodeName).
			StatusPhase(phase)
	}

	// scheduledInCurrentAdmission marks a Pod as bound to its node when the
	// workload's current quota reservation was made.
	scheduledInCurrentAdmission := corev1.PodCondition{
		Type:               corev1.PodScheduled,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(testStartTime),
	}

	// succeededPodFromEarlierAdmission is index 0 of workloadReadmittedWithReclaimedPod,
	// which succeeded on nodeName before the workload was evicted.
	succeededPodFromEarlierAdmission := indexedPod("pod-0", "0", corev1.PodSucceeded).
		NodeName(nodeName).
		CreationTimestamp(testStartTime.Add(-time.Hour)).
		StatusConditions(corev1.PodCondition{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(testStartTime.Add(-time.Hour)),
		}).
		Obj()

	// gatedPodOfRemainingIndex is index 1 of workloadReadmittedWithReclaimedPod, created
	// after the second admission and not yet ungated onto nodeName.
	gatedPodOfRemainingIndex := testingpod.MakePod("pod-1", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
		Label(batchv1.JobCompletionIndexAnnotation, "1").
		Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
		TopologySchedulingGate().
		CreationTimestamp(testStartTime).
		StatusPhase(corev1.PodPending).
		Obj()

	pendingPodWithSelector := testingpod.MakePod("pending-pod-selector", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		NodeSelector(corev1.LabelHostname, nodeName).
		StatusPhase(corev1.PodPending).
		Obj()

	gatedPod := testingpod.MakePod("gated-pod", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		TopologySchedulingGate().
		StatusPhase(corev1.PodPending).
		Obj()

	strayPod := testingpod.MakePod("stray-pod", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		NodeSelector(corev1.LabelHostname, nodeNameUnassigned).
		StatusPhase(corev1.PodPending).
		Obj()

	terminatingPod := basePod.DeepCopy()
	terminatingPod.DeletionTimestamp = &now
	terminatingPod.Finalizers = []string{podconstants.PodFinalizer}

	// terminatingIndexedPod is a Running pod of workloadWithTwoExpectedPods that is being deleted.
	terminatingIndexedPod := indexedPod("pod-0-terminating", "0", corev1.PodRunning).NodeName(nodeName).Obj()
	terminatingIndexedPod.DeletionTimestamp = &now
	terminatingIndexedPod.Finalizers = []string{podconstants.PodFinalizer}

	finishedWorkload := baseWorkload.DeepCopy()
	apimeta.SetStatusCondition(&finishedWorkload.Status.Conditions, metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "Finished"})

	evictedWorkload := baseWorkload.DeepCopy()
	apimeta.SetStatusCondition(&evictedWorkload.Status.Conditions, metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: "Evicted"})

	failedPod := basePod.DeepCopy()
	failedPod.Status.Phase = corev1.PodFailed
	failedPod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{FinishedAt: now},
			},
		},
	}

	deviceTaintEvictedCondition := corev1.PodCondition{
		Type:   corev1.DisruptionTarget,
		Status: corev1.ConditionTrue,
		Reason: "DeletionByDeviceTaintManager",
	}
	deviceTaintEvictedPod := terminatingPod.DeepCopy()
	deviceTaintEvictedPod.Status.Conditions = append(deviceTaintEvictedPod.Status.Conditions, deviceTaintEvictedCondition)

	deviceTaintEvictedFailedPod := failedPod.DeepCopy()
	deviceTaintEvictedFailedPod.DeletionTimestamp = &now
	deviceTaintEvictedFailedPod.Finalizers = []string{podconstants.PodFinalizer}
	deviceTaintEvictedFailedPod.Status.Conditions = append(deviceTaintEvictedFailedPod.Status.Conditions, deviceTaintEvictedCondition)

	schedulerPreemptedPod := terminatingPod.DeepCopy()
	schedulerPreemptedPod.Status.Conditions = append(schedulerPreemptedPod.Status.Conditions, corev1.PodCondition{
		Type:   corev1.DisruptionTarget,
		Status: corev1.ConditionTrue,
		Reason: corev1.PodReasonPreemptionByScheduler,
	})

	secondRunningPod := basePod.DeepCopy()
	secondRunningPod.Name = "test-pod-2"

	replacementPod := basePod.DeepCopy()
	replacementPod.Name = "test-pod-3"

	workloadTolerating := func(count int, toleration corev1.Toleration) *kueue.Workload {
		return utiltestingapi.MakeWorkload(wlName, nsName).
			Finalizers(kueue.ResourceInUseFinalizerName).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, count).
				Request(corev1.ResourceCPU, "1").
				Toleration(toleration).
				Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, int32(count)).Obj()).
							Obj()).
						Obj()).
					Obj(), testStartTime,
			).
			AdmittedAt(true, testStartTime).
			Obj()
	}

	baseNode := testingnode.MakeNode(nodeName)
	unassignedNode := testingnode.MakeNode(nodeNameUnassigned)
	// The TopologyAssignment refers to the node by its kubernetes.io/hostname
	// label, which can differ from the Node name.
	nodeObjectName := "node-object-name"
	nodeWithDifferentName := testingnode.MakeNode(nodeObjectName).Label(corev1.LabelHostname, nodeName)
	workloadWithTwoNodesAndQueue := workloadWithTwoNodes.DeepCopy()
	workloadWithTwoNodesAndQueue.Spec.QueueName = "lq"
	cqKind := configapi.SourceKindClusterQueue
	lqKind := configapi.SourceKindLocalQueue

	podOnNodeWithDifferentName := basePod.DeepCopy()
	podOnNodeWithDifferentName.Spec.NodeName = nodeObjectName
	// kubernetes.io/hostname is not guaranteed to be unique, so two Nodes can
	// carry the value a TopologyAssignment refers to.
	duplicateNodeNotReady := "duplicate-node-a"
	duplicateNodeReady := "duplicate-node-b"
	podOnDuplicateReadyNode := basePod.DeepCopy()
	podOnDuplicateReadyNode.Spec.NodeName = duplicateNodeReady

	readyNode := baseNode.Clone().StatusConditions(corev1.NodeCondition{
		Type:               corev1.NodeReady,
		Status:             corev1.ConditionTrue,
		LastTransitionTime: now}).Obj()
	jobOwner := metav1.OwnerReference{APIVersion: "batch/v1", Kind: "Job", Name: "train", UID: "job-uid", Controller: new(true)}
	admittedBefore := metav1.NewTime(testStartTime.Add(-3 * time.Minute))
	// lateEvictedPod was created after admittedBefore, and evicted by a device
	// taint one minute before the test starts.
	lateEvictedPod := deviceTaintEvictedPod.DeepCopy()
	lateEvictedPod.UID = "late-pod-uid"
	lateEvictedPod.OwnerReferences = []metav1.OwnerReference{jobOwner}
	lateEvictedPod.CreationTimestamp = metav1.NewTime(testStartTime.Add(-2 * time.Minute))
	lateEvictedPod.DeletionTimestamp = new(metav1.NewTime(testStartTime.Add(-time.Minute)))
	lateEvictedPod.Status.Conditions = []corev1.PodCondition{deviceTaintEvictedCondition}
	lateEvictedPod.Status.Conditions[0].LastTransitionTime = *lateEvictedPod.DeletionTimestamp

	// The Job was deleted and created again with the same name when the test starts.
	recreatedWorkload := baseWorkload.DeepCopy()
	recreatedWorkload.UID = "new-workload-uid"
	recreatedWorkload.CreationTimestamp = now
	recreatedWorkload.OwnerReferences = []metav1.OwnerReference{jobOwner}
	recreatedWorkload.OwnerReferences[0].UID = "new-job-uid"
	podWithoutOwner := lateEvictedPod.DeepCopy()
	podWithoutOwner.OwnerReferences = nil
	// The Pod of the deleted Job is evicted in the second the new workload is created.
	podOfDeletedJob := lateEvictedPod.DeepCopy()
	podOfDeletedJob.CreationTimestamp = now
	podOfDeletedJob.DeletionTimestamp = &now
	podOfDeletedJob.Status.Conditions[0].LastTransitionTime = now

	// The workload was evicted, and admitted again when the test starts.
	readmittedWorkload := baseWorkload.DeepCopy()
	readmittedWorkload.UID = "workload-uid"
	readmittedWorkload.CreationTimestamp = admittedBefore
	readmittedWorkload.OwnerReferences = []metav1.OwnerReference{jobOwner}
	readmittedEvictedCond := metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionFalse, Reason: "QuotaReserved", Message: "Previously: evicted", LastTransitionTime: now}
	apimeta.SetStatusCondition(&readmittedWorkload.Status.Conditions, readmittedEvictedCond)

	// The workload reserved quota again when the test starts without being
	// evicted, as after it was on hold.
	requeuedWorkload := baseWorkload.DeepCopy()
	requeuedWorkload.UID = "workload-uid"
	requeuedWorkload.CreationTimestamp = admittedBefore
	requeuedWorkload.OwnerReferences = []metav1.OwnerReference{jobOwner}

	elasticWorkload := baseWorkload.DeepCopy()
	elasticWorkload.Annotations = map[string]string{constants.ElasticJobAnnotation: "true", kueue.WorkloadSliceNameAnnotation: wlName}
	podOfElasticWorkload := deviceTaintEvictedPod.DeepCopy()
	podOfElasticWorkload.Annotations[kueue.WorkloadSliceNameAnnotation] = wlName

	cordonedNode := readyNode.DeepCopy()
	cordonedNode.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}}

	// The retry of evictedRetriedPod succeeded on the same node.
	evictedRetriedPod := indexedPod("evicted-pod", "0", corev1.PodRunning).NodeName(nodeName).
		StatusConditions(scheduledInCurrentAdmission, deviceTaintEvictedCondition).Obj()
	evictedRetriedPod.DeletionTimestamp = &now
	evictedRetriedPod.Finalizers = []string{podconstants.PodFinalizer}
	succeededRetryPod := indexedPod("retry-pod", "0", corev1.PodSucceeded).NodeName(nodeName).
		StatusConditions(scheduledInCurrentAdmission).Obj()
	evictedRetriedPodWithoutKeep := evictedRetriedPod.DeepCopy()
	delete(evictedRetriedPodWithoutKeep.Annotations, kueue.PodSetFailedNodeWithSucceededPodsAnnotation)
	succeededRetryPodWithoutKeep := succeededRetryPod.DeepCopy()
	delete(succeededRetryPodWithoutKeep.Annotations, kueue.PodSetFailedNodeWithSucceededPodsAnnotation)

	// The device taint eviction controller set DisruptionTarget on the running
	// Pod when the test starts, but did not delete it.
	disruptedRunningPod := basePod.DeepCopy()
	disruptedRunningPod.UID = "disrupted-pod-uid"
	disruptedRunningPod.Status.Conditions = []corev1.PodCondition{deviceTaintEvictedCondition}
	disruptedRunningPod.Status.Conditions[0].LastTransitionTime = now
	// The eviction was canceled, but the Pod succeeded with the condition left.
	succeededDisruptedPod := disruptedRunningPod.DeepCopy()
	succeededDisruptedPod.Status.Phase = corev1.PodSucceeded
	cancelDisruptionAndSucceed := func(ctx context.Context, t *testing.T, cl client.Client) {
		pod := &corev1.Pod{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(disruptedRunningPod), pod); err != nil {
			t.Fatalf("Failed to get the pod: %v", err)
		}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(testStartTime.Add(2 * time.Minute))}}
		pod.Status.Phase = corev1.PodSucceeded
		if err := cl.Status().Update(ctx, pod); err != nil {
			t.Fatalf("Failed to update the pod status: %v", err)
		}
	}

	tests := map[string]struct {
		initObjs            []client.Object
		reconcileRequests   []reconcile.Request
		customLabels        []configapi.ControllerMetricsCustomLabel
		wantUnhealthyNodes  []kueue.UnhealthyNode
		wantEvictedCond     *metav1.Condition
		wantEvictedCQLabels []string
		wantEvictedLQLabels []string
		wantEventReason     string
		wantPatchedPods     []string
		// wantTASNodeReplacements is a map of (cluster_queue, result) -> expected
		// counter value for the tas_node_replacements_total metric.
		wantTASNodeReplacements map[string]map[string]int
		// cqTeam, when set, configures a "team" custom ClusterQueue metric label with this value.
		cqTeam            string
		featureGates      map[featuregate.Feature]bool
		wantUnpatchedPods []string
		// beforeReconcile runs before the reconcile request with the same index.
		beforeReconcile map[int]func(context.Context, *testing.T, client.Client)
		// podDeleteEvents are passed to the Pod event handler before the first reconcile.
		podDeleteEvents []*corev1.Pod
		// podUpdateEvents are passed to the Pod event handler before the first reconcile.
		podUpdateEvents []*corev1.Pod
		// initDeviceTaintMarks prepares the device taint marks before the first reconcile.
		initDeviceTaintMarks func(*deviceTaintMarks)
		wantMarked           bool
		// failUnhealthyNodeAdds is the number of status patches adding the node that fail.
		failUnhealthyNodeAdds int
		// wantErrorAt lists the reconcile requests that return an error.
		wantErrorAt map[int]bool
		// ignoreUnhealthyNodes is used only when we expect the unhealthy nodes list to be cleared.
		// Patching the status in tests (via fake client and strategic merge interceptor)
		// doesn't correctly handle clearing the list.
		ignoreUnhealthyNodes bool
		injectPatchError     bool
	}{
		"Node Found and Healthy - not marked as unavailable": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node becomes healthy, it is removed from the list of nodes to replace": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithUnhealthyNode.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:    []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes:   nil,
			ignoreUnhealthyNodes: true,
		},
		"Node Ready, hostname label differs from Node name, reconciled by hostname - not marked as unavailable": {
			initObjs: []client.Object{
				nodeWithDifferentName.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				podOnNodeWithDifferentName.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node NotReady, hostname label differs from Node name - marked as unavailable by hostname": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
			initObjs: []client.Object{
				nodeWithDifferentName.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				podOnNodeWithDifferentName.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, hostname label differs from Node name, pod running on the Node - not marked (ReplaceNodeOnPodTermination)": {
			initObjs: []client.Object{
				nodeWithDifferentName.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				podOnNodeWithDifferentName.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Two Nodes share the hostname label - neither Node is evaluated": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
			initObjs: []client.Object{
				testingnode.MakeNode(duplicateNodeNotReady).Label(corev1.LabelHostname, nodeName).
					StatusConditions(corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionFalse,
						LastTransitionTime: now}).Obj(),
				testingnode.MakeNode(duplicateNodeReady).Label(corev1.LabelHostname, nodeName).
					StatusConditions(corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionTrue,
						LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				podOnDuplicateReadyNode.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node Found and Unhealthy (NotReady), ReplaceNodeOnPodTermination feature gate off - marked as unavailable immediately": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, pod running - not marked": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node NotReady, pod terminating, ReplaceNodeOnPodTermination off - marked": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				terminatingPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, pod terminating, marked as unavailable": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				terminatingPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, another workload's running pod does not prevent replacement": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				failedPod.DeepCopy(),
				testingpod.MakePod("other-workload-pod", nsName).
					Annotation(kueue.WorkloadAnnotation, "other-workload").
					NodeName(nodeName).StatusPhase(corev1.PodRunning).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, an unmanaged running pod does not prevent replacement": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				failedPod.DeepCopy(),
				testingpod.MakePod("unmanaged-pod", nsName).
					NodeName(nodeName).StatusPhase(corev1.PodRunning).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, pod failed, marked as unavailable": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				failedPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, 2 succeeded pods, 1 running pod -> waits": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				testingpod.MakePod("succeeded-pod-1", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).Obj(),
				testingpod.MakePod("succeeded-pod-2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).Obj(),
				testingpod.MakePod("running-pod-2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodRunning).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node NotReady, 2 succeeded pods, 1 pending pod, 1 failed pod -> waits": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				testingpod.MakePod("succeeded-pod-1", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).Obj(),
				testingpod.MakePod("succeeded-pod-2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).Obj(),
				testingpod.MakePod("pending-pod-2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodPending).Obj(),
				testingpod.MakePod("failed-pod-2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).StatusPhase(corev1.PodFailed).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node Deleted - marked as unavailable": {
			initObjs: []client.Object{
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node Deleted, late pod exists for reassigned workload -> UnhealthyNodes not polluted": {
			initObjs: []client.Object{
				workloadReassigned,
				testingpod.MakePod("late-pod", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					NodeSelector(corev1.LabelHostname, nodeName).
					StatusPhase(corev1.PodPending).
					Obj(),
			},
			reconcileRequests:    []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes:   nil,
			ignoreUnhealthyNodes: false,
		},
		"NodeReady missing, late pod exists for reassigned workload -> UnhealthyNodes not polluted": {
			initObjs: []client.Object{
				testingnode.MakeNode(nodeName).Obj(),
				workloadReassigned,
				testingpod.MakePod("late-pod", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					NodeSelector(corev1.LabelHostname, nodeName).
					StatusPhase(corev1.PodPending).
					Obj(),
			},
			reconcileRequests:    []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes:   nil,
			ignoreUnhealthyNodes: false,
		},
		"Node NotReady, patch fails during removal -> UnhealthyNodes not polluted": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadReassigned,
				testingpod.MakePod("late-pod", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					NodeSelector(corev1.LabelHostname, nodeName).
					StatusPhase(corev1.PodPending).
					Obj(),
			},
			reconcileRequests:    []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes:   nil,
			ignoreUnhealthyNodes: false,
			injectPatchError:     true,
		},
		"Two Nodes Unhealthy (NotReady) - workload evicted": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseNode.Clone().Name(nodeName2).StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoNodes.DeepCopy(),
				testingpod.MakePod("pod1", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).Obj(),
				testingpod.MakePod("pod2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName2).Obj(),
			},
			reconcileRequests: []reconcile.Request{
				{Name: nodeName},
				{Name: nodeName2},
			},
			wantUnhealthyNodes: nil,
			wantEvictedCond: &metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedDueToNodeFailures,
				Message: fmt.Sprintf(nodeMultipleFailuresEvictionMessageFormat, nodeName+", "+nodeName2),
			},
			wantTASNodeReplacements: map[string]map[string]int{
				"cq": {
					string(metrics.TASNodeReplacementResultMultipleNodeFailures): 1,
				},
			},
			ignoreUnhealthyNodes: true,
		},
		"Two Nodes Unhealthy (NotReady), custom ClusterQueue metric label - workload evicted": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
			cqTeam:       "ml",
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseNode.Clone().Name(nodeName2).StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoNodes.DeepCopy(),
				testingpod.MakePod("pod1", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName).Obj(),
				testingpod.MakePod("pod2", nsName).Annotation(kueue.WorkloadAnnotation, wlName).NodeName(nodeName2).Obj(),
			},
			reconcileRequests: []reconcile.Request{
				{Name: nodeName},
				{Name: nodeName2},
			},
			wantUnhealthyNodes: nil,
			wantEvictedCond: &metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedDueToNodeFailures,
				Message: fmt.Sprintf(nodeMultipleFailuresEvictionMessageFormat, nodeName+", "+nodeName2),
			},
			wantTASNodeReplacements: map[string]map[string]int{
				"cq": {
					string(metrics.TASNodeReplacementResultMultipleNodeFailures): 1,
				},
			},
			ignoreUnhealthyNodes: true,
		},
		"Node has untolerated NoExecute taint -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates:       map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
		},
		"Node has NoExecute taint with TolerationSeconds -> Healthy (wait for eviction)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Toleration(corev1.Toleration{
							Key:               "foo",
							Effect:            corev1.TaintEffectNoExecute,
							Operator:          corev1.TolerationOpExists,
							TolerationSeconds: new(int64(300)),
						}).
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node has NoExecute taint with TolerationSeconds, pod terminating -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Toleration(corev1.Toleration{
							Key:               "foo",
							Effect:            corev1.TaintEffectNoExecute,
							Operator:          corev1.TolerationOpExists,
							TolerationSeconds: new(int64(300)),
						}).
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
				terminatingPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoExecute taint, ReplaceNodeOnPodTermination on, pod running -> Healthy (wait)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node has untolerated NoExecute taint, ReplaceNodeOnPodTermination on, pod terminating -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
				terminatingPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoExecute taint, ReplaceNodeOnPodTermination on, no pods -> Unhealthy (immediate)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoExecute taint, ReplaceNodeOnPodTermination off -> Unhealthy (Immediate)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates:       map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
		},
		"Node has NoExecute taint with TolerationSeconds, ReplaceNodeOnPodTermination off -> Healthy (wait for eviction)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Toleration(corev1.Toleration{
							Key:               "foo",
							Effect:            corev1.TaintEffectNoExecute,
							Operator:          corev1.TolerationOpExists,
							TolerationSeconds: new(int64(300)),
						}).
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates:       map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
		},
		"Node has NoExecute taint with TolerationSeconds, ReplaceNodeOnPodTermination off, pod terminating -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Toleration(corev1.Toleration{
							Key:               "foo",
							Effect:            corev1.TaintEffectNoExecute,
							Operator:          corev1.TolerationOpExists,
							TolerationSeconds: new(int64(300)),
						}).
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
				terminatingPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates:       map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
		},
		"Node has NoExecute taint and pods missing -> Unhealthy (immediate)": {
			initObjs: []client.Object{
				testingnode.MakeNode(nodeName).
					Taints(corev1.Taint{
						Key:    "key1",
						Value:  "value1",
						Effect: corev1.TaintEffectNoExecute,
					}).
					StatusConditions(corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionTrue,
						LastTransitionTime: now,
					}).
					Obj(),
				baseWorkload.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has NoSchedule taint, ReplaceNodeOnPodTermination on, pod running -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node has NoSchedule taint, ReplaceNodeOnPodTermination off, pod running -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates:       map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
		},
		"Node has NoSchedule taint, tolerated -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Toleration(corev1.Toleration{
							Key:      "foo",
							Effect:   corev1.TaintEffectNoSchedule,
							Operator: corev1.TolerationOpExists,
						}).
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node has NoSchedule taint tolerated by assigned ResourceFlavor -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				utiltestingapi.MakeResourceFlavor("rf-toleration-flavor").
					Toleration(corev1.Toleration{
						Key:      "foo",
						Effect:   corev1.TaintEffectNoSchedule,
						Operator: corev1.TolerationOpExists,
					}).
					Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "rf-toleration-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Assigned node gets NoSchedule taint tolerated by AdmissionCheck PodSetUpdate -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: kueue.DefaultPodSetName,
								Tolerations: []corev1.Toleration{
									{
										Key:      "foo",
										Effect:   corev1.TaintEffectNoSchedule,
										Operator: corev1.TolerationOpExists,
									},
								},
							},
						},
					}).
					Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node Ready, pod evicted by a device taint is terminating -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint has terminated -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedFailedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint, replacement pod pending on the node -> Unhealthy, pending pod patched": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				pendingPodWithSelector.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantPatchedPods:    []string{pendingPodWithSelector.Name},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint, another pod of the workload running on the node -> Healthy (wait)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
				pendingPodWithSelector.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			wantMarked:         true,
			wantUnpatchedPods:  []string{pendingPodWithSelector.Name},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint, another pod of the workload running on the node, ReplaceNodeOnPodTermination off -> Healthy (wait)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.TASReplaceNodeOnPodTermination:      false,
			},
		},
		"Node Ready, pod evicted by a device taint while another pod of the workload runs on the node, evicted pod gone before the other pod stops -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					finishPodTermination(nsName, deviceTaintEvictedPod.Name)(ctx, t, cl)
					setPodPhase(nsName, secondRunningPod.Name, corev1.PodSucceeded)(ctx, t, cl)
				},
			},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint while another pod of the workload runs on the node, replacement pod runs on the node -> Healthy (wait)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					finishPodTermination(nsName, deviceTaintEvictedPod.Name)(ctx, t, cl)
					if err := cl.Create(ctx, replacementPod.DeepCopy()); err != nil {
						t.Fatalf("Failed to create the replacement pod: %v", err)
					}
				},
			},
			wantUnhealthyNodes: nil,
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint while another pod of the workload runs on the node, replacement pod runs on the node, then all pods stop -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					finishPodTermination(nsName, deviceTaintEvictedPod.Name)(ctx, t, cl)
					if err := cl.Create(ctx, replacementPod.DeepCopy()); err != nil {
						t.Fatalf("Failed to create the replacement pod: %v", err)
					}
				},
				2: func(ctx context.Context, t *testing.T, cl client.Client) {
					setPodPhase(nsName, secondRunningPod.Name, corev1.PodSucceeded)(ctx, t, cl)
					setPodPhase(nsName, replacementPod.Name, corev1.PodSucceeded)(ctx, t, cl)
				},
			},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint is gone before the node is replaced -> stays Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile:    map[int]func(context.Context, *testing.T, client.Client){1: finishPodTermination(nsName, deviceTaintEvictedPod.Name)},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			// Removing the node from unhealthyNodes fails the second reconcile.
			injectPatchError: true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, device taint mark, node removed from unhealthyNodes before seen there, pod gone -> not marked again": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					finishPodTermination(nsName, deviceTaintEvictedPod.Name)(ctx, t, cl)
					updateWorkloadStatus(wlKey, func(wl *kueue.Workload) { wl.Status.UnhealthyNodes = nil })(ctx, t, cl)
				},
			},
			wantUnhealthyNodes: nil,
			// The mark keeps the reported Pod, so that a late event for it does not mark the node again.
			wantMarked: true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, device taint mark, workload moved off the node with a failed pod left pinned -> mark dropped": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				pendingPodWithSelector.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					finishPodTermination(nsName, deviceTaintEvictedPod.Name)(ctx, t, cl)
					updateWorkloadStatus(wlKey, func(wl *kueue.Workload) {
						wl.Status.Admission = workloadReassigned.Status.Admission.DeepCopy()
						wl.Status.UnhealthyNodes = nil
					})(ctx, t, cl)
				},
			},
			wantUnhealthyNodes: nil,
			wantPatchedPods:    []string{pendingPodWithSelector.Name},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Device taint eviction followed by another node failure drops the workload's mark on the first node": {
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.TASReplaceMultipleFailedNodes:       false,
			},
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoNodes.DeepCopy(),
			},
			podDeleteEvents:   []*corev1.Pod{deviceTaintEvictedPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName2}},
			wantEvictedCond: &metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedDueToNodeFailures,
				Message: fmt.Sprintf(nodeMultipleFailuresEvictionMessageFormat, nodeName+", "+nodeName2),
			},
			ignoreUnhealthyNodes: true,
		},
		"Device taint eviction on a second failed node drops the mark when the workload is evicted": {
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.TASReplaceMultipleFailedNodes:       false,
			},
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithTwoNodes.DeepCopy(),
			},
			podDeleteEvents:   []*corev1.Pod{deviceTaintEvictedPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName2}, {Name: nodeName}},
			wantEvictedCond: &metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedDueToNodeFailures,
				Message: fmt.Sprintf(nodeMultipleFailuresEvictionMessageFormat, nodeName2+", "+nodeName),
			},
			ignoreUnhealthyNodes: true,
		},
		"Node deleted, device taint mark -> Unhealthy, mark dropped": {
			initObjs:           []client.Object{baseWorkload.DeepCopy()},
			podDeleteEvents:    []*corev1.Pod{deviceTaintEvictedPod.DeepCopy()},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, device taint mark, workload finished -> mark dropped": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: updateWorkloadStatus(wlKey, func(wl *kueue.Workload) {
					apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "Finished"})
				}),
			},
			ignoreUnhealthyNodes: true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node has NoSchedule taint tolerated permanently, pod evicted by a device taint is terminating -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadTolerating(1, corev1.Toleration{Key: "foo", Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpExists}),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node has NoExecute taint tolerated temporarily, pod evicted by a device taint, another pod running -> Healthy, pending pod patched": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				workloadTolerating(2, corev1.Toleration{Key: "foo", Effect: corev1.TaintEffectNoExecute, Operator: corev1.TolerationOpExists, TolerationSeconds: new(int64(300))}),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
				pendingPodWithSelector.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			wantPatchedPods:    []string{pendingPodWithSelector.Name},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, already in unhealthyNodes without a device taint eviction, no pods -> removed": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithUnhealthyNode.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			// The injected error on removal shows that the reconcile removes the node.
			injectPatchError: true,
			wantErrorAt:      map[int]bool{0: true},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node has untolerated NoSchedule taint, pod evicted by a device taint, another pod running -> Healthy, pending pod patched": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
				secondRunningPod.DeepCopy(),
				pendingPodWithSelector.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			wantPatchedPods:    []string{pendingPodWithSelector.Name},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint, TASReplaceNodeOnDeviceTaintEviction off -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			podDeleteEvents:    []*corev1.Pod{deviceTaintEvictedPod.DeepCopy()},
			wantUnhealthyNodes: nil,
		},
		"Node Ready, pod evicted by a device taint, TASFailedNodeReplacement off -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			podDeleteEvents:    []*corev1.Pod{deviceTaintEvictedPod.DeepCopy()},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASFailedNodeReplacement:       false,
				features.TASReplaceNodeOnPodTermination: false,
			},
		},
		"Node Ready, pod evicted by a device taint, TASReplaceNodeOnNodeTaints off -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.TASReplaceNodeOnNodeTaints:          false,
			},
		},
		"Node Ready, pod evicted by a device taint is gone before the first reconcile, Pod handler saw it -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
			},
			podDeleteEvents:    []*corev1.Pod{deviceTaintEvictedPod.DeepCopy()},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, terminating pod evicted by a device taint was created before the workload of the same name -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), recreatedWorkload.DeepCopy(), podWithoutOwner.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, Pod handler saw a pod evicted by a device taint from a deleted Job of the same name in the second the workload was created -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), recreatedWorkload.DeepCopy()},
			podDeleteEvents:   []*corev1.Pod{podOfDeletedJob.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, Pod handler saw a pod evicted by a device taint before the workload was admitted again -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), readmittedWorkload.DeepCopy()},
			podDeleteEvents:   []*corev1.Pod{lateEvictedPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			wantEvictedCond:   &readmittedEvictedCond,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint before the workload reserved quota again without an eviction -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), requeuedWorkload.DeepCopy(), lateEvictedPod.DeepCopy()},
			podDeleteEvents:   []*corev1.Pod{lateEvictedPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, Pod handler saw a pod of an elastic workload evicted by a device taint -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), elasticWorkload.DeepCopy()},
			podDeleteEvents:   []*corev1.Pod{podOfElasticWorkload.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"Node Ready, terminating pod of an elastic workload evicted by a device taint -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), elasticWorkload.DeepCopy(), podOfElasticWorkload.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"Node Ready, pod evicted by a device taint, its retry succeeded on the node -> Healthy, also after the pods are gone": {
			initObjs:          []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy(), evictedRetriedPod.DeepCopy(), succeededRetryPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					finishPodTermination(nsName, evictedRetriedPod.Name)(ctx, t, cl)
					if err := cl.Delete(ctx, succeededRetryPod.DeepCopy()); err != nil {
						t.Fatalf("Failed to delete the succeeded pod: %v", err)
					}
				},
			},
			wantMarked: true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node cordoned, pod evicted by a device taint, its retry succeeded on the node -> Healthy, also after the pods are gone and the node is uncordoned": {
			initObjs:          []client.Object{cordonedNode, baseWorkload.DeepCopy(), succeededRetryPod.DeepCopy()},
			podDeleteEvents:   []*corev1.Pod{evictedRetriedPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: func(ctx context.Context, t *testing.T, cl client.Client) {
					if err := cl.Delete(ctx, succeededRetryPod.DeepCopy()); err != nil {
						t.Fatalf("Failed to delete the succeeded pod: %v", err)
					}
					node := &corev1.Node{}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(cordonedNode), node); err != nil {
						t.Fatalf("Failed to get the node: %v", err)
					}
					node.Spec.Taints = nil
					if err := cl.Update(ctx, node); err != nil {
						t.Fatalf("Failed to uncordon the node: %v", err)
					}
				},
			},
			wantMarked: true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, in unhealthyNodes after a device taint eviction, retry of the evicted pod succeeded on the node -> removed": {
			initObjs: []client.Object{readyNode.DeepCopy(), workloadWithUnhealthyNode.DeepCopy(), evictedRetriedPod.DeepCopy(), succeededRetryPod.DeepCopy()},
			initDeviceTaintMarks: func(m *deviceTaintMarks) {
				m.recordEvictedPod(nodeName, workloadWithUnhealthyNode, evictedRetriedPod.UID)
				m.markNodeReported(nodeName, wlKey)
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			// The injected error on removal shows that the reconcile removes the node.
			injectPatchError: true,
			wantErrorAt:      map[int]bool{0: true},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint, its retry succeeded on the node, pods not annotated with Keep -> Unhealthy": {
			initObjs:           []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy(), evictedRetriedPodWithoutKeep.DeepCopy(), succeededRetryPodWithoutKeep.DeepCopy()},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod evicted by a device taint, its retry succeeded on the node, TASKeepNodeWithSucceededPods disabled -> Unhealthy": {
			initObjs:           []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy(), evictedRetriedPod.DeepCopy(), succeededRetryPod.DeepCopy()},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
				features.TASKeepNodeWithSucceededPods:        false,
			},
		},
		"Node Ready, device taint eviction of a running pod cancelled, then the pod succeeds -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy(), disruptedRunningPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile:   map[int]func(context.Context, *testing.T, client.Client){1: cancelDisruptionAndSucceed},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, Pod handler saw a running pod evicted by a device taint, eviction cancelled, then the pod succeeds -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy(), disruptedRunningPod.DeepCopy()},
			podUpdateEvents:   []*corev1.Pod{disruptedRunningPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			beforeReconcile:   map[int]func(context.Context, *testing.T, client.Client){0: cancelDisruptionAndSucceed},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod succeeded with the device taint eviction condition but was never deleted -> Healthy": {
			initObjs:          []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy(), succeededDisruptedPod.DeepCopy()},
			podUpdateEvents:   []*corev1.Pod{succeededDisruptedPod.DeepCopy()},
			reconcileRequests: []reconcile.Request{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, Pod handler saw the final delete of a running pod evicted by a device taint -> Unhealthy": {
			initObjs:           []client.Object{readyNode.DeepCopy(), baseWorkload.DeepCopy()},
			podDeleteEvents:    []*corev1.Pod{disruptedRunningPod.DeepCopy()},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, adding the node to unhealthyNodes fails, evicted pod gone before the retry -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests:     []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			beforeReconcile:       map[int]func(context.Context, *testing.T, client.Client){1: finishPodTermination(nsName, deviceTaintEvictedPod.Name)},
			failUnhealthyNodeAdds: 1,
			wantErrorAt:           map[int]bool{0: true},
			wantUnhealthyNodes:    []kueue.UnhealthyNode{{Name: nodeName}},
			wantMarked:            true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, device taint mark, node removed from unhealthyNodes before seen there, evicted pod still terminating -> not marked again": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}},
			// unhealthyNodes is cleared while the node stays in the topology assignment.
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				1: updateWorkloadStatus(wlKey, func(wl *kueue.Workload) { wl.Status.UnhealthyNodes = nil }),
			},
			wantUnhealthyNodes: nil,
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, device taint mark, node seen in unhealthyNodes and then removed, evicted pod still terminating -> not marked again": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}, {Name: nodeName}},
			// unhealthyNodes is cleared while the node stays in the topology assignment.
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				2: updateWorkloadStatus(wlKey, func(wl *kueue.Workload) { wl.Status.UnhealthyNodes = nil }),
			},
			wantUnhealthyNodes: nil,
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, device taint mark, unhealthyNodes cleared while the node stays assigned, new pod finishes while the evicted pod is still terminating -> not marked again": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				deviceTaintEvictedPod.DeepCopy(),
			},
			reconcileRequests: []reconcile.Request{{Name: nodeName}, {Name: nodeName}, {Name: nodeName}, {Name: nodeName}},
			beforeReconcile: map[int]func(context.Context, *testing.T, client.Client){
				// unhealthyNodes is cleared while the node stays assigned, and a new pod runs there.
				2: func(ctx context.Context, t *testing.T, cl client.Client) {
					updateWorkloadStatus(wlKey, func(wl *kueue.Workload) { wl.Status.UnhealthyNodes = nil })(ctx, t, cl)
					if err := cl.Create(ctx, secondRunningPod.DeepCopy()); err != nil {
						t.Fatalf("Failed to create the new pod: %v", err)
					}
				},
				3: setPodPhase(nsName, secondRunningPod.Name, corev1.PodSucceeded),
			},
			wantUnhealthyNodes: nil,
			wantMarked:         true,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, in unhealthyNodes, device taint mark of a deleted workload with the same name -> mark ignored, node removed": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				workloadWithUnhealthyNodeAndUID.DeepCopy(),
			},
			initDeviceTaintMarks: func(m *deviceTaintMarks) {
				deleted := baseWorkload.DeepCopy()
				deleted.UID = "deleted-uid"
				m.recordEvictedPod(nodeName, deleted, "evicted-pod-uid")
				m.markNodeReported(nodeName, wlKey)
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			// The injected error on removal shows that the reconcile removes the node.
			injectPatchError: true,
			wantErrorAt:      map[int]bool{0: true},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node Ready, pod preempted by the scheduler is terminating -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				schedulerPreemptedPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnDeviceTaintEviction: true,
			},
		},
		"Node NotReady, pod pending (assigned via nodeSelector) -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				pendingPodWithSelector,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, pod pending (gated by TopologySchedulingGate) -> Unhealthy (immediate)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				gatedPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoExecute taint, pod pending (assigned via nodeSelector) -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
				pendingPodWithSelector,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoExecute taint, pod pending (gated by TopologySchedulingGate) -> Unhealthy (immediate)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoExecute}).Obj(),
				baseWorkload.DeepCopy(),
				gatedPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node NotReady, pod pending, no hostname topology level -> Healthy (ignore)": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"rack"}).
									Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"rack-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), testStartTime,
					).
					AdmittedAt(true, testStartTime).
					Obj(),
				testingpod.MakePod("pending-pod-rack", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					NodeSelector("rack", "rack-1").
					StatusPhase(corev1.PodPending).
					Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node has NoSchedule taint, pod is Pending and on node, ReplaceNodeOnPodTermination on -> Unhealthy, pod patched": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("pending-pod", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					NodeSelector(corev1.LabelHostname, nodeName).
					StatusPhase(corev1.PodPending).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantPatchedPods:    []string{"pending-pod"},
		},
		"Node has NoSchedule taint, multiple pending pods, only matching one patched": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseNode.Clone().Name(nodeName2).StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName2).Obj(),
				workloadWithTwoNodes.DeepCopy(),
				testingpod.MakePod("pending-pod-1", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					NodeSelector(corev1.LabelHostname, nodeName).
					StatusPhase(corev1.PodPending).Obj(),
				testingpod.MakePod("pending-pod-2", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					NodeSelector(corev1.LabelHostname, nodeName2).
					StatusPhase(corev1.PodPending).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantPatchedPods:    []string{"pending-pod-1"},
		},
		"Node has untolerated NoSchedule taint, pod is Gated -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				gatedPod,
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoSchedule taint, workload has no pods at all -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
		},
		"Node has untolerated NoSchedule taint, all assigned pods succeeded, Pod not annotated with Keep -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("succeeded-pod", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, all assigned pods succeeded, Pod annotated with Replace -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("succeeded-pod", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsReplace).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, all assigned pods succeeded -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("succeeded-pod", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, both assigned indexes succeeded -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, both assigned indexes succeeded, TASKeepNodeWithSucceededPods disabled -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   false,
			},
		},
		"Node has untolerated NoSchedule taint, 1 of 2 assigned indexes succeeded and the other is not created -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, two succeeded pods for the same index and the other index is not created -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0-a", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-0-b", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, an index failed and its retry succeeded on the node -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0-a", "0", corev1.PodFailed).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-0-b", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, a succeeded index and an index pending by node selector -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodPending).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, an index succeeded while another Pod of the same index is pending by node selector -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0-a", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-0-b", "0", corev1.PodPending).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			wantPatchedPods:    []string{"pod-0-b"},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, a Pod being deleted and a succeeded Pod of the same index -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				terminatingIndexedPod.DeepCopy(),
				indexedPod("pod-0-b", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, a Pod being deleted and no succeeded Pod of the same index -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				terminatingIndexedPod.DeepCopy(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, PodSet count 1, index 0 succeeded and index 1 failed -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithParallelismOne.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodFailed).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node NotReady, PodSet count 1, index 0 succeeded and index 1 was failed by Kueue before it was bound -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadWithParallelismOne.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodFailed).StatusConditions(corev1.PodCondition{
					Type:               podTerminatedByKueueConditionType,
					Status:             corev1.ConditionTrue,
					Reason:             podTerminatedByKueueConditionReason,
					LastTransitionTime: metav1.NewTime(testStartTime),
				}).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node NotReady, PodSet count 1, index 0 succeeded and a Pod failed by Kueue in an earlier admission -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				workloadWithParallelismOne.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodFailed).StatusConditions(corev1.PodCondition{
					Type:               podTerminatedByKueueConditionType,
					Status:             corev1.ConditionTrue,
					Reason:             podTerminatedByKueueConditionReason,
					LastTransitionTime: metav1.NewTime(testStartTime.Add(-time.Hour)),
				}).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, PodSet count 1, index 0 failed and its retry succeeded -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithParallelismOne.DeepCopy(),
				indexedPod("pod-0-a", "0", corev1.PodFailed).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-0-b", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, PodSet count 1 declares an index label, a succeeded and a failed Pod without it -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithParallelismOne.DeepCopy(),
				testingpod.MakePod("pod-a", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).StatusConditions(scheduledInCurrentAdmission).Obj(),
				testingpod.MakePod("pod-b", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodFailed).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, 1 of 2 assigned indexes succeeded and the other is failed -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodFailed).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node NotReady, all assigned pods succeeded -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("succeeded-pod", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node NotReady, hostname label differs from Node name, all assigned pods succeeded -> Healthy": {
			initObjs: []client.Object{
				nodeWithDifferentName.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("succeeded-pod", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
					NodeSelector(corev1.LabelHostname, nodeName).
					NodeName(nodeObjectName).StatusPhase(corev1.PodSucceeded).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, both assigned indexes succeeded but only one Pod is annotated with Keep -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsReplace).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node deleted, all assigned indexes succeeded -> Healthy": {
			initObjs: []client.Object{
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"NodeReady missing, all assigned indexes succeeded -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().Label(corev1.LabelHostname, nodeName).Obj(),
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
				indexedPod("pod-1", "1", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node deleted, 1 of 2 assigned indexes succeeded -> Unhealthy": {
			initObjs: []client.Object{
				workloadWithTwoExpectedPods.DeepCopy(),
				indexedPod("pod-0", "0", corev1.PodSucceeded).NodeName(nodeName).StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, a succeeded Pod from an earlier admission and the remaining index gated -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadReadmittedWithReclaimedPod.DeepCopy(),
				succeededPodFromEarlierAdmission.DeepCopy(),
				gatedPodOfRemainingIndex.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, a succeeded Pod from an earlier admission and the remaining index not created -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				workloadReadmittedWithReclaimedPod.DeepCopy(),
				succeededPodFromEarlierAdmission.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node has untolerated NoSchedule taint, a Pod created before the admission succeeded after it -> Healthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).
					Taints(corev1.Taint{Key: "foo", Effect: corev1.TaintEffectNoSchedule}).Obj(),
				baseWorkload.DeepCopy(),
				testingpod.MakePod("succeeded-pod", nsName).Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
					CreationTimestamp(testStartTime.Add(-time.Hour)).
					NodeSelector(corev1.LabelHostname, nodeName).NodeName(nodeName).StatusPhase(corev1.PodSucceeded).
					StatusConditions(scheduledInCurrentAdmission).Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnNodeTaints:     true,
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node NotReady, a succeeded Pod from an earlier admission and the remaining index gated -> Unhealthy": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).
					Label(corev1.LabelHostname, nodeName).Obj(),
				workloadReadmittedWithReclaimedPod.DeepCopy(),
				succeededPodFromEarlierAdmission.DeepCopy(),
				gatedPodOfRemainingIndex.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Node deleted, a succeeded Pod from an earlier admission and the remaining index gated -> Unhealthy": {
			initObjs: []client.Object{
				workloadReadmittedWithReclaimedPod.DeepCopy(),
				succeededPodFromEarlierAdmission.DeepCopy(),
				gatedPodOfRemainingIndex.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: []kueue.UnhealthyNode{{Name: nodeName}},
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceNodeOnPodTermination: true,
				features.TASKeepNodeWithSucceededPods:   true,
			},
		},
		"Workload without admission (nil Admission status) - handled safely": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionTrue,
					LastTransitionTime: now}).Obj(),
				utiltestingapi.MakeWorkload(wlName, nsName).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				testingpod.MakePod("stray-pod-on-node", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					NodeSelector(corev1.LabelHostname, nodeName).
					StatusPhase(corev1.PodPending).
					Obj(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			wantPatchedPods:    []string{"stray-pod-on-node"},
		},
		"Node NotReady, workload missing TAS assignment but has late pod -> Workload marked Healthy, pod patched": {
			initObjs: []client.Object{
				unassignedNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				baseWorkload.DeepCopy(),
				strayPod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeNameUnassigned}},
			wantUnhealthyNodes: nil,
			wantPatchedPods:    []string{"stray-pod"},
		},
		"Node NotReady, finished workload on TAS node -> ignored": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				finishedWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
		},
		"Node NotReady, evicted workload on TAS node -> ignored": {
			initObjs: []client.Object{
				baseNode.Clone().StatusConditions(corev1.NodeCondition{
					Type:               corev1.NodeReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: now}).Obj(),
				evictedWorkload.DeepCopy(),
				basePod.DeepCopy(),
			},
			reconcileRequests:  []reconcile.Request{{Name: nodeName}},
			wantUnhealthyNodes: nil,
			wantEvictedCond: &metav1.Condition{
				Type:   kueue.WorkloadEvicted,
				Status: metav1.ConditionTrue,
				Reason: "Evicted",
			},
		},
		"Two Nodes missing with custom metric labels - workload evicted and metrics recorded": {
			initObjs: []client.Object{
				utiltestingapi.MakeClusterQueue("cq").Label("team", "team-a").Obj(),
				utiltestingapi.MakeLocalQueue("lq", nsName).ClusterQueue("cq").Label("project", "proj-1").Obj(),
				workloadWithTwoNodesAndQueue.DeepCopy(),
			},
			customLabels: []configapi.ControllerMetricsCustomLabel{
				{Name: "team", SourceKind: &cqKind},
				{Name: "project", SourceKind: &lqKind},
			},
			reconcileRequests: []reconcile.Request{
				{Name: nodeName},
				{Name: nodeName2},
			},
			wantUnhealthyNodes: nil,
			wantEvictedCond: &metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedDueToNodeFailures,
				Message: fmt.Sprintf(nodeMultipleFailuresEvictionMessageFormat, nodeName+", "+nodeName2),
			},
			wantEvictedCQLabels:  []string{"cq", kueue.WorkloadEvictedDueToNodeFailures, "", "", roletracker.RoleStandalone, "team-a"},
			wantEvictedLQLabels:  []string{"lq", nsName, kueue.WorkloadEvictedDueToNodeFailures, "", "", roletracker.RoleStandalone, "proj-1"},
			wantEventReason:      kueue.WorkloadEvicted + "DueTo" + kueue.WorkloadEvictedDueToNodeFailures,
			ignoreUnhealthyNodes: true,
		},
	}
	for name, tc := range tests {
		fakeClock.SetTime(testStartTime)
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			metrics.TASNodeReplacementsTotal.Reset()
			fakeClock.SetTime(testStartTime)

			initObjs := append([]client.Object{baseResourceFlavor.DeepCopy()}, tc.initObjs...)
			failedAdds := 0
			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(initObjs...).
				WithStatusSubresource(tc.initObjs...).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, client client.Client, subResource string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResource == "status" && (tc.injectPatchError || failedAdds < tc.failUnhealthyNodeAdds) {
							wl := &kueue.Workload{}
							if err := utiltesting.DecodeApplyConfiguration(applyConf, wl); err != nil {
								return err
							}
							listed := slices.Contains(wl.Status.UnhealthyNodes, kueue.UnhealthyNode{Name: nodeName})
							if tc.injectPatchError && wl.Name == wlName && !listed {
								// Fail only if it's trying to remove the node (it's not in the list anymore).
								return errors.New("injected patch error on removal")
							}
							if failedAdds < tc.failUnhealthyNodeAdds && wl.Name == wlName && listed {
								failedAdds++
								return errors.New("injected patch error on add")
							}
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, client, subResource, applyConf, opts...)
					},
				})
			ctx, _ := utiltesting.ContextWithLog(t)
			err := indexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			if err != nil {
				t.Fatalf("Failed to setup indexes: %v", err)
			}
			// Register WorkloadSliceNameKey index used by ListPodsForWorkloadSlice.
			if err := utiltesting.AsIndexer(clientBuilder).IndexField(ctx, &corev1.Pod{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexPodWorkloadSliceName); err != nil {
				t.Fatalf("Could not setup WorkloadSliceNameKey index: %v", err)
			}
			cl := clientBuilder.Build()

			var customLabels *metrics.CustomLabels
			var cacheOpts []schdcache.Option
			var reconcilerOpts []NodeReconcilerOption
			if tc.cqTeam != "" {
				customLabels = metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
				t.Cleanup(func() { metrics.InitMetricVectors(nil) })
				customLabels.CQStore("cq", map[string]string{"team": tc.cqTeam}, nil)
				reconcilerOpts = append(reconcilerOpts, withCustomLabels(customLabels))
			}
			if len(tc.customLabels) > 0 {
				customLabels = metrics.NewCustomLabels(tc.customLabels)
				t.Cleanup(func() { metrics.InitMetricVectors(nil) })
				cacheOpts = append(cacheOpts,
					schdcache.WithCustomLabels(customLabels),
					schdcache.WithLocalQueueMetrics(&metrics.LocalQueueMetricsConfig{
						Enabled:       true,
						QueueSelector: labels.Everything(),
					}),
				)
				reconcilerOpts = append(reconcilerOpts, withCustomLabels(customLabels))
			}

			cache := schdcache.New(cl, cacheOpts...)
			for _, obj := range tc.initObjs {
				if cq, ok := obj.(*kueue.ClusterQueue); ok {
					customLabels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
					if err := cache.AddClusterQueue(ctx, cq); err != nil {
						t.Fatalf("Failed to add ClusterQueue: %v", err)
					}
				}
			}

			recorder := &utiltesting.EventRecorder{}
			r := newNodeReconciler(cl, recorder, cache, nil, reconcilerOpts...)
			r.clock = fakeClock
			if tc.initDeviceTaintMarks != nil {
				tc.initDeviceTaintMarks(&r.deviceTaintMarks)
			}
			podHandler := &nodeFailurePodHandler{client: cl, deviceTaintMarks: &r.deviceTaintMarks}
			for _, pod := range tc.podDeleteEvents {
				podHandler.Delete(ctx, event.DeleteEvent{Object: pod}, &utiltesting.MockTypedRateLimitingInterface{})
			}
			for _, pod := range tc.podUpdateEvents {
				podHandler.Update(ctx, event.UpdateEvent{ObjectOld: pod, ObjectNew: pod}, &utiltesting.MockTypedRateLimitingInterface{})
			}

			for i, req := range tc.reconcileRequests {
				if before := tc.beforeReconcile[i]; before != nil {
					before(ctx, t, cl)
				}
				_, err = r.Reconcile(ctx, req)
				if wantErr := tc.wantErrorAt[i]; (err != nil) != wantErr {
					t.Errorf("Reconcile() error = %v, wantError %v for request %v", err, wantErr, req)
				}
			}
			wl := &kueue.Workload{}
			if err := cl.Get(ctx, wlKey, wl); err != nil {
				t.Fatalf("Failed to get workload %q: %v", wlName, err)
			}

			if !tc.ignoreUnhealthyNodes {
				if diff := cmp.Diff(tc.wantUnhealthyNodes, wl.Status.UnhealthyNodes, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected unhealthyNodes in status (-want/+got):\n%s", diff)
				}
			}
			if _, got := r.deviceTaintMarks.marks[deviceTaintKey{hostname: nodeName, wlKey: wlKey}]; got != tc.wantMarked {
				t.Errorf("Unexpected device taint mark: got %v, want %v", got, tc.wantMarked)
			}

			evictedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
			if diff := cmp.Diff(tc.wantEvictedCond, evictedCond, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("Unexpected WorkloadEvicted condition (-want/+got):\n%s", diff)
			}

			if len(tc.wantEvictedCQLabels) > 0 {
				gotCQEvicted, err := testutil.GetCounterMetricValue(
					metrics.EvictedWorkloadsTotal.WithLabelValues(tc.wantEvictedCQLabels...),
				)
				if err != nil {
					t.Fatalf("Failed to get EvictedWorkloadsTotal: %v", err)
				}
				if gotCQEvicted != 1 {
					t.Errorf("EvictedWorkloadsTotal = %v, want 1", gotCQEvicted)
				}

				gotCQEvictedOnce, err := testutil.GetCounterMetricValue(
					metrics.EvictedWorkloadsOnceTotal.WithLabelValues(tc.wantEvictedCQLabels...),
				)
				if err != nil {
					t.Fatalf("Failed to get EvictedWorkloadsOnceTotal: %v", err)
				}
				if gotCQEvictedOnce != 1 {
					t.Errorf("EvictedWorkloadsOnceTotal = %v, want 1", gotCQEvictedOnce)
				}
			}

			if len(tc.wantEvictedLQLabels) > 0 {
				gotLQEvicted, err := testutil.GetCounterMetricValue(
					metrics.LocalQueueEvictedWorkloadsTotal.WithLabelValues(tc.wantEvictedLQLabels...),
				)
				if err != nil {
					t.Fatalf("Failed to get LocalQueueEvictedWorkloadsTotal: %v", err)
				}
				if gotLQEvicted != 1 {
					t.Errorf("LocalQueueEvictedWorkloadsTotal = %v, want 1", gotLQEvicted)
				}
			}

			if tc.wantEventReason != "" {
				foundEvent := slices.ContainsFunc(recorder.RecordedEvents, func(ev utiltesting.EventRecord) bool {
					return ev.Reason == tc.wantEventReason && ev.Key == wlKey
				})
				if !foundEvent {
					t.Errorf("Expected event with reason %q, got %+v", tc.wantEventReason, recorder.RecordedEvents)
				}
			}

			for cqName, resultWants := range tc.wantTASNodeReplacements {
				for result, want := range resultWants {
					lvs := []string{cqName, result, roletracker.RoleStandalone}
					if tc.cqTeam != "" {
						lvs = append(lvs, tc.cqTeam)
					}
					val, err := testutil.GetCounterMetricValue(metrics.TASNodeReplacementsTotal.WithLabelValues(lvs...))
					if err != nil {
						t.Fatalf("Couldn't get value for metric tas_node_replacements_total for cq=%q result=%q: %v", cqName, result, err)
					}
					if want != int(val) {
						t.Errorf("tas_node_replacements_total: cq=%q result=%q: got %d, want %d", cqName, result, int(val), want)
					}
				}
			}

			for _, podName := range tc.wantUnpatchedPods {
				pod := &corev1.Pod{}
				if err := cl.Get(ctx, types.NamespacedName{Name: podName, Namespace: nsName}, pod); err != nil {
					t.Errorf("Expected pod %s to exist: %v", podName, err)
					continue
				}
				if pod.Status.Phase == corev1.PodFailed {
					t.Errorf("Expected pod %s not to be Failed", podName)
				}
			}
			for _, podName := range tc.wantPatchedPods {
				pod := &corev1.Pod{}
				if err := cl.Get(ctx, types.NamespacedName{Name: podName, Namespace: nsName}, pod); err != nil {
					t.Errorf("Expected pod %s to exist, but it was deleted or missing: %v", podName, err)
					continue
				}
				if pod.Status.Phase != corev1.PodFailed {
					t.Errorf("Expected pod %s to be Failed, got %s", podName, pod.Status.Phase)
				}
				var targetCond *corev1.PodCondition
				for i := range pod.Status.Conditions {
					if pod.Status.Conditions[i].Type == podTerminatedByKueueConditionType {
						targetCond = &pod.Status.Conditions[i]
						break
					}
				}
				if targetCond == nil || targetCond.Status != corev1.ConditionTrue || targetCond.Reason != podTerminatedByKueueConditionReason {
					t.Errorf("Expected %s condition to be True with Reason %s, got %v", podTerminatedByKueueConditionType, podTerminatedByKueueConditionReason, targetCond)
				}
			}
		})
	}
}

func TestGetWorkloadStatus(t *testing.T) {
	testStartTime := time.Now().Truncate(time.Second)
	nodeName := "test-node-name"
	nodeNameUnassigned := "test-node-unassigned"
	wlName := "test-workload"
	nsName := "default"
	wlKey := types.NamespacedName{Name: wlName, Namespace: nsName}

	baseWorkload := utiltestingapi.MakeWorkload(wlName, nsName).
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeName}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), testStartTime,
		).
		AdmittedAt(true, testStartTime).
		Obj()

	baseNode := testingnode.MakeNode(nodeName).
		StatusConditions(corev1.NodeCondition{
			Type:               corev1.NodeReady,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(testStartTime)}).
		Obj()

	unassignedNode := testingnode.MakeNode(nodeNameUnassigned).
		StatusConditions(corev1.NodeCondition{
			Type:               corev1.NodeReady,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(testStartTime)}).
		Obj()

	basePod := testingpod.MakePod("test-pod", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetPreferredTopologyAnnotation, "unconstrained").
		NodeName(nodeName).
		Obj()

	strayPod := testingpod.MakePod("stray-pod", nsName).
		Annotation(kueue.WorkloadAnnotation, wlName).
		Annotation(kueue.PodSetPreferredTopologyAnnotation, "unconstrained").
		NodeSelector(corev1.LabelHostname, nodeNameUnassigned).
		StatusPhase(corev1.PodPending).
		Obj()

	tests := map[string]struct {
		node         *corev1.Node
		nodeName     string
		initObjs     []client.Object
		wantStatus   workloadStatus
		wantDeleted  []string
		featureGates map[featuregate.Feature]bool
	}{
		"Healthy pod on assigned node": {
			node:       baseNode,
			nodeName:   nodeName,
			initObjs:   []client.Object{baseWorkload, basePod},
			wantStatus: workloadHealthy,
		},
		"Workload not found returns workloadHealthy": {
			node:       baseNode,
			nodeName:   nodeName,
			initObjs:   []client.Object{basePod}, // Only pod is created
			wantStatus: workloadHealthy,
		},
		"Node Ready, TASReplaceNodeOnNodeTaints disabled -> Healthy": {
			node:         baseNode,
			nodeName:     nodeName,
			initObjs:     []client.Object{baseWorkload, basePod},
			wantStatus:   workloadHealthy,
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnNodeTaints: false},
		},
		"Node NotReady, ReplaceNodeOnPodTermination disabled -> Unhealthy immediately": {
			node: testingnode.MakeNode(nodeName).
				StatusConditions(corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(testStartTime)}).
				Obj(),
			nodeName:     nodeName,
			initObjs:     []client.Object{baseWorkload, basePod},
			wantStatus:   workloadUnhealthy,
			featureGates: map[featuregate.Feature]bool{features.TASReplaceNodeOnPodTermination: false},
		},
		"Node NotReady, ReplaceNodeOnPodTermination enabled -> Healthy (Waiting for pod termination)": {
			node: testingnode.MakeNode(nodeName).
				StatusConditions(corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(testStartTime)}).
				Obj(),
			nodeName: nodeName,
			initObjs: []client.Object{
				baseWorkload.DeepCopy(),
				testingpod.MakePod("valid-pod", nsName).
					Annotation(kueue.WorkloadAnnotation, wlName).
					NodeName(nodeName).
					StatusPhase(corev1.PodRunning).
					Obj(),
			},
			wantStatus: workloadHealthy,
		},
		"Stray pending pod on unassigned node gets terminated (expectedOnNode == 0)": {
			node:     unassignedNode,
			nodeName: nodeNameUnassigned,
			initObjs: []client.Object{
				unassignedNode.DeepCopy(),
				baseWorkload.DeepCopy(),
				strayPod.DeepCopy(),
			},
			wantStatus:  workloadHealthy, // Node gets healthy status (doesn't trigger workload eviction)
			wantDeleted: []string{"stray-pod"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			clientBuilder := utiltesting.NewClientBuilder().WithObjects(tc.initObjs...)
			ctx, _ := utiltesting.ContextWithLog(t)
			if err := indexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
				t.Fatalf("Failed to setup indexes: %v", err)
			}
			if err := utiltesting.AsIndexer(clientBuilder).IndexField(ctx, &corev1.Pod{}, coreindexer.WorkloadSliceNameKey, coreindexer.IndexPodWorkloadSliceName); err != nil {
				t.Fatalf("Could not setup WorkloadSliceNameKey index: %v", err)
			}
			cl := clientBuilder.Build()

			reconciler := newNodeReconciler(cl, &utiltesting.EventRecorder{}, nil, nil)
			wl := &kueue.Workload{}
			_ = cl.Get(ctx, wlKey, wl)

			sliceName := workloadslicing.SliceName(wl)
			pods, err := workloadslicing.ListPodsForWorkloadSlice(ctx, cl, wl.Namespace, sliceName, client.MatchingFields{indexer.PodNodeSelectorHostnameKey: tc.nodeName})
			if err != nil {
				t.Fatalf("Failed to list pods: %v", err)
			}
			health, err := reconciler.getWorkloadStatus(ctx, tc.nodeName, tc.node, wlKey, wl, pods)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if health.status != tc.wantStatus {
				t.Errorf("Unexpected health status: %v", health.status)
			}
			var deletedNames []string
			for _, p := range health.podsToTerminate {
				deletedNames = append(deletedNames, p.Name)
			}
			if diff := cmp.Diff(tc.wantDeleted, deletedNames, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected pods to terminate (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestNodeFailurePodHandlerRecordsDeviceTaintEviction(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASReplaceNodeOnDeviceTaintEviction, true)
	base := utiltestingapi.MakeWorkload("wl", "ns").UID("wl-uid")
	pod := testingpod.MakePod("evicted", "ns").
		Annotation(kueue.WorkloadAnnotation, base.GetName()).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		NodeSelector(corev1.LabelHostname, "x1").
		NodeName("node-x1").
		StatusPhase(corev1.PodRunning).
		StatusConditions(corev1.PodCondition{
			Type:   corev1.DisruptionTarget,
			Status: corev1.ConditionTrue,
			Reason: "DeletionByDeviceTaintManager",
		}).
		Obj()
	cases := map[string]struct {
		wl          *kueue.Workload
		roleTracker *roletracker.RoleTracker
		want        workloadStatus
		wantQueued  []string
	}{
		"leader records the pod": {
			wl:          base.Clone().Obj(),
			roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
			want:        workloadUnhealthy,
			wantQueued:  []string{"x1"},
		},
		"single replica records the pod": {
			wl:         base.Clone().Obj(),
			want:       workloadUnhealthy,
			wantQueued: []string{"x1"},
		},
		"follower does not record the pod": {
			wl:          base.Clone().Obj(),
			roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleFollower),
			want:        workloadHealthy,
		},
		"late pod deletion after workload eviction is ignored": {
			wl:         base.Clone().EvictedAt(time.Now()).Obj(),
			want:       workloadHealthy,
			wantQueued: []string{"x1"},
		},
		"late pod deletion after workload completion is ignored": {
			wl:         base.Clone().Finished().Obj(),
			want:       workloadHealthy,
			wantQueued: []string{"x1"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			var marks deviceTaintMarks
			h := &nodeFailurePodHandler{
				client:           utiltesting.NewClientBuilder().WithObjects(tc.wl).Build(),
				deviceTaintMarks: &marks,
				roleTracker:      tc.roleTracker,
			}
			q := &recordingQueue{}
			h.Delete(ctx, event.DeleteEvent{Object: pod.DeepCopy()}, q)

			if got := marks.checkNodeStatus("x1", tc.wl); got != tc.want {
				t.Errorf("checkNodeStatus() = %v, want %v", got, tc.want)
			}
			if diff := cmp.Diff(tc.wantQueued, q.added); diff != "" {
				t.Errorf("Unexpected queued hostnames (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestNodeFailurePodHandlerQueuesHostname(t *testing.T) {
	cases := map[string]struct {
		pod  *corev1.Pod
		want []string
	}{
		"pending pod queues the hostname from its nodeSelector": {
			pod: testingpod.MakePod("pending", "ns").
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				NodeSelector(corev1.LabelHostname, "x1").
				StatusPhase(corev1.PodPending).
				Obj(),
			want: []string{"x1"},
		},
		"terminated pod queues the hostname from its nodeSelector, not the Node name": {
			pod: testingpod.MakePod("failed", "ns").
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				NodeSelector(corev1.LabelHostname, "x1").
				NodeName("node-x1").
				StatusPhase(corev1.PodFailed).
				Obj(),
			want: []string{"x1"},
		},
		"terminated pod without a hostname nodeSelector queues the Node name": {
			pod: testingpod.MakePod("failed", "ns").
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				NodeName("node-x1").
				StatusPhase(corev1.PodFailed).
				Obj(),
			want: []string{"node-x1"},
		},
		"running pod queues nothing": {
			pod: testingpod.MakePod("running", "ns").
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				NodeSelector(corev1.LabelHostname, "x1").
				NodeName("node-x1").
				StatusPhase(corev1.PodRunning).
				Obj(),
		},
		"non-TAS pod queues nothing": {
			pod: testingpod.MakePod("plain", "ns").
				NodeSelector(corev1.LabelHostname, "x1").
				StatusPhase(corev1.PodPending).
				Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			q := &recordingQueue{TypedRateLimitingInterface: workqueue.NewTypedRateLimitingQueue(
				workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())}
			defer q.ShutDown()

			h := &nodeFailurePodHandler{}
			h.Create(ctx, event.CreateEvent{Object: tc.pod}, q)

			if diff := cmp.Diff(tc.want, q.added, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected queued node names (-want/+got):\n%s", diff)
			}
		})
	}
}

type recordingQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added []string
}

func (q *recordingQueue) AddAfter(item reconcile.Request, _ time.Duration) {
	q.added = append(q.added, item.Name)
}

// finishPodTermination removes the finalizers of a terminating Pod, so the fake client deletes it.
func finishPodTermination(namespace, name string) func(context.Context, *testing.T, client.Client) {
	return func(ctx context.Context, t *testing.T, cl client.Client) {
		pod := &corev1.Pod{}
		podKey := types.NamespacedName{Name: name, Namespace: namespace}
		if err := cl.Get(ctx, podKey, pod); err != nil {
			t.Fatalf("Failed to get pod %q: %v", name, err)
		}
		pod.Finalizers = nil
		if err := cl.Update(ctx, pod); err != nil {
			t.Fatalf("Failed to remove finalizers from pod %q: %v", name, err)
		}
		if err := cl.Get(ctx, podKey, pod); !apierrors.IsNotFound(err) {
			t.Fatalf("Expected pod %q to be gone, got err %v", name, err)
		}
	}
}

func setPodPhase(namespace, name string, phase corev1.PodPhase) func(context.Context, *testing.T, client.Client) {
	return func(ctx context.Context, t *testing.T, cl client.Client) {
		pod := &corev1.Pod{}
		if err := cl.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, pod); err != nil {
			t.Fatalf("Failed to get pod %q: %v", name, err)
		}
		pod.Status.Phase = phase
		if err := cl.Status().Update(ctx, pod); err != nil {
			t.Fatalf("Failed to update the phase of pod %q: %v", name, err)
		}
	}
}

func updateWorkloadStatus(key types.NamespacedName, update func(*kueue.Workload)) func(context.Context, *testing.T, client.Client) {
	return func(ctx context.Context, t *testing.T, cl client.Client) {
		wl := &kueue.Workload{}
		if err := cl.Get(ctx, key, wl); err != nil {
			t.Fatalf("Failed to get workload: %v", err)
		}
		update(wl)
		if err := cl.Status().Update(ctx, wl); err != nil {
			t.Fatalf("Failed to update workload status: %v", err)
		}
	}
}
