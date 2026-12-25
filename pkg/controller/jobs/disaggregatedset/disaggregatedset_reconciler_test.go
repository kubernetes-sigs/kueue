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

package disaggregatedset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	utiltestingjobs "sigs.k8s.io/kueue/pkg/util/testingjobs"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
	testinglws "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingsts "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
)

const (
	testNS = "test-ns"
	testDS = "test-ds"
)

func TestReconciler(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := reconcile.Request{Name: testDS, Namespace: testNS}
	dsKey := types.NamespacedName{Name: testDS, Namespace: testNS}
	wl0Name := GetWorkloadName(testDS, testDS, 0)
	wl1Name := GetWorkloadName(testDS, testDS, 1)

	baseDS := testingds.MakeDisaggregatedSet(testDS, testNS).
		UID(testDS).
		Queue("lq").
		Roles(
			testingds.MakeRole("prefill").Replicas(2),
			testingds.MakeRole("decode").WithLeader().Size(3),
		)
	baseWorkload := utiltestingapi.MakeWorkload(wl0Name, testNS).
		Queue("lq").
		JobUID(testDS).
		OwnerReference(gvk, testDS, testDS).
		Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
		Annotation(controllerconstants.JobOwnerGVKAnnotation, gvk.String()).
		Annotation(controllerconstants.JobOwnerNameAnnotation, testDS).
		Annotation(controllerconstants.ComponentWorkloadIndexAnnotation, "0").
		Finalizers(kueue.ResourceInUseFinalizerName).
		PodSets(
			*utiltestingapi.MakePodSet("prefill", 2).RestartPolicy("").Image(utiltestingjobs.TestDefaultContainerImage).Obj(),
			*utiltestingapi.MakePodSet("decode-leader", 1).RestartPolicy("").Image(utiltestingjobs.TestDefaultContainerImage).Obj(),
			*utiltestingapi.MakePodSet("decode-worker", 2).RestartPolicy("").Image(utiltestingjobs.TestDefaultContainerImage).Obj(),
		).
		Priority(0)
	outOfSyncWorkload := baseWorkload.Clone().
		Condition(metav1.Condition{
			Type:               kueue.WorkloadFinished,
			Status:             metav1.ConditionTrue,
			Reason:             kueue.WorkloadFinishedReasonOutOfSync,
			Message:            "The prebuilt workload is out of sync with its user job",
			LastTransitionTime: metav1.NewTime(now),
		})
	basePod := testingpod.MakePod("test-ds-0-abc-prefill-0", testNS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName)

	// The child objects of slice 0, as the DisaggregatedSet and LeaderWorkerSet
	// controllers create them.
	const (
		prefillLWS = "test-ds-0-rev-prefill"
		decodeLWS  = "test-ds-0-rev-decode"
	)
	prefillLWSObj := testinglws.MakeLeaderWorkerSet(prefillLWS, testNS).
		UID(prefillLWS).
		OwnerReferenceWithUID(testDS, gvk, testDS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "prefill").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev")
	prefillSTS := testingsts.MakeStatefulSet(prefillLWS, testNS).
		UID(prefillLWS).
		OwnerReferenceWithUID(prefillLWS, leaderWorkerSetGVK, prefillLWS).
		Replicas(2)
	ungatedPrefillPod := testingpod.MakePod(prefillLWS+"-0", testNS).
		UID(prefillLWS+"-0").
		OwnerReferenceWithUID(prefillLWS, statefulSetGVK, prefillLWS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "prefill").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev").
		SuspendedByParent(FrameworkName)
	prefillPod := ungatedPrefillPod.Clone().Gate(podconstants.SchedulingGateName)
	ungatedAdoptedPrefillPod := ungatedPrefillPod.Clone().
		ManagedByKueueLabel().
		Queue("lq").
		GroupNameAnnotation(wl0Name).
		PrebuiltWorkloadAnnotation(wl0Name).
		GroupTotalCount("5").
		RoleHash("prefill")
	adoptedPrefillPod := ungatedAdoptedPrefillPod.Clone().Gate(podconstants.SchedulingGateName)
	// The new revision of the prefill role, during a rollout.
	const prefillRev2LWS = "test-ds-0-rev2-prefill"
	prefillRev2LWSObj := testinglws.MakeLeaderWorkerSet(prefillRev2LWS, testNS).
		UID(prefillRev2LWS).
		OwnerReferenceWithUID(testDS, gvk, testDS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "prefill").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev2")
	prefillRev2STS := testingsts.MakeStatefulSet(prefillRev2LWS, testNS).
		UID(prefillRev2LWS).
		OwnerReferenceWithUID(prefillRev2LWS, leaderWorkerSetGVK, prefillRev2LWS).
		Replicas(2)
	prefillRev2Pod := testingpod.MakePod(prefillRev2LWS+"-0", testNS).
		UID(prefillRev2LWS+"-0").
		OwnerReferenceWithUID(prefillRev2LWS, statefulSetGVK, prefillRev2LWS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "prefill").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev2").
		SuspendedByParent(FrameworkName).
		Gate(podconstants.SchedulingGateName)
	terminatingPrefillPod := ungatedAdoptedPrefillPod.Clone().
		NodeName("node").
		KueueFinalizer().
		DeletionTimestamp(now)
	runningPrefillPod := ungatedAdoptedPrefillPod.Clone().
		Name(prefillLWS + "-1").
		UID(prefillLWS + "-1").
		NodeName("node").
		StatusPhase(corev1.PodRunning)
	replacementPrefillPod := adoptedPrefillPod.Clone().Name(runningPrefillPod.Obj().Name).UID("replacement")
	decodeLWSObj := testinglws.MakeLeaderWorkerSet(decodeLWS, testNS).
		UID(decodeLWS).
		OwnerReferenceWithUID(testDS, gvk, testDS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "decode").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev")
	decodeLeaderSTS := testingsts.MakeStatefulSet(decodeLWS, testNS).
		UID(decodeLWS).
		OwnerReferenceWithUID(decodeLWS, leaderWorkerSetGVK, decodeLWS).
		Replicas(1)
	decodeLeaderPod := testingpod.MakePod(decodeLWS+"-0", testNS).
		UID(decodeLWS+"-0").
		OwnerReferenceWithUID(decodeLWS, statefulSetGVK, decodeLWS).
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "decode").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev").
		Label(leaderworkersetv1.WorkerIndexLabelKey, "0").
		SuspendedByParent(FrameworkName).
		Gate(podconstants.SchedulingGateName)
	decodeWorkerSTS := testingsts.MakeStatefulSet(decodeLWS+"-0", testNS).
		UID(decodeLWS+"-0-workers").
		OwnerReferenceWithUID(decodeLWS+"-0", podGVK, decodeLWS+"-0").
		OrdinalsStart(1).
		Replicas(2)
	decodeWorkerPod := testingpod.MakePod(decodeLWS+"-0-1", testNS).
		UID(decodeLWS+"-0-1").
		OwnerReferenceWithUID(decodeLWS+"-0", statefulSetGVK, decodeLWS+"-0-workers").
		Label(disaggregatedsetv1.SetNameLabelKey, testDS).
		Label(disaggregatedsetv1.SliceLabelKey, "0").
		Label(disaggregatedsetv1.RoleLabelKey, "decode").
		Label(disaggregatedsetv1.RevisionLabelKey, "rev").
		Label(leaderworkersetv1.WorkerIndexLabelKey, "1").
		SuspendedByParent(FrameworkName).
		Gate(podconstants.SchedulingGateName)

	cases := map[string]struct {
		featureGates  map[featuregate.Feature]bool
		ds            *disaggregatedsetv1.DisaggregatedSet
		owners        []client.Object
		workloads     []kueue.Workload
		pods          []corev1.Pod
		wantWorkloads []kueue.Workload
		wantPods      []corev1.Pod
		wantEvents    []utiltesting.EventRecord
		// createErr is returned by every Workload create, and by Reconcile.
		createErr error
		// replacementPod is created after recovery lists its running Pods.
		replacementPod *corev1.Pod
		// wantOwnerGets is the number of StatefulSets, LeaderWorkerSets and Pods
		// that Reconcile fetches one by one, when set.
		wantOwnerGets *int32
	}{
		"creates one Workload per slice": {
			ds: baseDS.Clone().Slices(2).Obj(),
			wantWorkloads: []kueue.Workload{
				*baseWorkload.Clone().Obj(),
				*baseWorkload.Clone().Name(wl1Name).
					Annotation(controllerconstants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: %s/%s", testNS, wl0Name),
				},
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: %s/%s", testNS, wl1Name),
				},
			},
		},
		"creates no Workloads for an unmanaged DisaggregatedSet": {
			ds: testingds.MakeDisaggregatedSet(testDS, testNS).
				UID(testDS).
				Roles(testingds.MakeRole("prefill")).
				Obj(),
		},
		"keeps a Workload that matches the spec": {
			ds:            baseDS.Clone().Obj(),
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
		},
		"deletes the Workloads of removed slices": {
			ds: baseDS.Clone().Slices(1).Obj(),
			workloads: []kueue.Workload{
				*baseWorkload.Clone().Obj(),
				*baseWorkload.Clone().Name(wl1Name).
					Annotation(controllerconstants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonDeletedWorkload,
					Message:   fmt.Sprintf("Deleted Workload: %s/%s", testNS, wl1Name),
				},
			},
		},
		"deletes every Workload when all roles are scaled to zero": {
			ds: testingds.MakeDisaggregatedSet(testDS, testNS).
				UID(testDS).
				Queue("lq").
				Roles(
					testingds.MakeRole("prefill").Replicas(0),
					testingds.MakeRole("decode").WithLeader().Size(3).Replicas(0),
				).
				Obj(),
			workloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonDeletedWorkload,
					Message:   fmt.Sprintf("Deleted Workload: %s/%s", testNS, wl0Name),
				},
			},
		},
		"updates the queue name of a Workload without reserved quota": {
			ds:            baseDS.Clone().Queue("lq2").Obj(),
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Queue("lq2").Obj()},
		},
		"keeps the queue name of a Workload with reserved quota": {
			ds: baseDS.Clone().Queue("lq2").Obj(),
			workloads: []kueue.Workload{
				*baseWorkload.Clone().SimpleReserveQuota("cq", "fl", now).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWorkload.Clone().SimpleReserveQuota("cq", "fl", now).Obj(),
			},
		},
		"propagates the workload-level waitForPodsReady annotation to the Workload spec": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			ds: baseDS.Clone().
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Obj(),
			workloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*baseWorkload.Clone().
					WaitForPodsReady(&kueue.WaitForPodsReady{TimeoutSeconds: new(int64(100))}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   "Updated workload spec WaitForPodsReady to timeoutSeconds=100",
				},
			},
		},
		"warns about an invalid workload-level waitForPodsReady annotation when nothing else changes": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			ds: baseDS.Clone().
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":0}`).
				Obj(),
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonInvalidWaitForPodsReady,
					Message:   "Ignored invalid WaitForPodsReady annotation: timeoutSeconds must be greater than 0",
				},
			},
		},
		"keeps a Workload whose PodSet counts no longer match the spec": {
			ds: baseDS.Clone().
				Roles(
					testingds.MakeRole("prefill").Replicas(3),
					testingds.MakeRole("decode").WithLeader().Size(3),
				).
				Obj(),
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
		},
		"leaves a deactivated Workload inactive": {
			ds:            baseDS.Clone().Obj(),
			workloads:     []kueue.Workload{*baseWorkload.Clone().Active(false).Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Active(false).Obj()},
		},
		"does not wait for a running Pod that only has the labels of the slice before recreating its out of sync Workload": {
			ds:        baseDS.Clone().Obj(),
			workloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods:      []corev1.Pod{*basePod.Clone().StatusPhase(corev1.PodRunning).Obj()},
			wantPods:  []corev1.Pod{*basePod.Clone().StatusPhase(corev1.PodRunning).Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonWorkloadRecreated,
					Message:   fmt.Sprintf("Recreating Workload %s/%s, it finished out of sync with its Pods", testNS, wl0Name),
				},
				{
					Key:       types.NamespacedName{Name: "test-ds-0-abc-prefill-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   "Not adopted by DisaggregatedSet test-ds: test-ds-0-abc-prefill-0 is not controlled by a StatefulSet",
				},
			},
		},
		"does not wait for a gated or failed Pod, or for a Pod of another slice, before recreating an out of sync Workload": {
			ds:        baseDS.Clone().Obj(),
			workloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods: []corev1.Pod{
				*basePod.Clone().Gate(podconstants.SchedulingGateName).Obj(),
				*basePod.Clone().Name("test-ds-0-abc-prefill-1").StatusPhase(corev1.PodFailed).Obj(),
				*basePod.Clone().Name("test-ds-1-abc-prefill-0").
					Label(disaggregatedsetv1.SliceLabelKey, "1").
					StatusPhase(corev1.PodRunning).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePod.Clone().Gate(podconstants.SchedulingGateName).Obj(),
				*basePod.Clone().Name("test-ds-0-abc-prefill-1").StatusPhase(corev1.PodFailed).Obj(),
				*basePod.Clone().Name("test-ds-1-abc-prefill-0").
					Label(disaggregatedsetv1.SliceLabelKey, "1").
					StatusPhase(corev1.PodRunning).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonWorkloadRecreated,
					Message:   fmt.Sprintf("Recreating Workload %s/%s, it finished out of sync with its Pods", testNS, wl0Name),
				},
				{
					Key:       types.NamespacedName{Name: "test-ds-0-abc-prefill-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   "Not adopted by DisaggregatedSet test-ds: test-ds-0-abc-prefill-0 is not controlled by a StatefulSet",
				},
				{
					Key:       types.NamespacedName{Name: "test-ds-1-abc-prefill-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   "Not adopted by DisaggregatedSet test-ds: test-ds-1-abc-prefill-0 is not controlled by a StatefulSet",
				},
			},
		},
		"does not wait for a deleting Pod of the slice that was never scheduled before recreating its out of sync Workload": {
			ds:        baseDS.Clone().Obj(),
			owners:    []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods: []corev1.Pod{
				*ungatedAdoptedPrefillPod.Clone().KueueFinalizer().DeletionTimestamp(now).StatusPhase(corev1.PodPending).Obj(),
			},
			wantPods: []corev1.Pod{
				*ungatedAdoptedPrefillPod.Clone().KueueFinalizer().DeletionTimestamp(now).StatusPhase(corev1.PodPending).Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonWorkloadRecreated,
					Message:   fmt.Sprintf("Recreating Workload %s/%s, it finished out of sync with its Pods", testNS, wl0Name),
				},
			},
		},
		"deletes the running Pods of a slice whose Workload finished out of sync": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*runningPrefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
		},
		"preserves a replacement Pod created while recovering an out of sync Workload": {
			ds:             baseDS.Clone().Obj(),
			owners:         []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:      []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods:           []corev1.Pod{*runningPrefillPod.Clone().Obj()},
			replacementPod: replacementPrefillPod.DeepCopy(),
			wantPods:       []corev1.Pod{*replacementPrefillPod.DeepCopy()},
			wantWorkloads:  []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
		},
		"waits for a deleting Pod of the slice that is on a node before recreating its out of sync Workload": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*terminatingPrefillPod.Clone().StatusPhase(corev1.PodRunning).Obj()},
			wantWorkloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*terminatingPrefillPod.Clone().StatusPhase(corev1.PodRunning).Obj()},
		},
		"deletes a Workload that finished out of sync once the Pods of the slice are gated": {
			ds:        baseDS.Clone().Obj(),
			owners:    []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods:      []corev1.Pod{*adoptedPrefillPod.Clone().Obj()},
			wantPods:  []corev1.Pod{*adoptedPrefillPod.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonWorkloadRecreated,
					Message:   fmt.Sprintf("Recreating Workload %s/%s, it finished out of sync with its Pods", testNS, wl0Name),
				},
			},
		},
		"leaves a Workload that finished for another reason": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().FinishedAt(now).Obj()},
			pods:          []corev1.Pod{*runningPrefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().FinishedAt(now).Obj()},
			wantPods:      []corev1.Pod{*runningPrefillPod.Clone().Obj()},
		},
		"resolves the owners of the slice Pods from one list of each kind": {
			ds: baseDS.Clone().Obj(),
			owners: []client.Object{
				decodeLWSObj.Obj(),
				testingsts.MakeStatefulSet(decodeLWS, testNS).
					UID(decodeLWS).
					OwnerReferenceWithUID(decodeLWS, leaderWorkerSetGVK, decodeLWS).
					Label(disaggregatedsetv1.SetNameLabelKey, testDS).
					Replicas(1).
					Obj(),
				testingsts.MakeStatefulSet(decodeLWS+"-0", testNS).
					UID(decodeLWS+"-0-workers").
					OwnerReferenceWithUID(decodeLWS+"-0", podGVK, decodeLWS+"-0").
					Label(disaggregatedsetv1.SetNameLabelKey, testDS).
					OrdinalsStart(1).
					Replicas(2).
					Obj(),
			},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*decodeLeaderPod.Clone().Obj(), *decodeWorkerPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*decodeLeaderPod.Clone().
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("decode-leader").
					Obj(),
				*decodeWorkerPod.Clone().
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("decode-worker").
					Obj(),
			},
			wantOwnerGets: new(int32(0)),
		},
		"adopts the Pods of every role into the pod group of their slice": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj(), decodeLWSObj.Obj(), decodeLeaderSTS.Obj(), decodeWorkerSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Obj(), *decodeLeaderPod.Clone().Obj(), *decodeWorkerPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*adoptedPrefillPod.Clone().Obj(),
				*decodeLeaderPod.Clone().
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("decode-leader").
					Obj(),
				*decodeWorkerPod.Clone().
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("decode-worker").
					Obj(),
			},
		},
		"sets the new queue name only on adopted Pods that are still gated": {
			ds:        baseDS.Clone().Queue("lq2").Obj(),
			owners:    []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods: []corev1.Pod{
				*adoptedPrefillPod.Clone().Obj(),
				*ungatedAdoptedPrefillPod.Clone().Name(prefillLWS + "-1").UID(prefillLWS + "-1").StatusPhase(corev1.PodRunning).Obj(),
			},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Queue("lq2").Obj()},
			wantPods: []corev1.Pod{
				*adoptedPrefillPod.Clone().Queue("lq2").Obj(),
				*ungatedAdoptedPrefillPod.Clone().Name(prefillLWS + "-1").UID(prefillLWS + "-1").StatusPhase(corev1.PodRunning).Obj(),
			},
		},
		"does not adopt a Pod whose labels do not match its LeaderWorkerSet": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Label(disaggregatedsetv1.RevisionLabelKey, "forged").Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*prefillPod.Clone().Label(disaggregatedsetv1.RevisionLabelKey, "forged").Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: prefillLWS + "-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message: fmt.Sprintf("Not adopted by DisaggregatedSet test-ds: label %s does not match LeaderWorkerSet %s",
						disaggregatedsetv1.RevisionLabelKey, prefillLWS),
				},
			},
		},
		"does not adopt a Pod whose ordinal is above the StatefulSet replicas": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Name(prefillLWS + "-2").Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*prefillPod.Clone().Name(prefillLWS + "-2").Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: prefillLWS + "-2", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   fmt.Sprintf("Not adopted by DisaggregatedSet test-ds: ordinal 2 is outside the replicas of StatefulSet %s", prefillLWS),
				},
			},
		},
		"keeps an adopted Pod above the StatefulSet replicas in its slice without an event, as after a scale-down": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*ungatedAdoptedPrefillPod.Clone().Name(prefillLWS + "-2").Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*ungatedAdoptedPrefillPod.Clone().Name(prefillLWS + "-2").Obj()},
		},
		"does not adopt a worker Pod whose ordinal is below the first ordinal of its StatefulSet": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{decodeLWSObj.Obj(), decodeLeaderSTS.Obj(), decodeLeaderPod.Obj(), decodeWorkerSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*decodeWorkerPod.Clone().Name(decodeLWS + "-0-0").Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*decodeLeaderPod.Clone().
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("decode-leader").
					Obj(),
				*decodeWorkerPod.Clone().Name(decodeLWS + "-0-0").Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: decodeLWS + "-0-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   fmt.Sprintf("Not adopted by DisaggregatedSet test-ds: ordinal 0 is outside the replicas of StatefulSet %s-0", decodeLWS),
				},
			},
		},
		"deletes a running member Pod above the StatefulSet replicas of a slice whose Workload finished out of sync": {
			ds: baseDS.Clone().Obj(),
			owners: []client.Object{
				prefillLWSObj.Obj(),
				testingsts.MakeStatefulSet(prefillLWS, testNS).
					UID(prefillLWS).
					OwnerReferenceWithUID(prefillLWS, leaderWorkerSetGVK, prefillLWS).
					Replicas(1).
					Obj(),
			},
			workloads:     []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*runningPrefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*outOfSyncWorkload.Clone().Obj()},
		},
		"adopts the Pods of a slice whose Workload exists while creating another slice's Workload fails": {
			createErr:     errors.New("create failed"),
			ds:            baseDS.Clone().Slices(2).Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*adoptedPrefillPod.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testDS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonFailedCreateWorkload,
					Message:   "Failed to create Workload: create failed",
				},
			},
		},
		"does not adopt a Pod whose LeaderWorkerSet belongs to another DisaggregatedSet": {
			ds: baseDS.Clone().Obj(),
			owners: []client.Object{
				testinglws.MakeLeaderWorkerSet(prefillLWS, testNS).
					UID(prefillLWS).
					OwnerReferenceWithUID(testDS, gvk, "other-ds").
					Label(disaggregatedsetv1.SetNameLabelKey, testDS).
					Label(disaggregatedsetv1.SliceLabelKey, "0").
					Label(disaggregatedsetv1.RoleLabelKey, "prefill").
					Label(disaggregatedsetv1.RevisionLabelKey, "rev").
					Obj(),
				prefillSTS.Obj(),
			},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*prefillPod.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: prefillLWS + "-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   fmt.Sprintf("Not adopted by DisaggregatedSet test-ds: LeaderWorkerSet %s is not controlled by the DisaggregatedSet", prefillLWS),
				},
			},
		},
		"ungates a Pod whose StatefulSet is gone": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*ungatedPrefillPod.Clone().Obj()},
		},
		"keeps a Pod gated whose StatefulSet was recreated with another UID": {
			ds: baseDS.Clone().Obj(),
			owners: []client.Object{
				prefillLWSObj.Obj(),
				testingsts.MakeStatefulSet(prefillLWS, testNS).
					UID("recreated").
					OwnerReferenceWithUID(prefillLWS, leaderWorkerSetGVK, prefillLWS).
					Replicas(2).
					Obj(),
			},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*prefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*prefillPod.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: prefillLWS + "-0", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   fmt.Sprintf("Not adopted by DisaggregatedSet test-ds: StatefulSet %s that controls %s-0 was recreated", prefillLWS, prefillLWS),
				},
			},
		},
		"keeps a worker Pod gated whose leader Pod was recreated with another UID": {
			ds: baseDS.Clone().Obj(),
			owners: []client.Object{
				decodeLWSObj.Obj(),
				decodeLeaderSTS.Obj(),
				decodeLeaderPod.Clone().UID("recreated").Obj(),
				decodeWorkerSTS.Obj(),
			},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*decodeWorkerPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*decodeLeaderPod.Clone().
					UID("recreated").
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("decode-leader").
					Obj(),
				*decodeWorkerPod.Clone().Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: decodeLWS + "-0-1", Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodNotAdopted,
					Message:   fmt.Sprintf("Not adopted by DisaggregatedSet test-ds: Pod %s-0 that controls %s-0 was recreated", decodeLWS, decodeLWS),
				},
			},
		},
		"ungates an adopted Pod whose owner reference was cleared": {
			ds:            baseDS.Clone().Obj(),
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*basePod.Clone().ManagedByKueueLabel().Gate(podconstants.SchedulingGateName).Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*basePod.Clone().ManagedByKueueLabel().Obj()},
		},
		"ungates an adopted Pod whose StatefulSet lost the reference to its LeaderWorkerSet": {
			ds: baseDS.Clone().Obj(),
			owners: []client.Object{
				prefillLWSObj.Obj(),
				testingsts.MakeStatefulSet(prefillLWS, testNS).UID(prefillLWS).Replicas(2).Obj(),
			},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*adoptedPrefillPod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods:      []corev1.Pod{*ungatedAdoptedPrefillPod.Clone().Obj()},
		},
		"does not adopt a new-revision Pod while the Pod it replaces is terminating on a node": {
			ds:        baseDS.Clone().Obj(),
			owners:    []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj(), prefillRev2LWSObj.Obj(), prefillRev2STS.Obj()},
			workloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods: []corev1.Pod{
				*terminatingPrefillPod.Clone().Obj(),
				*runningPrefillPod.Clone().Obj(),
				*prefillRev2Pod.Clone().Obj(),
			},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*terminatingPrefillPod.Clone().Obj(),
				*runningPrefillPod.Clone().Obj(),
				*prefillRev2Pod.Clone().Obj(),
			},
		},
		"adopts a new-revision Pod once the Pod it replaces is gone": {
			ds:            baseDS.Clone().Obj(),
			owners:        []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj(), prefillRev2LWSObj.Obj(), prefillRev2STS.Obj()},
			workloads:     []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods:          []corev1.Pod{*runningPrefillPod.Clone().Obj(), *prefillRev2Pod.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*runningPrefillPod.Clone().Obj(),
				*prefillRev2Pod.Clone().
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("prefill").
					Obj(),
			},
		},
		"adopts the oldest Pods first when the slice has fewer free slots": {
			ds:        baseDS.Clone().Obj(),
			owners:    []client.Object{prefillLWSObj.Obj(), prefillSTS.Obj(), prefillRev2LWSObj.Obj(), prefillRev2STS.Obj()},
			workloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			pods: []corev1.Pod{
				*prefillRev2Pod.Clone().CreationTimestamp(now).Obj(),
				*prefillPod.Clone().Name(prefillLWS + "-1").UID(prefillLWS + "-1").CreationTimestamp(now.Add(time.Second)).Obj(),
				*prefillPod.Clone().CreationTimestamp(now.Add(2 * time.Second)).Obj(),
			},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantPods: []corev1.Pod{
				*prefillRev2Pod.Clone().CreationTimestamp(now).
					ManagedByKueueLabel().
					Queue("lq").
					GroupNameAnnotation(wl0Name).
					PrebuiltWorkloadAnnotation(wl0Name).
					GroupTotalCount("5").
					RoleHash("prefill").
					Obj(),
				*adoptedPrefillPod.Clone().Name(prefillLWS + "-1").UID(prefillLWS + "-1").CreationTimestamp(now.Add(time.Second)).Obj(),
				*prefillPod.Clone().CreationTimestamp(now.Add(2 * time.Second)).Obj(),
			},
		},
		"ungates the Pods of a deleted DisaggregatedSet": {
			pods:     []corev1.Pod{*adoptedPrefillPod.Clone().Obj()},
			wantPods: []corev1.Pod{*ungatedAdoptedPrefillPod.Clone().Obj()},
		},
		"deletes a deactivated Workload when its slice is removed": {
			ds: baseDS.Clone().Obj(),
			workloads: []kueue.Workload{
				*baseWorkload.Clone().Obj(),
				*baseWorkload.Clone().Active(false).Name(wl1Name).
					Annotation(controllerconstants.ComponentWorkloadIndexAnnotation, "1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().Obj()},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       dsKey,
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonDeletedWorkload,
					Message:   fmt.Sprintf("Deleted Workload: %s/%s", testNS, wl1Name),
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder(disaggregatedsetv1.AddToScheme, leaderworkersetv1.AddToScheme)
			var ownerGets atomic.Int32
			clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, isWorkload := obj.(*kueue.Workload); isWorkload && tc.createErr != nil {
						return tc.createErr
					}
					return c.Create(ctx, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					pod, isPod := obj.(*corev1.Pod)
					if isPod && tc.replacementPod != nil && pod.Name == tc.replacementPod.Name {
						if err := c.Delete(ctx, pod); err != nil {
							return err
						}
						replacement := tc.replacementPod.DeepCopy()
						if err := c.Create(ctx, replacement); err != nil {
							return err
						}
						// The fake client does not enforce UID preconditions.
						preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
						if preconditions != nil && preconditions.UID != nil && *preconditions.UID != replacement.UID {
							return apierrors.NewConflict(corev1.Resource("pods"), pod.Name, errors.New("pod UID precondition failed"))
						}
					}
					return c.Delete(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch obj.(type) {
					case *appsv1.StatefulSet, *leaderworkersetv1.LeaderWorkerSet, *corev1.Pod:
						ownerGets.Add(1)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			indexer := utiltesting.AsIndexer(clientBuilder)

			objs := slices.Clone(tc.owners)
			if tc.ds != nil {
				objs = append(objs, tc.ds)
			}
			for i := range tc.workloads {
				objs = append(objs, &tc.workloads[i])
			}
			for i := range tc.pods {
				objs = append(objs, &tc.pods[i])
			}
			kClient := clientBuilder.WithObjects(objs...).Build()
			recorder := &utiltesting.EventRecorder{}

			reconciler, err := NewReconciler(ctx, kClient, indexer, recorder,
				jobframework.WithIntegrationManager(newTestIntegrationManager(t)))
			if err != nil {
				t.Fatalf("Error creating the reconciler: %v", err)
			}

			if _, err := reconciler.Reconcile(ctx, request); !errors.Is(err, tc.createErr) {
				t.Errorf("Reconcile returned error %v, want %v", err, tc.createErr)
			}

			gotWorkloads := &kueue.WorkloadList{}
			if err := kClient.List(ctx, gotWorkloads, client.InNamespace(testNS)); err != nil {
				t.Fatalf("Could not list Workloads after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items,
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
				cmpopts.SortSlices(func(a, b kueue.Workload) bool { return a.Name < b.Name }),
			); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}
			gotPods := &corev1.PodList{}
			if err := kClient.List(ctx, gotPods, client.InNamespace(testNS)); err != nil {
				t.Fatalf("Could not list Pods after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantPods, gotPods.Items,
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
				cmpopts.SortSlices(func(a, b corev1.Pod) bool { return a.Name < b.Name }),
			); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.SortSlices(utiltesting.SortEvents)); diff != "" {
				t.Errorf("Unexpected events (-want,+got):\n%s", diff)
			}
			if tc.wantOwnerGets != nil && ownerGets.Load() != *tc.wantOwnerGets {
				t.Errorf("Fetched %d owners one by one, want %d", ownerGets.Load(), *tc.wantOwnerGets)
			}
		})
	}
}

func TestReconcileDeletesOwnerAfterLastBlockingWorkloadIsRemoved(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	ctx, _ := utiltesting.ContextWithLog(t)
	ds := testingds.MakeDisaggregatedSet(testDS, testNS).
		UID(testDS).
		Queue("lq").
		Slices(1).
		Roles(testingds.MakeRole("prefill").Replicas(1)).
		Obj()
	deactivated := utiltestingapi.MakeWorkload(GetWorkloadName(testDS, testDS, 0), testNS).
		JobUID(testDS).
		OwnerReference(gvk, testDS, testDS).
		Active(false).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadEvicted,
			Status:             metav1.ConditionTrue,
			Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
			LastTransitionTime: metav1.NewTime(now),
		}).
		Obj()
	blocking := utiltestingapi.MakeWorkload(GetWorkloadName(testDS, testDS, 1), testNS).
		JobUID(testDS).
		OwnerReference(gvk, testDS, testDS).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
		AdmittedAt(true, now).
		Obj()
	clientBuilder := utiltesting.NewClientBuilder(disaggregatedsetv1.AddToScheme, leaderworkersetv1.AddToScheme)
	kClient := clientBuilder.WithObjects(ds, deactivated, blocking).Build()
	reconciler, err := NewReconciler(ctx, kClient, utiltesting.AsIndexer(clientBuilder), &utiltesting.EventRecorder{},
		jobframework.WithClock(fakeClock),
		jobframework.WithIntegrationManager(newTestIntegrationManager(t)),
		jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
			Workloads: &configapi.WorkloadRetentionPolicy{
				AfterDeactivatedByKueue: &metav1.Duration{Duration: time.Minute},
			},
		}),
	)
	if err != nil {
		t.Fatalf("Creating the reconciler: %v", err)
	}
	request := reconcile.Request{Name: testDS, Namespace: testNS}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("First Reconcile() error = %v", err)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(blocking), &kueue.Workload{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Blocking Workload still exists after the first reconcile: %v", err)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(ds), &disaggregatedsetv1.DisaggregatedSet{}); err != nil {
		t.Fatalf("DisaggregatedSet was deleted while the deactivated Workload remained: %v", err)
	}

	result, err := reconciler.Reconcile(ctx, request)
	if err != nil {
		t.Fatalf("Second Reconcile() error = %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, time.Minute)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(ds), &disaggregatedsetv1.DisaggregatedSet{}); err != nil {
		t.Fatalf("DisaggregatedSet was deleted before its deactivation retention period expired: %v", err)
	}

	fakeClock.Step(time.Minute)
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Third Reconcile() error = %v", err)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(ds), &disaggregatedsetv1.DisaggregatedSet{}); !apierrors.IsNotFound(err) {
		t.Errorf("DisaggregatedSet still exists after its last blocking Workload was removed and retention expired: %v", err)
	}
}
