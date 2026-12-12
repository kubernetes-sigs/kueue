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
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	"k8s.io/component-base/metrics/testutil"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconsts "sigs.k8s.io/kueue/pkg/controller/constants"
	utilindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/resources"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
)

type keyUIDs struct {
	key  types.NamespacedName
	uids []types.UID
}

func TestPodsReady(t *testing.T) {
	basePodWrapper := testingpod.MakePod("test-pod", "test-ns").Queue("test-queue")
	readyPodWrapper := basePodWrapper.Clone().
		StatusConditions(corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	// The kubelet flips PodReady to False once a pod completes, so a Succeeded pod
	// carries the same conditions as a pod that is not ready.
	succeededPodWrapper := basePodWrapper.Clone().
		StatusPhase(corev1.PodSucceeded).
		StatusConditions(corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse})
	groupDriverWrapper := basePodWrapper.Clone().Name("driver").GroupNameLabel("test-group")

	testCases := map[string]struct {
		pod          *corev1.Pod
		groupPods    []corev1.Pod
		featureGates map[featuregate.Feature]bool
		want         bool
	}{
		"single pod is ready": {
			pod:  readyPodWrapper.Clone().Obj(),
			want: true,
		},
		"single pod is not ready": {
			pod:  basePodWrapper.Clone().Obj(),
			want: false,
		},
		"pod group with all pods ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*readyPodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: true,
		},
		"pod group with fewer pods than expected": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").Obj(),
			},
			want: false,
		},
		"pod group with all pods present but not all ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").Obj(),
				*basePodWrapper.Clone().Name("worker-1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: false,
		},
		"single pod succeeded": {
			pod:  succeededPodWrapper.Clone().Obj(),
			want: true,
		},
		"single pod succeeded, gate disabled": {
			pod: succeededPodWrapper.Clone().Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.PodIntegrationCountSucceededPodsAsReady: false,
			},
			want: false,
		},
		"pod group with some pods succeeded and the rest ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*readyPodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: true,
		},
		"pod group with some pods succeeded and the rest ready, gate disabled": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*readyPodWrapper.Clone().Name("worker-2").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PodIntegrationCountSucceededPodsAsReady: false,
			},
			want: false,
		},
		"pod group with all pods succeeded": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").Obj(),
				*succeededPodWrapper.Clone().Name("worker-1").Obj(),
				*succeededPodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: true,
		},
		"pod group with all pods succeeded, gate disabled": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").Obj(),
				*succeededPodWrapper.Clone().Name("worker-1").Obj(),
				*succeededPodWrapper.Clone().Name("worker-2").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.PodIntegrationCountSucceededPodsAsReady: false,
			},
			want: false,
		},
		"pod group with some pods succeeded and one pending": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: false,
		},
		"serving pod group with some pods succeeded and the rest ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").PodGroupServingAnnotation().Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*readyPodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: false,
		},
		"serving pod group with all pods ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").PodGroupServingAnnotation().Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*readyPodWrapper.Clone().Name("worker-2").Obj(),
			},
			want: true,
		},
		"pod group without total count annotation": {
			pod: groupDriverWrapper.Clone().Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
			},
			want: false,
		},
		"pod group with malformed total count annotation": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("invalid").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
			},
			want: false,
		},
		"pod group within max not-ready count with gate enabled": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("1").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("1").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("1").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: true,
		},
		"pod group within max not-ready count even when fewer than total pods are created": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("1").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("1").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("1").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: true,
		},
		"pod group within max not-ready count with succeeded and ready pods": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("1").Obj(),
			groupPods: []corev1.Pod{
				*succeededPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("1").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("1").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.WaitForPodsReadyMaxNotReady: true},
			want:         true,
		},
		"pod group within max not-ready count with gate disabled": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("1").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("1").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("1").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: false,
			},
			want: false,
		},
		"pod group exceeding max not-ready count with gate enabled": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("1").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("1").Obj(),
				*basePodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("1").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with divergent max not-ready count annotations uses the strictest": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("2").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("2").Obj(),
				*basePodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("0").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("0").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with partially propagated max not-ready count falls back to 0": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("1").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("1").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with zero max not-ready count requires all pods ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("0").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("0").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("0").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("0").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with negative max not-ready count falls back to 0": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("-1").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("-1").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("-1").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("-1").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with max not-ready count equal to total count falls back to 0": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("3").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("3").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("3").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("3").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with max not-ready count exceeding total count falls back to 0": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("5").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("5").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("5").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("5").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
		"pod group with max not-ready count exceeding total count succeeds when all total pods ready": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("5").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("5").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("5").Obj(),
				*readyPodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("5").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: true,
		},
		"pod group with malformed max not-ready count falls back to 0": {
			pod: groupDriverWrapper.Clone().GroupTotalCount("3").GroupMaxNotReadyCount("invalid").Obj(),
			groupPods: []corev1.Pod{
				*readyPodWrapper.Clone().Name("driver").GroupMaxNotReadyCount("invalid").Obj(),
				*readyPodWrapper.Clone().Name("worker-1").GroupMaxNotReadyCount("invalid").Obj(),
				*basePodWrapper.Clone().Name("worker-2").GroupMaxNotReadyCount("invalid").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			want: false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			pod := FromObject(tc.pod)
			if len(tc.groupPods) != 0 {
				pod.isGroup = true
				pod.list = corev1.PodList{Items: tc.groupPods}
			}
			got := pod.PodsReady(ctx, nil)
			if tc.want != got {
				t.Errorf("Unexpected response (want: %v, got: %v)", tc.want, got)
			}
		})
	}
}

func TestRun(t *testing.T) {
	roleA := "role-a"
	gpu := corev1.ResourceName("nvidia.com/gpu")
	runInfoRoleA := []podset.PodSetInfo{{Name: kueue.NewPodSetReference(roleA)}}

	gatedGroupPod := func(name, cpu string) corev1.Pod {
		return *testingpod.MakePod(name, metav1.NamespaceDefault).
			Image("", nil).
			Request(corev1.ResourceCPU, cpu).
			RoleHash(roleA).
			KueueSchedulingGate().
			Obj()
	}
	ungatedGroupPod := func(name, cpu string) corev1.Pod {
		return *testingpod.MakePod(name, metav1.NamespaceDefault).
			Image("", nil).
			Request(corev1.ResourceCPU, cpu).
			RoleHash(roleA).
			Obj()
	}
	gatedOversizedPod := func() corev1.Pod {
		return *testingpod.MakePod("p1", metav1.NamespaceDefault).
			Image("", nil).
			Request(corev1.ResourceCPU, "1").
			Request(gpu, "1").
			RoleHash(roleA).
			KueueSchedulingGate().
			Obj()
	}
	ungatedOversizedPod := func() corev1.Pod {
		return *testingpod.MakePod("p1", metav1.NamespaceDefault).
			Image("", nil).
			Request(corev1.ResourceCPU, "1").
			Request(gpu, "1").
			RoleHash(roleA).
			Obj()
	}
	gatedInitContainerPod := func() corev1.Pod {
		p := podWithInitContainer("p1", roleA, "2")
		p.Namespace = metav1.NamespaceDefault
		gate(p)
		return *p
	}
	gatedSidecarPod := func() corev1.Pod {
		p := podWithSidecar("p1", roleA, "2")
		p.Namespace = metav1.NamespaceDefault
		gate(p)
		return *p
	}
	gatedPodLevelResourcesPod := func() corev1.Pod {
		p := podWithPodLevelResources("p1", roleA, "2")
		p.Namespace = metav1.NamespaceDefault
		gate(p)
		return *p
	}

	ungatedInitContainerPod := func() corev1.Pod {
		p := podWithInitContainer("p1", roleA, "2")
		p.Namespace = metav1.NamespaceDefault
		return *p
	}
	ungatedSidecarPod := func() corev1.Pod {
		p := podWithSidecar("p1", roleA, "2")
		p.Namespace = metav1.NamespaceDefault
		return *p
	}
	ungatedPodLevelResourcesPod := func() corev1.Pod {
		p := podWithPodLevelResources("p1", roleA, "2")
		p.Namespace = metav1.NamespaceDefault
		return *p
	}
	limitsPod := func(cpu string, gated bool) corev1.Pod {
		w := testingpod.MakePod("p1", metav1.NamespaceDefault).
			Image("", nil).
			RequestAndLimit(corev1.ResourceCPU, cpu).
			RoleHash(roleA)
		if gated {
			w = w.KueueSchedulingGate()
		}
		return *w.Obj()
	}
	runtimeClassPod := func(gated bool) corev1.Pod {
		p := gatedGroupPod("p1", "1")
		if !gated {
			p = ungatedGroupPod("p1", "1")
		}
		p.Spec.RuntimeClassName = new("kata")
		p.Spec.Overhead = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}
		return p
	}

	wlWithRoleA := func(cpu string) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
			PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).
				Request(corev1.ResourceCPU, cpu).
				Obj()).
			Obj()
	}
	wlWithRoleALimits := func(cpu string) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
			PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).
				Limit(corev1.ResourceCPU, cpu).
				Obj()).
			Obj()
	}
	wlWithRoleANoRequests := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
		PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).Obj()).
		Obj()
	wlWithRoleARuntimeClass := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
		PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).
			Request(corev1.ResourceCPU, "1").
			RuntimeClass("kata").
			Obj()).
		Obj()
	defaultRequestLimitRange := utiltesting.MakeLimitRange("defaults", metav1.NamespaceDefault).
		WithValue("DefaultRequest", corev1.ResourceCPU, "1").
		Obj()
	kataRuntimeClass := utiltesting.MakeRuntimeClass("kata", "kata").
		PodOverhead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}).
		Obj()
	verifyRoleRequests := map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true}

	testCases := map[string]struct {
		initObjects  []client.Object
		wl           *kueue.Workload
		pods         []corev1.Pod
		runInfo      []podset.PodSetInfo
		isGroup      bool
		featureGates map[featuregate.Feature]bool
		wantErr      error
		wantPods     []corev1.Pod
		wantEvents   []utiltesting.EventRecord
	}{
		"pod set info > 1 for the single pod": {
			wl:       utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).Obj(),
			pods:     []corev1.Pod{*testingpod.MakePod("test-pod", metav1.NamespaceDefault).Obj()},
			runInfo:  make([]podset.PodSetInfo, 2),
			wantErr:  podset.ErrInvalidPodsetInfo,
			wantPods: []corev1.Pod{*testingpod.MakePod("test-pod", metav1.NamespaceDefault).Obj()},
		},
		"honest group within reservation is ungated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedGroupPod("p1", "1"), gatedGroupPod("p2", "1")},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedGroupPod("p1", "1"), ungatedGroupPod("p2", "1")},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
				{Key: types.NamespacedName{Name: "p2", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"forged hash requesting more than the role reserves keeps only that pod gated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedGroupPod("p1", "1"), gatedGroupPod("p2", "2")},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedGroupPod("p1", "1"), gatedGroupPod("p2", "2")},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
				{
					Key:       types.NamespacedName{Name: "p2", Namespace: metav1.NamespaceDefault},
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonPodExceedsRoleRequests,
					Message:   `Pod "p2" requests more cpu than podset "role-a" reserves`,
				},
			},
		},
		"pod requesting a resource the role reserves none of is kept gated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedOversizedPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{gatedOversizedPod()},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more nvidia.com/gpu than podset "role-a" reserves`,
			}},
		},
		"pod requesting less than the role reserves is ungated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedGroupPod("p1", "500m")},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedGroupPod("p1", "500m")},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"unknown role name is a permanent error": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods: []corev1.Pod{
				*testingpod.MakePod("p1", metav1.NamespaceDefault).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					RoleHash("role-unknown").
					KueueSchedulingGate().
					Obj(),
			},
			runInfo: runInfoRoleA,
			isGroup: true,
			wantErr: podset.ErrInvalidPodsetInfo,
			wantPods: []corev1.Pod{
				*testingpod.MakePod("p1", metav1.NamespaceDefault).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					RoleHash("role-unknown").
					KueueSchedulingGate().
					Obj(),
			},
		},
		"init-container requests above the reservation keep the pod gated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedInitContainerPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{gatedInitContainerPod()},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more cpu than podset "role-a" reserves`,
			}},
		},
		"sidecar requests above the reservation keep the pod gated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedSidecarPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{gatedSidecarPod()},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more cpu than podset "role-a" reserves`,
			}},
		},
		"pod-level resource requests above the reservation keep the pod gated": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedPodLevelResourcesPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{gatedPodLevelResourcesPod()},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more cpu than podset "role-a" reserves`,
			}},
		},
		"pod fitting a role whose template sets only limits is ungated": {
			featureGates: verifyRoleRequests,
			wl:           wlWithRoleALimits("1"),
			pods:         []corev1.Pod{limitsPod("1", true)},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{limitsPod("1", false)},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"pod requesting more than a limits-only role reserves is kept gated": {
			featureGates: verifyRoleRequests,
			wl:           wlWithRoleALimits("1"),
			pods:         []corev1.Pod{limitsPod("2", true)},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{limitsPod("2", true)},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more cpu than podset "role-a" reserves`,
			}},
		},
		"pod fitting a role whose requests come from the LimitRange defaultRequest is ungated": {
			featureGates: verifyRoleRequests,
			initObjects:  []client.Object{defaultRequestLimitRange},
			wl:           wlWithRoleANoRequests,
			pods:         []corev1.Pod{gatedGroupPod("p1", "1")},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedGroupPod("p1", "1")},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"pod requesting more than the LimitRange defaultRequest is kept gated": {
			featureGates: verifyRoleRequests,
			initObjects:  []client.Object{defaultRequestLimitRange},
			wl:           wlWithRoleANoRequests,
			pods:         []corev1.Pod{gatedGroupPod("p1", "2")},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{gatedGroupPod("p1", "2")},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more cpu than podset "role-a" reserves`,
			}},
		},
		"pod with RuntimeClass overhead fitting its role is ungated": {
			featureGates: verifyRoleRequests,
			initObjects:  []client.Object{kataRuntimeClass},
			wl:           wlWithRoleARuntimeClass,
			pods:         []corev1.Pod{runtimeClassPod(true)},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{runtimeClassPod(false)},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"RuntimeClass overhead increase keeps an oversized replacement pod gated": {
			featureGates: verifyRoleRequests,
			initObjects:  []client.Object{kataRuntimeClass},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).
					Request(corev1.ResourceCPU, "1").RuntimeClass("kata").
					PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(roleA)).
					Count(2).ResourceUsage(corev1.ResourceCPU, "2200m").Obj()).Obj()).Obj(),
			pods:     []corev1.Pod{runtimeClassPod(true)},
			runInfo:  runInfoRoleA,
			isGroup:  true,
			wantPods: []corev1.Pod{runtimeClassPod(true)},
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault},
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonPodExceedsRoleRequests,
				Message:   `Pod "p1" requests more cpu than podset "role-a" reserves`,
			}},
		},
		"RuntimeClass overhead increase still allows a pod fitting the original role": {
			featureGates: verifyRoleRequests,
			initObjects: []client.Object{utiltesting.MakeRuntimeClass("kata", "kata").
				PodOverhead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}).Obj()},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).
					Request(corev1.ResourceCPU, "1").RuntimeClass("kata").
					PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(roleA)).
					Count(2).ResourceUsage(corev1.ResourceCPU, "3").Obj()).Obj()).Obj(),
			pods:     []corev1.Pod{runtimeClassPod(true)},
			runInfo:  runInfoRoleA,
			isGroup:  true,
			wantPods: []corev1.Pod{runtimeClassPod(false)},
			wantEvents: []utiltesting.EventRecord{{
				Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted,
			}},
		},
		"RuntimeClass overhead decrease preserves the original role overhead": {
			featureGates: verifyRoleRequests,
			initObjects: []client.Object{utiltesting.MakeRuntimeClass("kata", "kata").
				PodOverhead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}).Obj()},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(roleA), 2).
					Request(corev1.ResourceCPU, "1").RuntimeClass("kata").
					PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(roleA)).
					Count(2).ResourceUsage(corev1.ResourceCPU, "3").Obj()).Obj()).Obj(),
			pods:     []corev1.Pod{runtimeClassPod(true)},
			runInfo:  runInfoRoleA,
			isGroup:  true,
			wantPods: []corev1.Pod{runtimeClassPod(false)},
			wantEvents: []utiltesting.EventRecord{{
				Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted,
			}},
		},
		"PodIntegrationVerifyRoleRequests=false ungates a forged oversized pod": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: false},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedGroupPod("p1", "1"), gatedGroupPod("p2", "2")},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedGroupPod("p1", "1"), ungatedGroupPod("p2", "2")},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
				{Key: types.NamespacedName{Name: "p2", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"PodIntegrationVerifyRoleRequests=false ungates a pod requesting an unreserved resource": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: false},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedOversizedPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedOversizedPod()},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"PodIntegrationVerifyRoleRequests=false ungates a pod with oversized init-container requests": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: false},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedInitContainerPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedInitContainerPod()},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"PodIntegrationVerifyRoleRequests=false ungates a pod with oversized sidecar requests": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: false},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedSidecarPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedSidecarPod()},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
		"PodIntegrationVerifyRoleRequests=false ungates a pod with oversized pod-level requests": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: false},
			wl:           wlWithRoleA("1"),
			pods:         []corev1.Pod{gatedPodLevelResourcesPod()},
			runInfo:      runInfoRoleA,
			isGroup:      true,
			wantPods:     []corev1.Pod{ungatedPodLevelResourcesPod()},
			wantEvents: []utiltesting.EventRecord{
				{Key: types.NamespacedName{Name: "p1", Namespace: metav1.NamespaceDefault}, EventType: corev1.EventTypeNormal, Reason: jobframework.ReasonStarted},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.featureGates != nil {
				features.SetFeatureGatesDuringTest(t, tc.featureGates)
			}

			pod := FromObject(&tc.pods[0])
			if tc.isGroup {
				pod.isGroup = true
				pod.list.Items = tc.pods
			}

			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder()
			if err := SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}

			kClient := clientBuilder.
				WithIndex(&corev1.LimitRange{}, utilindexer.LimitRangeHasContainerOrPodType, utilindexer.IndexLimitRangeHasContainerOrPodType).
				WithObjects(tc.initObjects...).
				WithLists(&corev1.PodList{Items: tc.pods}).
				Build()
			recorder := &utiltesting.EventRecorder{}

			gotErr := pod.Run(ctx, kClient, tc.wl, tc.runInfo, recorder, "")

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("error mismatch (-want +got):\n%s", diff)
			}
			if tc.wantErr != nil && podset.IsPermanent(tc.wantErr) && !podset.IsPermanent(gotErr) {
				t.Errorf("got error %v, want permanent", gotErr)
			}

			gotPods := make([]corev1.Pod, len(tc.pods))
			for i := range tc.pods {
				got := &corev1.Pod{}
				if err := kClient.Get(ctx, client.ObjectKeyFromObject(&tc.pods[i]), got); err != nil {
					t.Fatalf("get pod %q: %v", tc.pods[i].Name, err)
				}
				gotPods[i] = *got
			}
			if diff := cmp.Diff(tc.wantPods, gotPods, podCmpOpts...); diff != "" {
				t.Errorf("pods mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents,
				cmpopts.EquateEmpty(),
				cmpopts.SortSlices(func(a, b utiltesting.EventRecord) bool {
					return a.Key.String() < b.Key.String()
				}),
			); diff != "" {
				t.Errorf("events mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestConstructComposableWorkloadPodGroupRoleLimit(t *testing.T) {
	makePodGroup := func(roleCount int) *Pod {
		pods := make([]corev1.Pod, roleCount)
		for i := range pods {
			pods[i] = *testingpod.MakePod(fmt.Sprintf("pod-%d", i), "ns").
				UID(fmt.Sprintf("test-uid-%d", i)).
				Queue("user-queue").
				GroupNameLabel("test-group").
				GroupTotalCount(strconv.Itoa(roleCount)).
				Annotation(podconstants.RoleHashAnnotation, fmt.Sprintf("role-%02d", i)).
				Image("", nil).
				Obj()
		}
		return &Pod{
			pod:     pods[0],
			isFound: true,
			isGroup: true,
			list:    corev1.PodList{Items: pods},
		}
	}

	testCases := map[string]struct {
		roleCount int
		wantErr   error
	}{
		"allows maximum pod group roles": {
			roleCount: jobframework.MaxPodSets,
		},
		"rejects more than maximum pod group roles": {
			roleCount: jobframework.MaxPodSets + 1,
			wantErr:   errIncorrectGroupRoleCount,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			kClient := utiltesting.NewClientBuilder().Build()

			wl, gotErr := makePodGroup(tc.roleCount).ConstructComposableWorkload(ctx, kClient, nil, nil, nil)

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("error mismatch (-want +got):\n%s", diff)
			}
			if tc.wantErr == nil && len(wl.Spec.PodSets) != tc.roleCount {
				t.Fatalf("podSets count = %d, want %d", len(wl.Spec.PodSets), tc.roleCount)
			}
		})
	}
}
func TestConstructGroupPodSetsRoleHashOrderingWhenShapeOrderingDisabled(t *testing.T) {
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.PodGroupSchedulingShapeOrdering: false,
	})

	leader := *testingpod.MakePod("", "").
		RoleHash("zzzz").
		Request(corev1.ResourceCPU, "1").
		ContainerName("leader").
		Obj()

	worker := *testingpod.MakePod("", "").
		RoleHash("aaaa").
		Request(corev1.ResourceCPU, "4").
		ContainerName("worker").
		Obj()

	got, err := constructGroupPodSets([]corev1.Pod{leader, worker}, nil)
	if err != nil {
		t.Fatalf("constructGroupPodSets() error = %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("constructGroupPodSets() returned %d PodSets, want 2", len(got))
	}

	gotOrder := []string{
		got[0].Template.Spec.Containers[0].Name,
		got[1].Template.Spec.Containers[0].Name,
	}

	wantOrder := []string{"worker", "leader"}
	if diff := cmp.Diff(wantOrder, gotOrder); diff != "" {
		t.Errorf("PodSet order mismatch (-want, +got):\n%s", diff)
	}
}

func TestConstructGroupPodSetsSameShapeOrdering(t *testing.T) {
	makePod := func(name, roleHash string) corev1.Pod {
		return *testingpod.MakePod(name, "").
			RoleHash(roleHash).
			Request(corev1.ResourceCPU, "1").
			Obj()
	}

	testCases := map[string]struct {
		pods         []corev1.Pod
		reversedPods []corev1.Pod
		wantOrder    []string
	}{
		"same shape and count uses PodSet name as tie-breaker": {
			pods: []corev1.Pod{
				makePod("worker", "zzzz"),
				makePod("leader", "aaaa"),
			},
			wantOrder: []string{
				string(kueue.NewPodSetReference("aaaa")),
				string(kueue.NewPodSetReference("zzzz")),
			},
		},
		"same shape uses count before PodSet name": {
			pods: []corev1.Pod{
				makePod("small-1", "zzzz"),
				makePod("small-2", "zzzz"),
				makePod("large-1", "aaaa"),
				makePod("large-2", "aaaa"),
				makePod("large-3", "aaaa"),
			},
			reversedPods: []corev1.Pod{
				makePod("large-1", "aaaa"),
				makePod("large-2", "aaaa"),
				makePod("large-3", "aaaa"),
				makePod("small-1", "zzzz"),
				makePod("small-2", "zzzz"),
			},
			wantOrder: []string{
				string(kueue.NewPodSetReference("zzzz")),
				string(kueue.NewPodSetReference("aaaa")),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, err := constructGroupPodSets(tc.pods, nil)
			if err != nil {
				t.Fatalf("constructGroupPodSets() error = %v", err)
			}

			if len(got) != len(tc.wantOrder) {
				t.Fatalf("constructGroupPodSets() returned %d PodSets, want %d", len(got), len(tc.wantOrder))
			}

			gotOrder := make([]string, len(got))
			for i := range got {
				gotOrder[i] = string(got[i].Name)
			}

			if diff := cmp.Diff(tc.wantOrder, gotOrder); diff != "" {
				t.Errorf("PodSet order mismatch (-want, +got):\n%s", diff)
			}

			if tc.reversedPods == nil {
				return
			}

			gotReversed, err := constructGroupPodSets(tc.reversedPods, nil)
			if err != nil {
				t.Fatalf("constructGroupPodSets() with reversed input error = %v", err)
			}

			gotReversedOrder := make([]string, len(gotReversed))
			for i := range gotReversed {
				gotReversedOrder[i] = string(gotReversed[i].Name)
			}

			if diff := cmp.Diff(gotOrder, gotReversedOrder); diff != "" {
				t.Errorf("PodSet order depends on input pod order (-first, +second):\n%s", diff)
			}
		})
	}
}

func TestConstructGroupPodSetsRoleHashDoesNotAffectOrder(t *testing.T) {
	leader := *testingpod.MakePod("", "").
		Request(corev1.ResourceCPU, "1").
		ContainerName("leader").
		Obj()

	worker := *testingpod.MakePod("", "").
		Request(corev1.ResourceCPU, "4").
		ContainerName("worker").
		Obj()

	leaderShapeHash, err := utilpod.GenerateRoleHash(&leader.Spec)
	if err != nil {
		t.Fatalf("failed to calculate leader shape hash: %v", err)
	}
	workerShapeHash, err := utilpod.GenerateRoleHash(&worker.Spec)
	if err != nil {
		t.Fatalf("failed to calculate worker shape hash: %v", err)
	}

	// Make the client-supplied role-hash ordering intentionally opposite
	// to the shape-derived ordering.
	if leaderShapeHash < workerShapeHash {
		leader.Annotations[podconstants.RoleHashAnnotation] = "zzzz"
		worker.Annotations[podconstants.RoleHashAnnotation] = "aaaa"
	} else {
		leader.Annotations[podconstants.RoleHashAnnotation] = "aaaa"
		worker.Annotations[podconstants.RoleHashAnnotation] = "zzzz"
	}

	pods := []corev1.Pod{leader, worker}

	got, err := constructGroupPodSets(pods, nil)
	if err != nil {
		t.Fatalf("constructGroupPodSets() error = %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("constructGroupPodSets() returned %d PodSets, want 2", len(got))
	}

	// Record the order before changing the role-hashes.
	firstOrder := []string{
		got[0].Template.Spec.Containers[0].Name,
		got[1].Template.Spec.Containers[0].Name,
	}

	// Swap only the client-supplied role-hashes.
	leader.Annotations[podconstants.RoleHashAnnotation],
		worker.Annotations[podconstants.RoleHashAnnotation] =
		worker.Annotations[podconstants.RoleHashAnnotation],
		leader.Annotations[podconstants.RoleHashAnnotation]

	got, err = constructGroupPodSets(pods, nil)
	if err != nil {
		t.Fatalf("constructGroupPodSets() after swapping role-hashes error = %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("constructGroupPodSets() after swapping role-hashes returned %d PodSets, want 2", len(got))
	}

	secondOrder := []string{
		got[0].Template.Spec.Containers[0].Name,
		got[1].Template.Spec.Containers[0].Name,
	}

	if diff := cmp.Diff(firstOrder, secondOrder); diff != "" {
		t.Errorf("PodSet order changed after swapping client-supplied role-hashes (-before, +after):\n%s", diff)
	}
}

func TestConstructGroupPodSetsOrderIndependentOfInputOrder(t *testing.T) {
	leader := *testingpod.MakePod("leader", "").
		RoleHash("zzzz").
		Request(corev1.ResourceCPU, "1").
		Obj()

	worker := *testingpod.MakePod("worker", "").
		RoleHash("aaaa").
		Request(corev1.ResourceCPU, "1").
		Obj()

	leaderShapeHash, err := utilpod.GenerateRoleHash(&leader.Spec)
	if err != nil {
		t.Fatalf("failed to calculate leader shape hash: %v", err)
	}
	workerShapeHash, err := utilpod.GenerateRoleHash(&worker.Spec)
	if err != nil {
		t.Fatalf("failed to calculate worker shape hash: %v", err)
	}

	if leaderShapeHash != workerShapeHash {
		t.Fatalf("expected identical PodSpecs to have the same shape hash, got %q and %q",
			leaderShapeHash, workerShapeHash)
	}

	got1, err := constructGroupPodSets([]corev1.Pod{leader, worker}, nil)
	if err != nil {
		t.Fatalf("constructGroupPodSets() error = %v", err)
	}

	got2, err := constructGroupPodSets([]corev1.Pod{worker, leader}, nil)
	if err != nil {
		t.Fatalf("constructGroupPodSets() with reversed input error = %v", err)
	}

	if len(got1) != 2 || len(got2) != 2 {
		t.Fatalf("expected 2 PodSets, got %d and %d", len(got1), len(got2))
	}

	firstOrder := []string{
		string(got1[0].Name),
		string(got1[1].Name),
	}

	secondOrder := []string{
		string(got2[0].Name),
		string(got2[1].Name),
	}

	if diff := cmp.Diff(firstOrder, secondOrder); diff != "" {
		t.Errorf("PodSet order depends on input pod order (-first, +second):\n%s", diff)
	}
}

func TestConstructComposableWorkloadDeploymentJobUID(t *testing.T) {
	deploymentGVK := appsv1.SchemeGroupVersion.WithKind("Deployment")
	statefulSetGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")
	replicaSetGVK := appsv1.SchemeGroupVersion.WithKind("ReplicaSet")

	// The pod integration cannot import the parent integrations, so the ancestor walk is
	// given equivalent registrations to resolve against.
	manager := jobframework.NewIntegrationManager()
	for _, parent := range []struct {
		name    string
		gvk     schema.GroupVersionKind
		jobType runtime.Object
	}{
		{"deployment", deploymentGVK, &appsv1.Deployment{}},
		{"statefulset", statefulSetGVK, &appsv1.StatefulSet{}},
	} {
		if err := manager.RegisterIntegration(parent.name, jobframework.IntegrationCallbacks{
			GVK:           parent.gvk,
			JobType:       parent.jobType,
			NewReconciler: jobframework.NewNoopReconcilerFactory(parent.gvk),
			SetupWebhook:  func(ctrl.Manager, ...jobframework.Option) error { return nil },
		}); err != nil {
			t.Fatalf("registering %s: %v", parent.name, err)
		}
	}
	t.Cleanup(manager.EnableIntegrationsForTest(t, "deployment", "statefulset"))

	deployment := testingdeployment.MakeDeployment("test-deployment", "ns").UID("deployment-uid").Queue("user-queue").Obj()
	unqueuedDeployment := testingdeployment.MakeDeployment("test-deployment", "ns").UID("deployment-uid").Obj()
	statefulSet := testingstatefulset.MakeStatefulSet("test-statefulset", "ns").UID("statefulset-uid").Queue("user-queue").Obj()

	ownedBy := func(gvk schema.GroupVersionKind, name, uid string) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: gvk.GroupVersion().String(),
			Kind:       gvk.Kind,
			Name:       name,
			UID:        types.UID(uid),
			Controller: new(true),
		}
	}
	deploymentOwner := ownedBy(deploymentGVK, "test-deployment", "deployment-uid")
	replicaSet := func(name, uid string, owners ...metav1.OwnerReference) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{
			Name: name, Namespace: "ns", UID: types.UID(uid), OwnerReferences: owners}
	}
	podOwnedBy := func(podName, rsName, rsUID string) *testingpod.PodWrapper {
		return testingpod.MakePod(podName, "ns").
			UID(podName+"-uid").
			SuspendedByParent(deploymentconstants.FrameworkName).
			OwnerReferenceWithUID(rsName, replicaSetGVK, rsUID).
			Image("", nil)
	}
	gatedPod := func() *testingpod.PodWrapper { return podOwnedBy("pod", "test-rs", "rs-uid") }
	owningReplicaSet := replicaSet("test-rs", "rs-uid", deploymentOwner)
	rollingUpdate := []client.Object{
		deployment,
		replicaSet("test-deployment-old", "old-rs-uid", deploymentOwner),
		replicaSet("test-deployment-new", "new-rs-uid", deploymentOwner),
	}

	failMetadataReads := func(err error) interceptor.Funcs {
		return interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isMetadata := obj.(*metav1.PartialObjectMetadata); isMetadata {
					return err
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}
	}
	errAPIDown := errors.New("api is down")

	testCases := map[string]struct {
		featureGates               map[featuregate.Feature]bool
		pod                        *corev1.Pod
		ancestors                  []client.Object
		interceptors               interceptor.Funcs
		manageJobsWithoutQueueName bool
		wantJobUID                 string
		wantErr                    error
	}{
		"deployment pod is labelled with the deployment UID": {
			pod:        gatedPod().Obj(),
			ancestors:  []client.Object{deployment, owningReplicaSet},
			wantJobUID: "deployment-uid",
		},
		"pod from the outgoing replicaset of a rolling update": {
			pod:        podOwnedBy("old-pod", "test-deployment-old", "old-rs-uid").Obj(),
			ancestors:  rollingUpdate,
			wantJobUID: "deployment-uid",
		},
		"pod from the incoming replicaset of a rolling update": {
			pod:        podOwnedBy("new-pod", "test-deployment-new", "new-rs-uid").Obj(),
			ancestors:  rollingUpdate,
			wantJobUID: "deployment-uid",
		},
		"feature disabled keeps the pod UID without walking the owners": {
			pod:          gatedPod().Obj(),
			ancestors:    []client.Object{deployment, owningReplicaSet},
			featureGates: map[featuregate.Feature]bool{features.DeploymentJobUIDLabel: false},
			interceptors: failMetadataReads(errors.New("owners must not be walked while the feature is disabled")),
			wantJobUID:   "pod-uid",
		},
		"queue-name on the pod rather than the deployment keeps the pod UID": {
			pod:        gatedPod().Queue("user-queue").Obj(),
			ancestors:  []client.Object{unqueuedDeployment, owningReplicaSet},
			wantJobUID: "pod-uid",
		},
		"deployment without a queue-name is used when unqueued jobs are managed": {
			pod:                        gatedPod().Queue("user-queue").Obj(),
			ancestors:                  []client.Object{unqueuedDeployment, owningReplicaSet},
			manageJobsWithoutQueueName: true,
			wantJobUID:                 "deployment-uid",
		},
		"ancestor that is not a deployment keeps the pod UID": {
			pod: testingpod.MakePod("pod", "ns").
				UID("pod-uid").
				SuspendedByParent("statefulset").
				OwnerReferenceWithUID("test-statefulset", statefulSetGVK, "statefulset-uid").
				Image("", nil).
				Obj(),
			ancestors:  []client.Object{statefulSet},
			wantJobUID: "pod-uid",
		},
		"pod gated by an external parent keeps the pod UID": {
			pod: testingpod.MakePod("pod", "ns").
				UID("pod-uid").
				SuspendedByParent("spark-driver").
				OwnerReferenceWithUID("test-rs", replicaSetGVK, "rs-uid").
				Image("", nil).
				Obj(),
			ancestors:  []client.Object{deployment, owningReplicaSet},
			wantJobUID: "pod-uid",
		},
		"pod not gated by a parent integration keeps the pod UID": {
			// The shape a Pod under an unmanaged Deployment actually has: the
			// queue-name is its own and the Deployment webhook stamped nothing.
			pod: testingpod.MakePod("pod", "ns").
				UID("pod-uid").
				Queue("user-queue").
				OwnerReferenceWithUID("test-rs", replicaSetGVK, "rs-uid").
				Image("", nil).
				Obj(),
			ancestors:  []client.Object{unqueuedDeployment, owningReplicaSet},
			wantJobUID: "pod-uid",
		},
		"standalone pod keeps the pod UID": {
			pod:        testingpod.MakePod("pod", "ns").UID("pod-uid").Image("", nil).Obj(),
			wantJobUID: "pod-uid",
		},
		"replicaset without a deployment owner keeps the pod UID": {
			pod:        gatedPod().Obj(),
			ancestors:  []client.Object{replicaSet("test-rs", "rs-uid")},
			wantJobUID: "pod-uid",
		},
		"replicaset UID not matching the owner reference keeps the pod UID": {
			pod:        gatedPod().Obj(),
			ancestors:  []client.Object{deployment, replicaSet("test-rs", "recreated-rs-uid", deploymentOwner)},
			wantJobUID: "pod-uid",
		},
		"missing replicaset is surfaced for retry": {
			pod:       gatedPod().Obj(),
			ancestors: []client.Object{deployment},
			wantErr:   jobframework.ErrWorkloadOwnerNotFound,
		},
		"replicaset lookup failure is surfaced for retry": {
			pod:          gatedPod().Obj(),
			ancestors:    []client.Object{deployment, owningReplicaSet},
			interceptors: failMetadataReads(errAPIDown),
			wantErr:      errAPIDown,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)

			kClient := utiltesting.NewClientBuilder().
				WithInterceptorFuncs(tc.interceptors).
				WithObjects(tc.ancestors...).
				Build()

			pod := &Pod{
				pod:                        *tc.pod,
				isFound:                    true,
				integrationManager:         manager,
				manageJobsWithoutQueueName: tc.manageJobsWithoutQueueName,
			}
			wl, gotErr := pod.ConstructComposableWorkload(ctx, kClient, nil, nil, nil)

			if tc.wantErr != nil {
				if !errors.Is(gotErr, tc.wantErr) {
					t.Fatalf("error = %v, want %v", gotErr, tc.wantErr)
				}
				return
			}
			if gotErr != nil {
				t.Fatalf("unexpected error: %v", gotErr)
			}
			if gotJobUID := wl.Labels[controllerconsts.JobUIDLabel]; gotJobUID != tc.wantJobUID {
				t.Errorf("job-uid label = %q, want %q", gotJobUID, tc.wantJobUID)
			}
			// The Deployment UID belongs on the Workload only; patching it onto the Pod
			// would race with informers that already observed the Pod.
			if diff := cmp.Diff(*tc.pod, pod.pod); diff != "" {
				t.Errorf("pod was modified (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPodSets(t *testing.T) {
	testCases := map[string]struct {
		pod          *Pod
		wantPodSets  func(pod *Pod) []kueue.PodSet
		featureGates map[featuregate.Feature]bool
	}{
		"no annotations": {
			pod: FromObject(testingpod.MakePod("pod", "ns").Obj()),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Obj(),
				}
			},
		},
		"with required topology annotation": {
			pod: FromObject(testingpod.MakePod("pod", "ns").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						RequiredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Obj(),
				}
			},
		},
		"with required topology preferred": {
			pod: FromObject(testingpod.MakePod("pod", "ns").
				Annotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Obj(),
				}
			},
		},
		"without required topology annotation if TAS is disabled": {
			pod: FromObject(testingpod.MakePod("pod", "ns").
				Annotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"without preferred topology annotation if TAS is disabled": {
			pod: FromObject(testingpod.MakePod("pod", "ns").
				Annotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Obj(),
			),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"with topology spreading annotation": {
			pod: FromObject(testingpod.MakePod("pod", "ns").
				Annotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Annotation(kueue.PodSetTopologySpreadingAnnotation, `{"workloadLabelSelectors":[{"key":"app","operator":"In","values":["main"]}]}`).
				Obj(),
			),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Annotations(map[string]string{
							kueue.PodSetTopologySpreadingAnnotation: `{"workloadLabelSelectors":[{"key":"app","operator":"In","values":["main"]}]}`,
						}).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading: true,
			},
		},
		"topology spreading annotation dropped when feature gate is disabled": {
			pod: FromObject(testingpod.MakePod("pod", "ns").
				Annotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.com/block").
				Annotation(kueue.PodSetTopologySpreadingAnnotation, `{"workloadLabelSelectors":[{"key":"app","operator":"In","values":["main"]}]}`).
				Obj(),
			),
			wantPodSets: func(pod *Pod) []kueue.PodSet {
				return []kueue.PodSet{
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						PodSpec(*pod.pod.Spec.DeepCopy()).
						PreferredTopologyRequest("cloud.com/block").
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Obj(),
				}
			},
			featureGates: map[featuregate.Feature]bool{
				features.TASTopologySpreading: false,
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, _ := utiltesting.ContextWithLog(t)
			gotPodSets, err := tc.pod.PodSets(ctx, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.wantPodSets(tc.pod), gotPodSets); diff != "" {
				t.Errorf("pod sets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func podWithInitContainer(name, roleHash, cpu string) *corev1.Pod {
	pod := testingpod.MakePod(name, "ns").
		Image("", nil).
		Request(corev1.ResourceCPU, "1").
		RoleHash(roleHash).
		Obj()
	pod.Spec.InitContainers = []corev1.Container{{
		Name:  "init",
		Image: pod.Spec.Containers[0].Image,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
		},
	}}
	return pod
}

func podWithSidecar(name, roleHash, cpu string) *corev1.Pod {
	pod := testingpod.MakePod(name, "ns").
		Image("", nil).
		Request(corev1.ResourceCPU, "1").
		RoleHash(roleHash).
		Obj()
	pod.Spec.InitContainers = []corev1.Container{{
		Name:          "sidecar",
		Image:         pod.Spec.Containers[0].Image,
		RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
		},
	}}
	return pod
}

func podWithPodLevelResources(name, roleHash, cpu string) *corev1.Pod {
	pod := testingpod.MakePod(name, "ns").
		Image("", nil).
		Request(corev1.ResourceCPU, "1").
		RoleHash(roleHash).
		Obj()
	pod.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
	}
	return pod
}

func TestConstructGroupPodSets(t *testing.T) {
	podSetRole := kueue.NewPodSetReference("role-a")
	basePod := testingpod.MakePod("pod", "ns").
		Image("", nil).
		Request(corev1.ResourceCPU, "1").
		RoleHash(string(podSetRole)).
		Obj()
	higherRequestPod := testingpod.MakePod("pod-2", "ns").
		Image("", nil).
		Request(corev1.ResourceCPU, "2").
		RoleHash(string(podSetRole)).
		Obj()

	testCases := map[string]struct {
		pods        []corev1.Pod
		wantPodSets []kueue.PodSet
	}{
		"folds pods with matching role hash": {
			pods: []corev1.Pod{
				*basePod.DeepCopy(),
				*testingpod.MakePod("pod-2", "ns").
					Image("", nil).
					Request(corev1.ResourceCPU, "500m").
					RoleHash(string(podSetRole)).
					Obj(),
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(podSetRole, 2).
					PodSpec(*basePod.Spec.DeepCopy()).
					PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
					Obj(),
			},
		},
		"uses the first pod as the role template": {
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-2", "ns").
					Image("", nil).
					Request(corev1.ResourceCPU, "500m").
					RoleHash(string(podSetRole)).
					Obj(),
				*basePod.DeepCopy(),
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(podSetRole, 2).
					PodSpec(testingpod.MakePod("pod-2", "ns").
						Image("", nil).
						Request(corev1.ResourceCPU, "500m").
						RoleHash(string(podSetRole)).
						Obj().Spec).
					PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
					Obj(),
			},
		},
		"keeps the first pod template when a later pod requests more": {
			pods: []corev1.Pod{
				*basePod.DeepCopy(),
				*higherRequestPod.DeepCopy(),
			},
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(podSetRole, 2).
					PodSpec(*basePod.Spec.DeepCopy()).
					PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
					Obj(),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotPodSets, gotErr := constructGroupPodSets(tc.pods, nil)
			if gotErr != nil {
				t.Fatalf("unexpected error: %v", gotErr)
			}
			if diff := cmp.Diff(tc.wantPodSets, gotPodSets, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("pod sets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestConstructGroupPodSetsFast(t *testing.T) {
	podSetRole := kueue.NewPodSetReference("role-a")
	basePod := testingpod.MakePod("pod", "ns").
		Image("", nil).
		Request(corev1.ResourceCPU, "1").
		RoleHash(string(podSetRole)).
		Obj()

	testCases := map[string]struct {
		pods            []corev1.Pod
		groupTotalCount int
		wantPodSets     []kueue.PodSet
	}{
		"builds pod set from matching pods": {
			pods: []corev1.Pod{
				*basePod.DeepCopy(),
				*testingpod.MakePod("pod-2", "ns").
					Image("", nil).
					Request(corev1.ResourceCPU, "500m").
					RoleHash(string(podSetRole)).
					Obj(),
			},
			groupTotalCount: 2,
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(podSetRole, 2).
					PodSpec(*basePod.Spec.DeepCopy()).
					PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
					Obj(),
			},
		},
		"snapshots the first runnable pod": {
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-2", "ns").
					Image("", nil).
					Request(corev1.ResourceCPU, "500m").
					RoleHash(string(podSetRole)).
					Obj(),
				*basePod.DeepCopy(),
			},
			groupTotalCount: 2,
			wantPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet(podSetRole, 2).
					PodSpec(testingpod.MakePod("pod-2", "ns").
						Image("", nil).
						Request(corev1.ResourceCPU, "500m").
						RoleHash(string(podSetRole)).
						Obj().Spec).
					PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
					Obj(),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotPodSets, gotErr := constructGroupPodSetsFast(tc.pods, tc.groupTotalCount)
			if gotErr != nil {
				t.Fatalf("unexpected error: %v", gotErr)
			}
			if diff := cmp.Diff(tc.wantPodSets, gotPodSets, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("pod sets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestConstructGroupPodSetsFastAdmissionGroupTotalCount(t *testing.T) {
	testCases := map[string]struct {
		groupTotalCount string
		featureGates    map[featuregate.Feature]bool
		wantCount       int32
		wantErr         bool
	}{
		"group total count equal to the int32 maximum": {
			groupTotalCount: "2147483647",
			wantCount:       2147483647,
		},
		"group total count above the int32 maximum": {
			groupTotalCount: "2147483648",
			wantErr:         true,
		},
		"group total count that wraps around in int32": {
			groupTotalCount: "4294967297",
			wantErr:         true,
		},
		"group total count that wraps around in int32, PodGroupValidateTotalCountAnnotation disabled": {
			groupTotalCount: "4294967297",
			featureGates:    map[featuregate.Feature]bool{features.PodGroupValidateTotalCountAnnotation: false},
			wantCount:       1,
		},
		"empty group total count": {
			groupTotalCount: "",
			wantErr:         true,
		},
		"malformed group total count": {
			groupTotalCount: "abc",
			wantErr:         true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			pod := testingpod.MakePod("pod", "ns").
				Image("", nil).
				GroupNameLabel("group").
				GroupTotalCount(tc.groupTotalCount).
				Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
				RoleHash("role-a").
				Obj()
			p := &Pod{pod: *pod, isGroup: true, list: corev1.PodList{Items: []corev1.Pod{*pod}}}

			gotPodSets, gotErr := p.constructGroupPodSets(nil)
			if gotErr != nil {
				if !tc.wantErr {
					t.Fatalf("unexpected error: %v", gotErr)
				}
				return
			}
			if tc.wantErr {
				t.Fatal("expected an error, got none")
			}
			if len(gotPodSets) != 1 {
				t.Fatalf("got %d PodSets, want 1", len(gotPodSets))
			}
			if gotPodSets[0].Count != tc.wantCount {
				t.Errorf("got PodSet count %d, want %d", gotPodSets[0].Count, tc.wantCount)
			}
		})
	}
}

var (
	podCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(corev1.Pod{}, "TypeMeta", "ObjectMeta.ResourceVersion",
			"ObjectMeta.DeletionTimestamp"),
		cmpopts.IgnoreFields(corev1.PodCondition{}, "LastTransitionTime"),
	}
	defaultWorkloadCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.SortSlices(func(a, b kueue.Workload) bool {
			return a.Name < b.Name
		}),
		cmpopts.SortSlices(func(a, b metav1.Condition) bool {
			return a.Type < b.Type
		}),
		cmpopts.IgnoreFields(
			kueue.Workload{}, "TypeMeta",
			"ObjectMeta.ResourceVersion",
		),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	}
)

// TestReconciler verifies pod and pod-group reconciliation behavior across pod states, Workload presence, and feature-gate settings.
func TestReconciler(t *testing.T) {
	// the clock is primarily used with second rounded times
	// use the current time trimmed.
	now := time.Now().Truncate(time.Second)

	const (
		localTestQueueName = "test-queue"
		localUserQueueName = "user-queue"
		clusterQueueName   = "cq"
	)

	basePodWrapper := testingpod.MakePod("pod", "ns").
		UID("test-uid").
		Queue(localUserQueueName).
		Request(corev1.ResourceCPU, "1").
		Image("", nil)
	noQueuePodWrapper := testingpod.MakePod("pod", "ns").
		UID("test-uid").
		Request(corev1.ResourceCPU, "1").
		Image("", nil)

	podUID := "dc85db45"
	emptyGroupOwner := &appsv1.StatefulSet{
		Name:      "sts",
		Namespace: "ns",
		UID:       "sts-uid",
	}
	emptyGroupIntegrationManager := jobframework.NewIntegrationManager()
	t.Cleanup(emptyGroupIntegrationManager.EnableExternalIntegrationsForTest(t, "StatefulSet.v1.apps"))
	emptyGroupWorkload := utiltestingapi.MakeWorkload("test-group", "ns").Group().
		Finalizers(kueue.ResourceInUseFinalizerName).
		Queue(localUserQueueName).
		OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
		ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).Obj(), now).
		AdmittedAt(true, now.Add(-time.Second)).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadEvicted,
			Status:  metav1.ConditionTrue,
			Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
			Message: "Exceeded the PodsReady timeout",
		}).
		Obj()
	emptyGroupWantWorkload := emptyGroupWorkload.DeepCopy()
	emptyGroupWantWorkload.Status.Admission = nil
	workload.SetRequeuedCondition(emptyGroupWantWorkload, kueue.WorkloadEvictedByPodsReadyTimeout, "Exceeded the PodsReady timeout", false)
	workload.UnsetQuotaReservationWithCondition(
		emptyGroupWantWorkload,
		workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonPendingEvaluation, kueue.WorkloadPending), //nolint:staticcheck // SA1019: fallback
		"Exceeded the PodsReady timeout",
		now,
	)
	emptyGroupFinalizedWorkload := emptyGroupWorkload.DeepCopy()
	emptyGroupFinalizedWorkload.Finalizers = nil
	unmanagedOwner := metav1.OwnerReference{
		APIVersion: corev1.SchemeGroupVersion.String(),
		Kind:       "ConfigMap",
		Name:       "config",
		UID:        "config-uid",
	}

	testCases := map[string]struct {
		reconcileKey           *types.NamespacedName
		initObjects            []client.Object
		wantDeletedInitObjects []client.ObjectKey
		clusterQueues          []kueue.ClusterQueue
		localQueues            []kueue.LocalQueue
		withoutSchedulerCache  bool
		pods                   []corev1.Pod
		wantPods               []corev1.Pod
		workloads              []kueue.Workload
		wantWorkloads          []kueue.Workload
		wantErr                error
		workloadCmpOpts        cmp.Options
		excessPodsExpectations []keyUIDs
		// If true, the test will delete workloads before running reconcile
		deleteWorkloads       bool
		wantEvents            []utiltesting.EventRecord
		wantExcessPodsDeleted []testingmetrics.MetricDataPoint
		reconcilerOptions     []jobframework.Option
		featureGates          map[featuregate.Feature]bool
	}{
		"scheduling gate is removed and node selector is added if workload is admitted": {
			initObjects: []client.Object{
				utiltestingapi.MakeResourceFlavor("unit-test-flavor").NodeLabel(corev1.LabelArchStable, "arm64").Obj(),
			},
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				NodeSelector(corev1.LabelArchStable, "arm64").
				KueueFinalizer().
				Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Label(constants.LocalQueueLabel, localUserQueueName).
				Label(constants.ClusterQueueLabel, clusterQueueName).
				Annotation(kueue.WorkloadAnnotation, "unit-test").
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
			},
		},
		"single pod with admitted prebuilt workload and implicit TAS remains in sync": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				PrebuiltWorkloadLabel("prebuilt-workload").
				KueueFinalizer().
				TopologySchedulingGate().
				Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Label(constants.LocalQueueLabel, localUserQueueName).
				Label(constants.ClusterQueueLabel, clusterQueueName).
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Annotation(kueue.WorkloadAnnotation, "prebuilt-workload").
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				PrebuiltWorkloadLabel("prebuilt-workload").
				KueueFinalizer().
				TopologySchedulingGate().
				Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
				Label(constants.LocalQueueLabel, localUserQueueName).
				Label(constants.ClusterQueueLabel, clusterQueueName).
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Annotation(kueue.WorkloadAnnotation, "prebuilt-workload").
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Obj()).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
						PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
						Obj()).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"non-matching admitted workload is deleted and pod is finalized": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				Obj()},
			wantPods: nil,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Obj(),
			},
			wantErr:         jobframework.ErrNoMatchingWorkloads,
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "No matching Workload; restoring pod templates according to existent Workload",
				},
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "DeletedWorkload",
					Message:   "Deleted not matching Workload: ns/unit-test",
				},
			},
		},
		"single pod request for a pod that has joined a group is dropped without retry": {
			reconcileKey: &types.NamespacedName{Namespace: "ns", Name: "pod"},
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				GroupNameLabel("test-group").
				GroupTotalCount("1").
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				GroupNameLabel("test-group").
				GroupTotalCount("1").
				Obj()},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"the workload is created when queue name is set": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Queue(localTestQueueName).
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Queue(localTestQueueName).
				Obj()},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Labels(map[string]string{
						controllerconsts.JobUIDLabel: "test-uid",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/" + GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()),
				},
			},
		},
		"when the queue-name changed": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName + "-changed").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName + "-changed").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Labels(map[string]string{
						controllerconsts.JobUIDLabel: "test-uid",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName+"-changed").
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Labels(map[string]string{
						controllerconsts.JobUIDLabel: "test-uid",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when the queue-name changed in pod-groupr": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName+"-changed").
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when the queue-name changed in serving pod-groupr": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					PodGroupServingAnnotation().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					PodGroupServingAnnotation().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					PodGroupServingAnnotation().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue(localTestQueueName + "-changed").
					PodGroupServingAnnotation().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"the pod reconciliation is skipped when 'kueue.x-k8s.io/managed' label is not set": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				Obj()},
			wantWorkloads:   []kueue.Workload{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"pod is stopped when workload is evicted": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				Queue(localTestQueueName).
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				Queue(localTestQueueName).
				StatusConditions(corev1.PodCondition{
					Type:    "TerminationTarget",
					Status:  corev1.ConditionTrue,
					Reason:  "WorkloadEvictedDueToPreempted",
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("job", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("job", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Preempted to accommodate a higher priority Workload",
				},
			},
		},
		"workload of a still gated pod is requeued when evicted by preemption before admission": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending, LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending, LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             "NoReservation",
						Message:            "The workload has no reservation",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonPendingEvaluation, kueue.WorkloadPending), //nolint:staticcheck // SA1019: fallback
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"workload of an ungated pod is parked when evicted by preemption": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				StatusConditions(corev1.PodCondition{
					Type:    "TerminationTarget",
					Status:  corev1.ConditionTrue,
					Reason:  "WorkloadEvictedDueToPreempted",
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now.Add(-time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					PastAdmittedTime(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             "NoReservation",
						Message:            "The workload has no reservation",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonPendingEvaluation, kueue.WorkloadPending), //nolint:staticcheck // SA1019: fallback
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Preempted to accommodate a higher priority Workload",
				},
			},
		},
		"workload of a still gated pod is requeued when evicted due to node failures": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending, LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedDueToNodeFailures,
						Message:            "Node failure",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending, LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             "NoReservation",
						Message:            "The workload has no reservation",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedDueToNodeFailures,
						Message:            "Node failure",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonPendingEvaluation, kueue.WorkloadPending), //nolint:staticcheck // SA1019: fallback
						Message:            "Node failure",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedDueToNodeFailures,
						Message:            "Node failure",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"parked workload of a still gated pod is requeued": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"parked workload of an ungated pod stays parked": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				StatusConditions(corev1.PodCondition{
					Type:    "TerminationTarget",
					Status:  corev1.ConditionTrue,
					Reason:  "WorkloadEvictedDueToPreempted",
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localUserQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Preempted to accommodate a higher priority Workload",
				},
			},
		},
		"pod is finalized when it's succeeded": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				StatusPhase(corev1.PodSucceeded).
				StatusMessage("Job finished successfully").
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				StatusPhase(corev1.PodSucceeded).
				StatusMessage("Job finished successfully").
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Job finished successfully",
					}).
					Obj(),
			},
			workloadCmpOpts: append(
				defaultWorkloadCmpOpts,
				// This is required because SSA doesn't work properly for the fake k8s client.
				// Reconciler appends "Finished" condition using SSA. Fake client will just
				// replace all the older conditions.
				// See: https://github.com/kubernetes-sigs/controller-runtime/issues/2341
				cmpopts.IgnoreSliceElements(func(c metav1.Condition) bool {
					return c.Type == "Admitted"
				}),
			),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/unit-test' is declared finished",
				},
			},
		},
		"workload status condition is added even if the pod is finalized": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				StatusPhase(corev1.PodSucceeded).
				StatusMessage("Job finished successfully").
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				StatusPhase(corev1.PodSucceeded).
				StatusMessage("Job finished successfully").
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Job finished successfully",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/unit-test' is declared finished",
				},
			},
		},
		"pod without scheduling gate is terminated if workload is not admitted": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				StatusConditions(corev1.PodCondition{
					Type:    "TerminationTarget",
					Status:  corev1.ConditionTrue,
					Reason:  string(jobframework.StopReasonNotAdmitted),
					Message: "Not admitted by cluster queue",
				}).
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Not admitted by cluster queue",
				},
			},
		},
		"when a workload is created for the pod it has its ProvReq annotations copied": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod").
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					ManagedByKueueLabel().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod").
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					ManagedByKueueLabel().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "ns").
					Annotations(map[string]string{controllerconsts.ProvReqAnnotationPrefix + "test-annotation": "test-val"}).
					Obj(),
			},
			workloadCmpOpts: cmp.Options{
				cmpopts.IgnoreFields(kueue.Workload{},
					"TypeMeta",
					"ObjectMeta.Name",
					"ObjectMeta.Finalizers",
					"ObjectMeta.ResourceVersion",
					"ObjectMeta.OwnerReferences",
					"ObjectMeta.Labels",
					"Spec",
				),
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/" + GetWorkloadNameForPod("pod", "test-uid"),
				},
			},
		},
		"workload is composed and created for the pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is composed and created for the pod group, WorkloadIdentifierAnnotations enabled": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameAnnotation("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameAnnotation("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameAnnotation("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameAnnotation("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is composed and created for the pod group with fast admission": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Obj(),
			},
			wantPods: []corev1.Pod{
				// Other pods are created on second reconcile
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Annotation("invalid-provreq-prefix/test-annotation-2", "test-val-2").
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Annotation(controllerconsts.ProvReqAnnotationPrefix+"test-annotation", "test-val").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is composed and created for the pod group with max exec time": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet("dc85db45", 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					MaximumExecutionTimeSeconds(10).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is recreated when max exec time changes": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet("dc85db45", 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					MaximumExecutionTimeSeconds(5).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label(controllerconsts.MaxExecTimeSecondsLabel, "10").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet("dc85db45", 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					MaximumExecutionTimeSeconds(10).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "UpdatedWorkload",
					Message:   "Updated not matching Workload for suspended job: ns/test-group",
				},
			},
		},
		"workload is found for the pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"pod group does not adopt a workload that is not a pod group workload": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("shared-wl-name").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("shared-wl-name").
					GroupTotalCount("1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("shared-wl-name", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("shared-wl-name", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Warning",
					Reason:    ReasonWorkloadNameConflict,
					Message:   `A Workload named "shared-wl-name" already exists but is not a pod group workload; this pod group cannot be admitted`,
				},
			},
		},
		"deleted pods of a group refused adoption of a foreign workload are finalized": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("shared-wl-name").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			// The pod is gone once the kueue finalizer is removed.
			wantPods: []corev1.Pod{},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("shared-wl-name", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("shared-wl-name", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Warning",
					Reason:    ReasonWorkloadNameConflict,
					Message:   `A Workload named "shared-wl-name" already exists but is not a pod group workload; this pod group cannot be admitted`,
				},
			},
		},
		"pod group adopts a foreign workload when PodIntegrationValidateGroupOwner is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.PodIntegrationValidateGroupOwner: false,
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("shared-wl-name").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("shared-wl-name").
					GroupTotalCount("1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("shared-wl-name", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("shared-wl-name", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "UpdatedWorkload",
					Message:   "Updated not matching Workload for suspended job: ns/shared-wl-name",
				},
			},
		},
		"fast-admission group with an oversized member is not blocked when workload is deleted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					RoleHash("role-a").
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("oversized").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Request(corev1.ResourceCPU, "2").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					RoleHash("role-a").
					Obj(),
			},
			wantPods: []corev1.Pod{},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference("role-a"), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "oversized", "test-uid").
					Queue(localUserQueueName).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference("role-a")).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: append(defaultWorkloadCmpOpts, cmpopts.IgnoreFields(kueue.Workload{}, "ObjectMeta.DeletionTimestamp")),
			deleteWorkloads: true,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Workload is deleted",
				},
				{
					Key:       types.NamespacedName{Name: "oversized", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Workload is deleted",
				},
			},
		},
		"scheduling gate is removed for all pods in the group if workload is admitted": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			initObjects: []client.Object{
				utiltestingapi.MakeResourceFlavor("unit-test-flavor").NodeLabel(corev1.LabelArchStable, "arm64").Obj(),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					NodeSelector(corev1.LabelArchStable, "arm64").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					NodeSelector(corev1.LabelArchStable, "arm64").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
			},
		},
		"scheduling gate is kept for a group pod requesting more than its role reserves": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			initObjects: []client.Object{
				utiltestingapi.MakeResourceFlavor("unit-test-flavor").NodeLabel(corev1.LabelArchStable, "arm64").Obj(),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Request(corev1.ResourceCPU, "2").
					RoleHash(podUID).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					NodeSelector(corev1.LabelArchStable, "arm64").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Request(corev1.ResourceCPU, "2").
					RoleHash(podUID).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Warning",
					Reason:    ReasonPodExceedsRoleRequests,
					Message:   `Pod "pod2" requests more cpu than podset "dc85db45" reserves`,
				},
			},
		},
		"scheduling gate is removed for a group pod requesting more than its role reserves when PodIntegrationVerifyRoleRequests is disabled": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: false},
			initObjects: []client.Object{
				utiltestingapi.MakeResourceFlavor("unit-test-flavor").NodeLabel(corev1.LabelArchStable, "arm64").Obj(),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Request(corev1.ResourceCPU, "2").
					RoleHash(podUID).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					NodeSelector(corev1.LabelArchStable, "arm64").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Request(corev1.ResourceCPU, "2").
					RoleHash(podUID).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					NodeSelector(corev1.LabelArchStable, "arm64").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localUserQueueName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
			},
		},
		"workload is not finished if the pod in the group is running": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},

			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					AdmittedAt(true, now).
					ReclaimablePods(kueue.ReclaimablePod{Name: kueue.NewPodSetReference(podUID), Count: 1}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"workload is finished if all pods in the group has finished": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Condition(metav1.Condition{
						Type:    "Finished",
						Status:  "True",
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Pods succeeded: 2/2.",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/test-group' is declared finished",
				},
			},
		},
		"workload is not deleted if the pod in group has been deleted after admission": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj()},
			wantPods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				GroupNameLabel("test-group").
				GroupTotalCount("2").
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"pod group remains stopped when workload is evicted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"Pods are finalized even if one of the pods in the finished group is absent": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					KueueFinalizer().
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},

			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    "Finished",
						Status:  "True",
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Pods succeeded: 1/2. Pods failed: 1/2",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    "Finished",
						Status:  "True",
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Pods succeeded: 1/2. Pods failed: 1/2",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/test-group' is declared finished",
				},
			},
		},
		"workload for pod group with different queue names shouldn't be created": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue("new-test-queue").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue("new-test-queue").
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},

			workloads:       []kueue.Workload{},
			wantWorkloads:   []kueue.Workload{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"all pods in group should be removed if workload is deleted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").Obj()).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Queue(localTestQueueName).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: append(defaultWorkloadCmpOpts, cmpopts.IgnoreFields(kueue.Workload{}, "ObjectMeta.DeletionTimestamp")),
			deleteWorkloads: true,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Workload is deleted",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Workload is deleted",
				},
			},
		},
		"replacement pod should be started for pod group of size 1": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
			},
		},
		"replacement pod should be started for set of Running, Failed, Succeeded pods": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(3).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReclaimablePods(kueue.ReclaimablePod{Name: kueue.NewPodSetReference(podUID), Count: 1}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(3).Obj()).Obj(), now).
					ReclaimablePods(kueue.ReclaimablePod{
						Name:  kueue.NewPodSetReference(podUID),
						Count: 1,
					}).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "replacement", "test-uid").
					ReclaimablePods(kueue.ReclaimablePod{Name: kueue.NewPodSetReference(podUID), Count: 1}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "test-group", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 1 owner reference(s)",
				},
				{
					Key:       types.NamespacedName{Name: "replacement", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
			},
		},
		"pod group of size 2 is finished when 2 pods has succeeded and 1 pod has failed": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Condition(metav1.Condition{
						Type:    "Finished",
						Status:  "True",
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Pods succeeded: 2/2.",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/test-group' is declared finished",
				},
			},
		},
		"wl should not get the quota reservation cleared for a running pod group of size 1": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusPhase(corev1.PodRunning).
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusPhase(corev1.PodRunning).
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"wl should get the quota reservation cleared for a failed pod group of size 1": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusPhase(corev1.PodFailed).
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusPhase(corev1.PodFailed).
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Annotations(map[string]string{podconstants.IsGroupWorkloadAnnotationKey: podconstants.IsGroupWorkloadAnnotationValue}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now.Add(-time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Annotations(map[string]string{podconstants.IsGroupWorkloadAnnotationKey: podconstants.IsGroupWorkloadAnnotationValue}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					PastAdmittedTime(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             "NoReservation",
						Message:            "The workload has no reservation",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonPendingEvaluation, kueue.WorkloadPending), //nolint:staticcheck // SA1019: fallback
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadRequeued,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"deleted pods in group are finalized and no workload is created from them if the workload doesn't match": {
			// The non-matching Workload is being deleted, so a Workload built from the terminating pods would be pinned to their node.
			// Kueue's finalizer was the pods' last one, so they are gone once it is removed.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					Delete().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("incorrect-role-name", 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads:   []kueue.Workload{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			deleteWorkloads: true,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Warning",
					Reason:    "ErrWorkloadCompose",
					Message:   "'test-group' group has fewer runnable pods than expected",
				},
			},
		},
		"deleted pods in group are not finalized and a workload is created from them if the workload doesn't match and FinalizeTerminatingPodGroups is disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinalizeTerminatingPodGroups: false},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					Delete().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					Delete().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("incorrect-role-name", 1).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(clusterQueueName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "unit-test-flavor", "2").
								Count(2).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).Request(corev1.ResourceCPU, "1").
							NodeName("test-node").
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			deleteWorkloads: true,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is not created when every pod of the group is terminating and already finalized": {
			// Regression test for a kubelet-stuck pod teardown: the pod keeps a non-Kueue finalizer (so it lingers Terminating in the API) but Kueue's own finalizer and its Workload are gone.
			// The foreign finalizer stands in for the kubelet-held teardown: client and API server cannot keep an object with a deletionTimestamp and no finalizers at all. No new Workload must be
			// created for it - the pod can never be scheduled again and the
			// recreated Workload would only hang a reservation.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			// notably: no workloads and no CreatedWorkload event
		},
		"workload is created when one pod of the group is live and another is terminating and finalized": {
			// Replacement-in-progress: a fresh gated (live) member coexists with the old
			// terminating member that already lost Kueue's finalizer. The all-terminating
			// skip must not fire while any member pod still needs lifecycle management.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is created from the live pod when another pod of the group is terminating on a node": {
			// The terminating pod still has Kueue's finalizer, so without the gate it would be kept over the gated live pod.
			// Its deletionTimestamp is in the future, as during the grace period.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload keeps the queue of the live pod when a terminating pod of the group has another queue-name": {
			// The reconcile after the Workload was built from the live pod: the terminating pod lost Kueue's finalizer and sorts first, but must not represent the group.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localUserQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localUserQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"workload is created from the terminating pod and the live pod is deleted when FinalizeTerminatingPodGroups is disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinalizeTerminatingPodGroups: false},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							NodeName("test-node").
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "pod1-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		"workload is not created while the live pods of the group, without the terminating pod, are fewer than the total": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Warning",
					Reason:    "ErrWorkloadCompose",
					Message:   "'test-group' group has fewer runnable pods than expected",
				},
			},
		},
		"workload is created from the live pods only when they fill the group next to a terminating pod": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					UID("pod3-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("2").
					DeletionTimestamp(now.Add(15 * time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					UID("pod3-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "pod3-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload keeps the owner reference of a deleted pod that was never bound when FinalizeTerminatingPodGroups is enabled": {
			// An unbound deleted pod is already inactive, so the gate leaves it as it is.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueSchedulingGate().
					Finalizer("example.com/hold").
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					KueueSchedulingGate().
					Finalizer("example.com/hold").
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "pod1-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is not created and pods are finalized when every group pod is terminating and no workload remains": {
			// The Workload is gone, so finalize directly: drop the pod's finalizer, never re-create one.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantPods:        []corev1.Pod{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			// notably: the pod is gone, no workloads, no CreatedWorkload event
		},
		"workload is created for an all-terminating no-workload group when FinalizeTerminatingPodGroups is disabled": {
			// Gate disabled keeps the legacy behavior this gate replaces (verified by running):
			// Load does not short-circuit, so a Workload is re-created for the terminating
			// group, pinning the admission-mutated NodeName into the PodSet.
			featureGates: map[featuregate.Feature]bool{features.FinalizeTerminatingPodGroups: false},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							NodeName("test-node").
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"finalization of an all-terminating group must not touch another group via a pod/workload name collision": {
			// Regression guard: Load used to rewrite the shared request key to the first pod's
			// name, so finalizing this group would have reached the Workload named after that pod
			// (a different group's object) and stripped its finalizer.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				// A legit pod-group Workload from another group, whose name equals this group's pod name.
				*utiltestingapi.MakeWorkload("pod1", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "other-group-pod", "other-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					Finalizer("example.com/hold").
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("pod1", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "other-group-pod", "other-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			// notably: the pod lingers (foreign finalizer), the foreign Workload keeps its own finalizer, no CreatedWorkload event
		},
		"all-terminating group is not finalized when the same-named Workload is controller-owned by someone else": {
			// With PodIntegrationValidateGroupOwner, ListChildWorkloads leaves out a same-named
			// Workload owned by another object, which doesn't mean that no Workload remains. The
			// all-terminating gate must see it: a Workload that remains blocks finalization of
			// this group.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localTestQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Deployment"), "other-job", "other-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					Queue(localTestQueueName).
					GroupNameLabel("test-group").
					NodeName("test-node").
					GroupTotalCount("1").
					Delete().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(localTestQueueName).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Deployment"), "other-job", "other-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Warning",
					Reason:    "WorkloadNameConflict",
					Message:   `A Workload named "test-group" already exists but is not a pod group workload; this pod group cannot be admitted`,
				},
			},
		},
		"workload is not deleted if all of the pods in the group are deleted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Delete().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Delete().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"workload is not deleted if one pod role is absent from the cluster": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("absent-pod-role", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("absent-pod-role", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"if pod group is finished and wl is deleted, new workload shouldn't be created": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			workloads:       []kueue.Workload{},
			wantWorkloads:   []kueue.Workload{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"if pod in group is scheduling gated and wl is deleted, workload should be recreated": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			workloads: []kueue.Workload{},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Request(corev1.ResourceCPU, "1").
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"if there's not enough non-failed pods in the group, workload should not be created": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					Obj(),
			},
			workloads:       []kueue.Workload{},
			wantWorkloads:   []kueue.Workload{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Warning",
					Reason:    "ErrWorkloadCompose",
					Message:   "'test-group' group has fewer runnable pods than expected",
				},
			},
		},
		"pod group is considered finished if there is an unretriable pod and no running pods": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("a119f908", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("a119f908", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonFailed,
						Message: "Pods succeeded: 1/3.",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			featureGates:    map[featuregate.Feature]bool{features.DeclareWorkloadFailureOnUnretriablePodGroups: true},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/test-group' is declared finished",
				},
			},
		},
		"pod group is considered finished as succeeded if there is an unretriable pod and no running pods and DeclareWorkloadFailureOnUnretriablePodGroups is disabled": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("a119f908", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("a119f908", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "Pods succeeded: 1/3.",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			featureGates:    map[featuregate.Feature]bool{features.DeclareWorkloadFailureOnUnretriablePodGroups: false},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/test-group' is declared finished",
				},
			},
		},
		"reclaimable pods updated for pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("4ebdd4a6", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("4ebdd4a6", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReclaimablePods(kueue.ReclaimablePod{Name: "4ebdd4a6", Count: 1}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"reclaimablePods field is not updated for a serving pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					PodGroupServingAnnotation().
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					PodGroupServingAnnotation().
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					PodGroupServingAnnotation().
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					PodGroupServingAnnotation().
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					PodGroupServingAnnotation().
					StatusPhase(corev1.PodRunning).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					Request(corev1.ResourceMemory, "1Gi").
					GroupTotalCount("3").
					PodGroupServingAnnotation().
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("4ebdd4a6", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment("4ebdd4a6").Obj(), utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("4ebdd4a6", 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment("4ebdd4a6").Obj(), utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"excess pods before wl creation, youngest pods are deleted": {
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue(localUserQueueName, "ns").ClusterQueue("nonexistent-cq").Obj(),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now.Add(time.Minute)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		"excess pods without a scheduler cache are counted with an empty ClusterQueue": {
			withoutSchedulerCache: true,
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now.Add(time.Minute)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		"excess pods without a queue name, youngest pods are deleted": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			pods: []corev1.Pod{
				*noQueuePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*noQueuePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now.Add(time.Minute)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*noQueuePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		"excess pods of a held LocalQueue are counted with its ClusterQueue": {
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue(clusterQueueName).Obj(),
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue(localUserQueueName, "ns").ClusterQueue(clusterQueueName).StopPolicy(kueue.Hold).Obj(),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now.Add(time.Minute)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": clusterQueueName, "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		"excess pods before admission, youngest pods are deleted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(time.Minute)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute * 2)).
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(time.Minute)).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Queue(localUserQueueName).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod3", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		// In this case, group-total-count is equal to the number of pods in the cluster.
		// But one of the roles is missing, and another role has an excess pod.
		"excess pods in pod set after admission, youngest pods are deleted": {
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue(clusterQueueName).Obj(),
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue(localUserQueueName, "ns").ClusterQueue(clusterQueueName).Obj(),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute * 2)).
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("aaf269e6", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet("aaf269e6", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			excessPodsExpectations: []keyUIDs{{
				key:  types.NamespacedName{Name: "another-group", Namespace: "ns"},
				uids: []types.UID{"pod"},
			}},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": clusterQueueName, "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		"waiting to observe previous deletion of excess pod, no pods are deleted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			excessPodsExpectations: []keyUIDs{{
				key:  types.NamespacedName{Name: "test-group", Namespace: "ns"},
				uids: []types.UID{"pod2"},
			}},
		},
		"delete excess pod that is gated": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					CreationTimestamp(now.Add(time.Minute)).
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod3", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "ExcessPodDeleted",
					Message:   "Excess pod deleted",
				},
			},
			wantExcessPodsDeleted: []testingmetrics.MetricDataPoint{{
				Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
				Value:  1,
			}},
		},
		// If an excess pod is already deleted and finalized, but an external finalizer blocks
		// pod deletion, kueue should ignore such a pod, when creating a workload.
		"deletion of excess pod is blocked by another controller": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueSchedulingGate().
					Finalizer("kubernetes").
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now.Add(time.Minute)).
					Delete().
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueSchedulingGate().
					Finalizer("kubernetes").
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					CreationTimestamp(now.Add(time.Minute)).
					Delete().
					Obj(),
			},
			workloads: []kueue.Workload{},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"deleted pods in incomplete group are finalized": {
			// All listed pods are terminating with no Workload, so finalization precedes composition: no ErrWorkloadCompose event.
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("p1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodPending).
					Delete().
					Obj(),
				*basePodWrapper.
					Clone().
					Name("p2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("group").
					GroupTotalCount("3").
					StatusPhase(corev1.PodPending).
					Delete().
					Obj(),
			},
			wantPods:        []corev1.Pod{},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"finalize workload for non existent pod with FinishOrphanedWorkloads disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinishOrphanedWorkloads: false},
			reconcileKey: &types.NamespacedName{Namespace: "ns", Name: "deleted_pod"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted_pod", "").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted_pod", "").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"finalize workload for non existent pod with FinishOrphanedWorkloads enabled": {
			reconcileKey: &types.NamespacedName{Namespace: "ns", Name: "deleted_pod"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted_pod", "").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted_pod", "").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadFinishedReasonOwnerNotFound,
						Message:            "The workload's owner no longer exists",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"foreign workload sharing the pod group name is not finalized": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "victim-job", "victim-job-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "victim-job", "victim-job-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"foreign workload with the group annotation sharing the pod group name is not finalized": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "victim-job", "victim-job-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "victim-job", "victim-job-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"foreign workload sharing the pod group name is finalized when the gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationValidateGroupOwner: false},
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "victim-job", "victim-job-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "victim-job", "victim-job-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadFinishedReasonOwnerNotFound,
						Message:            "The workload's owner no longer exists",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"pod group workload is finalized when all pods are gone": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted-pod", "deleted-pod-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted-pod", "deleted-pod-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"prebuilt pod group workload without the group marker is still finalized": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted-pod", "deleted-pod-uid").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted-pod", "deleted-pod-uid").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"empty pod group with a live StatefulSet owner completes eviction with FinishOrphanedWorkloads disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinishOrphanedWorkloads: false},
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
			},
			workloads: []kueue.Workload{*emptyGroupWorkload.DeepCopy()},
			wantWorkloads: []kueue.Workload{
				*emptyGroupWantWorkload.DeepCopy(),
			},
			workloadCmpOpts: cmp.Options{
				defaultWorkloadCmpOpts,
				cmpopts.IgnoreFields(kueue.WorkloadStatus{}, "Admission"),
			},
		},
		"empty pod group with a live StatefulSet owner completes eviction with FinishOrphanedWorkloads enabled": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
			},
			workloads: []kueue.Workload{*emptyGroupWorkload.DeepCopy()},
			wantWorkloads: []kueue.Workload{
				*emptyGroupWantWorkload.DeepCopy(),
			},
			workloadCmpOpts: cmp.Options{
				defaultWorkloadCmpOpts,
				cmpopts.IgnoreFields(kueue.WorkloadStatus{}, "Admission"),
			},
		},
		"empty pod group with a UID-mismatched StatefulSet owner is finalized": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects: []client.Object{func() *appsv1.StatefulSet {
				owner := emptyGroupOwner.DeepCopy()
				owner.UID = "replacement-sts-uid"
				return owner
			}()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
			},
			workloads:       []kueue.Workload{*emptyGroupWorkload.DeepCopy()},
			wantWorkloads:   []kueue.Workload{*emptyGroupFinalizedWorkload.DeepCopy()},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"empty pod group with a deleting StatefulSet owner is finalized": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects: []client.Object{func() *appsv1.StatefulSet {
				owner := emptyGroupOwner.DeepCopy()
				owner.DeletionTimestamp = new(metav1.NewTime(now))
				owner.Finalizers = []string{"test-finalizer"}
				return owner
			}()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
			},
			workloads:       []kueue.Workload{*emptyGroupWorkload.DeepCopy()},
			wantWorkloads:   []kueue.Workload{*emptyGroupFinalizedWorkload.DeepCopy()},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"empty pod group with an unmanaged live owner is finalized": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects: []client.Object{&corev1.ConfigMap{
				Name: "config", Namespace: "ns", UID: "config-uid",
			}},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
			},
			workloads: []kueue.Workload{*func() *kueue.Workload {
				wl := emptyGroupWorkload.DeepCopy()
				wl.OwnerReferences[0] = unmanagedOwner
				return wl
			}()},
			wantWorkloads: []kueue.Workload{*func() *kueue.Workload {
				wl := emptyGroupFinalizedWorkload.DeepCopy()
				wl.OwnerReferences[0] = unmanagedOwner
				return wl
			}()},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"replacement pods are owning the workload": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement-for-pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement-for-pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "replacement-for-pod1", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "test-group", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 1 owner reference(s)",
				},
			},
		},
		"all pods in a group should receive the event about preemption, unless already terminating": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusConditions(corev1.PodCondition{
						Type:    "TerminationTarget",
						Status:  corev1.ConditionTrue,
						Reason:  "WorkloadEvictedDueToPreempted",
						Message: "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod3").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("3").
					StatusConditions(corev1.PodCondition{
						Type:    "TerminationTarget",
						Status:  corev1.ConditionTrue,
						Reason:  "WorkloadEvictedDueToPreempted",
						Message: "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod3", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Preempted to accommodate a higher priority Workload",
				},
				{
					Key:       types.NamespacedName{Name: "pod3", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Preempted to accommodate a higher priority Workload",
				},
			},
		},
		"preemption reason should be propagated to termination target": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					StatusConditions(corev1.PodCondition{
						Type:    "TerminationTarget",
						Status:  corev1.ConditionTrue,
						Reason:  "WorkloadEvictedDueToPodsReadyTimeout",
						Message: "Workload evicted due to a PodsReady timeout",
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             "PodsReadyTimeout",
						Message:            "Workload evicted due to a PodsReady timeout",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  "PodsReadyTimeout",
						Message: "Workload evicted due to a PodsReady timeout",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 3).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             "PodsReadyTimeout",
						Message:            "Workload evicted due to a PodsReady timeout",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  "PodsReadyTimeout",
						Message: "Workload evicted due to a PodsReady timeout",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Workload evicted due to a PodsReady timeout",
				},
			},
		},
		"the failed pods are finalized in order": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("active-pod").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("deleted").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					StatusPhase(corev1.PodFailed).
					DeletionTimestamp(now.Add(-4 * time.Minute)).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("active-pod").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement1").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement2").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("4").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 4).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "active-pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 4).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "active-pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "deleted", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "replacement1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "replacement2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "test-group", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 2 owner reference(s)",
				},
			},
		},
		"no failed pods are finalized while waiting for expectations": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("active-pod").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("active-pod").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "active-pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "active-pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			excessPodsExpectations: []keyUIDs{{
				key:  types.NamespacedName{Name: "test-group", Namespace: "ns"},
				uids: []types.UID{"some-other-pod"},
			}},
		},
		"no unnecessary additional failed pods are finalized": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("finished-with-error").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error-no-finalizer").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("finished-with-error").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("finished-with-error-no-finalizer").
					ManagedByKueueLabel().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusPhase(corev1.PodFailed).
					StatusConditions(corev1.PodCondition{
						Type:               corev1.ContainersReady,
						Status:             corev1.ConditionFalse,
						Reason:             string(corev1.PodFailed),
						LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)).Rfc3339Copy(),
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 4).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error-no-finalizer", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 4).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "finished-with-error-no-finalizer", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "replacement", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "test-group", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 1 owner reference(s)",
				},
			},
		},
		"workload is created with correct labels for a single pod": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				Label("toCopyKey", "toCopyValue").
				Label("dontCopyKey", "dontCopyValue").
				KueueFinalizer().
				KueueSchedulingGate().
				Queue(localTestQueueName).
				Obj()},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithLabelKeysToCopy(sets.New("toCopyKey", "keyAbsentInThePod")),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Labels(map[string]string{
						controllerconsts.JobUIDLabel: "test-uid",
						"toCopyKey":                  "toCopyValue",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/" + GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()),
				},
			},
		},
		"workload is created with correct labels for pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label("toCopyKey1", "toCopyValue1").
					Label("dontCopyKey", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("0").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label("toCopyKey1", "toCopyValue1").
					Label("toCopyKey2", "toCopyValue2").
					Label("dontCopyKey", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("1").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithLabelKeysToCopy(sets.New("toCopyKey1", "toCopyKey2")),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Labels(map[string]string{
						"toCopyKey1": "toCopyValue1",
						"toCopyKey2": "toCopyValue2",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"reconciler returns error in case pod group pod index is bigger or equal pod group total count": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				GroupNameLabel("test-group").
				GroupIndex("1").
				GroupTotalCount("1").
				Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantErr:         utilpod.ErrValidation,
		},
		"reconciler returns error in case pod group pod index is less than 0": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				GroupNameLabel("test-group").
				GroupIndex("-1").
				GroupTotalCount("1").
				Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantErr:         utilpod.ErrInvalidUInt,
		},
		"reconciler returns error in case of label mismatch in pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label("toCopyKey1", "toCopyValue1").
					Label("dontCopyKey", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label("toCopyKey1", "otherValue").
					Label("toCopyKey2", "toCopyValue2").
					Label("dontCopyKey", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithLabelKeysToCopy(sets.New("toCopyKey1", "toCopyKey2")),
			},
			wantWorkloads:   nil,
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantErr:         errPodGroupLabelsMismatch,
		},
		"workload is created for pod group whose pods differ only in a label Kueue never copies": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Label("toCopyKey1", "toCopyValue1").
					Label(controllerconsts.ConcurrentAdmissionParentLabelKey, "true").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("0").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Label("toCopyKey1", "toCopyValue1").
					Label(controllerconsts.ConcurrentAdmissionParentLabelKey, "false").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("1").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithLabelKeysToCopy(sets.New("toCopyKey1", controllerconsts.ConcurrentAdmissionParentLabelKey)),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Labels(map[string]string{
						"toCopyKey1": "toCopyValue1",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is created with correct annotations for a single pod": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				Annotation("toCopyAnn", "toCopyValue").
				Annotation("dontCopyAnn", "dontCopyValue").
				KueueFinalizer().
				KueueSchedulingGate().
				Queue(localTestQueueName).
				Obj()},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithAnnotationsToCopy(sets.New("toCopyAnn", "keyAbsentInThePod")),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localTestQueueName).
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Label(controllerconsts.JobUIDLabel, "test-uid").
					Annotations(map[string]string{
						"toCopyAnn": "toCopyValue",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/" + GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()),
				},
			},
		},
		"workload is created with correct annotations for pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "toCopyValue1").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("0").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "toCopyValue1").
					Annotation("toCopyAnn2", "toCopyValue2").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("1").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithAnnotationsToCopy(sets.New("toCopyAnn1", "toCopyAnn2")),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotations(map[string]string{
						podconstants.IsGroupWorkloadAnnotationKey: podconstants.IsGroupWorkloadAnnotationValue,
						"toCopyAnn1": "toCopyValue1",
						"toCopyAnn2": "toCopyValue2",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"workload is created with correct annotations for pod group when CustomMetricLabels is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.CustomMetricLabels: false,
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "toCopyValue1").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("0").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "toCopyValue1").
					Annotation("toCopyAnn2", "toCopyValue2").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupIndex("1").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithAnnotationsToCopy(sets.New("toCopyAnn1", "toCopyAnn2")),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							PodIndexLabel(new(kueue.PodGroupPodIndexLabel)).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Annotations(map[string]string{
						podconstants.IsGroupWorkloadAnnotationKey: podconstants.IsGroupWorkloadAnnotationValue,
						"toCopyAnn1": "toCopyValue1",
						"toCopyAnn2": "toCopyValue2",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "CreatedWorkload",
					Message:   "Created Workload: ns/test-group",
				},
			},
		},
		"reconciler returns error in case of annotation mismatch in pod group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "toCopyValue1").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "otherValue").
					Annotation("toCopyAnn2", "toCopyValue2").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithAnnotationsToCopy(sets.New("toCopyAnn1", "toCopyAnn2")),
			},
			wantWorkloads:   nil,
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantErr:         errPodGroupAnnotationsMismatch,
		},
		"reconciler returns error in case of annotation mismatch in pod group when CustomMetricLabels is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.CustomMetricLabels: false,
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "toCopyValue1").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					Annotation("toCopyAnn1", "otherValue").
					Annotation("toCopyAnn2", "toCopyValue2").
					Annotation("dontCopyAnn", "dontCopyValue").
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantPods: nil,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithAnnotationsToCopy(sets.New("toCopyAnn1", "toCopyAnn2")),
			},
			wantWorkloads:   nil,
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantErr:         errPodGroupAnnotationsMismatch,
		},
		"admission check message is recorded as event for a single pod": {
			pods: []corev1.Pod{*basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				KueueSchedulingGate().
				Obj()},
			wantPods: nil,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					Active(false).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "acName1",
						State:   kueue.CheckStatePending,
						Message: "Not admitted.",
					}).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "acName2",
						State:   kueue.CheckStatePending,
						Message: "Test message.",
					}).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(false, now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadNameForPod(basePodWrapper.GetName(), basePodWrapper.GetUID()), "ns").Finalizers(kueue.ResourceInUseFinalizerName).
					Active(false).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "acName1",
						State:   kueue.CheckStatePending,
						Message: "Not admitted.",
					}).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "acName2",
						State:   kueue.CheckStatePending,
						Message: "Test message.",
					}).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(false, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    jobframework.ReasonUpdatedAdmissionCheck,
					Message:   "acName1: Not admitted.; acName2: Test message.",
				},
			},
		},
		"admission check message is recorded as event for each pod in the group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Active(false).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "acName",
						State:   kueue.CheckStatePending,
						Message: "Not admitted, ETA: 2024-02-22T10:36:40Z.",
					}).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(false, now).
					Obj(),
			},
			wantPods: nil,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Active(false).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:    "acName",
						State:   kueue.CheckStatePending,
						Message: "Not admitted, ETA: 2024-02-22T10:36:40Z.",
					}).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							SchedulingGates(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}).
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(false, now).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    jobframework.ReasonUpdatedAdmissionCheck,
					Message:   "acName: Not admitted, ETA: 2024-02-22T10:36:40Z.",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    jobframework.ReasonUpdatedAdmissionCheck,
					Message:   "acName: Not admitted, ETA: 2024-02-22T10:36:40Z.",
				},
			},
		},
		"deleted unschedulable pods are finalized": {
			featureGates: map[featuregate.Feature]bool{features.PodIntegrationVerifyRoleRequests: true},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodRunning).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodRunning).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("replacement").
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, podUID).
					Label(constants.LocalQueueLabel, localUserQueueName).
					Label(constants.ClusterQueueLabel, clusterQueueName).
					Annotation(kueue.WorkloadAnnotation, "test-group").
					CreationTimestamp(now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					Priority(0).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "replacement", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "replacement", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Started",
					Message:   "Admitted by clusterQueue cq",
				},
				{
					Key:       types.NamespacedName{Name: "test-group", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 1 owner reference(s)",
				},
			},
		},
		"shouldn't set waiting for pods ready condition to true when all pods pending": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
		},
		"should set waiting for pods ready condition to true when at least one pod failed": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
		},
		"should set waiting for pods ready condition to true when at least one pod deleted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					Delete().
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					Delete().
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
		},
		"should set waiting for pods ready condition to true when workload was evicted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
		},
		"should update reason and message on waiting for pods ready condition when workload was evicted again": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					Delete().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: "Exceeded the PodsReady timeout",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: "Exceeded the PodsReady timeout",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: "Exceeded the PodsReady timeout",
					}).
					Obj(),
			},
		},
		"shouldn't change waiting for pods ready condition when it's true and workload was readmitted": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodFailed).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadWaitingForReplacementPods,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a higher priority Workload",
					}).
					Obj(),
			},
		},
		"should set waiting for pods ready condition to false when pods was replaced": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  WorkloadPodsFailed,
						Message: "Some Failed pods need replacement",
					}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadPodsReady,
						Message: "No pods need replacement",
					}).
					Obj(),
			},
		},
		"when the prebuilt workload exists its owner info is updated": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("dc85db45", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusConditions(corev1.PodCondition{
						Type:    ConditionTypeTerminationTarget,
						Status:  corev1.ConditionTrue,
						Reason:  "NotAdmitted",
						Message: "Not admitted by cluster queue",
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusConditions(corev1.PodCondition{
						Type:    ConditionTypeTerminationTarget,
						Status:  corev1.ConditionTrue,
						Reason:  "NotAdmitted",
						Message: "Not admitted by cluster queue",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("dc85db45", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "prebuilt-workload", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 2 owner reference(s)",
				},
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Not admitted by cluster queue",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Not admitted by cluster queue",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when the prebuilt workload is partially owned": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("dc85db45", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusConditions(corev1.PodCondition{
						Type:    ConditionTypeTerminationTarget,
						Status:  corev1.ConditionTrue,
						Reason:  "NotAdmitted",
						Message: "Not admitted by cluster queue",
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusConditions(corev1.PodCondition{
						Type:    ConditionTypeTerminationTarget,
						Status:  corev1.ConditionTrue,
						Reason:  "NotAdmitted",
						Message: "Not admitted by cluster queue",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("dc85db45", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "prebuilt-workload", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 1 owner reference(s)",
				},
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Not admitted by cluster queue",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "Not admitted by cluster queue",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when the prebuilt workload is already finished and owned by a non-first pod in the group": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet("dc85db45", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "The workload is declared finished",
					}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					UID("pod1-uid").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					UID("pod2-uid").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					PodSets(*utiltestingapi.MakePodSet("dc85db45", 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "pod2-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "pod1-uid").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonSucceeded,
						Message: "The workload is declared finished",
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "FinishedWorkload",
					Message:   "Workload 'ns/prebuilt-workload' is declared finished",
				},
				{
					Key:       types.NamespacedName{Name: "prebuilt-workload", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "OwnerReferencesAdded",
					Message:   "Added 1 owner reference(s)",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when the prebuilt workload is not equivalent to the job": {
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusConditions(corev1.PodCondition{
						Type:    ConditionTypeTerminationTarget,
						Status:  corev1.ConditionTrue,
						Reason:  "NoMatchingWorkload",
						Message: "missing workload",
					}).
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					PrebuiltWorkloadLabel("prebuilt-workload").
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					StatusConditions(corev1.PodCondition{
						Type:    ConditionTypeTerminationTarget,
						Status:  corev1.ConditionTrue,
						Reason:  "NoMatchingWorkload",
						Message: "missing workload",
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("prebuilt-workload", "ns").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					Queue(localTestQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  "OutOfSync",
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod1", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "missing workload",
				},
				{
					Key:       types.NamespacedName{Name: "pod2", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "missing workload",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
			wantErr:         jobframework.ErrPrebuiltWorkloadNotFound,
		},
		"when workload is deactivated by kueue; objectRetentionPolicies.workloads.afterDeactivatedByKueue=0; should delete the job": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 0},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					AdmittedAt(true, now.Add(-time.Second)).
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
					PastAdmittedTime(1).
					Active(false).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonPendingEvaluation, kueue.WorkloadPending), //nolint:staticcheck // SA1019: fallback
						Message: "The workload is deactivated",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionFalse,
						Reason:  workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message: "The workload is deactivated",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message: "The workload is deactivated",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Stopped",
					Message:   "The workload is deactivated",
				},
				{
					Key:       types.NamespacedName{Name: "pod", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Deleted",
					Message:   "Deleted: deactivation retention period expired",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when workload owned by a StatefulSet is deactivated by kueue; objectRetentionPolicies.workloads.afterDeactivatedByKueue=0; should delete the StatefulSet instead of the pod": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 0},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantDeletedInitObjects: []client.ObjectKey{{Namespace: "ns", Name: "sts"}},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "sts", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Deleted",
					Message:   "Deleted: deactivation retention period expired",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when workload is deactivated by kueue and its owner has an admitted workload; objectRetentionPolicies.workloads.afterDeactivatedByKueue=0; should not delete the owner": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 0},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when workload is deactivated by kueue and its owner has a workload within the retention period; objectRetentionPolicies.workloads.afterDeactivatedByKueue=1m; should not delete the owner": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: time.Minute},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when all workloads of the owner are deactivated by kueue; objectRetentionPolicies.workloads.afterDeactivatedByKueue=1m; should delete the owner": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: time.Minute},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}).
					Obj(),
			},
			wantDeletedInitObjects: []client.ObjectKey{{Namespace: "ns", Name: "sts"}},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: "sts", Namespace: "ns"},
					EventType: "Normal",
					Reason:    "Deleted",
					Message:   "Deleted: deactivation retention period expired",
				},
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when all workloads of the owner are deactivated by kueue and one is finished; objectRetentionPolicies.workloads.afterDeactivatedByKueue=0; should not delete the owner": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects:  []client.Object{emptyGroupOwner.DeepCopy()},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 0},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOutOfSync,
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadFinishedReasonOutOfSync,
						Message: "The prebuilt workload is out of sync with its user job",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"when all workloads of the owner are deactivated by kueue and one is being deleted; objectRetentionPolicies.workloads.afterDeactivatedByKueue=0; should not delete the owner": {
			reconcileKey: &types.NamespacedName{Namespace: "group/ns", Name: "test-group"},
			initObjects: []client.Object{
				emptyGroupOwner.DeepCopy(),
				// The fake client clears the deletion timestamp on create, so the
				// Workload being deleted is not part of workloads.
				utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					DeletionTimestamp(now).
					Obj(),
			},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithIntegrationManager(emptyGroupIntegrationManager),
				jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
					Workloads: &configapi.WorkloadRetentionPolicy{
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 0},
					},
				}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					PodGroupServingAnnotation().
					SuspendedByParent("statefulset").
					OwnerReferenceWithUID("sts", appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts-uid").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					DeletionTimestamp(now).
					Obj(),
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(appsv1.SchemeGroupVersion.WithKind("StatefulSet"), "sts", "sts-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
					Active(false).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
						Message:            "The workload is deactivated",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
		"pod group with WaitForPodsReady marks workload PodsReady when within GroupMaxNotReadyCount": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyMaxNotReady: true,
			},
			reconcilerOptions: []jobframework.Option{
				jobframework.WithWaitForPodsReady(&configapi.WaitForPodsReady{}),
			},
			pods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodRunning).
					StatusConditions(corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					GroupMaxNotReadyCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					GroupMaxNotReadyCount("1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*basePodWrapper.
					Clone().
					Name("pod1").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodRunning).
					StatusConditions(corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					GroupMaxNotReadyCount("1").
					Obj(),
				*basePodWrapper.
					Clone().
					Name("pod2").
					ManagedByKueueLabel().
					KueueFinalizer().
					StatusPhase(corev1.PodPending).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					GroupMaxNotReadyCount("1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("test-group", "ns").Group().Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Queue(localUserQueueName).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod1", "test-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueueName).PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}).
					Obj(),
			},
			workloadCmpOpts: defaultWorkloadCmpOpts,
		},
	}

	for name, tc := range testCases {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s WorkloadRequestUseMergePatch enabled: %t", name, enabled), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, enabled)
				features.SetFeatureGatesDuringTest(t, tc.featureGates)

				ctx, log := utiltesting.ContextWithLog(t)

				clientBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})
				indexer := utiltesting.AsIndexer(clientBuilder)
				if err := SetupIndexes(ctx, indexer); err != nil {
					t.Fatalf("Could not setup indexes: %v", err)
				}

				// The reconciler reads the job's Namespace to evaluate managedJobsNamespaceSelector.
				namespace := utiltesting.MakeNamespace("ns")
				kcBuilder := clientBuilder.WithObjects(namespace).WithObjects(tc.initObjects...)
				for i := range tc.pods {
					kcBuilder = kcBuilder.WithObjects(&tc.pods[i])
				}

				for i := range tc.workloads {
					kcBuilder = kcBuilder.WithStatusSubresource(&tc.workloads[i])
				}

				kClient := kcBuilder.Build()
				for _, testWl := range tc.workloads {
					if err := kClient.Create(ctx, &testWl); err != nil {
						t.Fatalf("Could not create workload: %v", err)
					}

					if tc.deleteWorkloads {
						if err := kClient.Delete(ctx, &testWl); err != nil {
							t.Fatalf("Could not delete workload: %v", err)
						}
					}
				}
				cqCache := schdcache.New(kClient)
				for i := range tc.clusterQueues {
					if err := cqCache.AddClusterQueue(ctx, &tc.clusterQueues[i]); err != nil {
						t.Fatalf("Inserting clusterQueue %s in cache: %v", tc.clusterQueues[i].Name, err)
					}
				}
				for i := range tc.localQueues {
					if err := cqCache.AddLocalQueue(&tc.localQueues[i]); err != nil {
						t.Fatalf("Inserting queue %s/%s in cache: %v", tc.localQueues[i].Namespace, tc.localQueues[i].Name, err)
					}
				}
				recorder := &utiltesting.EventRecorder{}
				reconcilerOptions := append(tc.reconcilerOptions, jobframework.WithClock(testingclock.NewFakeClock(now)))
				if !tc.withoutSchedulerCache {
					reconcilerOptions = append(reconcilerOptions, jobframework.WithCache(cqCache))
				}
				reconciler, err := NewReconciler(ctx, kClient, indexer, recorder, reconcilerOptions...)
				if err != nil {
					t.Errorf("Error creating the reconciler: %v", err)
				}
				pReconciler := reconciler.(*Reconciler)
				for _, e := range tc.excessPodsExpectations {
					pReconciler.expectationsStore.ExpectUIDs(log, e.key, e.uids)
				}

				var reconcileRequest reconcile.Request
				if tc.reconcileKey != nil {
					reconcileRequest.NamespacedName = *tc.reconcileKey
				} else {
					reconcileRequest = reconcileRequestForPod(&tc.pods[0])
				}
				metrics.ExcessPodsDeletedTotal.Reset()
				_, err = reconciler.Reconcile(ctx, reconcileRequest)

				if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
					t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
				}

				var gotPods corev1.PodList
				if err := kClient.List(ctx, &gotPods); err != nil {
					if tc.wantPods != nil || !apierrors.IsNotFound(err) {
						t.Fatalf("Could not get Pod after reconcile: %v", err)
					}
				}
				if tc.wantPods != nil {
					if diff := cmp.Diff(tc.wantPods, gotPods.Items, podCmpOpts...); diff != "" {
						t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
					}
				}

				var gotWorkloads kueue.WorkloadList
				if err := kClient.List(ctx, &gotWorkloads); err != nil {
					t.Fatalf("Could not get Workloads after reconcile: %v", err)
				}

				// The fake client with patch.Apply cannot reset the Admission field (patch.Merge can).
				// However, other important Status fields (e.g. Conditions) still reflect the change,
				// so we deliberately ignore the Admission field here.
				if features.Enabled(features.WorkloadRequestUseMergePatch) {
					tc.workloadCmpOpts = append(tc.workloadCmpOpts, cmpopts.IgnoreFields(kueue.WorkloadStatus{}, "Admission"))
				}

				if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items, tc.workloadCmpOpts...); diff != "" {
					for i, p := range tc.pods {
						// Make life easier when changing the hashing function.
						hash, _ := getRoleHash(p)
						t.Logf("note, the hash for pod[%v] = %s", i, hash)
					}
					t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
				}

				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.SortSlices(utiltesting.SortEvents)); diff != "" {
					t.Errorf("unexpected events (-want/+got):\n%s", diff)
				}

				gotExcessPodsDeleted := testingmetrics.CollectFilteredGaugeVec(metrics.ExcessPodsDeletedTotal, nil)
				if diff := cmp.Diff(tc.wantExcessPodsDeleted, gotExcessPodsDeleted, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected kueue_excess_pods_deleted_total (-want,+got):\n%s", diff)
				}

				var gotDeletedInitObjects []client.ObjectKey
				for _, obj := range tc.initObjects {
					key := client.ObjectKeyFromObject(obj)
					err := kClient.Get(ctx, key, obj.DeepCopyObject().(client.Object))
					if client.IgnoreNotFound(err) != nil {
						t.Fatalf("Could not get %T %s after reconcile: %v", obj, key, err)
					}
					if err != nil {
						gotDeletedInitObjects = append(gotDeletedInitObjects, key)
					}
				}
				if diff := cmp.Diff(tc.wantDeletedInitObjects, gotDeletedInitObjects); diff != "" {
					t.Errorf("Deleted init objects after reconcile (-want,+got):\n%s", diff)
				}
			})
		}
	}
}

func TestRecordPodSchedulingGateRemovalSeconds(t *testing.T) {
	const pogGroupPodSetName = "dc85db45"

	now := time.Now().Truncate(time.Second)

	const (
		rfName = "rf"
		cqName = "cq"
		lqName = "lq"
	)

	testCases := map[string]struct {
		isGroup            bool
		pods               []corev1.Pod
		workloads          []kueue.Workload
		wantPods           []corev1.Pod
		wantMetricsCount   uint64
		wantMetricsSeconds float64
		wantErr            error
	}{
		"one workload for pod group with two pods; they remove the scheduling gates with different delays": {
			isGroup: true,
			pods: []corev1.Pod{
				*testingpod.MakePod("pod1", metav1.NamespaceDefault).
					UID("pod1-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					NodeSelector(corev1.LabelArchStable, "arm64").
					KueueFinalizer().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, pogGroupPodSetName).
					Label(constants.LocalQueueLabel, lqName).
					Label(constants.ClusterQueueLabel, cqName).
					Annotation(kueue.WorkloadAnnotation, "group").
					Obj(),
				*testingpod.MakePod("pod2", metav1.NamespaceDefault).
					UID("pod2-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("group", metav1.NamespaceDefault).Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(lqName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(pogGroupPodSetName), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "pod1-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "pod2-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(cqName).
							PodSets(utiltestingapi.MakePodSetAssignment(pogGroupPodSetName).
								Assignment(corev1.ResourceCPU, rfName, "1").
								Obj()).
							Obj(),
						now.Add(-2*time.Second),
					).
					AdmittedAt(true, now.Add(-2*time.Second)).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadWaitingForReplacementPods,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadPodsReady,
						Message: "No pods need replacement",
					}).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod1", metav1.NamespaceDefault).
					UID("pod1-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					NodeSelector(corev1.LabelArchStable, "arm64").
					KueueFinalizer().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, pogGroupPodSetName).
					Label(constants.LocalQueueLabel, lqName).
					Label(constants.ClusterQueueLabel, cqName).
					Annotation(kueue.WorkloadAnnotation, "group").
					Obj(),
				*testingpod.MakePod("pod2", metav1.NamespaceDefault).
					UID("pod2-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					NodeSelector(corev1.LabelArchStable, "arm64").
					KueueFinalizer().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, pogGroupPodSetName).
					Label(constants.LocalQueueLabel, lqName).
					Label(constants.ClusterQueueLabel, cqName).
					Annotation(kueue.WorkloadAnnotation, "group").
					Obj(),
			},
			wantMetricsCount:   uint64(1),
			wantMetricsSeconds: float64(2),
			wantErr:            nil,
		},
		"one workload for pod group with two pods; they remove the scheduling gates at the same time": {
			isGroup: true,
			pods: []corev1.Pod{
				*testingpod.MakePod("pod1", metav1.NamespaceDefault).
					UID("pod1-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Obj(),
				*testingpod.MakePod("pod2", metav1.NamespaceDefault).
					UID("pod2-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("group", metav1.NamespaceDefault).Group().Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(lqName).
					PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(pogGroupPodSetName), 2).Request(corev1.ResourceCPU, "1").Obj()).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "pod1-uid").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "pod2-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(cqName).
							PodSets(utiltestingapi.MakePodSetAssignment(pogGroupPodSetName).
								Assignment(corev1.ResourceCPU, rfName, "1").
								Obj()).
							Obj(),
						now.Add(-2*time.Second),
					).
					AdmittedAt(true, now.Add(-2*time.Second)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod1", metav1.NamespaceDefault).
					UID("pod1-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					NodeSelector(corev1.LabelArchStable, "arm64").
					KueueFinalizer().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, pogGroupPodSetName).
					Label(constants.LocalQueueLabel, lqName).
					Label(constants.ClusterQueueLabel, cqName).
					Annotation(kueue.WorkloadAnnotation, "group").
					Obj(),
				*testingpod.MakePod("pod2", metav1.NamespaceDefault).
					UID("pod2-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					NodeSelector(corev1.LabelArchStable, "arm64").
					KueueFinalizer().
					GroupNameLabel("group").
					GroupTotalCount("2").
					Label(constants.PodSetLabel, pogGroupPodSetName).
					Label(constants.LocalQueueLabel, lqName).
					Label(constants.ClusterQueueLabel, cqName).
					Annotation(kueue.WorkloadAnnotation, "group").
					Obj(),
			},
			wantMetricsCount:   uint64(2),
			wantMetricsSeconds: float64(4),
			wantErr:            nil,
		},
		"one workload with one pod (no group)": {
			isGroup: false,
			pods: []corev1.Pod{
				*testingpod.MakePod("pod", metav1.NamespaceDefault).
					UID("pod-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					KueueFinalizer().
					KueueSchedulingGate().
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(lqName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "pod-uid").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(cqName).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, rfName, "1").
								Obj()).
							Obj(),
						now.Add(-2*time.Second),
					).
					AdmittedAt(true, now.Add(-2*time.Second)).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingpod.MakePod("pod", metav1.NamespaceDefault).
					UID("pod-uid").
					Queue(lqName).
					Image("", nil).
					Request(corev1.ResourceCPU, "1").
					ManagedByKueueLabel().
					NodeSelector(corev1.LabelArchStable, "arm64").
					KueueFinalizer().
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Label(constants.LocalQueueLabel, lqName).
					Label(constants.ClusterQueueLabel, cqName).
					Annotation(kueue.WorkloadAnnotation, "wl").
					Obj(),
			},
			wantMetricsCount:   uint64(1),
			wantMetricsSeconds: float64(2),
			wantErr:            nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			metrics.ClearClusterQueueMetrics(cqName)

			ctx, _ := utiltesting.ContextWithLog(t)

			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(utiltesting.MakeNamespace(metav1.NamespaceDefault)).
				WithObjects(utiltestingapi.MakeResourceFlavor(rfName).NodeLabel(corev1.LabelArchStable, "arm64").Obj()).
				WithLists(&corev1.PodList{Items: tc.pods}).
				WithLists(&kueue.WorkloadList{Items: tc.workloads}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})

			indexer := utiltesting.AsIndexer(clientBuilder)
			if err := SetupIndexes(ctx, indexer); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}

			kClient := clientBuilder.Build()
			clock := testingclock.NewFakeClock(now)

			reconciler, err := NewReconciler(ctx, kClient, indexer, &utiltesting.EventRecorder{}, jobframework.WithClock(clock))
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			_, err = reconciler.Reconcile(ctx, reconcileRequestForPod(&tc.pods[0]))
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
			}

			gotPods := &corev1.PodList{}
			if err := kClient.List(ctx, gotPods); err != nil {
				t.Fatalf("Could not get Pods after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantPods, gotPods.Items, podCmpOpts...); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}

			count, err := testutil.GetHistogramMetricCount(
				metrics.PodSchedulingGateRemovalSeconds.WithLabelValues(podconstants.SchedulingGateName, cqName, strconv.FormatBool(tc.isGroup), roletracker.RoleStandalone),
			)
			if err != nil {
				t.Fatalf("Error getting PodSchedulingGateRemovalSeconds metric count: %v", err)
			}
			if diff := cmp.Diff(tc.wantMetricsCount, count, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Invalid PodSchedulingGateRemovalSeconds count (-want,+got):\n%s", diff)
			}

			seconds, err := testutil.GetHistogramMetricValue(
				metrics.PodSchedulingGateRemovalSeconds.WithLabelValues(podconstants.SchedulingGateName, cqName, strconv.FormatBool(tc.isGroup), roletracker.RoleStandalone),
			)
			if err != nil {
				t.Fatalf("Error getting PodSchedulingGateRemovalSeconds metric seconds: %v", err)
			}
			if diff := cmp.Diff(tc.wantMetricsSeconds, seconds, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Invalid PodSchedulingGateRemovalSeconds seconds (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestReconciler_ErrorFinalizingPod(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	basePodWrapper := testingpod.MakePod("pod", "ns").
		UID("test-uid").
		Queue("user-queue").
		Request(corev1.ResourceCPU, "1").
		Image("", nil)

	baseWl := *utiltestingapi.MakeWorkload("unit-test", "ns").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now)

	wantPod := *basePodWrapper.
		Clone().
		ManagedByKueueLabel().
		StatusPhase(corev1.PodSucceeded).
		StatusMessage("Job finished successfully").
		Obj()

	// Workload should be finished after the second reconcile
	wantWl := baseWl.Clone().
		ControllerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
		AdmittedAt(true, now).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadFinished,
			Status:  metav1.ConditionTrue,
			Reason:  kueue.WorkloadFinishedReasonSucceeded,
			Message: "Job finished successfully",
		}).
		Obj()

	for _, useMergePatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("WorkloadRequestUseMergePatch enabled: %t", useMergePatch), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)

			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder()
			if err := SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}

			pod := *basePodWrapper.
				Clone().
				ManagedByKueueLabel().
				KueueFinalizer().
				StatusPhase(corev1.PodSucceeded).
				StatusMessage("Job finished successfully").
				Obj()

			wl := *baseWl.Clone().AdmittedAt(true, now).Obj()

			reqcount := 0
			errMock := fmt.Errorf("connection refused: %w", syscall.ECONNREFUSED)

			kcBuilder := clientBuilder.
				WithObjects(utiltesting.MakeNamespace("ns")).
				WithObjects(pod.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						_, isPod := obj.(*corev1.Pod)
						if isPod {
							defer func() { reqcount++ }()
							if reqcount == 0 {
								// return a connection refused error for the first update request.
								return errMock
							}
							if reqcount == 1 {
								// Exec a regular update operation for the second request
								return client.Patch(ctx, obj, patch, opts...)
							}
						}
						return client.Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})

			kClient := kcBuilder.Build()
			if err := ctrl.SetControllerReference(&pod, &wl, kClient.Scheme()); err != nil {
				t.Fatalf("Could not setup owner reference in Workloads: %v", err)
			}
			if err := kClient.Create(ctx, &wl); err != nil {
				t.Fatalf("Could not create workload: %v", err)
			}
			recorder := &utiltesting.EventRecorder{}

			reconciler, err := NewReconciler(ctx, kClient, nil, recorder, jobframework.WithClock(testingclock.NewFakeClock(now)))
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			podKey := client.ObjectKeyFromObject(&pod)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: podKey,
			})

			if diff := cmp.Diff(errMock, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Expected reconcile error (-want,+got):\n%s", diff)
			}

			// Reconcile for the second time
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: podKey,
			})
			if err != nil {
				t.Errorf("Got unexpected error while running reconcile:\n%v", err)
			}

			var gotPod corev1.Pod
			if err := kClient.Get(ctx, podKey, &gotPod); err != nil {
				t.Fatalf("Could not get Pod after second reconcile: %v", err)
			}

			// Validate that pod has no finalizer after the second reconcile
			if diff := cmp.Diff(wantPod, gotPod, podCmpOpts...); diff != "" {
				t.Errorf("Pod after second reconcile (-want,+got):\n%s", diff)
			}

			var gotWorkloads kueue.WorkloadList
			if err := kClient.List(ctx, &gotWorkloads); err != nil {
				t.Fatalf("Could not get Workloads after second reconcile: %v", err)
			}

			// The fake client with patch.Apply cannot reset the Admission field (patch.Merge can).
			// However, other important Status fields (e.g. Conditions) still reflect the change,
			// so we deliberately ignore the Admission field here.
			if features.Enabled(features.WorkloadRequestUseMergePatch) {
				defaultWorkloadCmpOpts = append(defaultWorkloadCmpOpts, cmpopts.IgnoreFields(kueue.WorkloadStatus{}, "Admission"))
			}

			if diff := cmp.Diff([]kueue.Workload{*wantWl}, gotWorkloads.Items, defaultWorkloadCmpOpts...); diff != "" {
				t.Errorf("Workloads after second reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestIsPodOwnerManagedByQueue(t *testing.T) {
	integrationManager := newTestIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job", "ray.io/raycluster"))
	testCases := map[string]struct {
		ownerReference metav1.OwnerReference
		wantRes        bool
	}{
		"batch/v1/Job": {
			ownerReference: metav1.OwnerReference{
				APIVersion: "batch/v1",
				Controller: new(true),
				Kind:       "Job",
			},
			wantRes: true,
		},
		"apps/v1/ReplicaSet": {
			ownerReference: metav1.OwnerReference{
				APIVersion: "apps/v1",
				Controller: new(true),
				Kind:       "ReplicaSet",
			},
			wantRes: false,
		},
		"ray.io/v1/RayCluster": {
			ownerReference: metav1.OwnerReference{
				APIVersion: "ray.io/v1",
				Controller: new(true),
				Kind:       "RayCluster",
			},
			wantRes: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			pod := testingpod.MakePod("pod", "ns").
				UID("test-uid").
				Request(corev1.ResourceCPU, "1").
				Image("", nil).
				Obj()

			pod.OwnerReferences = append(pod.OwnerReferences, tc.ownerReference)

			if managedByKueue := integrationManager.IsOwnerManagedByKueueForObject(pod); tc.wantRes != managedByKueue {
				t.Errorf("Unexpected 'IsOwnerManagedByKueueForObject' result\n want: %t\n got: %t)", tc.wantRes, managedByKueue)
			}
		})
	}
}

func TestGetWorkloadNameForPod(t *testing.T) {
	wantWlNameStart := "pod-unit-test-"
	wlName1 := GetWorkloadNameForPod("unit-test", "test-uid")
	if strings.Index(wlName1, wantWlNameStart) != 0 {
		t.Fatalf("Expecting %q to start with %q", wlName1, wantWlNameStart)
	}

	// The same name is generated for with the same input.
	wlName2 := GetWorkloadNameForPod("unit-test", "test-uid")
	if wlName2 != wlName1 {
		t.Fatalf("Expecting %q to be equal to %q", wlName2, wlName1)
	}

	// Different suffix is generated with different uid
	wlName3 := GetWorkloadNameForPod("unit-test", "test-uid2")
	if wlName3 == wlName1 {
		t.Fatalf("Expecting %q to be different then %q", wlName3, wlName1)
	}
	if strings.Index(wlName3, wantWlNameStart) != 0 {
		t.Fatalf("Expecting %q to start with %q", wlName3, wantWlNameStart)
	}
}

func TestFirstExceededResource(t *testing.T) {
	testCases := map[string]struct {
		pod          *corev1.Pod
		reserved     *corev1.Pod
		wantResource corev1.ResourceName
		want         bool
	}{
		"equal requests do not exceed": {
			pod:      testingpod.MakePod("p", "ns").Request(corev1.ResourceCPU, "1").Obj(),
			reserved: testingpod.MakePod("r", "ns").Request(corev1.ResourceCPU, "1").Obj(),
			want:     false,
		},
		"fewer requests do not exceed": {
			pod:      testingpod.MakePod("p", "ns").Request(corev1.ResourceCPU, "500m").Obj(),
			reserved: testingpod.MakePod("r", "ns").Request(corev1.ResourceCPU, "1").Obj(),
			want:     false,
		},
		"more of a reserved resource exceeds": {
			pod:          testingpod.MakePod("p", "ns").Request(corev1.ResourceCPU, "100").Obj(),
			reserved:     testingpod.MakePod("r", "ns").Request(corev1.ResourceCPU, "1").Obj(),
			wantResource: corev1.ResourceCPU,
			want:         true,
		},
		"requesting an unreserved resource exceeds": {
			pod:          testingpod.MakePod("p", "ns").Request(corev1.ResourceCPU, "1").Request(corev1.ResourceMemory, "1Gi").Obj(),
			reserved:     testingpod.MakePod("r", "ns").Request(corev1.ResourceCPU, "1").Obj(),
			wantResource: corev1.ResourceMemory,
			want:         true,
		},
		"empty pod and empty reserved do not exceed": {
			pod:      testingpod.MakePod("p", "ns").Obj(),
			reserved: testingpod.MakePod("r", "ns").Obj(),
			want:     false,
		},
		"empty reserved treats missing resources as zero": {
			pod:          testingpod.MakePod("p", "ns").Request(corev1.ResourceCPU, "1").Obj(),
			reserved:     testingpod.MakePod("r", "ns").Obj(),
			wantResource: corev1.ResourceCPU,
			want:         true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			reserved := resources.NewRequestsFromPodSpec(&tc.reserved.Spec)
			gotResource, got := firstExceededResource(tc.pod, reserved)
			if got != tc.want || gotResource != tc.wantResource {
				t.Errorf("firstExceededResource() = (%q, %v), want (%q, %v)", gotResource, got, tc.wantResource, tc.want)
			}
		})
	}
}

func TestReconciler_DeletePodAfterTransientErrorsOnUpdateOrDeleteOps(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	connRefusedErrMock := fmt.Errorf("connection refused: %w", syscall.ECONNREFUSED)
	ctx, _ := utiltesting.ContextWithLog(t)
	var triggerUpdateErr, triggerDeleteErr bool

	podUID := "dc85db45"

	basePodWrapper := testingpod.MakePod("pod", "ns").
		UID("test-uid").
		Queue("user-queue").
		Request(corev1.ResourceCPU, "1").
		Image("", nil)

	pods := []corev1.Pod{
		*basePodWrapper.
			Clone().
			ManagedByKueueLabel().
			KueueFinalizer().
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			CreationTimestamp(now).
			Obj(),
		*basePodWrapper.
			Clone().
			Name("pod2").
			ManagedByKueueLabel().
			KueueFinalizer().
			GroupNameLabel("test-group").
			CreationTimestamp(now.Add(time.Minute)).
			GroupTotalCount("2").
			Obj(),
		*basePodWrapper.
			Clone().
			Name("excessPod").
			ManagedByKueueLabel().
			KueueFinalizer().
			GroupNameLabel("test-group").
			CreationTimestamp(now.Add(time.Minute * 2)).
			GroupTotalCount("2").
			Obj(),
	}

	wl := *utiltestingapi.MakeWorkload("test-group", "ns").Group().
		PodSets(
			*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 2).
				Request(corev1.ResourceCPU, "1").
				Obj(),
		).
		Queue("user-queue").
		OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod", "test-uid").
		OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod2", "test-uid").
		OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "excessPod", "test-uid").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).Obj(), now).
		AdmittedAt(true, now).
		Obj()

	clientBuilder := utiltesting.NewClientBuilder()
	indexer := utiltesting.AsIndexer(clientBuilder)
	if err := SetupIndexes(ctx, indexer); err != nil {
		t.Fatalf("Could not setup indexes: %v", err)
	}

	for i := range pods {
		clientBuilder = clientBuilder.WithObjects(&pods[i])
	}

	kcBuilder := clientBuilder.
		WithObjects(utiltesting.MakeNamespace("ns")).
		WithStatusSubresource(&wl).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if triggerUpdateErr {
					return connRefusedErrMock
				}
				return client.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if triggerDeleteErr {
					return connRefusedErrMock
				}
				return client.Delete(ctx, obj, opts...)
			},
		})

	kClient := kcBuilder.Build()
	if err := kClient.Create(ctx, &wl); err != nil {
		t.Fatalf("Could not create workload: %v", err)
	}

	recorder := &utiltesting.EventRecorder{}
	reconciler, err := NewReconciler(ctx, kClient, indexer, recorder, jobframework.WithClock(testingclock.NewFakeClock(now)))
	if err != nil {
		t.Errorf("Error creating the reconciler: %v", err)
	}
	reconcileRequest := reconcileRequestForPod(&pods[0])

	// Reconcile for the first time. It'll try  to remove the finalizers but fail
	triggerUpdateErr = true
	_, err = reconciler.Reconcile(ctx, reconcileRequest)
	if diff := cmp.Diff(connRefusedErrMock, err, cmpopts.EquateErrors()); diff != "" {
		t.Errorf("Expected reconcile error (-want,+got):\n%s", diff)
	}

	// Reconcile for the second time to remove the finalizers. Then it should attempt to delete the pod but fail
	triggerUpdateErr = false
	triggerDeleteErr = true
	_, err = reconciler.Reconcile(ctx, reconcileRequest)
	if diff := cmp.Diff(connRefusedErrMock, err, cmpopts.EquateErrors()); diff != "" {
		t.Errorf("Expected reconcile error (-want,+got):\n%s", diff)
	}

	// Reconcile for the third time and delete the pod
	triggerDeleteErr = false
	_, err = reconciler.Reconcile(ctx, reconcileRequest)
	if err != nil {
		t.Errorf("Got unexpected error while running reconcile:\n%v", err)
	}

	// Verify that the pod has been indeed deleted
	var gotPod corev1.Pod
	podKey := client.ObjectKeyFromObject(&pods[2])
	err = kClient.Get(ctx, podKey, &gotPod)
	if err == nil {
		t.Fatalf("Expected pod %q to be deleted", podKey.String())
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("Got unexpected error %v when checking if pod %q was deleted", err, podKey.String())
	}
}

func TestReconciler_UngateGroupWithTerminatingExcessPodWithoutKueueFinalizer(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)

	podUID := "dc85db45"

	basePodWrapper := testingpod.MakePod("pod", "ns").
		Queue("user-queue").
		Request(corev1.ResourceCPU, "1").
		Image("", nil).
		ManagedByKueueLabel().
		GroupNameLabel("test-group").
		GroupTotalCount("1")

	// The old pod has no Kueue finalizer left and lingers on its node, so removing it as
	// excess neither patches nor deletes it.
	oldPod := *basePodWrapper.
		Clone().
		Name("old-pod").
		UID("old-pod-uid").
		Finalizer("example.com/hold").
		NodeName("test-node").
		DeletionTimestamp(now.Add(15 * time.Minute)).
		Obj()
	newPod := *basePodWrapper.
		Clone().
		Name("new-pod").
		UID("new-pod-uid").
		KueueFinalizer().
		KueueSchedulingGate().
		Obj()

	wl := *utiltestingapi.MakeWorkload("test-group", "ns").Group().
		PodSets(*utiltestingapi.MakePodSet(kueue.NewPodSetReference(podUID), 1).Request(corev1.ResourceCPU, "1").Obj()).
		Queue("user-queue").
		OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "new-pod", "new-pod-uid").
		Obj()

	clientBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
	})
	indexer := utiltesting.AsIndexer(clientBuilder)
	if err := SetupIndexes(ctx, indexer); err != nil {
		t.Fatalf("Could not setup indexes: %v", err)
	}
	kClient := clientBuilder.
		WithObjects(utiltesting.MakeNamespace("ns"), &oldPod, &newPod).
		WithObjects(utiltestingapi.MakeResourceFlavor("unit-test-flavor").NodeLabel(corev1.LabelArchStable, "arm64").Obj()).
		WithStatusSubresource(&kueue.Workload{}).
		Build()
	if err := kClient.Create(ctx, &wl); err != nil {
		t.Fatalf("Could not create workload: %v", err)
	}

	reconciler, err := NewReconciler(ctx, kClient, indexer, &utiltesting.EventRecorder{}, jobframework.WithClock(testingclock.NewFakeClock(now)))
	if err != nil {
		t.Fatalf("Error creating the reconciler: %v", err)
	}
	reconcileRequest := reconcileRequestForPod(&newPod)

	// The first reconcile, before admission, removes the old pod as excess.
	if _, err := reconciler.Reconcile(ctx, reconcileRequest); err != nil {
		t.Fatalf("Unexpected error in the first reconcile: %v", err)
	}

	var gotWl kueue.Workload
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(&wl), &gotWl); err != nil {
		t.Fatalf("Could not get workload: %v", err)
	}
	gotWl.Status = utiltestingapi.MakeWorkload("test-group", "ns").
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(podUID)).
					Assignment(corev1.ResourceCPU, "unit-test-flavor", "1").
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj().Status
	if err := kClient.Status().Update(ctx, &gotWl); err != nil {
		t.Fatalf("Could not admit workload: %v", err)
	}

	// The second reconcile must not wait for an event about the old pod, which never comes.
	if _, err := reconciler.Reconcile(ctx, reconcileRequest); err != nil {
		t.Fatalf("Unexpected error in the second reconcile: %v", err)
	}

	var gotPod corev1.Pod
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(&newPod), &gotPod); err != nil {
		t.Fatalf("Could not get pod: %v", err)
	}
	if isGated(&gotPod) {
		t.Errorf("Pod %q is still gated after the workload was admitted", gotPod.Name)
	}
}

func TestReconciler_ExcessPodDeletedWhileClusterQueueIsDeleted(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)

	basePodWrapper := testingpod.MakePod("pod", "ns").
		Queue("user-queue").
		Request(corev1.ResourceCPU, "1").
		Image("", nil).
		ManagedByKueueLabel().
		KueueFinalizer().
		KueueSchedulingGate().
		GroupNameLabel("test-group").
		GroupTotalCount("1")
	pod := *basePodWrapper.
		Clone().
		UID("pod-uid").
		CreationTimestamp(now).
		Obj()
	excessPod := *basePodWrapper.
		Clone().
		Name("excess-pod").
		UID("excess-pod-uid").
		CreationTimestamp(now.Add(time.Minute)).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()

	var cqCache *schdcache.Cache
	clientBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		// The ClusterQueue is deleted while the excess pod is being deleted, in the
		// order of the ClusterQueue delete handler: the cache first, then the metrics.
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			cqCache.DeleteClusterQueue(cq)
			metrics.ClearDeletedClusterQueueMetrics(kueue.ClusterQueueReference(cq.Name))
			return c.Delete(ctx, obj, opts...)
		},
	})
	indexer := utiltesting.AsIndexer(clientBuilder)
	if err := SetupIndexes(ctx, indexer); err != nil {
		t.Fatalf("Could not setup indexes: %v", err)
	}
	kClient := clientBuilder.
		WithObjects(utiltesting.MakeNamespace("ns"), &pod, &excessPod).
		WithStatusSubresource(&kueue.Workload{}).
		Build()

	cqCache = schdcache.New(kClient)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
	}
	if err := cqCache.AddLocalQueue(utiltestingapi.MakeLocalQueue("user-queue", "ns").ClusterQueue(cq.Name).Obj()); err != nil {
		t.Fatalf("Inserting queue in cache: %v", err)
	}

	reconciler, err := NewReconciler(ctx, kClient, indexer, &utiltesting.EventRecorder{}, jobframework.WithClock(testingclock.NewFakeClock(now)), jobframework.WithCache(cqCache))
	if err != nil {
		t.Fatalf("Error creating the reconciler: %v", err)
	}

	metrics.ExcessPodsDeletedTotal.Reset()
	if _, err := reconciler.Reconcile(ctx, reconcileRequestForPod(&pod)); err != nil {
		t.Fatalf("Unexpected error in reconcile: %v", err)
	}

	wantExcessPodsDeleted := []testingmetrics.MetricDataPoint{{
		Labels: map[string]string{"cluster_queue": "", "replica_role": roletracker.RoleStandalone},
		Value:  1,
	}}
	gotExcessPodsDeleted := testingmetrics.CollectFilteredGaugeVec(metrics.ExcessPodsDeletedTotal, nil)
	if diff := cmp.Diff(wantExcessPodsDeleted, gotExcessPodsDeleted); diff != "" {
		t.Errorf("Unexpected kueue_excess_pods_deleted_total (-want,+got):\n%s", diff)
	}
}

func TestPod_IsActive(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	type fields struct {
		pod  corev1.Pod
		list corev1.PodList
	}
	tests := map[string]struct {
		fields                 fields
		enableFastQuotaRelease bool
		want                   bool
	}{
		"RegularPod": {
			want: false,
		},
		"PodGroup_NotActive": {
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "deleted-with-expired-grace",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(-time.Minute))),
							DeletionGracePeriodSeconds: new(int64(30)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
						{
							Name:   "succeeded",
							Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
						},
						{
							Name:   "failed",
							Status: corev1.PodStatus{Phase: corev1.PodFailed},
						},
					},
				},
			},
		},
		"PodGroup_GatedRunning_NotActive": {
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name: "gated-running",
							Spec: corev1.PodSpec{
								SchedulingGates: []corev1.PodSchedulingGate{
									{Name: podconstants.SchedulingGateName},
								},
							},
							Status: corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: false,
		},
		"PodGroup_Active": {
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "deleted-with-expired-grace",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(-time.Minute))),
							DeletionGracePeriodSeconds: new(int64(30)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
						{
							Name:   "succeeded",
							Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
						},
						{
							Name:   "failed",
							Status: corev1.PodStatus{Phase: corev1.PodFailed},
						},
						{
							Name:                       "deleted-within-grace",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(30 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: true,
		},
		"FastQuotaRelease_PodWithDeletionTimestamp_Inactive": {
			enableFastQuotaRelease: true,
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "terminating-within-grace",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(30 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: false,
		},
		"FastQuotaRelease_Disabled_PodWithDeletionTimestampWithinGrace_Active": {
			enableFastQuotaRelease: false,
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "terminating-within-grace",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(30 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: true,
		},
		"FastQuotaRelease_Disabled_PodPastDeletionTimestamp_Inactive": {
			enableFastQuotaRelease: false,
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "terminating-past-deadline",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(-10 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: false,
		},
		"FastQuotaRelease_Disabled_PodAtDeletionTimestamp_Active": {
			enableFastQuotaRelease: false,
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "terminating-at-deadline",
							DeletionTimestamp:          new(metav1.NewTime(now)),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: true,
		},
		"FastQuotaRelease_MixedGroup_SomeTerminating_SomeRunning": {
			enableFastQuotaRelease: true,
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "terminating-pod",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(-10 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
						{
							Name:   "running-pod",
							Status: corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: true,
		},
		"FastQuotaRelease_AllTerminating": {
			enableFastQuotaRelease: true,
			fields: fields{
				list: corev1.PodList{
					Items: []corev1.Pod{
						{
							Name:                       "terminating-pod-1",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(-10 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(90)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
						{
							Name:                       "terminating-pod-2",
							DeletionTimestamp:          new(metav1.NewTime(now.Add(-5 * time.Second))),
							DeletionGracePeriodSeconds: new(int64(300)),
							Status:                     corev1.PodStatus{Phase: corev1.PodRunning},
						},
					},
				},
			},
			want: false,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.FastQuotaReleaseInPodIntegration, tt.enableFastQuotaRelease)
			p := &Pod{
				pod:   tt.fields.pod,
				list:  tt.fields.list,
				clock: testingclock.NewFakeClock(now),
			}
			if got := p.IsActive(); got != tt.want {
				t.Errorf("IsActive() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestIsPodRunnableOrSucceeded covers https://github.com/kubernetes-sigs/kueue/issues/13830:
// a pod that already ran (so it kept its NodeName) and terminated cleanly while being deleted
// must not be misclassified as still active just because NodeName is non-empty.
func TestIsPodRunnableOrSucceeded(t *testing.T) {
	now := time.Now()

	tests := map[string]struct {
		pod  corev1.Pod
		want bool
	}{
		"running, not being deleted": {
			pod: corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			want: true,
		},
		"succeeded, not being deleted": {
			pod: corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			want: true,
		},
		"failed, not being deleted": {
			pod: corev1.Pod{
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			},
			want: false,
		},
		"deleting, never scheduled (no NodeName)": {
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.NewTime(now))},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			},
			want: false,
		},
		"deleting, still running with a NodeName": {
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.NewTime(now))},
				Spec:       corev1.PodSpec{NodeName: "node-1"},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			},
			want: true,
		},
		"deleting, terminated Succeeded but kept its NodeName, non-serving group": {
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.NewTime(now))},
				Spec:       corev1.PodSpec{NodeName: "node-1"},
				Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			// Batch groups keep a terminated-but-deleting pod counted as active so the
			// group can still be declared finished once every pod has concluded.
			want: true,
		},
		"deleting, terminated Succeeded but kept its NodeName, serving group": {
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: new(metav1.NewTime(now)),
					Annotations: map[string]string{
						podconstants.GroupServingAnnotationKey: podconstants.GroupServingAnnotationValue,
					},
				},
				Spec:   corev1.PodSpec{NodeName: "node-1"},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			want: false,
		},
		"deleting, terminated Failed with a NodeName": {
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.NewTime(now))},
				Spec:       corev1.PodSpec{NodeName: "node-1"},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed},
			},
			want: false,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := IsPodRunnableOrSucceeded(&tc.pod); got != tc.want {
				t.Errorf("IsPodRunnableOrSucceeded() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSortActivePods pins down the ordering behavior of sortActivePods, in particular
// the finalizer and gated-state tiebreakers that are implemented with cmputil.CompareBool.
func TestSortActivePods(t *testing.T) {
	now := time.Now()

	tests := map[string]struct {
		pods     []corev1.Pod
		wantPods []string
	}{
		"finalizer state takes priority over creation timestamp": {
			pods: []corev1.Pod{
				*testingpod.MakePod("no-finalizer-newer", "ns").
					CreationTimestamp(now).
					Obj(),
				*testingpod.MakePod("has-finalizer-older", "ns").
					KueueFinalizer().
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantPods: []string{"has-finalizer-older", "no-finalizer-newer"},
		},
		"non-gated pods sort before gated pods with the same finalizer state": {
			pods: []corev1.Pod{
				*testingpod.MakePod("gated", "ns").
					KueueSchedulingGate().
					Obj(),
				*testingpod.MakePod("not-gated", "ns").
					Obj(),
			},
			wantPods: []string{"not-gated", "gated"},
		},
		"older creation timestamp sorts first when finalizer and gate state match": {
			pods: []corev1.Pod{
				*testingpod.MakePod("newer", "ns").
					CreationTimestamp(now).
					Obj(),
				*testingpod.MakePod("older", "ns").
					CreationTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantPods: []string{"older", "newer"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sortActivePods(tc.pods)
			gotPods := make([]string, len(tc.pods))
			for i, p := range tc.pods {
				gotPods[i] = p.Name
			}
			if diff := cmp.Diff(tc.wantPods, gotPods); diff != "" {
				t.Errorf("sortActivePods() ordering mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestSortInactivePods pins down the ordering behavior of sortInactivePods, in particular
// the finalizer tiebreaker that is implemented with cmputil.CompareBool.
func TestSortInactivePods(t *testing.T) {
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)

	tests := map[string]struct {
		pods     []corev1.Pod
		wantPods []string
	}{
		"finalizer state takes priority over last-active time": {
			pods: []corev1.Pod{
				*testingpod.MakePod("no-finalizer-active-later", "ns").
					DeletionTimestamp(now.Add(-time.Minute)).
					Obj(),
				*testingpod.MakePod("has-finalizer-active-earlier", "ns").
					KueueFinalizer().
					DeletionTimestamp(now.Add(-time.Hour)).
					Obj(),
			},
			wantPods: []string{"has-finalizer-active-earlier", "no-finalizer-active-later"},
		},
		"more recently active pods sort first when finalizer state matches": {
			pods: []corev1.Pod{
				*testingpod.MakePod("active-earlier", "ns").
					DeletionTimestamp(now.Add(-time.Hour)).
					Obj(),
				*testingpod.MakePod("active-later", "ns").
					DeletionTimestamp(now.Add(-time.Minute)).
					Obj(),
			},
			wantPods: []string{"active-later", "active-earlier"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sortInactivePods(fakeClock, tc.pods)
			gotPods := make([]string, len(tc.pods))
			for i, p := range tc.pods {
				gotPods[i] = p.Name
			}
			if diff := cmp.Diff(tc.wantPods, gotPods); diff != "" {
				t.Errorf("sortInactivePods() ordering mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStop(t *testing.T) {
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)

	testCases := map[string]struct {
		pod               *corev1.Pod
		stopReason        jobframework.StopReason
		eventMsg          string
		deleteBeforePatch bool
		wantPatched       bool
		wantDeleted       bool
		wantStopped       []client.Object
		wantErr           error
	}{
		"the pod isn’t being deleted": {
			pod: testingpod.MakePod("pod", metav1.NamespaceDefault).
				ResourceVersion("1").
				Obj(),
			stopReason:        jobframework.StopReasonWorkloadEvicted,
			eventMsg:          "Test message",
			deleteBeforePatch: false,
			wantPatched:       true,
			wantDeleted:       true,
			wantStopped: []client.Object{
				testingpod.MakePod("pod", metav1.NamespaceDefault).
					ResourceVersion("1").
					Obj(),
			},
			wantErr: nil,
		},
		"the pod has already been deleted": {
			pod: testingpod.MakePod("pod", metav1.NamespaceDefault).
				ResourceVersion("1").
				Obj(),
			stopReason:        jobframework.StopReasonWorkloadEvicted,
			eventMsg:          "Test message",
			deleteBeforePatch: true,
			wantPatched:       true,
			wantDeleted:       false,
			wantStopped: []client.Object{
				testingpod.MakePod("pod", metav1.NamespaceDefault).
					ResourceVersion("1").
					Obj(),
			},
			wantErr: nil,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			var patched, deleted bool

			kcBuilder := utiltesting.NewClientBuilder().
				WithObjects(tc.pod).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if tc.deleteBeforePatch {
							obj, _, err := utiltesting.ConvertApplyConfigToObject(applyConf)
							if err != nil {
								t.Fatalf("Could not convert ApplyConfiguration to client.Object: %v", err)
							}
							if err := c.Delete(ctx, obj); err != nil {
								t.Fatalf("Could not delete pod: %v", err)
							}
						}
						patched = true
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleted = true
						return c.Delete(ctx, obj, opts...)
					},
				})
			kClient := kcBuilder.Build()

			p := Pod{
				pod:   *tc.pod,
				clock: fakeClock,
			}

			stopped, err := p.Stop(ctx, kClient, nil, tc.stopReason, tc.eventMsg)

			if diff := cmp.Diff(tc.wantPatched, patched); diff != "" {
				t.Errorf("patched mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantDeleted, deleted); diff != "" {
				t.Errorf("deleted mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantStopped, stopped); diff != "" {
				t.Errorf("stopped mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("error mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
func TestReorderPodSets(t *testing.T) {
	tests := map[string]struct {
		podSets   []kueue.PodSet
		reference []kueue.PodSetReference
		want      []kueue.PodSet
	}{
		"reorders to match workload": {
			podSets: []kueue.PodSet{
				{Name: "worker"},
				{Name: "leader"},
			},
			reference: []kueue.PodSetReference{
				"leader",
				"worker",
			},
			want: []kueue.PodSet{
				{Name: "leader"},
				{Name: "worker"},
			},
		},
		"keeps unmatched podsets": {
			podSets: []kueue.PodSet{
				{Name: "worker"},
				{Name: "extra"},
				{Name: "leader"},
			},
			reference: []kueue.PodSetReference{
				"leader",
				"worker",
			},
			want: []kueue.PodSet{
				{Name: "leader"},
				{Name: "worker"},
				{Name: "extra"},
			},
		},
		"keeps podset order when already matching": {
			podSets: []kueue.PodSet{
				{Name: "leader"},
				{Name: "worker"},
			},
			reference: []kueue.PodSetReference{
				"leader",
				"worker",
			},
			want: []kueue.PodSet{
				{Name: "leader"},
				{Name: "worker"},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := reorderPodSets(tc.podSets, tc.reference)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("reorderPodSets() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
