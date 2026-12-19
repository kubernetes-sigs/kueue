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

package workloadslicing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestEnabled(t *testing.T) {
	tests := map[string]struct {
		object metav1.Object
		want   bool
	}{
		"NilObject": {},
		"NilAnnotation": {
			object: &batchv1.Job{},
		},
		"EmptyAnnotation": {
			object: &batchv1.Job{
				Annotations: map[string]string{},
			},
		},
		"Enabled": {
			object: &batchv1.Job{
				Annotations: map[string]string{
					EnabledAnnotationKey: EnabledAnnotationValue,
				},
			},
			want: true,
		},
		"NotEnabled": {
			object: &batchv1.Job{
				Annotations: map[string]string{
					EnabledAnnotationKey: "True", // <-- value is case sensitive.
				},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Always false when feature is disabled.
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, false)
			if got := Enabled(tt.object); got {
				t.Error("Enabled() = true, want false when feature is not enabled")
			}
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
			if got := Enabled(tt.object); got != tt.want {
				t.Errorf("Enabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestListPodsForWorkloadSlice(t *testing.T) {
	errListPods := errors.New("list pods failed")
	basePod := testingpod.MakePod("", "ns")
	// Match the omitted fields after the fake client's JSON round trip.
	basePod.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	basePod.Spec.SchedulingGates = nil
	originPod := basePod.Clone().Name("origin-pod").
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Annotation(kueue.WorkloadAnnotation, "origin").
		Label("role", "worker").NodeName("node-a").Obj()
	replacementPod := basePod.Clone().Name("replacement-pod").
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Annotation(kueue.WorkloadAnnotation, "replacement").
		Label("role", "worker").NodeName("node-a").Obj()
	succeededPod := basePod.Clone().Name("succeeded-pod").
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Label("role", "worker").NodeName("node-b").StatusPhase(corev1.PodSucceeded).Obj()
	failedPod := basePod.Clone().Name("failed-pod").
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Label("role", "launcher").NodeName("node-a").StatusPhase(corev1.PodFailed).Obj()
	regularPod := basePod.Clone().Name("regular-pod").
		Annotation(kueue.WorkloadAnnotation, "regular").
		Label("role", "worker").NodeName("node-a").Obj()
	pods := []client.Object{
		originPod,
		replacementPod,
		succeededPod,
		failedPod,
		regularPod,
		basePod.Clone().Name("other-namespace").Namespace("other").
			Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
			Label("role", "worker").NodeName("node-a").Obj(),
		basePod.Clone().Name("other-slice-pod").
			Annotation(kueue.WorkloadAnnotation, "origin").
			Annotation(kueue.WorkloadSliceNameAnnotation, "other").
			Label("role", "worker").NodeName("node-a").Obj(),
		basePod.Clone().Name("unrelated-pod").
			Label("role", "worker").NodeName("node-a").Obj(),
	}
	testCases := map[string]struct {
		sliceName   string
		listOptions []client.ListOption
		wantPods    []*corev1.Pod
		wantErr     error
	}{
		"all pods in the slice chain, including terminal pods": {
			sliceName: "origin",
			wantPods:  []*corev1.Pod{originPod, replacementPod, succeededPod, failedPod},
		},
		"additional label selector": {
			sliceName:   "origin",
			listOptions: []client.ListOption{client.MatchingLabels{"role": "worker"}},
			wantPods:    []*corev1.Pod{originPod, replacementPod, succeededPod},
		},
		"matching fields": {
			sliceName:   "origin",
			listOptions: []client.ListOption{client.MatchingFields{tasindexer.PodNodeNameKey: "node-a"}},
			wantPods:    []*corev1.Pod{originPod, replacementPod, failedPod},
		},
		"field and label selectors": {
			sliceName: "origin",
			listOptions: []client.ListOption{
				client.MatchingFields{tasindexer.PodNodeNameKey: "node-a"},
				client.MatchingLabels{"role": "worker"},
			},
			wantPods: []*corev1.Pod{originPod, replacementPod},
		},
		"matching fields selector": {
			sliceName: "origin",
			listOptions: []client.ListOption{client.MatchingFieldsSelector{
				Selector: fields.OneTermEqualSelector(tasindexer.PodNodeNameKey, "node-a"),
			}},
			wantPods: []*corev1.Pod{originPod, replacementPod, failedPod},
		},
		"list options with field and label selectors": {
			sliceName: "origin",
			listOptions: []client.ListOption{&client.ListOptions{
				FieldSelector: fields.OneTermEqualSelector(tasindexer.PodNodeNameKey, "node-a"),
				LabelSelector: labels.SelectorFromSet(labels.Set{"role": "worker"}),
			}},
			wantPods: []*corev1.Pod{originPod, replacementPod},
		},
		"empty field selector": {
			sliceName:   "origin",
			listOptions: []client.ListOption{client.MatchingFields{}},
			wantPods:    []*corev1.Pod{originPod, replacementPod, succeededPod, failedPod},
		},
		"no pods match the node": {
			sliceName:   "origin",
			listOptions: []client.ListOption{client.MatchingFields{tasindexer.PodNodeNameKey: "unknown-node"}},
			wantPods:    []*corev1.Pod{},
		},
		"conflicting slice selector": {
			sliceName:   "origin",
			listOptions: []client.ListOption{client.MatchingFields{indexer.WorkloadSliceNameKey: "regular"}},
			wantPods:    []*corev1.Pod{},
		},
		"regular workload uses the workload annotation": {
			sliceName: "regular",
			wantPods:  []*corev1.Pod{regularPod},
		},
		"no matching pods": {
			sliceName: "missing",
			wantPods:  []*corev1.Pod{},
		},
		"list failure is returned": {
			sliceName: "origin",
			wantErr:   errListPods,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().
				WithObjects(pods...).
				WithIndex(&corev1.Pod{}, indexer.WorkloadSliceNameKey, indexer.IndexPodWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
						if _, ok := objs.(*corev1.PodList); ok && errors.Is(tc.wantErr, errListPods) {
							return errListPods
						}
						return c.List(ctx, objs, opts...)
					},
				})
			if err := tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(builder)); err != nil {
				t.Fatalf("Failed to set up indexes: %v", err)
			}
			gotPods, err := ListPodsForWorkloadSlice(ctx, builder.Build(), "ns", tc.sliceName, tc.listOptions...)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantPods, gotPods,
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
				cmpopts.SortSlices(func(a, b *corev1.Pod) bool { return a.Name < b.Name }),
			); diff != "" {
				t.Errorf("Unexpected pods (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFindActiveWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	errGetWorkload := errors.New("get workload failed")
	errListWorkload := errors.New("list workloads failed")
	origin := utiltestingapi.MakeWorkload("origin", "ns").
		Request(corev1.ResourceCPU, "1").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Creation(now.Add(-time.Minute)).
		SimpleReserveQuota("cq", "flavor", now).
		AdmittedAt(true, now)
	replacement := utiltestingapi.MakeWorkload("replacement", "ns").
		Request(corev1.ResourceCPU, "1").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Creation(now).
		SimpleReserveQuota("cq", "flavor", now).
		AdmittedAt(true, now)
	variant := utiltestingapi.MakeWorkload("variant", "ns").
		Request(corev1.ResourceCPU, "1").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		OwnerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "replacement", "parent").
		Creation(now.Add(time.Second)).
		SimpleReserveQuota("cq", "flavor", now).
		AdmittedAt(true, now)

	testCases := map[string]struct {
		featureGates    map[featuregate.Feature]bool
		excludeVariants bool
		requestName     string
		workloads       []*kueue.Workload
		wantWorkload    *kueue.Workload
		wantError       error
	}{
		"ordinary workload does not require the slice index": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("origin", "ns").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantWorkload: utiltestingapi.MakeWorkload("origin", "ns").
				Request(corev1.ResourceCPU, "1").
				Obj(),
		},
		"ordinary workload is not redirected with elastic jobs enabled": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("origin", "ns").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				replacement.Obj(),
			},
			wantWorkload: utiltestingapi.MakeWorkload("origin", "ns").
				Request(corev1.ResourceCPU, "1").
				Obj(),
		},
		"disabled elastic jobs retain the requested slice": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Obj()},
			wantWorkload: origin.Obj(),
		},
		"missing workload without elastic jobs does not require the slice index": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"missing workload without a replacement": {},
		"get error is returned": {
			wantError: errGetWorkload,
		},
		"list error after a missing origin is returned": {
			wantError: errListWorkload,
		},
		"list error after an existing origin is returned": {
			workloads: []*kueue.Workload{origin.Obj()},
			wantError: errListWorkload,
		},
		"latest admitted slice replaces an admitted origin": {
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Obj()},
			wantWorkload: replacement.Obj(),
		},
		"finished origin resolves to the replacement": {
			workloads:    []*kueue.Workload{origin.Clone().FinishedAt(now).Obj(), replacement.Obj()},
			wantWorkload: replacement.Obj(),
		},
		"deleted origin resolves to the replacement": {
			workloads:    []*kueue.Workload{replacement.Obj()},
			wantWorkload: replacement.Obj(),
		},
		"request for a replacement uses the chain annotation": {
			requestName:  "replacement",
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Obj()},
			wantWorkload: replacement.Obj(),
		},
		"non-admitted workload is retained for condition reset": {
			workloads:    []*kueue.Workload{origin.Clone().AdmittedAt(false, now).Obj()},
			wantWorkload: origin.Clone().AdmittedAt(false, now).Obj(),
		},
		"finished workload is retained when there is no active slice": {
			workloads:    []*kueue.Workload{origin.Clone().FinishedAt(now).Obj()},
			wantWorkload: origin.Clone().FinishedAt(now).Obj(),
		},
		"evicted replacement is ignored even before quota release": {
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Clone().EvictedAt(now).Obj()},
			wantWorkload: origin.Obj(),
		},
		"finished replacement is ignored": {
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Clone().FinishedAt(now).Obj()},
			wantWorkload: origin.Obj(),
		},
		"quota reserved but not admitted replacement is ignored": {
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Clone().AdmittedAt(false, now).Obj()},
			wantWorkload: origin.Obj(),
		},
		"replacement in another namespace is ignored": {
			workloads: []*kueue.Workload{
				origin.Obj(),
				utiltestingapi.MakeWorkload("replacement", "other").
					Request(corev1.ResourceCPU, "1").
					Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
					SimpleReserveQuota("cq", "flavor", now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantWorkload: origin.Obj(),
		},
		"tracker excludes variants": {
			featureGates: map[featuregate.Feature]bool{
				features.ConcurrentAdmission: true,
			},
			workloads:       []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			excludeVariants: true,
			wantWorkload:    replacement.Obj(),
		},
		"ungaters retain variant selection": {
			featureGates: map[featuregate.Feature]bool{
				features.ConcurrentAdmission: true,
			},
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			wantWorkload: variant.Obj(),
		},
		"concurrent admission disabled retains variant selection": {
			featureGates: map[featuregate.Feature]bool{
				features.ConcurrentAdmission: false,
			},
			workloads:       []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			excludeVariants: true,
			wantWorkload:    variant.Obj(),
		},
		"same creation timestamp is ordered by UID": {
			workloads:    []*kueue.Workload{origin.Clone().Creation(now).UID("z").Obj(), replacement.Clone().UID("a").Obj()},
			wantWorkload: origin.Clone().Creation(now).UID("z").Obj(),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kueue.Workload); ok && errors.Is(tc.wantError, errGetWorkload) {
						return errGetWorkload
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
					if _, ok := objs.(*kueue.WorkloadList); ok && errors.Is(tc.wantError, errListWorkload) {
						return errListWorkload
					}
					return c.List(ctx, objs, opts...)
				},
			})
			if features.Enabled(features.ElasticJobsViaWorkloadSlices) {
				builder.WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName)
			}
			for _, wl := range tc.workloads {
				builder.WithObjects(wl)
			}
			key := types.NamespacedName{Namespace: "ns", Name: "origin"}
			if tc.requestName != "" {
				key.Name = tc.requestName
			}
			got, err := FindActiveWorkload(ctx, builder.Build(), key, tc.excludeVariants)
			if diff := cmp.Diff(tc.wantError, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantWorkload, got, cmpopts.IgnoreFields(kueue.Workload{}, "TypeMeta", "ObjectMeta.ResourceVersion")); diff != "" {
				t.Errorf("Unexpected Workload (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestFindLatestAdmittedWorkload(t *testing.T) {
	fakeClock := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
	errListWorkloads := errors.New("list workloads failed")

	origin := utiltestingapi.MakeWorkload("origin", "ns").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Creation(fakeClock.Now().Add(-time.Minute)).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), fakeClock.Now().Add(-time.Minute)).
		AdmittedAt(true, fakeClock.Now().Add(-time.Minute))
	replacement := utiltestingapi.MakeWorkload("replacement", "ns").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Creation(fakeClock.Now()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), fakeClock.Now()).
		AdmittedAt(true, fakeClock.Now())
	variant := utiltestingapi.MakeWorkload("variant", "ns").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
		Creation(fakeClock.Now().Add(time.Second)).
		OwnerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "replacement", "parent-uid").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), fakeClock.Now()).
		AdmittedAt(true, fakeClock.Now())

	testCases := map[string]struct {
		featureGates    map[featuregate.Feature]bool
		excludeVariants bool
		workload        *kueue.Workload
		workloads       []*kueue.Workload
		wantName        string
		wantErr         error
	}{
		"nil workload": {},
		"origin without the elastic annotation retains the slice lookup": {
			workload:  utiltestingapi.MakeWorkload("origin", "ns").Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Obj()},
			wantName:  "replacement",
		},
		"elastic feature gate disabled retains the slice lookup": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			workload:     origin.Obj(),
			workloads:    []*kueue.Workload{origin.Obj(), replacement.Obj()},
			wantName:     "replacement",
		},
		"no admitted slice": {
			workload: origin.Obj(),
		},
		"list failure is returned": {
			workload: origin.Obj(),
			wantErr:  errListWorkloads,
		},
		"finished origin resolves to the replacement": {
			workload: origin.Clone().
				FinishedAt(fakeClock.Now()).
				Obj(),
			workloads: []*kueue.Workload{origin.Clone().
				FinishedAt(fakeClock.Now()).
				Obj(), replacement.Obj()},
			wantName: "replacement",
		},
		"latest admitted replacement is selected": {
			workload:  origin.Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Obj()},
			wantName:  "replacement",
		},
		"newer admitted variant does not hide the replacement slice": {
			excludeVariants: true,
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
				features.ConcurrentAdmission:                true,
			},
			workload: origin.Obj(),
			workloads: []*kueue.Workload{
				origin.Clone().
					FinishedAt(fakeClock.Now()).
					Obj(),
				replacement.Obj(),
				variant.Obj(),
			},
			wantName: "replacement",
		},
		"scheduling feature gate disabled preserves variant selection": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
				features.ConcurrentAdmission:                true,
			},
			workload:  origin.Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			wantName:  "variant",
		},
		"ungater lookup preserves variant selection with the scheduling gate enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
				features.ConcurrentAdmission:                true,
			},
			workload:  origin.Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			wantName:  "variant",
		},
		"concurrent admission disabled preserves variant selection": {
			excludeVariants: true,
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
				features.ConcurrentAdmission:                false,
			},
			workload:  origin.Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			wantName:  "variant",
		},
		"elastic feature gate disabled still excludes variants": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: false,
				features.ConcurrentAdmission:          true,
			},
			excludeVariants: true,
			workload:        origin.Obj(),
			workloads:       []*kueue.Workload{origin.Obj(), replacement.Obj(), variant.Obj()},
			wantName:        "replacement",
		},
		"evicted replacement is ignored": {
			workload: replacement.Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Clone().
				EvictedAt(fakeClock.Now()).
				Obj()},
			wantName: "origin",
		},
		"finished replacement is ignored": {
			workload: replacement.Obj(),
			workloads: []*kueue.Workload{origin.Obj(), replacement.Clone().
				FinishedAt(fakeClock.Now()).
				Obj()},
			wantName: "origin",
		},
		"replacement in another namespace is ignored": {
			workload: origin.Obj(),
			workloads: []*kueue.Workload{origin.Obj(),
				utiltestingapi.MakeWorkload("replacement", "other").
					Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), fakeClock.Now()).
					AdmittedAt(true, fakeClock.Now()).
					Obj()},
			wantName: "origin",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
						if _, ok := objs.(*kueue.WorkloadList); ok && errors.Is(tc.wantErr, errListWorkloads) {
							return errListWorkloads
						}
						return c.List(ctx, objs, opts...)
					},
				})
			for _, wl := range tc.workloads {
				builder = builder.WithObjects(wl)
			}
			got, err := FindLatestAdmittedWorkload(ctx, builder.Build(), tc.workload, tc.excludeVariants)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			var gotName string
			if got != nil {
				gotName = got.Name
			}
			if diff := cmp.Diff(tc.wantName, gotName); diff != "" {
				t.Errorf("Unexpected workload name (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPreviousAdmittedPodSetCounts(t *testing.T) {
	now := time.Now()
	errListWorkloads := errors.New("list workloads failed")
	wl := utiltestingapi.MakeWorkload("", "ns").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "chain")
	admitted := wl.Clone().Name("admitted").
		PodSets(*utiltestingapi.MakePodSet("workers", 4).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: "workers", Count: new(int32(2))},
		).Obj(), now).
		AdmittedAt(true, now).
		FinishedAt(now).
		Obj()
	reclaimed := wl.Clone().Name("reclaimed").
		PodSets(*utiltestingapi.MakePodSet("workers", 3).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: "workers", Count: new(int32(3))},
		).Obj(), now).
		AdmittedAt(true, now).
		ReclaimablePods(kueue.ReclaimablePod{Name: "workers", Count: 1}).
		FinishedAt(now).
		Obj()
	shrunk := wl.Clone().Name("shrunk").
		// Admitted for 4, then scaled down in place to 2: the assignment still
		// says 4 but the effective count is the current spec.
		PodSets(*utiltestingapi.MakePodSet("workers", 2).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: "workers", Count: new(int32(4))},
		).Obj(), now).
		AdmittedAt(true, now).
		Obj()
	pending := wl.Clone().Name("pending").
		PodSets(*utiltestingapi.MakePodSet("workers", 3).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: "workers", Count: new(int32(3))},
		).Obj(), now).
		Obj()
	current := wl.Clone().Name("current").
		PodSets(*utiltestingapi.MakePodSet("workers", 5).Obj()).
		Obj()

	cases := map[string]struct {
		existing   []client.Object
		current    *kueue.Workload
		wantCounts workload.PodSetsCounts
		wantError  error
	}{
		"latest admitted finished slice is the baseline; pending intermediate is ignored": {
			existing:   []client.Object{admitted, pending},
			current:    current,
			wantCounts: workload.PodSetsCounts{"workers": 2},
		},
		"reclaimed pods reduce the baseline": {
			existing:   []client.Object{reclaimed},
			current:    current,
			wantCounts: workload.PodSetsCounts{"workers": 2},
		},
		"in-place scale-down uses the current spec, not the stale assignment": {
			existing:   []client.Object{shrunk},
			current:    current,
			wantCounts: workload.PodSetsCounts{"workers": 2},
		},
		"the workload itself is not its own baseline": {
			existing: []client.Object{admitted},
			current:  admitted,
		},
		"no admitted predecessor": {
			existing: []client.Object{pending},
			current:  current,
		},
		"listing workloads fails": {
			existing:  []client.Object{admitted},
			current:   current,
			wantError: errListWorkloads,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			c := utiltesting.NewClientBuilder().
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
						if _, ok := objs.(*kueue.WorkloadList); ok && errors.Is(tc.wantError, errListWorkloads) {
							return errListWorkloads
						}
						return c.List(ctx, objs, opts...)
					},
				}).
				WithObjects(tc.existing...).
				Build()
			got, err := PreviousAdmittedPodSetCounts(ctx, c, tc.current)
			if diff := cmp.Diff(tc.wantError, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCounts, got); diff != "" {
				t.Errorf("unexpected counts (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPreemptibleSliceKey(t *testing.T) {
	testReference := workload.NewReference("test", "test")
	tests := map[string]struct {
		wl   *kueue.Workload
		want *workload.Reference
	}{
		"NilAnnotations": {
			wl: &kueue.Workload{},
		},
		"EmptyAnnotations": {
			wl: &kueue.Workload{
				Annotations: make(map[string]string),
			},
		},
		"Found": {
			wl: &kueue.Workload{
				Annotations: map[string]string{WorkloadSliceReplacementFor: string(testReference)},
			},
			want: &testReference,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(ReplacementForKey(tt.wl), tt.want); diff != "" {
				t.Errorf("ReplacementForKey() (-want,+got)\n:%s", diff)
			}
		})
	}
}

var (
	testJobGVK = batchv1.SchemeGroupVersion.WithKind("Job")

	testJobObject = &batchv1.Job{
		Name: "test",
		UID:  uuid.NewUUID(),
	}
)

func testWorkloadClientBuilder() *fake.ClientBuilder {
	testSchema := runtime.NewScheme()
	_ = kueue.AddToScheme(testSchema)
	return fake.NewClientBuilder().
		WithScheme(testSchema).
		WithStatusSubresource(&kueue.Workload{}).
		WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(testJobGVK), indexer.WorkloadOwnerIndexFunc(testJobGVK))
}

func testWorkload(name, jobName string, jobUID types.UID, created time.Time) *utiltestingapi.WorkloadWrapper {
	return utiltestingapi.MakeWorkload(name, "default").
		OwnerReference(testJobGVK, jobName, string(jobUID)).
		Creation(created).
		ResourceVersion("1").
		Request(corev1.ResourceCPU, "100m")
}

func TestFindNotFinishedWorkloads(t *testing.T) {
	// test "constants".
	now := time.Now()
	errListWorkloads := errors.New("list workloads failed")

	// test cases.
	tests := map[string]struct {
		clnt         client.Client
		jobObject    client.Object
		jobObjectGVK schema.GroupVersionKind
		want         []kueue.Workload
		wantErr      error
	}{
		"ListFailure": {
			clnt: utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, objs client.ObjectList, _ ...client.ListOption) error {
					if _, ok := objs.(*kueue.WorkloadList); ok {
						return errListWorkloads
					}
					return nil
				},
			}).Build(),
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			wantErr:      errListWorkloads,
		},
		"EmptyList": {
			clnt:         testWorkloadClientBuilder().Build(),
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			want:         []kueue.Workload{},
		},
		"SortedAndFiltered": {
			clnt: testWorkloadClientBuilder().WithLists(&kueue.WorkloadList{
				Items: []kueue.Workload{
					*testWorkload("test-2", testJobObject.Name, testJobObject.UID, now).ResourceVersion("200").Obj(),
					*testWorkload("test-1", testJobObject.Name, testJobObject.UID, now.Add(-time.Minute)).ResourceVersion("100").Obj(),
					*testWorkload("test-0", testJobObject.Name, testJobObject.UID, now.Add(-time.Hour)).ResourceVersion("10").Finished().Obj(),
					*testWorkload("test-4", "some-other-job", uuid.NewUUID(), now).ResourceVersion("100").Obj(),
				},
			}).Build(),
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			want: []kueue.Workload{
				*testWorkload("test-1", testJobObject.Name, testJobObject.UID, now.Add(-time.Minute)).ResourceVersion("100").Obj(),
				*testWorkload("test-2", testJobObject.Name, testJobObject.UID, now).ResourceVersion("200").Obj(),
			},
		},
		"TwoActiveWorkloads_WithoutTimestampCollision": {
			clnt: testWorkloadClientBuilder().WithLists(&kueue.WorkloadList{
				// Note: the workloads names and order is deliberate to assert that workloads are sorted
				// by creating timestamp and then (on collision) by the tiebreaker.
				//
				// Also note: we are deliberately using identical resourceVersion value to emphasize that
				// resourceVersion comes into play only with creationTimestamp collision.
				Items: []kueue.Workload{
					*testWorkload("test-22", testJobObject.Name, testJobObject.UID, now).
						ResourceVersion("200").
						Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-21"))).
						Obj(),
					*testWorkload("test-21", testJobObject.Name, testJobObject.UID, now.Add(-time.Second)).
						ResourceVersion("100").
						Obj(),
				},
			}).Build(),
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			want: []kueue.Workload{
				*testWorkload("test-21", testJobObject.Name, testJobObject.UID, now.Add(-time.Second)).
					ResourceVersion("100").
					Obj(),
				*testWorkload("test-22", testJobObject.Name, testJobObject.UID, now).
					ResourceVersion("200").
					Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-21"))).
					Obj(),
			},
		},
		"TwoActiveWorkloads_TimestampCollision": {
			clnt: testWorkloadClientBuilder().WithLists(&kueue.WorkloadList{
				// Note: the workloads names and order is deliberate to assert that workloads are sorted
				// by creating timestamp and then (on collision) by the tiebreaker.
				Items: []kueue.Workload{
					*testWorkload("test-22", testJobObject.Name, testJobObject.UID, now).
						ResourceVersion("200").
						Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-21"))).
						Obj(),
					*testWorkload("test-21", testJobObject.Name, testJobObject.UID, now).
						ResourceVersion("100").
						Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-20"))).
						Obj(),
				},
			}).Build(),
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			want: []kueue.Workload{
				*testWorkload("test-21", testJobObject.Name, testJobObject.UID, now).
					ResourceVersion("100").
					Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-20"))).
					Obj(),
				*testWorkload("test-22", testJobObject.Name, testJobObject.UID, now).
					ResourceVersion("200").
					Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-21"))).
					Obj(),
			},
		},
		// Regression test for https://github.com/kubernetes-sigs/kueue/issues/11166:
		// When two workloads have identical timestamps and neither's ReplacementFor
		// annotation points to the other (e.g., v1 and v3 from a v1→v2→v3 chain where
		// v2 was finished), the comparator must return 0 rather than 1 in both
		// directions, which would violate the antisymmetry required by slices.SortFunc.
		"TwoActiveWorkloads_TimestampCollision_NeitherReplacesOther": {
			clnt: testWorkloadClientBuilder().WithLists(&kueue.WorkloadList{
				Items: []kueue.Workload{
					// test-23 (v3) has ReplacementFor pointing to test-22 (v2), not test-21 (v1).
					*testWorkload("test-23", testJobObject.Name, testJobObject.UID, now).
						ResourceVersion("300").
						Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-22"))).
						Obj(),
					// test-21 (v1) has no ReplacementFor annotation (it was the first slice).
					*testWorkload("test-21", testJobObject.Name, testJobObject.UID, now).
						ResourceVersion("100").
						Obj(),
				},
			}).Build(),
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			// Both workloads should be returned without a panic.
			// Since neither replaces the other, the comparator returns 0 (equal).
			want: []kueue.Workload{
				*testWorkload("test-21", testJobObject.Name, testJobObject.UID, now).
					ResourceVersion("100").
					Obj(),
				*testWorkload("test-23", testJobObject.Name, testJobObject.UID, now).
					ResourceVersion("300").
					Annotation(WorkloadSliceReplacementFor, string(workload.NewReference("default", "test-22"))).
					Obj(),
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			got, err := FindNotFinishedWorkloads(ctx, tt.clnt, tt.jobObject, tt.jobObjectGVK)
			if diff := cmp.Diff(tt.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("FindActiveSlices() error (-want,+got):\n%s", diff)
				return
			}
			if diff := cmp.Diff(got, tt.want, cmpopts.EquateApproxTime(time.Second)); diff != "" {
				t.Errorf("FindActiveSlices() got(-),want(+): %s", diff)
			}
		})
	}
}

func TestEnsureWorkloadSlices(t *testing.T) {
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)
	fiveMinutesAgo := now.Add(-5 * time.Minute)
	testWorkload := utiltestingapi.MakeWorkload("", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, "")

	errTest := errors.New("test error")

	tests := map[string]struct {
		clnt                  client.Client
		jobPodSets            []kueue.PodSet
		jobObject             client.Object
		jobObjectGVK          schema.GroupVersionKind
		wantWorkload          *kueue.Workload
		wantCompatible        bool
		wantErr               error
		wantFinishedWorkloads map[string]string
	}{
		"FailedListWorkloads": {
			clnt: func() client.Client {
				listCalls := 0
				return testWorkloadClientBuilder().
					WithInterceptorFuncs(interceptor.Funcs{
						List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
							listCalls++
							if listCalls == 1 {
								return errTest
							}
							return c.List(ctx, obj, opts...)
						},
					}).
					Build()
			}(),
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantErr:        errTest,
			wantCompatible: true,
		},
		// No workloads.
		"NoWorkloadSlices": {
			clnt:           testWorkloadClientBuilder().Build(),
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
		},
		// One workload.
		"OneWorkloadSlice_IncompatibleWithJob": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).Build(),
			jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet("different-name", 1).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
		},
		"OneWorkloadSlice_CurrentWorkload": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).Build(),
			jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			wantCompatible: true,
		},
		"OneWorkloadSlice_ReservedQuota_ScaleUp": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj()).Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
		},
		"OneWorkloadSlice_ReservedQuota_ScaleUp_MultiplePodSets": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(
						*utiltestingapi.MakePodSet("scale-up", 3).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("scale-down", 3).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("stay-the-same", 3).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").
						PodSets(
							utiltestingapi.MakePodSetAssignment("scaled-up").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
							utiltestingapi.MakePodSetAssignment("scale-down").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
							utiltestingapi.MakePodSetAssignment("stay-the-same").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
						).
						Obj(), now).
					Obj()).Build(),
			jobPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("scale-up", 4).Request(corev1.ResourceCPU, "1").Obj(),      // <-- scaled-up.
				*utiltestingapi.MakePodSet("stay-the-same", 3).Request(corev1.ResourceCPU, "1").Obj(), // <-- stayed the same.
				*utiltestingapi.MakePodSet("scale-down", 1).Request(corev1.ResourceCPU, "1").Obj(),    // <-- scaled-down.
			},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
		},
		"OneWorkloadSlice_ReservedQuota_ScaleDown": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
					Obj()).Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("2").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
				Obj(),
		},
		"OneWorkloadSlice_ReservedQuota_ScaleDown_MultiplePodSets": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(
						*utiltestingapi.MakePodSet("scale-down", 3).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("stay-the-same", 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").
						PodSets(
							utiltestingapi.MakePodSetAssignment("scale-down").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
							utiltestingapi.MakePodSetAssignment("stay-the-same").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
						).
						Obj(), now).
					Obj()).Build(),
			jobPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("scale-down", 1).Request(corev1.ResourceCPU, "1").Obj(),    // <-- scaled-down.
				*utiltestingapi.MakePodSet("stay-the-same", 3).Request(corev1.ResourceCPU, "1").Obj(), // <-- stayed the same.
			},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("2").
				PodSets(
					*utiltestingapi.MakePodSet("scale-down", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("stay-the-same", 3).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("default").
					PodSets(
						utiltestingapi.MakePodSetAssignment("scale-down").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
						utiltestingapi.MakePodSetAssignment("stay-the-same").Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
					).
					Obj(), now).
				Obj(),
		},
		"OneWorkloadSlice_UnreservedQuota_ScaleUp": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("2").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
		},
		"OneWorkloadSlice_UnreservedQuota_ScaleDown": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("2").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
		},
		"OneWorkloadSlice_UpdateFailure": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return errTest
				}}).Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantErr:        errTest,
			wantCompatible: true,
		},
		//
		"TwoWorkloads_BothUnreserved_NewIsCurrent": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				Creation(now).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			wantFinishedWorkloads: map[string]string{
				testJobObject.Name + "-1": kueue.WorkloadFinishedReasonOutOfSync,
			},
		},
		"TwoWorkloads_BothUnreserved_NewIsCurrent_FailureToPatchOldSliceStatus": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						return errTest
					},
				}).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantErr:        errTest,
			wantCompatible: true,
		},
		"TwoWorkloads_NewIsIncompatible": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				Build(),
			jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet("different-key", 1).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
		},
		"TwoWorkloads_BothWithReservedQuota": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantFinishedWorkloads: map[string]string{
				testJobObject.Name + "-1": kueue.WorkloadFinishedReasonOutOfSync,
			},
		},
		"TwoWorkloads_OldWithReservedQuotaAndEvicted_NewWithoutQuotaReservation": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					EvictedAt(now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").Creation(fiveMinutesAgo).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
				EvictedAt(now).Obj(),
		},
		"TwoWorkloadSlices_NewIsUnreservedAndCurrent": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				Creation(now).
				Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
		},
		"TwoWorkloadSlices_NewIsUnreservedAndOutOfSync_ScaleUp": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("2").
				Creation(now).
				Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
		},
		"TwoWorkloadSlices_NewIsUnreservedAndOutOfSync_ScaleDown": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("2").
				Creation(now).
				Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
				Obj(),
		},
		"TwoWorkloadSlices_NewIsUnreservedAndOutOfSync_UpdateFailure": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj()).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
						// Assert that we are updating correct workload slice.
						if obj.GetName() != testJobObject.Name+"-2" {
							t.Errorf("unexptected workload update: %v", obj)
						}
						return errTest
					},
				}).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantErr:        errTest,
			wantCompatible: true,
		},
		"TwoWorkloads_OldWithReservedQuota_NewWithReplacementAnnotationAndQuota": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.NewReference(testJobObject.Namespace, testJobObject.Name+"-1"))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				Creation(now).
				Annotation(WorkloadSliceReplacementFor, string(workload.NewReference(testJobObject.Namespace, testJobObject.Name+"-1"))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
				Obj(),
			wantFinishedWorkloads: map[string]string{
				testJobObject.Name + "-1": kueue.WorkloadSliceReplaced,
			},
		},
		//
		"MoreThanTwoWorkloadSlices": {
			clnt: testWorkloadClientBuilder().WithObjects(
				testWorkload.Clone().
					Name(testJobObject.Name+"-1").
					ResourceVersion("100").
					Creation(fiveMinutesAgo).
					PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Count: 1}).
					Obj(),
				testWorkload.Clone().
					Name(testJobObject.Name+"-2").
					ResourceVersion("101").
					Creation(fiveMinutesAgo.Add(time.Second)).
					PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Count: 2}).
					Obj(),
				testWorkload.Clone().
					Name(testJobObject.Name+"-3").
					ResourceVersion("102").
					Creation(fiveMinutesAgo.Add(2*time.Second)).
					PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Count: 3}).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{{Name: kueue.DefaultPodSetName, Count: 3}},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: testWorkload.Clone().
				Name(testJobObject.Name + "-3").
				ResourceVersion("102").
				Creation(fiveMinutesAgo.Add(2 * time.Second)).
				PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Count: 3}).
				Obj(),
			wantFinishedWorkloads: map[string]string{
				testJobObject.Name + "-1": kueue.WorkloadFinishedReasonOutOfSync,
				testJobObject.Name + "-2": kueue.WorkloadFinishedReasonOutOfSync,
			},
		},
		// The origin still reserves quota while eviction is pending, so it is returned
		// to the job reconciler until an admitted replacement takes over its Pods.
		"EvictedOriginWithReservedReplacement_ReplacementNotAdmitted": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(false, now).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				Creation(fiveMinutesAgo).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
				SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
				Obj(),
		},
		// Once the replacement is admitted, it takes over the origin's Pods, so the
		// origin is finished with a "SliceReplaced" reason and the replacement is selected.
		"EvictedOriginWithReservedReplacement_ReplacementAdmitted": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				Creation(now).
				Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
				SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).
				Obj(),
			wantFinishedWorkloads: map[string]string{
				testJobObject.Name + "-1": kueue.WorkloadSliceReplaced,
			},
		},
		// An admitted replacement that was itself evicted no longer owns the origin's Pods,
		// so it must not replace the origin: the origin is returned and stays unfinished.
		"EvictedOriginWithReservedReplacement_ReplacementAdmittedAndEvicted": {
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
					Obj(),
				utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
					Obj()).
				Build(),
			jobPodSets:     []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:      testJobObject,
			jobObjectGVK:   testJobGVK,
			wantCompatible: true,
			wantWorkload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
				OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
				ResourceVersion("1").
				Creation(fiveMinutesAgo).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
				SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
				Obj(),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			manager := Manager{Client: tt.clnt, Clock: fakeClock}
			gotWorkload, gotCompatible, gotError := manager.EnsureWorkloadSlices(ctx, tt.jobPodSets, tt.jobObject, tt.jobObjectGVK)
			if diff := cmp.Diff(tt.wantErr, gotError, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("EnsureWorkloadSlices() error (-want,+got):\n%s", diff)
				return
			}
			if diff := cmp.Diff(tt.wantWorkload, gotWorkload, cmpopts.EquateApproxTime(time.Second)); diff != "" {
				t.Errorf("EnsureWorkloadSlices() (-want,+got):\n%s", diff)
			}
			if gotCompatible != tt.wantCompatible {
				t.Errorf("EnsureWorkloadSlices() compatible = %v, want %v", gotCompatible, tt.wantCompatible)
			}
			var workloads kueue.WorkloadList
			if err := tt.clnt.List(ctx, &workloads); err != nil {
				t.Fatalf("Failed to list workloads: %v", err)
			}
			gotFinished := make(map[string]string)
			for _, wl := range workloads.Items {
				if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished); cond != nil && cond.Status == metav1.ConditionTrue {
					gotFinished[wl.Name] = cond.Reason
				}
			}
			if diff := cmp.Diff(tt.wantFinishedWorkloads, gotFinished, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("EnsureWorkloadSlices() finished workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNormalizeActiveSlices(t *testing.T) {
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)

	admitted := func(w *utiltestingapi.WorkloadWrapper) *utiltestingapi.WorkloadWrapper {
		return w.ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj(),
		).Obj(), now)
	}

	tests := map[string]struct {
		partialScaleUp    bool
		partialPreemption bool
		workloads         []kueue.Workload
		wantSurvivor      string
		wantKeptAdmitted  string
		wantDeleted       string
		wantErr           error
	}{
		"two admitted, keep newest": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor: "wl-b",
		},
		"admitted + pending replacement, keep replacement": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor:     "wl-b",
			wantKeptAdmitted: "wl-a",
		},
		"evicted admitted + pending, keep pending and finish evicted": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).
					EvictedAt(now).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor: "wl-b",
		},
		// wl-b is a partial scale-up probe (it carries a minCount) replacing the
		// evicted wl-a. It's treated like any other pending replacement and kept.
		"evicted admitted with pending probe, keep probe and finish evicted": {
			partialScaleUp: true,
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).
					EvictedAt(now).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").SetMinimumCount(2).Obj()).Obj(),
			},
			wantSurvivor: "wl-b",
		},
		// Same shape as above, but without the feature enabled: minCount could only
		// have come from classic PartialAdmission here. Same outcome either way.
		"evicted admitted with minCount but feature disabled, keep pending and finish evicted": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).
					EvictedAt(now).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").SetMinimumCount(2).Obj()).Obj(),
			},
			wantSurvivor: "wl-b",
		},
		"forked DAG, both replace same finished target, keep newest": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-old").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-old").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor: "wl-b",
		},
		"all non-admitted non-evicted, keep newest": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor: "wl-b",
		},
		"all evicted, survivor is nil": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).
					EvictedAt(now).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).
					EvictedAt(now).Obj(),
			},
			wantSurvivor: "",
		},
		"admitted + pending without replacement annotation, keep admitted": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor: "wl-a",
		},
		"three workloads, admitted + two pending, keep replacement targeting admitted": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-old").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor:     "wl-c",
			wantKeptAdmitted: "wl-a",
		},
		"four same-second slices, chained replacements, admitted slice survives": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-d", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-c").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor:     "wl-d",
			wantKeptAdmitted: "wl-c",
		},
		"forked claim in adversarial order, admitted fork wins over pending": {
			workloads: []kueue.Workload{
				// Adversarial iteration order: wl-c before wl-b before wl-a.
				// wl-b and wl-c both claim to replace wl-a (forked chain from a race).
				// wl-c is admitted and has a pending replacement wl-d.
				*admitted(utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-d", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-c").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor:     "wl-d",
			wantKeptAdmitted: "wl-c",
		},
		// Neither holds a reservation, so the survivor is the latest one. The
		// caller passes these already sorted with a UID tie-break, so the last
		// is the latest even when both were created in the same second.
		"admitted with pending reclaim target + pending replacement, cancel replacement and keep admitted": {
			partialPreemption: true,
			workloads: []kueue.Workload{
				func() kueue.Workload {
					wl := admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").
						Creation(now.Add(-time.Minute)).
						Annotation(constants.PartialPreemptionAnnotation, "true").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj()
					admittedCount := int32(3)
					wl.Status.Admission.PodSetAssignments[0].Count = &admittedCount
					targetCount := int32(1)
					wl.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: &targetCount}
					return *wl
				}(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor: "wl-a",
			wantDeleted:  "wl-b",
		},
		"two pending slices created in the same second": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor: "wl-b",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: tc.partialScaleUp,
				features.PartialPreemption:                                     tc.partialPreemption,
			})
			ctx, _ := utiltesting.ContextWithLog(t)
			testSchema := runtime.NewScheme()
			_ = kueue.AddToScheme(testSchema)
			var objs []client.Object
			for i := range tc.workloads {
				objs = append(objs, &tc.workloads[i])
			}
			clnt := fake.NewClientBuilder().
				WithScheme(testSchema).
				WithStatusSubresource(&kueue.Workload{}).
				WithObjects(objs...).
				Build()

			survivor, err := normalizeActiveSlices(ctx, clnt, fakeClock, tc.workloads)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("normalizeActiveSlices() error (-want,+got):\n%s", diff)
			}
			gotName := ""
			if survivor != nil {
				gotName = survivor.Name
			}
			if gotName != tc.wantSurvivor {
				t.Errorf("normalizeActiveSlices() survivor = %q, want %q", gotName, tc.wantSurvivor)
			}

			for i := range tc.workloads {
				wl := &kueue.Workload{}
				err := clnt.Get(ctx, client.ObjectKeyFromObject(&tc.workloads[i]), wl)
				if tc.workloads[i].Name == tc.wantDeleted {
					if !apierrors.IsNotFound(err) {
						t.Errorf("cancelled workload %q should be deleted, get error = %v", tc.workloads[i].Name, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("failed to get workload %s: %v", tc.workloads[i].Name, err)
				}
				kept := wl.Name == tc.wantSurvivor || wl.Name == tc.wantKeptAdmitted
				if !kept && !workload.IsFinished(wl) {
					t.Errorf("workload %q should be finished but is not", wl.Name)
				}
			}
		})
	}
}

func TestFinishReplacedWorkloadSlices(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	pending := utiltestingapi.MakeWorkload("new", "ns").
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old")
	admitted := pending.Clone().ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	finished := func(reason string) metav1.Condition {
		return metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: reason, LastTransitionTime: metav1.NewTime(now)}
	}

	tests := map[string]struct {
		workloads    []*kueue.Workload
		wantFinished []string
	}{
		"single slice": {workloads: []*kueue.Workload{old.Obj()}},
		"admitted replacement finishes the predecessor": {
			workloads:    []*kueue.Workload{old.Obj(), admitted.Obj()},
			wantFinished: []string{"old"},
		},
		"quota reservation is sufficient before full admission": {
			workloads:    []*kueue.Workload{old.Obj(), pending.Clone().ReserveQuotaAt(admission, now).Obj()},
			wantFinished: []string{"old"},
		},
		"every replaced slice in a chain is finished": {
			workloads: []*kueue.Workload{
				old.Obj(),
				admitted.Clone().Name("mid").Obj(),
				admitted.Clone().Name("last").
					Annotation(WorkloadSliceReplacementFor, "ns/mid").Obj(),
			},
			wantFinished: []string{"old", "mid"},
		},
		"pending replacement retains the predecessor": {
			workloads: []*kueue.Workload{old.Obj(), pending.Obj()},
		},
		"evicted replacement is not evidence": {
			workloads: []*kueue.Workload{old.Obj(), admitted.Clone().EvictedAt(now).Obj()},
		},
		"finished replacement is not evidence": {
			workloads: []*kueue.Workload{old.Obj(), admitted.Clone().Condition(finished(kueue.WorkloadFinishedReasonFailed)).Obj()},
		},
		"already finished predecessor is left untouched": {
			workloads: []*kueue.Workload{old.Clone().Condition(finished(kueue.WorkloadSliceReplaced)).Obj(), admitted.Obj()},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			var objects []client.Object
			for _, wl := range tc.workloads {
				objects = append(objects, wl.DeepCopy())
			}
			cl := utiltesting.NewClientBuilder().WithObjects(objects...).WithStatusSubresource(&kueue.Workload{}).
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration}).
				Build()
			clk := testingclock.NewFakeClock(now)

			if err := FinishReplacedWorkloadSlices(ctx, cl, clk, pending.Obj()); err != nil {
				t.Fatal(err)
			}

			wantFinished := sets.New(tc.wantFinished...)
			for _, o := range objects {
				want := o.(*kueue.Workload)
				got := &kueue.Workload{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(want), got); err != nil {
					t.Fatal(err)
				}
				if wantFinished.Has(got.Name) {
					if !IsReplaced(got.Status) {
						t.Errorf("%s was not finished with WorkloadSliceReplaced: %v", got.Name, got.Status.Conditions)
					}
					continue
				}
				if diff := cmp.Diff(want.Status, got.Status, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("%s status changed unexpectedly (-want,+got): %s", got.Name, diff)
				}
			}
		})
	}
}

// TestFinishReplacedSliceCopiesDeactivation covers both places where the job controller finishes a slice as replaced.
func TestFinishReplacedSliceCopiesDeactivation(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	slice := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-time.Minute)).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	replacement := utiltestingapi.MakeWorkload("new", "ns").Creation(now).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)

	// Each finisher returns the copy of the replacement that its caller goes on with.
	finishers := map[string]func(context.Context, client.Client, *testingclock.FakeClock, []kueue.Workload) (*kueue.Workload, error){
		"FinishReplacedWorkloadSlices": func(ctx context.Context, cl client.Client, clk *testingclock.FakeClock, _ []kueue.Workload) (*kueue.Workload, error) {
			wl := replacement.Obj().DeepCopy()
			return wl, FinishReplacedWorkloadSlices(ctx, cl, clk, wl)
		},
		"normalizeActiveSlices": func(ctx context.Context, cl client.Client, clk *testingclock.FakeClock, wls []kueue.Workload) (*kueue.Workload, error) {
			return normalizeActiveSlices(ctx, cl, clk, wls)
		},
	}
	tests := map[string]struct {
		sliceActive bool
		// reactivateSlice reactivates the slice right after the replacement is deactivated, so the listed copy of the slice is stale.
		reactivateSlice       bool
		wantWrites            []string
		wantReplacementActive bool
		wantSliceFinished     bool
		wantConflict          bool
	}{
		"the deactivation of the slice is copied to the replacement before the slice is finished": {
			wantWrites:        []string{"deactivate new", "finish old"},
			wantSliceFinished: true,
		},
		"the replacement of an active slice stays active": {
			sliceActive:           true,
			wantWrites:            []string{"finish old"},
			wantReplacementActive: true,
			wantSliceFinished:     true,
		},
		"a stale copy of the slice does not finish it": {
			reactivateSlice: true,
			wantWrites:      []string{"deactivate new"},
			wantConflict:    true,
		},
	}
	for finisherName, finish := range finishers {
		for name, tc := range tests {
			for _, useMergePatch := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/WorkloadRequestUseMergePatch=%t", finisherName, name, useMergePatch), func(t *testing.T) {
					features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
					ctx, _ := utiltesting.ContextWithLog(t)
					var writes []string
					cl := utiltesting.NewClientBuilder().
						WithObjects(slice.Clone().Active(tc.sliceActive).Obj(), replacement.Obj().DeepCopy()).
						WithStatusSubresource(&kueue.Workload{}).
						WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
						WithInterceptorFuncs(interceptor.Funcs{
							Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
								if err := c.Patch(ctx, obj, patch, opts...); err != nil {
									return err
								}
								writes = append(writes, "deactivate "+obj.GetName())
								if !tc.reactivateSlice {
									return nil
								}
								current := &kueue.Workload{}
								if err := c.Get(ctx, client.ObjectKeyFromObject(slice.Obj()), current); err != nil {
									return err
								}
								current.Spec.Active = new(true)
								return c.Update(ctx, current)
							},
							SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
								if err := c.SubResource(subResource).Patch(ctx, obj, patch, opts...); err != nil {
									return err
								}
								writes = append(writes, "finish "+obj.GetName())
								return nil
							},
							SubResourceApply: func(ctx context.Context, c client.Client, subResource string, applyConfig runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
								applied := &kueue.Workload{}
								if err := utiltesting.DecodeApplyConfiguration(applyConfig, applied); err != nil {
									return err
								}
								if err := utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResource, applyConfig, opts...); err != nil {
									return err
								}
								writes = append(writes, "finish "+applied.Name)
								return nil
							},
						}).
						Build()
					listed := &kueue.WorkloadList{}
					if err := cl.List(ctx, listed); err != nil {
						t.Fatal(err)
					}
					slices.SortFunc(listed.Items, func(a, b kueue.Workload) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })

					got, err := finish(ctx, cl, testingclock.NewFakeClock(now), listed.Items)
					if tc.wantConflict != apierrors.IsConflict(err) || (!tc.wantConflict && err != nil) {
						t.Fatalf("Unexpected error: %v, want a Conflict: %t", err, tc.wantConflict)
					}
					if diff := cmp.Diff(tc.wantWrites, writes); diff != "" {
						t.Errorf("Unexpected writes (-want,+got):\n%s", diff)
					}
					if err == nil && workload.IsActive(got) != tc.wantReplacementActive {
						t.Errorf("The caller's copy of the replacement is active: %t, want %t", workload.IsActive(got), tc.wantReplacementActive)
					}
					stored := &kueue.Workload{}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(replacement.Obj()), stored); err != nil {
						t.Fatal(err)
					}
					if workload.IsActive(stored) != tc.wantReplacementActive {
						t.Errorf("The stored replacement is active: %t, want %t", workload.IsActive(stored), tc.wantReplacementActive)
					}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(slice.Obj()), stored); err != nil {
						t.Fatal(err)
					}
					if IsReplaced(stored.Status) != tc.wantSliceFinished {
						t.Errorf("The slice is finished as replaced: %t, want %t", IsReplaced(stored.Status), tc.wantSliceFinished)
					}
				})
			}
		}
	}
}

// TestFinishReplacedSliceCopiesDeactivationDownAChain lists a chain of slices that reserved quota in reverse chain order.
// The List of FinishReplacedWorkloadSlices is not sorted, and normalizeActiveSlices orders slices created in the same second by UID.
func TestFinishReplacedSliceCopiesDeactivationDownAChain(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now).Active(false).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	mid := utiltestingapi.MakeWorkload("mid", "ns").Creation(now).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	last := mid.Clone().Name("last").Annotation(WorkloadSliceReplacementFor, "ns/mid")

	finishers := map[string]func(context.Context, client.Client, *testingclock.FakeClock, []kueue.Workload) (*kueue.Workload, error){
		"FinishReplacedWorkloadSlices": func(ctx context.Context, cl client.Client, clk *testingclock.FakeClock, _ []kueue.Workload) (*kueue.Workload, error) {
			wl := last.Obj().DeepCopy()
			return wl, FinishReplacedWorkloadSlices(ctx, cl, clk, wl)
		},
		"normalizeActiveSlices": func(ctx context.Context, cl client.Client, clk *testingclock.FakeClock, wls []kueue.Workload) (*kueue.Workload, error) {
			return normalizeActiveSlices(ctx, cl, clk, wls)
		},
	}
	for name, finish := range finishers {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			var writes []string
			cl := utiltesting.NewClientBuilder().
				WithObjects(old.Obj().DeepCopy(), mid.Obj().DeepCopy(), last.Obj().DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						items := list.(*kueue.WorkloadList).Items
						order := map[string]int{"mid": 0, "old": 1, "last": 2}
						slices.SortFunc(items, func(a, b kueue.Workload) int { return order[a.Name] - order[b.Name] })
						return nil
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						writes = append(writes, "deactivate "+obj.GetName())
						return c.Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subResource string, applyConfig runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						applied := &kueue.Workload{}
						if err := utiltesting.DecodeApplyConfiguration(applyConfig, applied); err != nil {
							return err
						}
						writes = append(writes, "finish "+applied.Name)
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResource, applyConfig, opts...)
					},
				}).
				Build()
			listed := &kueue.WorkloadList{}
			if err := cl.List(ctx, listed); err != nil {
				t.Fatal(err)
			}

			got, err := finish(ctx, cl, testingclock.NewFakeClock(now), listed.Items)
			if err != nil {
				t.Fatal(err)
			}
			if workload.IsActive(got) {
				t.Error("The caller's copy of the last slice is active")
			}
			// Every slice of the chain is deactivated before any slice is finished, so no finished slice leaves an active replacement.
			wantWrites := []string{"deactivate mid", "deactivate last", "finish old", "finish mid"}
			if diff := cmp.Diff(wantWrites, writes, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("Unexpected writes (-want,+got):\n%s", diff)
			}
			firstFinish := slices.IndexFunc(writes, func(w string) bool { return strings.HasPrefix(w, "finish ") })
			if firstFinish >= 0 && slices.ContainsFunc(writes[firstFinish:], func(w string) bool { return strings.HasPrefix(w, "deactivate ") }) {
				t.Errorf("A slice was finished before the chain was deactivated: %v", writes)
			}
			for _, wl := range []*kueue.Workload{mid.Obj(), last.Obj()} {
				stored := &kueue.Workload{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), stored); err != nil {
					t.Fatal(err)
				}
				if workload.IsActive(stored) {
					t.Errorf("The stored slice %s is active", stored.Name)
				}
			}
		})
	}
}

// errInjectedWrite stands for an API server that refuses a write to a workload slice.
var errInjectedWrite = errors.New("injected write failure")

// newSliceWritesClient records each deactivation, finish and deletion of a workload slice in writes.
// The write equal to *failWrite, such as "deactivate mid", fails, so a test can stop a reconcile at any write.
func newSliceWritesClient(writes *[]string, failWrite *string, objs ...client.Object) client.Client {
	record := func(write string) error {
		if failWrite != nil && write == *failWrite {
			return errInjectedWrite
		}
		*writes = append(*writes, write)
		return nil
	}
	return utiltesting.NewClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(&kueue.Workload{}).
		WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := record("deactivate " + obj.GetName()); err != nil {
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if err := record("delete " + obj.GetName()); err != nil {
					return err
				}
				return c.Delete(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if err := record("finish " + obj.GetName()); err != nil {
					return err
				}
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
			SubResourceApply: func(ctx context.Context, c client.Client, subResource string, applyConfig runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				applied := &kueue.Workload{}
				if err := utiltesting.DecodeApplyConfiguration(applyConfig, applied); err != nil {
					return err
				}
				if err := record("finish " + applied.Name); err != nil {
					return err
				}
				return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResource, applyConfig, opts...)
			},
		}).
		Build()
}

// listSortedSlices lists the workloads that are not finished in creation order, as FindNotFinishedWorkloads hands them to normalizeActiveSlices.
func listSortedSlices(ctx context.Context, t *testing.T, cl client.Client) []kueue.Workload {
	t.Helper()
	listed := &kueue.WorkloadList{}
	if err := cl.List(ctx, listed); err != nil {
		t.Fatal(err)
	}
	notFinished := slices.DeleteFunc(listed.Items, func(wl kueue.Workload) bool { return workload.IsFinished(&wl) })
	slices.SortFunc(notFinished, func(a, b kueue.Workload) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	return notFinished
}

// sliceFinishers runs both places where the job controller finishes a slice as replaced.
// Each returns the copy of caller that its caller goes on with.
func sliceFinishers(caller *kueue.Workload) map[string]func(context.Context, *testing.T, client.Client, *testingclock.FakeClock) (*kueue.Workload, error) {
	return map[string]func(context.Context, *testing.T, client.Client, *testingclock.FakeClock) (*kueue.Workload, error){
		"FinishReplacedWorkloadSlices": func(ctx context.Context, _ *testing.T, cl client.Client, clk *testingclock.FakeClock) (*kueue.Workload, error) {
			wl := caller.DeepCopy()
			return wl, FinishReplacedWorkloadSlices(ctx, cl, clk, wl)
		},
		"normalizeActiveSlices": func(ctx context.Context, t *testing.T, cl client.Client, clk *testingclock.FakeClock) (*kueue.Workload, error) {
			return normalizeActiveSlices(ctx, cl, clk, listSortedSlices(ctx, t, cl))
		},
	}
}

// TestFinishReplacedSliceCopiesDeactivationToEveryFork lists several slices that all replace a deactivated slice, a state a race can create.
// normalizeActiveSlices keeps the later admitted fork, and FinishReplacedWorkloadSlices finishes none of them.
// So every fork left unfinished must take the deactivation, because the scheduler can still admit a pending or evicted one.
func TestFinishReplacedSliceCopiesDeactivationToEveryFork(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-2*time.Minute)).Active(false).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	a := utiltestingapi.MakeWorkload("a", "ns").Creation(now.Add(-time.Minute)).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	pending := utiltestingapi.MakeWorkload("pending", "ns").Creation(now.Add(-40*time.Second)).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old")
	evicted := a.Clone().Name("evicted").Creation(now.Add(-20 * time.Second)).EvictedAt(now)
	b := a.Clone().Name("b").Creation(now)
	forks := []*kueue.Workload{a.Obj(), pending.Obj(), evicted.Obj(), b.Obj()}

	for name, finish := range sliceFinishers(b.Obj()) {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			var writes []string
			objs := []client.Object{old.Obj().DeepCopy()}
			for _, fork := range forks {
				objs = append(objs, fork.DeepCopy())
			}
			cl := newSliceWritesClient(&writes, nil, objs...)

			got, err := finish(ctx, t, cl, testingclock.NewFakeClock(now))
			if err != nil {
				t.Fatal(err)
			}
			if workload.IsActive(got) {
				t.Errorf("The caller's copy of %s is active", got.Name)
			}
			firstFinish := slices.IndexFunc(writes, func(w string) bool { return strings.HasPrefix(w, "finish ") })
			if firstFinish < 0 || slices.ContainsFunc(writes[firstFinish:], func(w string) bool { return strings.HasPrefix(w, "deactivate ") }) {
				t.Errorf("Every fork must be deactivated before a slice is finished, writes: %v", writes)
			}
			for _, wl := range forks {
				stored := &kueue.Workload{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), stored); err != nil {
					t.Fatal(err)
				}
				if !workload.IsFinished(stored) && workload.IsActive(stored) {
					t.Errorf("The stored fork %s is active and not finished", stored.Name)
				}
			}
			stored := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(old.Obj()), stored); err != nil {
				t.Fatal(err)
			}
			if !IsReplaced(stored.Status) {
				t.Error("The deactivated slice is not finished as replaced")
			}
		})
	}
}

// TestFinishReplacedSliceStopsWhenTheDeactivationFails injects a failed deactivation patch.
// No slice may be finished then, because finishing it would hand the Job to a replacement that is still active.
// A second reconcile without the failure must complete the propagation that the first one left partway.
func TestFinishReplacedSliceStopsWhenTheDeactivationFails(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-2*time.Minute)).Active(false).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	mid := utiltestingapi.MakeWorkload("mid", "ns").Creation(now.Add(-time.Minute)).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	last := mid.Clone().Name("last").Creation(now).Annotation(WorkloadSliceReplacementFor, "ns/mid")

	tests := map[string]struct {
		slices     []*utiltestingapi.WorkloadWrapper
		failOn     string
		wantWrites []string
		// wantInactive lists the replacements that are inactive after the failed reconcile.
		wantInactive []string
		// wantReplaced lists the slices finished as replaced after the second reconcile.
		wantReplaced []string
	}{
		"the deactivation of the replacement fails": {
			slices:       []*utiltestingapi.WorkloadWrapper{old, mid},
			failOn:       "deactivate mid",
			wantReplaced: []string{"old"},
		},
		"the deactivation fails partway down a chain": {
			slices:       []*utiltestingapi.WorkloadWrapper{old, mid, last},
			failOn:       "deactivate last",
			wantWrites:   []string{"deactivate mid"},
			wantInactive: []string{"mid"},
			wantReplaced: []string{"old", "mid"},
		},
	}
	for name, tc := range tests {
		caller := tc.slices[len(tc.slices)-1].Obj()
		for finisherName, finish := range sliceFinishers(caller) {
			t.Run(name+"/"+finisherName, func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				var writes []string
				failOn := tc.failOn
				var objs []client.Object
				for _, wl := range tc.slices {
					objs = append(objs, wl.Obj().DeepCopy())
				}
				cl := newSliceWritesClient(&writes, &failOn, objs...)

				if _, err := finish(ctx, t, cl, testingclock.NewFakeClock(now)); !errors.Is(err, errInjectedWrite) {
					t.Fatalf("Unexpected error: %v, want %v", err, errInjectedWrite)
				}
				if diff := cmp.Diff(tc.wantWrites, writes); diff != "" {
					t.Errorf("Unexpected writes after the failure (-want,+got):\n%s", diff)
				}
				for _, wl := range tc.slices {
					stored := &kueue.Workload{}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(wl.Obj()), stored); err != nil {
						t.Fatal(err)
					}
					if workload.IsFinished(stored) {
						t.Errorf("The slice %s was finished although the propagation failed", stored.Name)
					}
					if wantInactive := stored.Name == "old" || slices.Contains(tc.wantInactive, stored.Name); workload.IsActive(stored) == wantInactive {
						t.Errorf("The stored slice %s is active: %t, want %t", stored.Name, workload.IsActive(stored), !wantInactive)
					}
				}

				failOn = ""
				got, err := finish(ctx, t, cl, testingclock.NewFakeClock(now))
				if err != nil {
					t.Fatalf("The reconcile after the failure: %v", err)
				}
				if workload.IsActive(got) {
					t.Errorf("The caller's copy of %s is active after the second reconcile", got.Name)
				}
				for _, wl := range tc.slices {
					stored := &kueue.Workload{}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(wl.Obj()), stored); err != nil {
						t.Fatal(err)
					}
					if workload.IsActive(stored) {
						t.Errorf("The stored slice %s is active after the second reconcile", stored.Name)
					}
					if IsReplaced(stored.Status) != slices.Contains(tc.wantReplaced, stored.Name) {
						t.Errorf("The slice %s is finished as replaced: %t, want %t", stored.Name, IsReplaced(stored.Status), !IsReplaced(stored.Status))
					}
				}
			})
		}
	}
}

// TestNormalizeActiveSlicesDeactivatesAForkWhoseFinishFails lists a fork beside the admitted slice that both replace a deactivated slice.
// normalizeActiveSlices finishes the fork after the deactivated slice, and that finish can fail.
// The scheduler can then still admit a pending fork or requeue an evicted one, so the fork must take the deactivation before the slice it replaces is finished.
func TestNormalizeActiveSlicesDeactivatesAForkWhoseFinishFails(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-2*time.Minute)).Active(false).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	fork := utiltestingapi.MakeWorkload("fork", "ns").Creation(now.Add(-time.Minute)).
		Annotation(WorkloadSliceReplacementFor, "ns/old")
	admitted := utiltestingapi.MakeWorkload("admitted", "ns").Creation(now).
		Annotation(WorkloadSliceReplacementFor, "ns/old").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)

	tests := map[string]*utiltestingapi.WorkloadWrapper{
		"a pending fork":  fork.Clone(),
		"an evicted fork": fork.Clone().ReserveQuotaAt(admission, now).AdmittedAt(true, now).EvictedAt(now),
	}
	for name, fork := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			var writes []string
			failWrite := "finish fork"
			cl := newSliceWritesClient(&writes, &failWrite, old.Obj().DeepCopy(), fork.Obj().DeepCopy(), admitted.Obj().DeepCopy())

			if _, err := normalizeActiveSlices(ctx, cl, testingclock.NewFakeClock(now), listSortedSlices(ctx, t, cl)); !errors.Is(err, errInjectedWrite) {
				t.Fatalf("Unexpected error: %v, want %v", err, errInjectedWrite)
			}
			stored := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(old.Obj()), stored); err != nil {
				t.Fatal(err)
			}
			if !IsReplaced(stored.Status) {
				t.Fatalf("The deactivated slice is not finished as replaced, writes: %v", writes)
			}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(fork.Obj()), stored); err != nil {
				t.Fatal(err)
			}
			if workload.IsFinished(stored) {
				t.Fatalf("The fork was finished although its finish failed, writes: %v", writes)
			}
			if workload.IsActive(stored) {
				t.Errorf("The fork is active and not finished after the slice it replaces was finished, writes: %v", writes)
			}
		})
	}
}

// TestFinishReplacedSliceConvergesAfterAFailedWrite fails each write of a fault-free reconcile in turn, on a chain with a pending fork.
// The failed reconcile must return the error, and the next reconcile must reach the activation of the fault-free one.
// A retry of FinishReplacedWorkloadSlices does not list a predecessor whose replacement is already finished, so a failed finish can leave that predecessor unfinished.
// So a slice need not be finished after the retry, but one that is must be finished for the same reason as in the fault-free reconcile.
func TestFinishReplacedSliceConvergesAfterAFailedWrite(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-3*time.Minute)).Active(false).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	mid := utiltestingapi.MakeWorkload("mid", "ns").Creation(now.Add(-2*time.Minute)).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old").
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	last := mid.Clone().Name("last").Creation(now.Add(-time.Minute)).Annotation(WorkloadSliceReplacementFor, "ns/mid")
	pending := utiltestingapi.MakeWorkload("pending", "ns").Creation(now).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/mid")
	all := []*kueue.Workload{old.Obj(), mid.Obj(), last.Obj(), pending.Obj()}

	type sliceState struct {
		Active   bool
		Finished string
	}
	run := func(ctx context.Context, t *testing.T, finish func(context.Context, *testing.T, client.Client, *testingclock.FakeClock) (*kueue.Workload, error), failWrite string) ([]string, map[string]sliceState) {
		t.Helper()
		var writes []string
		var objs []client.Object
		for _, wl := range all {
			objs = append(objs, wl.DeepCopy())
		}
		cl := newSliceWritesClient(&writes, &failWrite, objs...)
		_, err := finish(ctx, t, cl, testingclock.NewFakeClock(now))
		if failWrite != "" {
			if !errors.Is(err, errInjectedWrite) {
				t.Fatalf("Failing %q returned %v, want %v", failWrite, err, errInjectedWrite)
			}
			failWrite = ""
			_, err = finish(ctx, t, cl, testingclock.NewFakeClock(now))
		}
		if err != nil {
			t.Fatal(err)
		}
		states := make(map[string]sliceState)
		for _, wl := range all {
			stored := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), stored); err != nil {
				t.Fatal(err)
			}
			state := sliceState{Active: workload.IsActive(stored)}
			if c := apimeta.FindStatusCondition(stored.Status.Conditions, kueue.WorkloadFinished); c != nil && c.Status == metav1.ConditionTrue {
				state.Finished = c.Reason
			}
			states[stored.Name] = state
		}
		return writes, states
	}
	for name, finish := range sliceFinishers(last.Obj()) {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			writes, want := run(ctx, t, finish, "")
			if len(writes) < 4 {
				t.Fatalf("The fault-free reconcile made too few writes to fail each of them: %v", writes)
			}
			for _, failWrite := range writes {
				t.Run(failWrite, func(t *testing.T) {
					_, got := run(ctx, t, finish, failWrite)
					for name, state := range got {
						if state.Active != want[name].Active || (state.Finished != "" && state.Finished != want[name].Finished) {
							t.Errorf("The state after failing %q and reconciling again differs from the fault-free one (-want,+got):\n%s", failWrite, cmp.Diff(want, got))
							break
						}
					}
				})
			}
		})
	}
}

// TestFinishReplacedWorkloadSlicesPassesNothingOnFromASliceItKeeps lists a deactivated slice whose only replacement holds no quota.
// FinishReplacedWorkloadSlices does not finish the slice, so the slice still holds the Job and its replacement keeps its own activation.
func TestFinishReplacedWorkloadSlicesPassesNothingOnFromASliceItKeeps(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-time.Minute)).Active(false).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).AdmittedAt(true, now)
	pending := utiltestingapi.MakeWorkload("pending", "ns").Creation(now).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old")
	ctx, _ := utiltesting.ContextWithLog(t)
	var writes []string
	cl := newSliceWritesClient(&writes, nil, old.Obj().DeepCopy(), pending.Obj().DeepCopy())

	if err := FinishReplacedWorkloadSlices(ctx, cl, testingclock.NewFakeClock(now), pending.Obj().DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 0 {
		t.Errorf("Unexpected writes: %v", writes)
	}
}

// TestNormalizeActiveSlicesPassesNothingOnFromAKeptSlice covers deactivated slices that normalizeActiveSlices does not finish as replaced.
// Their replacements do not become the Job's workload through them, so they keep their own activation.
func TestNormalizeActiveSlicesPassesNothingOnFromAKeptSlice(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	admitted := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-2*time.Minute)).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	pending := utiltestingapi.MakeWorkload("pending", "ns").Creation(now.Add(-time.Minute)).
		Annotation(WorkloadSliceReplacementFor, "ns/old")
	next := utiltestingapi.MakeWorkload("next", "ns").Creation(now).
		Annotation(WorkloadSliceReplacementFor, "ns/pending")

	reclaiming := admitted.Clone().Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).Obj()
	reclaiming.Status.Admission.PodSetAssignments[0].Count = new(int32(3))
	reclaiming.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(int32(1))}

	tests := map[string]struct {
		partialPreemption bool
		workloads         []*kueue.Workload
		// keepsActive names the replacement of the deactivated slice.
		keepsActive  string
		wantSurvivor string
		wantWrites   []string
	}{
		"a deactivated slice that holds quota is kept with its pending replacement": {
			workloads:    []*kueue.Workload{admitted.Clone().Active(false).Obj(), pending.Obj()},
			keepsActive:  "pending",
			wantSurvivor: "pending",
		},
		"a deactivated pending replacement that is selected keeps its own replacement out of it": {
			workloads:    []*kueue.Workload{admitted.Obj(), pending.Clone().Active(false).Obj(), next.Obj()},
			keepsActive:  "next",
			wantSurvivor: "pending",
			wantWrites:   []string{"finish next"},
		},
		"a deactivated pending replacement that is withdrawn is deleted, not finished as replaced": {
			partialPreemption: true,
			workloads:         []*kueue.Workload{reclaiming, pending.Clone().Active(false).Obj(), next.Obj()},
			keepsActive:       "next",
			wantSurvivor:      "old",
			wantWrites:        []string{"delete pending", "finish next"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, tc.partialPreemption)
			ctx, _ := utiltesting.ContextWithLog(t)
			var writes []string
			var objs []client.Object
			for _, wl := range tc.workloads {
				objs = append(objs, wl.DeepCopy())
			}
			cl := newSliceWritesClient(&writes, nil, objs...)

			survivor, err := normalizeActiveSlices(ctx, cl, testingclock.NewFakeClock(now), listSortedSlices(ctx, t, cl))
			if err != nil {
				t.Fatal(err)
			}
			if survivor == nil {
				t.Fatalf("No survivor, want %s", tc.wantSurvivor)
			}
			if survivor.Name != tc.wantSurvivor {
				t.Errorf("Unexpected survivor %s, want %s", survivor.Name, tc.wantSurvivor)
			}
			if diff := cmp.Diff(tc.wantWrites, writes); diff != "" {
				t.Errorf("Unexpected writes (-want,+got):\n%s", diff)
			}
			stored := &kueue.Workload{}
			if err := cl.Get(ctx, types.NamespacedName{Namespace: "ns", Name: tc.keepsActive}, stored); err != nil {
				t.Fatal(err)
			}
			if !workload.IsActive(stored) {
				t.Errorf("The replacement %s was deactivated", tc.keepsActive)
			}
		})
	}
}

func TestReplacedWorkloadSlice(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)

	tests := map[string]struct {
		featureGates map[featuregate.Feature]bool
		wl           *workload.Info
		snap         *schdcache.Snapshot
		wantWorkload *workload.Info
		wantTargets  []*preemption.Target
	}{
		"FeatureNotEnabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"EdgeCase_WorkloadIsNil": {},
		"EdgeCase_SnapshotIsNil": {
			wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").Obj()),
		},
		"WorkloadWithoutReplacementAnnotation": {
			wl:   workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").Obj()),
			snap: &schdcache.Snapshot{},
		},
		"ReplacedWorkloadIsNotFound_MissingClusterQueue": {
			wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-new", "default").
				Annotation(WorkloadSliceReplacementFor, "test-old").
				Obj()),
			snap: &schdcache.Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*schdcache.CohortSnapshot{},
					map[kueue.ClusterQueueReference]*schdcache.ClusterQueueSnapshot{}),
			},
		},
		"EdgeCase_ReplacedWorkloadIsNotFound_NotInClusterQueue": {
			wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-new", "default").
				Annotation(WorkloadSliceReplacementFor, "test-old").
				Admission(utiltestingapi.MakeAdmission("default").Obj()).
				Obj()),
			snap: &schdcache.Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*schdcache.CohortSnapshot{},
					map[kueue.ClusterQueueReference]*schdcache.ClusterQueueSnapshot{
						"default": {},
					}),
			},
		},
		"ReplacedWorkloadIsFound": {
			wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-new", "default").
				Annotation(WorkloadSliceReplacementFor, "test-old").
				Admission(utiltestingapi.MakeAdmission("default").Obj()).
				Obj()),
			snap: &schdcache.Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*schdcache.CohortSnapshot{},
					map[kueue.ClusterQueueReference]*schdcache.ClusterQueueSnapshot{
						"default": {
							Workloads: map[workload.Reference]*workload.Info{
								"test-old": workload.NewInfo(log, utiltestingapi.MakeWorkload("test-old", "default").Obj()),
							},
						},
					}),
			},
			wantWorkload: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-old", "default").Obj()),
			wantTargets: []*preemption.Target{
				{WorkloadInfo: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-old", "default").Obj())},
			},
		},
		"CrossNamespaceReplacementIsRejected": {
			wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-new", "other-ns").
				Annotation(WorkloadSliceReplacementFor, "default/test-old").
				Admission(utiltestingapi.MakeAdmission("shared-cq").Obj()).
				Obj()),
			snap: &schdcache.Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*schdcache.CohortSnapshot{},
					map[kueue.ClusterQueueReference]*schdcache.ClusterQueueSnapshot{
						"shared-cq": {
							Workloads: map[workload.Reference]*workload.Info{
								"default/test-old": workload.NewInfo(log, utiltestingapi.MakeWorkload("test-old", "default").Obj()),
							},
						},
					},
				),
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tt.featureGates)
			targets, wl := ReplacedWorkloadSlice(tt.wl, tt.snap)
			if diff := cmp.Diff(tt.wantTargets, targets, cmpopts.IgnoreUnexported(preemption.Target{})); diff != "" {
				t.Errorf("ReplacedWorkloadSlice() targets (+want,-got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantWorkload, wl); diff != "" {
				t.Errorf("ReplacedWorkloadSlice() workload (+want,-got):\n%s", diff)
			}
		})
	}
}

func TestScaledDown(t *testing.T) {
	tests := map[string]struct {
		oldCounts workload.PodSetsCounts
		newCounts workload.PodSetsCounts
		want      bool
	}{
		"EmptyCounts": {},
		"OnePodSetScaledDown": {
			oldCounts: workload.PodSetsCounts{
				"foo": 3,
				"bar": 5,
			},
			newCounts: workload.PodSetsCounts{
				"foo": 3,
				"bar": 4,
			},
			want: true,
		},
		"AllPodSetsScaledDown": {
			oldCounts: workload.PodSetsCounts{
				"foo": 3,
				"bar": 5,
			},
			newCounts: workload.PodSetsCounts{
				"foo": 2,
				"bar": 4,
			},
			want: true,
		},
		"OnePodSetScaledDownAndOnePodSetScaledUp": {
			oldCounts: workload.PodSetsCounts{
				"foo": 3,
				"bar": 5,
			},
			newCounts: workload.PodSetsCounts{
				"foo": 2,
				"bar": 6,
			},
		},
		// Edge cases.
		"ExtraneousPodSetScaledUp": {
			oldCounts: workload.PodSetsCounts{
				"foo": 3,
				"bar": 5,
			},
			newCounts: workload.PodSetsCounts{
				"foo": 2,
				"baz": 6, // <-- extraneous
			},
			want: true,
		},
		"ExtraneousPodSetScaledDown": {
			oldCounts: workload.PodSetsCounts{
				"foo": 3,
				"bar": 5,
			},
			newCounts: workload.PodSetsCounts{
				"foo": 2,
				"baz": 1, // <-- extraneous
			},
			want: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := ScaledDown(tt.oldCounts, tt.newCounts); got != tt.want {
				t.Errorf("ScaledDown() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFindLatestAdmittedWorkloadForSliceIncludesFinished(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	finished := utiltestingapi.MakeWorkload("finished", "ns").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
		Creation(now.Add(-time.Minute)).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now.Add(-time.Minute)).
		AdmittedAt(true, now.Add(-time.Minute)).
		FinishedAt(now).
		Obj()
	current := utiltestingapi.MakeWorkload("current", "ns").
		Annotation(EnabledAnnotationKey, EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
		Creation(now).
		Obj()
	cl := utiltesting.NewClientBuilder().
		WithObjects(finished, current).
		WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
		Build()

	got, err := FindLatestAdmittedWorkloadForSlice(t.Context(), cl, current.Namespace, SliceName(current), WithFinishedWorkloads())
	if err != nil {
		t.Fatalf("FindLatestAdmittedWorkloadForSlice() error: %v", err)
	}
	if got == nil || got.Name != finished.Name {
		t.Fatalf("FindLatestAdmittedWorkloadForSlice() = %v, want %q", got, finished.Name)
	}
}

func TestFindLatestActiveWorkload(t *testing.T) {
	now := time.Now()
	admission := utiltestingapi.MakeAdmission("cq").Obj()

	live := func(name string, created time.Time) *utiltestingapi.WorkloadWrapper {
		return testWorkload(name, testJobObject.Name, testJobObject.UID, created).
			ReserveQuotaAt(admission, created)
	}

	cases := map[string]struct {
		workloads []kueue.Workload
		want      string
	}{
		"none": {},
		"the only reserved one": {
			workloads: []kueue.Workload{*live("only", now).Obj()},
			want:      "only",
		},
		"the newest reserved one": {
			workloads: []kueue.Workload{
				*live("older", now.Add(-time.Minute)).Obj(),
				*live("newer", now).Obj(),
			},
			want: "newer",
		},
		// A pending AdmissionCheck does not disqualify a slice from being the
		// chain's active one: FindLatestActiveWorkload only tracks quota
		// reservation. Callers that must wait for full admission apply their
		// own additional check on the result.
		"quota reservation is active even with a pending admission check": {
			workloads: []kueue.Workload{
				*live("reserved", now).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			want: "reserved",
		},
		// Eviction sets its condition before the reservation is released, so a
		// slice can still report one while its capacity is on the way out. The
		// older slice is the one still holding capacity.
		"a newer slice that is being evicted": {
			workloads: []kueue.Workload{
				*live("older", now.Add(-time.Minute)).Obj(),
				*live("evicting", now).EvictedAt(now).Obj(),
			},
			want: "older",
		},
		"every slice is being evicted": {
			workloads: []kueue.Workload{
				*live("one", now.Add(-time.Minute)).EvictedAt(now).Obj(),
				*live("two", now).EvictedAt(now).Obj(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := testWorkloadClientBuilder().
				WithLists(&kueue.WorkloadList{Items: tc.workloads}).Build()

			got, err := FindLatestActiveWorkload(ctx, cl, testJobObject, testJobGVK)
			if err != nil {
				t.Fatalf("FindLatestActiveWorkload() error = %v", err)
			}
			var gotName string
			if got != nil {
				gotName = got.Name
			}
			if gotName != tc.want {
				t.Errorf("FindLatestActiveWorkload() = %q, want %q", gotName, tc.want)
			}
		})
	}
}
