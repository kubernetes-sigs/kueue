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

package pod

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ctrlconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

const (
	ownerTestNamespace = "test-ns"
	deployName         = "my-deploy"
	deployUID          = types.UID("deploy-uid")
	// Value of the "app" selector label MakeDeployment(deployName, ...) stamps.
	deployAppLabel = deployName + "-pod"
)

var rsGVK = appsv1.SchemeGroupVersion.WithKind("ReplicaSet")

// makeTestDeployment returns the Deployment every chain in this file hangs
// pods under, in the given pause state.
func makeTestDeployment(pauseState deploymentPauseState) *appsv1.Deployment {
	d := testingdeployment.MakeDeployment(deployName, ownerTestNamespace).UID(string(deployUID))
	switch pauseState {
	case kueuePaused:
		return d.PausedByKueue().Obj()
	case userPaused:
		return d.Paused(true).Obj()
	default:
		return d.Obj()
	}
}

type deploymentPauseState int

const (
	unpaused deploymentPauseState = iota
	userPaused
	kueuePaused
)

// makeTestReplicaSet returns a ReplicaSet controlled by the test Deployment.
func makeTestReplicaSet(name string, uid types.UID) *appsv1.ReplicaSet {
	return &appsv1.ReplicaSet{
		Name:      name,
		Namespace: ownerTestNamespace,
		UID:       uid,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "Deployment",
			Name:       deployName,
			UID:        deployUID,
			Controller: new(true),
		}},
	}
}

// makeOwnedPod returns a pod of the Deployment's ReplicaSet carrying the
// parent-suspension annotation, with the mutations applied.
func makeOwnedPod(name string, rs *appsv1.ReplicaSet, mutate ...func(*testingpod.PodWrapper)) *corev1.Pod {
	pod := testingpod.MakePod(name, ownerTestNamespace).
		UID(name+"-uid").
		Label("app", deployAppLabel).
		SuspendedByParent(deploymentconstants.FrameworkName).
		OwnerReferenceWithUID(rs.Name, rsGVK, string(rs.UID))
	for _, m := range mutate {
		m(pod)
	}
	return pod.Obj()
}

// makeForeignPod returns a pod matching the Deployment's selector without
// being owned by one of its ReplicaSets, with the mutations applied.
func makeForeignPod(name string, mutate ...func(*testingpod.PodWrapper)) *corev1.Pod {
	pod := testingpod.MakePod(name, ownerTestNamespace).
		UID(name+"-uid").
		Label("app", deployAppLabel)
	for _, m := range mutate {
		m(pod)
	}
	return pod.Obj()
}

func gatedPod() func(*testingpod.PodWrapper) {
	return func(p *testingpod.PodWrapper) {
		p.KueueSchedulingGate()
	}
}

func failingPod() func(*testingpod.PodWrapper) {
	return func(p *testingpod.PodWrapper) {
		p.StatusPhase(corev1.PodRunning).
			StatusContainerStatuses(corev1.ContainerStatus{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			})
	}
}

// newOwnerTestClient returns a fake client with the ReplicaSet index
// deploymentPodsState relies on.
func newOwnerTestClient(objs ...client.Object) client.Client {
	return utiltesting.NewClientBuilder().WithObjects(objs...).
		WithIndex(&appsv1.ReplicaSet{}, deploymentconstants.ReplicaSetControllerUIDIndexKey, IndexReplicaSetControllerUID).
		Build()
}

func TestFindParentDeployment(t *testing.T) {
	rs := makeTestReplicaSet("my-deploy-abc123", "rs-uid")

	tests := map[string]struct {
		pod      *corev1.Pod
		objects  []client.Object
		wantName string
		wantNil  bool
	}{
		"pod with no owner references returns nil": {
			pod:     testingpod.MakePod("my-pod", ownerTestNamespace).Obj(),
			wantNil: true,
		},
		"pod with non-ReplicaSet owner returns nil": {
			pod: testingpod.MakePod("my-pod", ownerTestNamespace).
				OwnerReference("my-job", appsv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			wantNil: true,
		},
		"pod whose ReplicaSet does not exist returns nil": {
			pod: testingpod.MakePod("my-pod", ownerTestNamespace).
				OwnerReference("deleted-rs", rsGVK).
				Obj(),
			wantNil: true,
		},
		"ReplicaSet with no Deployment owner returns nil": {
			pod: testingpod.MakePod("my-pod", ownerTestNamespace).
				OwnerReferenceWithUID("orphan-rs", rsGVK, "orphan-rs-uid").
				Obj(),
			objects: []client.Object{
				&appsv1.ReplicaSet{
					Name:      "orphan-rs",
					Namespace: ownerTestNamespace,
					UID:       "orphan-rs-uid",
				},
			},
			wantNil: true,
		},
		"Deployment does not exist returns nil": {
			pod: testingpod.MakePod("my-pod", ownerTestNamespace).
				OwnerReferenceWithUID(rs.Name, rsGVK, string(rs.UID)).
				Obj(),
			objects: []client.Object{rs},
			wantNil: true,
		},
		"full chain Pod -> ReplicaSet -> Deployment returns the Deployment": {
			pod: testingpod.MakePod("my-pod", ownerTestNamespace).
				OwnerReferenceWithUID(rs.Name, rsGVK, string(rs.UID)).
				Obj(),
			objects:  []client.Object{rs, makeTestDeployment(unpaused)},
			wantName: deployName,
		},
		"mismatched ReplicaSet UID returns nil": {
			pod: testingpod.MakePod("my-pod", ownerTestNamespace).
				OwnerReferenceWithUID(rs.Name, rsGVK, "wrong-uid").
				Obj(),
			objects: []client.Object{rs, makeTestDeployment(unpaused)},
			wantNil: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			c := newOwnerTestClient(tc.objects...)

			got, err := findParentDeployment(ctx, c, tc.pod)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantNil {
				if got != nil {
					t.Errorf("expected nil, got %s", got.Name)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil Deployment, got nil")
			}
			if diff := cmp.Diff(tc.wantName, got.Name); diff != "" {
				t.Errorf("unexpected Deployment name (-want +got):\n%s", diff)
			}
		})
	}
}

func TestResumeParent(t *testing.T) {
	rs := makeTestReplicaSet("my-deploy-abc123", "rs-uid")
	repPod := func() *corev1.Pod {
		// The reconciler calls ResumeParent once the pod runs, so the
		// representative pod is ungated by default.
		return makeOwnedPod("my-pod", rs)
	}

	tests := map[string]struct {
		gateEnabled bool
		pauseState  deploymentPauseState
		pods        []client.Object
		// makeJob overrides how the reconciled Pod is built; the default is
		// an ungated owned pod.
		makeJob    func() *Pod
		wantPaused bool
		wantAnnot  bool
		wantEvent  string
	}{
		"unpauses a Kueue-paused Deployment when no pod waits for quota": {
			gateEnabled: true,
			pauseState:  kueuePaused,
			pods:        []client.Object{rs, repPod()},
			wantPaused:  false,
			wantAnnot:   false,
			wantEvent:   ReasonUnpausedByKueue,
		},
		"keeps the pause while sibling pods are still gated": {
			gateEnabled: true,
			pauseState:  kueuePaused,
			pods: []client.Object{
				rs, repPod(),
				makeOwnedPod("my-pod-sibling", rs, gatedPod()),
			},
			wantPaused: true,
			wantAnnot:  true,
		},
		"unpauses when a sibling pod fails even if others are still gated": {
			gateEnabled: true,
			pauseState:  kueuePaused,
			pods: []client.Object{
				rs, repPod(),
				makeOwnedPod("my-pod-sibling", rs, gatedPod()),
				makeOwnedPod("my-pod-failing", rs, failingPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
			wantEvent:  ReasonUnpausedByKueue,
		},
		"re-pauses after a failure blip lifted the pause and the pod recovered": {
			gateEnabled: true,
			// The unpause on failure removed the annotation; the recovered
			// pod must re-establish it while a sibling is still gated.
			pauseState: unpaused,
			pods: []client.Object{
				rs, repPod(),
				makeOwnedPod("my-pod-sibling", rs, gatedPod()),
			},
			wantPaused: true,
			wantAnnot:  true,
			wantEvent:  ReasonPausedByKueue,
		},
		"ignores a foreign gated pod when deciding whether to re-pause": {
			gateEnabled: true,
			// Same shape as the re-pause case, but the gated pod only
			// matches the selector; it is not owned by the Deployment.
			pauseState: unpaused,
			pods: []client.Object{
				rs, repPod(),
				makeForeignPod("my-pod-foreign", gatedPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
		},
		"does not touch a user-paused Deployment": {
			gateEnabled: true,
			pauseState:  userPaused,
			pods: []client.Object{
				rs, repPod(),
				makeOwnedPod("my-pod-sibling", rs, gatedPod()),
			},
			wantPaused: true,
			wantAnnot:  false,
		},
		"lifts a Kueue pause even while sibling pods are gated when the gate is off": {
			gateEnabled: false,
			pauseState:  kueuePaused,
			pods: []client.Object{
				rs, repPod(),
				makeOwnedPod("my-pod-sibling", rs, gatedPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
			wantEvent:  ReasonUnpausedByKueue,
		},
		"no-op without the Kueue annotation when the gate is off": {
			gateEnabled: false,
			pauseState:  unpaused,
			pods: []client.Object{
				rs, repPod(),
				makeOwnedPod("my-pod-sibling", rs, gatedPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
		},
		"no-op for non-Deployment pod": {
			gateEnabled: true,
			pods: []client.Object{
				testingpod.MakePod("standalone-pod", ownerTestNamespace).Obj(),
			},
			makeJob: func() *Pod {
				return &Pod{pod: *testingpod.MakePod("standalone-pod", ownerTestNamespace).Obj()}
			},
			wantPaused: false,
			wantAnnot:  false,
		},
		"handles pod group using first pod": {
			gateEnabled: true,
			pauseState:  kueuePaused,
			pods: []client.Object{
				makeTestReplicaSet("my-deploy-abc123", "rs-uid"), repPod(),
			},
			makeJob: func() *Pod {
				return &Pod{isGroup: true, list: corev1.PodList{Items: []corev1.Pod{*repPod()}}}
			},
			wantPaused: false,
			wantAnnot:  false,
			wantEvent:  ReasonUnpausedByKueue,
		},
		"empty pod group is a no-op": {
			gateEnabled: true,
			makeJob: func() *Pod {
				return &Pod{isGroup: true, list: corev1.PodList{}}
			},
			wantPaused: false,
			wantAnnot:  false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.DeploymentParentSuspension, tc.gateEnabled)

			ctx, _ := utiltesting.ContextWithLog(t)
			objects := append(tc.pods, makeTestDeployment(tc.pauseState))
			c := newOwnerTestClient(objects...)

			p := &Pod{pod: *repPod()}
			if tc.makeJob != nil {
				p = tc.makeJob()
			}

			recorder := &utiltesting.EventRecorder{}
			if err := p.ResumeParent(ctx, c, recorder); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			deploy := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKey{Name: deployName, Namespace: ownerTestNamespace}, deploy); err != nil {
				t.Fatalf("failed to get Deployment: %v", err)
			}
			if deploy.Spec.Paused != tc.wantPaused {
				t.Errorf("Deployment.Spec.Paused = %v, want %v", deploy.Spec.Paused, tc.wantPaused)
			}
			_, hasAnnot := deploy.Annotations[ctrlconstants.PausedByKueueAnnotation]
			if hasAnnot != tc.wantAnnot {
				t.Errorf("PausedByKueueAnnotation present = %v, want %v", hasAnnot, tc.wantAnnot)
			}
			gotReasons := make([]string, 0, len(recorder.RecordedEvents))
			for _, ev := range recorder.RecordedEvents {
				gotReasons = append(gotReasons, ev.Reason)
			}
			wantReasons := []string{}
			if tc.wantEvent != "" {
				wantReasons = []string{tc.wantEvent}
			}
			if diff := cmp.Diff(wantReasons, gotReasons); diff != "" {
				t.Errorf("unexpected events (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSuspendParent(t *testing.T) {
	rs := makeTestReplicaSet("my-deploy-abc123", "rs-uid")
	// The reconciler calls SuspendParent for gated or terminated pods, so
	// the representative pod is gated unless a case overrides it.
	gatedRepPod := func() *corev1.Pod {
		return makeOwnedPod("my-pod", rs, gatedPod())
	}

	tests := map[string]struct {
		pauseState deploymentPauseState
		pods       []client.Object
		// makeJob overrides how the reconciled Pod is built; the default is
		// the gated representative pod.
		makeJob    func() *Pod
		wantPaused bool
		wantAnnot  bool
		wantEvent  string
	}{
		"pauses parent Deployment when a gated pod waits for quota": {
			pauseState: unpaused,
			pods:       []client.Object{rs, gatedRepPod()},
			wantPaused: true,
			wantAnnot:  true,
			wantEvent:  ReasonPausedByKueue,
		},
		"keeps an already Kueue-paused Deployment paused": {
			pauseState: kueuePaused,
			pods:       []client.Object{rs, gatedRepPod()},
			wantPaused: true,
			wantAnnot:  true,
		},
		"does not touch a user-paused Deployment": {
			pauseState: userPaused,
			pods:       []client.Object{rs, gatedRepPod()},
			wantPaused: true,
			wantAnnot:  false,
		},
		"does not pause when a sibling pod is failing": {
			pauseState: unpaused,
			pods: []client.Object{
				rs, gatedRepPod(),
				makeOwnedPod("my-pod-failing", rs, failingPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
		},
		"unpauses a Kueue-paused Deployment when a sibling pod is failing": {
			pauseState: kueuePaused,
			pods: []client.Object{
				rs, gatedRepPod(),
				makeOwnedPod("my-pod-failing", rs, failingPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
			wantEvent:  ReasonUnpausedByKueue,
		},
		"does not pause when the representative pod has failed": {
			pauseState: unpaused,
			pods: []client.Object{
				rs,
				makeOwnedPod("my-pod", rs, func(p *testingpod.PodWrapper) {
					p.StatusPhase(corev1.PodFailed)
				}),
			},
			wantPaused: false,
			wantAnnot:  false,
		},
		"pauses when a sibling is gated even if the representative pod is terminal": {
			pauseState: unpaused,
			pods: []client.Object{
				rs,
				makeOwnedPod("my-pod", rs, func(p *testingpod.PodWrapper) {
					p.StatusPhase(corev1.PodSucceeded)
				}),
				makeOwnedPod("my-pod-other", rs, gatedPod()),
			},
			wantPaused: true,
			wantAnnot:  true,
			wantEvent:  ReasonPausedByKueue,
		},
		"ignores a foreign gated pod with colliding labels": {
			pauseState: unpaused,
			pods: []client.Object{
				rs,
				// Terminal representative pod: without the ownership filter
				// the foreign gated pod would pause the Deployment.
				makeOwnedPod("my-pod", rs, func(p *testingpod.PodWrapper) {
					p.StatusPhase(corev1.PodSucceeded)
				}),
				makeForeignPod("my-pod-foreign", gatedPod()),
			},
			wantPaused: false,
			wantAnnot:  false,
		},
		"no-op for non-Deployment pod": {
			pauseState: unpaused,
			pods:       []client.Object{testingpod.MakePod("plain", ownerTestNamespace).Obj()},
			makeJob: func() *Pod {
				return &Pod{pod: *testingpod.MakePod("plain", ownerTestNamespace).Obj()}
			},
			wantPaused: false,
			wantAnnot:  false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			objects := append(tc.pods, makeTestDeployment(tc.pauseState))
			c := newOwnerTestClient(objects...)

			p := &Pod{pod: *gatedRepPod()}
			if tc.makeJob != nil {
				p = tc.makeJob()
			}

			recorder := &utiltesting.EventRecorder{}
			if err := p.SuspendParent(ctx, c, recorder); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			deploy := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKey{Name: deployName, Namespace: ownerTestNamespace}, deploy); err != nil {
				t.Fatalf("failed to get Deployment: %v", err)
			}
			if deploy.Spec.Paused != tc.wantPaused {
				t.Errorf("Deployment.Spec.Paused = %v, want %v", deploy.Spec.Paused, tc.wantPaused)
			}
			_, hasAnnot := deploy.Annotations[ctrlconstants.PausedByKueueAnnotation]
			if hasAnnot != tc.wantAnnot {
				t.Errorf("PausedByKueueAnnotation present = %v, want %v", hasAnnot, tc.wantAnnot)
			}
			gotReasons := make([]string, 0, len(recorder.RecordedEvents))
			for _, ev := range recorder.RecordedEvents {
				gotReasons = append(gotReasons, ev.Reason)
			}
			wantReasons := []string{}
			if tc.wantEvent != "" {
				wantReasons = []string{tc.wantEvent}
			}
			if diff := cmp.Diff(wantReasons, gotReasons); diff != "" {
				t.Errorf("unexpected events (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParentSuspensionNoChurnInSteadyState(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.DeploymentParentSuspension, true)

	rs := makeTestReplicaSet("my-deploy-abc123", "rs-uid")
	gatedRepPod := makeOwnedPod("my-pod", rs, gatedPod())
	runningPod := makeOwnedPod("my-pod-running", rs)
	gatedSibling := makeOwnedPod("my-pod-sibling", rs, gatedPod())

	ctx, _ := utiltesting.ContextWithLog(t)
	c := newOwnerTestClient(makeTestDeployment(kueuePaused), rs, gatedRepPod, runningPod, gatedSibling)
	recorder := &utiltesting.EventRecorder{}

	// Repeated reconciles of both the gated and the running pod against the
	// converged, Kueue-paused Deployment: every reconcile must be a read-only
	// no-op.
	gatedJob := &Pod{pod: *gatedRepPod}
	runningJob := &Pod{pod: *runningPod}
	for range 5 {
		if err := gatedJob.SuspendParent(ctx, c, recorder); err != nil {
			t.Fatalf("SuspendParent: %v", err)
		}
		if err := runningJob.ResumeParent(ctx, c, recorder); err != nil {
			t.Fatalf("ResumeParent: %v", err)
		}
	}

	deploy := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKey{Name: deployName, Namespace: ownerTestNamespace}, deploy); err != nil {
		t.Fatalf("failed to get Deployment: %v", err)
	}
	if !deploy.Spec.Paused {
		t.Error("Deployment.Spec.Paused = false, want true")
	}
	if got := deploy.Annotations[ctrlconstants.PausedByKueueAnnotation]; got != "true" {
		t.Errorf("PausedByKueueAnnotation = %q, want %q", got, "true")
	}
	// A pause or unpause is always followed by an event, so an empty
	// recorder proves none of the repeated reconciles wrote anything.
	gotReasons := make([]string, 0, len(recorder.RecordedEvents))
	for _, ev := range recorder.RecordedEvents {
		gotReasons = append(gotReasons, ev.Reason)
	}
	if diff := cmp.Diff([]string{}, gotReasons); diff != "" {
		t.Errorf("unexpected events (-want +got):\n%s", diff)
	}
}

func TestDeploymentPodsState(t *testing.T) {
	rs := makeTestReplicaSet("my-deploy-abc123", "rs-uid")
	otherDeployRS := makeTestReplicaSet("other-deploy-abc123", "other-rs-uid")
	otherDeployRS.OwnerReferences[0].UID = "other-deploy-uid"

	tests := map[string]struct {
		pods      []client.Object
		wantGated bool
		wantFail  bool
	}{
		"no pods": {
			pods: []client.Object{rs},
		},
		"healthy owned pod only": {
			pods: []client.Object{rs, makeOwnedPod("pod-1", rs)},
		},
		"gated owned pod only": {
			pods:      []client.Object{rs, makeOwnedPod("pod-1", rs, gatedPod())},
			wantGated: true,
		},
		"failing owned pod only": {
			pods:     []client.Object{rs, makeOwnedPod("pod-1", rs, failingPod())},
			wantFail: true,
		},
		"gated and failing owned pods": {
			pods: []client.Object{
				rs,
				makeOwnedPod("pod-1", rs, gatedPod()),
				makeOwnedPod("pod-2", rs, failingPod()),
			},
			wantGated: true,
			wantFail:  true,
		},
		"gated owned pod with failure-like status is gated but not failing": {
			pods: []client.Object{rs, makeOwnedPod("pod-1", rs, gatedPod(), failingPod())},
			// A gated pod is never in a failure state, but it still waits for
			// quota, so it counts as gated.
			wantGated: true,
		},
		"pod in different namespace is not matched": {
			pods: []client.Object{
				rs,
				func() *corev1.Pod {
					p := makeForeignPod("pod-1", gatedPod())
					p.Namespace = "other-ns"
					return p
				}(),
			},
		},
		"deleting gated pod is not counted": {
			pods: []client.Object{
				rs,
				makeOwnedPod("pod-1", rs, gatedPod(), func(p *testingpod.PodWrapper) {
					p.Finalizer("test-finalizer")
					p.DeletionTimestamp(time.Now())
				}),
			},
		},
		"deleting failing pod is not counted": {
			pods: []client.Object{
				rs,
				makeOwnedPod("pod-1", rs, failingPod(), func(p *testingpod.PodWrapper) {
					p.Finalizer("test-finalizer")
					p.DeletionTimestamp(time.Now())
				}),
			},
		},
		"live gated pod is counted next to a deleting one": {
			pods: []client.Object{
				rs,
				makeOwnedPod("pod-1", rs, gatedPod(), func(p *testingpod.PodWrapper) {
					p.Finalizer("test-finalizer")
					p.DeletionTimestamp(time.Now())
				}),
				makeOwnedPod("pod-2", rs, gatedPod()),
			},
			wantGated: true,
		},
		"foreign gated pod with colliding labels is ignored": {
			pods: []client.Object{
				rs,
				makeForeignPod("pod-1", gatedPod()),
			},
		},
		"pod owned by a ReplicaSet of another Deployment is ignored": {
			pods: []client.Object{
				rs,
				makeOwnedPod("pod-1", otherDeployRS, gatedPod()),
			},
		},
		"pod with no controller reference is ignored": {
			pods: []client.Object{
				rs,
				func() *corev1.Pod {
					p := makeForeignPod("pod-1", gatedPod())
					p.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: rsGVK.GroupVersion().String(),
						Kind:       rsGVK.Kind,
						Name:       rs.Name,
						// No Controller: not a controlled member of the RS.
					}}
					return p
				}(),
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			deploy := makeTestDeployment(unpaused)
			objects := append(tc.pods, deploy)
			c := newOwnerTestClient(objects...)

			gotGated, gotFailing, err := deploymentPodsState(ctx, c, deploy)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotGated != tc.wantGated {
				t.Errorf("deploymentPodsState() hasGated = %v, want %v", gotGated, tc.wantGated)
			}
			if gotFailing != tc.wantFail {
				t.Errorf("deploymentPodsState() hasFailing = %v, want %v", gotFailing, tc.wantFail)
			}
		})
	}
}

func TestPodInFailureState(t *testing.T) {
	waitingPod := func(reason string) *corev1.Pod {
		return testingpod.MakePod("pod", ownerTestNamespace).
			StatusContainerStatuses(corev1.ContainerStatus{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
			}).
			Obj()
	}
	scheduledCond := func(status corev1.ConditionStatus, reason string) *corev1.Pod {
		return testingpod.MakePod("pod", ownerTestNamespace).
			StatusConditions(corev1.PodCondition{
				Type:   corev1.PodScheduled,
				Status: status,
				Reason: reason,
			}).
			Obj()
	}

	tests := map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"gated pod is not failing": {
			pod: testingpod.MakePod("pod", ownerTestNamespace).KueueSchedulingGate().Obj(),
		},
		"running and Ready pod is not failing": {
			pod: testingpod.MakePod("pod", ownerTestNamespace).
				StatusPhase(corev1.PodRunning).
				StatusConditions(corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}).
				StatusContainerStatuses(corev1.ContainerStatus{
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}).
				Obj(),
		},
		"running but not Ready pod is not failing": {
			pod: testingpod.MakePod("pod", ownerTestNamespace).
				StatusPhase(corev1.PodRunning).
				StatusConditions(corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse}).
				StatusContainerStatuses(corev1.ContainerStatus{
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}).
				Obj(),
		},
		"ContainerCreating is not failing": {
			pod: waitingPod("ContainerCreating"),
		},
		"PodInitializing is not failing": {
			pod: waitingPod("PodInitializing"),
		},
		"phase Succeeded is not failing": {
			pod: testingpod.MakePod("pod", ownerTestNamespace).StatusPhase(corev1.PodSucceeded).Obj(),
		},
		// Unschedulable is transient node pressure: either it clears or the
		// pod stays gated behind quota; unpausing for it would flap.
		"PodScheduled False with an unschedulable reason is not failing": {
			pod: scheduledCond(corev1.ConditionFalse, corev1.PodReasonUnschedulable),
		},
		"PodScheduled False with another reason is not failing": {
			pod: scheduledCond(corev1.ConditionFalse, "SomeOtherReason"),
		},
		"PodScheduled True is not failing": {
			pod: scheduledCond(corev1.ConditionTrue, ""),
		},
		"phase Failed is failing": {
			pod:  testingpod.MakePod("pod", ownerTestNamespace).StatusPhase(corev1.PodFailed).Obj(),
			want: true,
		},
		"container CrashLoopBackOff is failing": {
			pod:  waitingPod("CrashLoopBackOff"),
			want: true,
		},
		"init container CrashLoopBackOff is failing": {
			pod: func() *corev1.Pod {
				p := testingpod.MakePod("pod", ownerTestNamespace).Obj()
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				}}
				return p
			}(),
			want: true,
		},
		"container ImagePullBackOff is failing": {
			pod:  waitingPod("ImagePullBackOff"),
			want: true,
		},
		// The first, transient pull attempt is not a failure signal: the
		// kubelet retries, and a stuck pull escalates to ImagePullBackOff.
		"container ErrImagePull is not failing": {
			pod: waitingPod("ErrImagePull"),
		},
		"container RunContainerError is failing": {
			pod:  waitingPod("RunContainerError"),
			want: true,
		},
		"container CreateContainerError is failing": {
			pod:  waitingPod("CreateContainerError"),
			want: true,
		},
		"container CreateContainerConfigError is failing": {
			pod:  waitingPod("CreateContainerConfigError"),
			want: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := podInFailureState(tc.pod); got != tc.want {
				t.Errorf("podInFailureState() = %v, want %v", got, tc.want)
			}
		})
	}
}
