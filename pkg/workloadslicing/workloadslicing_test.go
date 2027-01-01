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
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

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
		replaceAtAdmissionOff bool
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
			// The predecessor was never admitted, so it owns no Pods: a replacement
			// that holds quota supersedes it right away.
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
		"TwoWorkloads_OldAdmitted_NewWithReplacementAnnotationAndQuota": {
			// The replacement only holds quota: it is still pending (admission checks
			// or a delayed topology request) and can still be rejected, so the admitted
			// predecessor is kept and nothing is finished until the replacement is admitted.
			clnt: testWorkloadClientBuilder().WithObjects(
				utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					AdmittedAt(true, now).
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
		// The same holds with the gate disabled: only an admitted replacement takes over.
		"EvictedOriginWithReservedReplacement_ReplacementNotAdmitted_GateDisabled": {
			replaceAtAdmissionOff: true,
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
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, !tt.replaceAtAdmissionOff)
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

	reserved := func(w *utiltestingapi.WorkloadWrapper) *utiltestingapi.WorkloadWrapper {
		return w.ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj(),
		).Obj(), now)
	}
	admitted := func(w *utiltestingapi.WorkloadWrapper) *utiltestingapi.WorkloadWrapper {
		return reserved(w).AdmittedAt(true, now)
	}

	tests := map[string]struct {
		replaceAtAdmissionOff bool
		partialScaleUp        bool
		partialPreemption     bool
		jobCounts             workload.PodSetsCounts
		workloads             []kueue.Workload
		wantSurvivor          string
		wantKeptAdmitted      string
		wantDeleted           string
		wantFinishedReason    map[string]string
		wantErr               error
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
		// wl-b holds quota but waits for its admission checks; the admitted wl-a
		// keeps the job running until wl-b is admitted.
		"admitted + reserved replacement, keep both": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*reserved(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor:     "wl-b",
			wantKeptAdmitted: "wl-a",
		},
		// The job scaled again while wl-b waited for admission: wl-c replaces wl-b.
		// Holding quota is enough to supersede wl-b, which never owned a Pod,
		// while the admitted wl-a is kept until wl-c is admitted.
		"admitted + reserved replacement + reserved replacement of it, finish the middle one": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*reserved(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*reserved(utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-b").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor:     "wl-c",
			wantKeptAdmitted: "wl-a",
		},
		// The job scaled again while wl-b waited for admission: the new wl-c
		// replaces the admitted wl-a directly, and wl-b is superseded.
		"admitted + reserved replacement + newer replacement of the same slice, finish the older pending one": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*reserved(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			wantSurvivor:       "wl-c",
			wantKeptAdmitted:   "wl-a",
			wantFinishedReason: map[string]string{"wl-b": kueue.WorkloadSliceReplaced},
		},
		// Same, with both replacements created in the same second and sorted so
		// the current one comes first: the job's size breaks the tie.
		"admitted + two same-second replacements of it, keep the one sized like the job": {
			jobCounts: workload.PodSetsCounts{kueue.DefaultPodSetName: 3},
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*reserved(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor:       "wl-c",
			wantKeptAdmitted:   "wl-a",
			wantFinishedReason: map[string]string{"wl-b": kueue.WorkloadSliceReplaced},
		},
		// wl-b was finished when wl-c took its quota. While wl-c waits for
		// admission the chain link to wl-a is carried over the gap: wl-a is kept
		// and wl-c is the pending replacement.
		"admitted + reserved head of a chain whose middle is gone, keep both": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*reserved(utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-b").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor:     "wl-c",
			wantKeptAdmitted: "wl-a",
		},
		// Same gap, once wl-c is admitted: the older admitted wl-a is finished as
		// replaced although wl-c does not reference it directly.
		"admitted + admitted head of a chain whose middle is gone, finish the older as replaced": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-2 * time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-b").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor:       "wl-c",
			wantFinishedReason: map[string]string{"wl-a": kueue.WorkloadSliceReplaced},
		},
		// wl-b and wl-c were created in the same second and the UID tie-break
		// sorts the admitted replacement wl-c first. Its predecessor wl-b names
		// the finished wl-a, so the fallback must not take wl-c, which links to
		// wl-b, for wl-b's predecessor: that would finish wl-c instead of wl-b.
		"admitted replacement sorted before its admitted predecessor whose own predecessor is gone, finish the predecessor": {
			jobCounts: workload.PodSetsCounts{kueue.DefaultPodSetName: 3},
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-c", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-b").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			wantSurvivor:       "wl-c",
			wantFinishedReason: map[string]string{"wl-b": kueue.WorkloadSliceReplaced},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission:        !tc.replaceAtAdmissionOff,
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

			survivor, err := normalizeActiveSlices(ctx, clnt, fakeClock, tc.workloads, tc.jobCounts, nil)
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
				if want, ok := tc.wantFinishedReason[wl.Name]; ok {
					if got := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished); got == nil || got.Reason != want {
						t.Errorf("workload %q Finished reason = %v, want %q", wl.Name, got, want)
					}
				}
			}
		})
	}
}

func TestReplacementChainHead(t *testing.T) {
	origin := utiltestingapi.MakeWorkload("origin", "ns")
	mid := utiltestingapi.MakeWorkload("mid", "ns").Annotation(WorkloadSliceReplacementFor, "ns/origin")
	last := utiltestingapi.MakeWorkload("last", "ns").Annotation(WorkloadSliceReplacementFor, "ns/mid")
	other := utiltestingapi.MakeWorkload("other", "ns")

	tests := map[string]struct {
		workloads []kueue.Workload
		wantHead  string
		wantErr   bool
	}{
		"single slice":                      {workloads: []kueue.Workload{*origin.Obj()}, wantHead: "origin"},
		"admitted + its replacement":        {workloads: []kueue.Workload{*origin.Obj(), *mid.Obj()}, wantHead: "mid"},
		"three-link chain":                  {workloads: []kueue.Workload{*origin.Obj(), *mid.Obj(), *last.Obj()}, wantHead: "last"},
		"head referencing a finished slice": {workloads: []kueue.Workload{*last.Obj()}, wantHead: "last"},
		// The job scaled again while mid waits for admission: the new slice
		// replaces the admitted origin, and mid is superseded.
		"admitted origin + pending replacement": {
			workloads: []kueue.Workload{
				*origin.Clone().ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).AdmittedAt(true, time.Now()).Obj(),
				*mid.Obj(),
			},
			wantHead: "origin",
		},
		"admitted origin + evicted pending replacement": {
			workloads: []kueue.Workload{
				*origin.Clone().ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).AdmittedAt(true, time.Now()).Obj(),
				*mid.Clone().EvictedAt(time.Now()).Obj(),
			},
			wantHead: "origin",
		},
		// Both admitted (the predecessor is not finished yet) and created in the
		// same second, with the replacement sorted first.
		"admitted replacement sorted before its admitted predecessor": {
			workloads: []kueue.Workload{
				*mid.Clone().ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).AdmittedAt(true, time.Now()).Obj(),
				*origin.Clone().ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).AdmittedAt(true, time.Now()).Obj(),
			},
			wantHead: "mid",
		},
		"two unrelated slices": {workloads: []kueue.Workload{*origin.Obj(), *other.Obj()}, wantErr: true},
		"fork":                 {workloads: []kueue.Workload{*origin.Obj(), *mid.Obj(), *other.Clone().Annotation(WorkloadSliceReplacementFor, "ns/origin").Obj()}, wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			head, err := ReplacementChainHead(tc.workloads)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ReplacementChainHead() error = %v, wantErr %t", err, tc.wantErr)
			}
			if err == nil && head.Name != tc.wantHead {
				t.Errorf("ReplacementChainHead() = %q, want %q", head.Name, tc.wantHead)
			}
		})
	}
}

func TestFinishReplacedWorkloadSlices(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	old := utiltestingapi.MakeWorkload("old", "ns").Creation(now.Add(-time.Minute)).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	pending := utiltestingapi.MakeWorkload("new", "ns").Creation(now).
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(WorkloadSliceReplacementFor, "ns/old")
	admitted := pending.Clone().ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	finished := func(reason string) metav1.Condition {
		return metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: reason, LastTransitionTime: metav1.NewTime(now)}
	}

	tests := map[string]struct {
		replaceAtAdmissionOff bool
		workloads             []*kueue.Workload
		wantFinished          []string
	}{
		"single slice": {workloads: []*kueue.Workload{old.Obj()}},
		"admitted replacement finishes the predecessor": {
			workloads:    []*kueue.Workload{old.Obj(), admitted.Obj()},
			wantFinished: []string{"old"},
		},
		"quota reservation alone is not sufficient before full admission": {
			workloads: []*kueue.Workload{old.Obj(), pending.Clone().ReserveQuotaAt(admission, now).Obj()},
		},
		"quota reservation finishes the predecessor with the gate disabled": {
			replaceAtAdmissionOff: true,
			workloads:             []*kueue.Workload{old.Obj(), pending.Clone().ReserveQuotaAt(admission, now).Obj()},
			wantFinished:          []string{"old"},
		},
		"admitted head whose middle link is gone finishes the admitted ancestor": {
			workloads:    []*kueue.Workload{old.Obj(), admitted.Clone().Name("last").Annotation(WorkloadSliceReplacementFor, "ns/mid").Obj()},
			wantFinished: []string{"old"},
		},
		"reserved head whose middle link is gone keeps the admitted ancestor": {
			workloads: []*kueue.Workload{old.Obj(), pending.Clone().Name("last").Annotation(WorkloadSliceReplacementFor, "ns/mid").ReserveQuotaAt(admission, now).Obj()},
		},
		"quota reservation supersedes a predecessor that was never admitted": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("old", "ns").ReserveQuotaAt(admission, now).Obj(),
				pending.Clone().ReserveQuotaAt(admission, now).Obj(),
			},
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
		"admitted replacement evicted afterwards still retires the predecessor": {
			workloads:    []*kueue.Workload{old.Obj(), admitted.Clone().EvictedAt(now).Obj()},
			wantFinished: []string{"old"},
		},
		"evicted replacement is not evidence with the gate disabled": {
			replaceAtAdmissionOff: true,
			workloads:             []*kueue.Workload{old.Obj(), admitted.Clone().EvictedAt(now).Obj()},
		},
		"replacement evicted before admission is not evidence": {
			workloads: []*kueue.Workload{old.Obj(), pending.Clone().ReserveQuotaAt(admission, now).EvictedAt(now).Obj()},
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
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, !tc.replaceAtAdmissionOff)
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

func scaleUpReplacementFixtures(now time.Time) (predecessor, replacement *utiltestingapi.WorkloadWrapper) {
	admission := utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj(),
	).Obj()
	predecessor = utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		ResourceVersion("1").Creation(now.Add(-time.Minute)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(admission, now).AdmittedAt(true, now)
	replacement = utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		ResourceVersion("1").Creation(now).
		Annotation(WorkloadSliceReplacementFor, string(workload.NewReference(testJobObject.Namespace, testJobObject.Name+"-1"))).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
		ReserveQuotaAt(admission, now)
	return predecessor, replacement
}

func evictedBy(w *utiltestingapi.WorkloadWrapper, reason string, now time.Time) *utiltestingapi.WorkloadWrapper {
	return w.Condition(metav1.Condition{
		Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(now),
		Reason: reason, Message: "evicted by test",
	})
}

// A scale-up replacement that is deactivated before admission (its admission
// check was rejected) must leave the admitted predecessor running and must not
// be recreated for the same size.
func TestRejectedScaleUpReplacement(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, true)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	fakeClock := testingclock.NewFakeClock(now)
	predecessor, rejected := scaleUpReplacementFixtures(now)
	rejected = evictedBy(rejected.Active(false), kueue.WorkloadDeactivated+"DueToAdmissionCheck", now).
		Finalizers(kueue.ResourceInUseFinalizerName)
	three := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()}
	four := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()}

	clnt := testWorkloadClientBuilder().WithObjects(predecessor.Obj(), rejected.Obj()).Build()
	var rejectedReported []string
	manager := Manager{Client: clnt, Clock: fakeClock}
	ensure := func(podSets []kueue.PodSet) *kueue.Workload {
		t.Helper()
		workloads, err := FindNotFinishedWorkloads(ctx, clnt, testJobObject, testJobGVK)
		if err != nil {
			t.Fatal(err)
		}
		if len(workloads) > 1 {
			// Exercise the callback the Manager wires in EnsureWorkloadSlices.
			if _, err := normalizeActiveSlices(ctx, clnt, fakeClock, workloads, nil, func(r *kueue.Workload) { rejectedReported = append(rejectedReported, r.Name) }); err != nil {
				t.Fatal(err)
			}
		}
		wl, compatible, err := manager.EnsureWorkloadSlices(ctx, podSets, testJobObject, testJobGVK)
		if err != nil || !compatible {
			t.Fatalf("EnsureWorkloadSlices() = %v, %t, want compatible", err, compatible)
		}
		return wl
	}

	// Reconcile with the job still asking for 3: the rejected replacement is
	// finished, the predecessor is kept, and no new slice is requested.
	if wl := ensure(three); wl == nil || wl.Name != predecessor.Obj().Name {
		t.Fatalf("EnsureWorkloadSlices() returned %v, want the admitted predecessor", wl)
	}
	if diff := cmp.Diff([]string{rejected.Obj().Name}, rejectedReported); diff != "" {
		t.Errorf("rejected replacements reported (-want,+got):\n%s", diff)
	}
	got := &kueue.Workload{}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(rejected.Obj()), got); err != nil {
		t.Fatal(err)
	}
	if cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadFinished); cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != WorkloadSliceScaleUpRejected {
		t.Fatalf("rejected replacement should be finished with %s, got %v", WorkloadSliceScaleUpRejected, cond)
	}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(predecessor.Obj()), got); err != nil || !workload.IsAdmitted(got) || workload.IsFinished(got) {
		t.Fatalf("predecessor must stay admitted, err=%v admitted=%t finished=%t", err, workload.IsAdmitted(got), workload.IsFinished(got))
	}

	// Still asking for 3 on later reconciles: the finished replacement is the
	// record of the rejection; hold, do not create a replacement.
	for range 2 {
		if wl := ensure(three); wl == nil || wl.Name != predecessor.Obj().Name {
			t.Fatalf("EnsureWorkloadSlices() = %v, want the predecessor to be held", wl)
		}
	}
	if diff := cmp.Diff([]string{rejected.Obj().Name}, rejectedReported); diff != "" {
		t.Errorf("rejection must be reported once (-want,+got):\n%s", diff)
	}
	// The hold removes Kueue's finalizer from the record, so deleting it
	// completes at once instead of leaving the name taken.
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(rejected.Obj()), got); err != nil {
		t.Fatal(err)
	}
	if controllerutil.ContainsFinalizer(got, kueue.ResourceInUseFinalizerName) {
		t.Fatalf("the hold must remove %s from the rejected replacement, got finalizers %v", kueue.ResourceInUseFinalizerName, got.Finalizers)
	}

	// Asking for a different size requests a new slice.
	if wl := ensure(four); wl != nil {
		t.Fatalf("EnsureWorkloadSlices() = %v, want a new slice to be created", wl)
	}

	// Deleting the finished replacement lifts the hold for its size.
	if err := clnt.Delete(ctx, rejected.Obj()); err != nil {
		t.Fatal(err)
	}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(rejected.Obj()), got); !apierrors.IsNotFound(err) {
		t.Fatalf("rejected replacement should be gone after Delete, err=%v", err)
	}
	if wl := ensure(three); wl != nil {
		t.Fatalf("EnsureWorkloadSlices() = %v, want a new slice once the rejected one is gone", wl)
	}
}

// A record that is being deleted but still carries a finalizer keeps the hold
// (its name is still taken) and has the finalizer removed by the hold.
func TestRejectedScaleUpReplacement_RecordBeingDeleted(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, true)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	predecessor, rejected := scaleUpReplacementFixtures(now)
	record := rejected.
		Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: WorkloadSliceScaleUpRejected, LastTransitionTime: metav1.NewTime(now)}).
		Finalizers(kueue.ResourceInUseFinalizerName).
		DeletionTimestamp(now)
	three := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()}

	clnt := testWorkloadClientBuilder().WithObjects(predecessor.Obj(), record.Obj()).Build()
	manager := Manager{Client: clnt, Clock: testingclock.NewFakeClock(now)}
	wl, compatible, err := manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK)
	if err != nil || !compatible {
		t.Fatalf("EnsureWorkloadSlices() = %v, %t, want compatible", err, compatible)
	}
	if wl == nil || wl.Name != predecessor.Obj().Name {
		t.Fatalf("EnsureWorkloadSlices() = %v, want the predecessor held while the record is being deleted", wl)
	}
	// Removing the last finalizer completes the deletion.
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(record.Obj()), &kueue.Workload{}); !apierrors.IsNotFound(err) {
		t.Fatalf("record should be gone once the hold removed its finalizer, err=%v", err)
	}
	wl, _, err = manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK)
	if err != nil || wl != nil {
		t.Fatalf("EnsureWorkloadSlices() = %v, %v, want a new slice once the record is gone", wl, err)
	}
}

// With the gate disabled a replacement that holds quota retires its
// predecessor, so an evicted one is returned to stop the job, as before.
func TestRejectedScaleUpReplacement_GateDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, false)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	predecessor, rejected := scaleUpReplacementFixtures(now)
	rejected = evictedBy(rejected.Active(false), kueue.WorkloadDeactivated+"DueToAdmissionCheck", now)
	three := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()}

	clnt := testWorkloadClientBuilder().WithObjects(predecessor.Obj(), rejected.Obj()).Build()
	manager := Manager{Client: clnt, Clock: testingclock.NewFakeClock(now)}
	wl, compatible, err := manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK)
	if err != nil || !compatible {
		t.Fatalf("EnsureWorkloadSlices() = %v, %t, want compatible", err, compatible)
	}
	if wl == nil || wl.Name != rejected.Obj().Name {
		t.Fatalf("EnsureWorkloadSlices() returned %v, want the evicted replacement", wl)
	}
	got := &kueue.Workload{}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(rejected.Obj()), got); err != nil || workload.IsFinished(got) {
		t.Fatalf("replacement must not be finished with the gate off, err=%v", err)
	}
}

// If finishing the rejected replacement fails, the next reconcile sees the
// same deactivated replacement, finishes it and holds the rejected size.
func TestRejectedScaleUpReplacement_InterruptedFinish(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, true)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	fakeClock := testingclock.NewFakeClock(now)
	predecessor, rejected := scaleUpReplacementFixtures(now)
	rejected = evictedBy(rejected.Active(false), kueue.WorkloadDeactivated+"DueToAdmissionCheck", now)
	three := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()}

	errFinish := errors.New("finish failed")
	failFinish := true
	clnt := testWorkloadClientBuilder().WithObjects(predecessor.Obj(), rejected.Obj()).
		WithInterceptorFuncs(interceptor.Funcs{
			// Status patches are server-side applies; fail the one that finishes the replacement.
			SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				if target, _, err := utiltesting.ConvertApplyConfigToObject(obj); err == nil && failFinish && target.GetName() == rejected.Obj().Name {
					return errFinish
				}
				return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if failFinish && obj.GetName() == rejected.Obj().Name {
					return errFinish
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	manager := Manager{Client: clnt, Clock: fakeClock}

	if _, _, err := manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK); !errors.Is(err, errFinish) {
		t.Fatalf("EnsureWorkloadSlices() error = %v, want %v", err, errFinish)
	}
	got := &kueue.Workload{}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(rejected.Obj()), got); err != nil || workload.IsFinished(got) {
		t.Fatalf("rejected replacement must not be finished yet, err=%v", err)
	}

	failFinish = false
	wl, _, err := manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK)
	if err != nil || wl == nil || wl.Name != predecessor.Obj().Name {
		t.Fatalf("EnsureWorkloadSlices() = %v, %v, want the predecessor to be held", wl, err)
	}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(rejected.Obj()), got); err != nil || !workload.IsFinished(got) {
		t.Fatalf("rejected replacement should be finished on retry, err=%v finished=%t", err, workload.IsFinished(got))
	}
}

// An admitted replacement evicted before the slice it replaced was finished
// still retires it: the predecessor is finished before the evicted replacement
// is handed to the job reconciler, which stops the job and releases its quota.
func TestAdmittedReplacementEvictedBeforePredecessorFinished(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, true)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	predecessor, replacement := scaleUpReplacementFixtures(now)
	replacement = evictedBy(replacement.AdmittedAt(true, now), kueue.WorkloadEvictedByPreemption, now)
	three := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()}

	clnt := testWorkloadClientBuilder().WithObjects(predecessor.Obj(), replacement.Obj()).Build()
	manager := Manager{Client: clnt, Clock: testingclock.NewFakeClock(now)}
	wl, compatible, err := manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK)
	if err != nil || !compatible {
		t.Fatalf("EnsureWorkloadSlices() = %v, %t, want compatible", err, compatible)
	}
	if wl == nil || wl.Name != replacement.Obj().Name {
		t.Fatalf("EnsureWorkloadSlices() returned %v, want the evicted admitted replacement so the job is stopped", wl)
	}
	got := &kueue.Workload{}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(predecessor.Obj()), got); err != nil {
		t.Fatal(err)
	}
	if cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadFinished); cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != kueue.WorkloadSliceReplaced {
		t.Fatalf("predecessor should be finished with %s, got %v", kueue.WorkloadSliceReplaced, cond)
	}
}

// A scale-up replacement evicted by a retried admission check before admission
// is kept pending with its reservation released; the admitted predecessor is
// returned so the job is not stopped, and no second replacement is created.
func TestRetriedScaleUpReplacement(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, true)
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	fakeClock := testingclock.NewFakeClock(now)
	predecessor, retrying := scaleUpReplacementFixtures(now)
	retrying = evictedBy(retrying, kueue.WorkloadEvictedByAdmissionCheck, now).
		AdmissionCheck(kueue.AdmissionCheckState{Name: "prov", State: kueue.CheckStatePending, RetryCount: new(int32(1))})
	three := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()}

	clnt := testWorkloadClientBuilder().WithObjects(predecessor.Obj(), retrying.Obj()).Build()
	manager := Manager{Client: clnt, Clock: fakeClock}

	for i := range 2 {
		wl, compatible, err := manager.EnsureWorkloadSlices(ctx, three, testJobObject, testJobGVK)
		if err != nil || !compatible {
			t.Fatalf("reconcile %d: EnsureWorkloadSlices() = %v, %t, want compatible", i, err, compatible)
		}
		if wl == nil || wl.Name != predecessor.Obj().Name {
			t.Fatalf("reconcile %d: EnsureWorkloadSlices() returned %v, want the admitted predecessor", i, wl)
		}
	}
	got := &kueue.Workload{}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(retrying.Obj()), got); err != nil {
		t.Fatal(err)
	}
	if workload.IsFinished(got) {
		t.Fatal("retrying replacement must not be finished")
	}
	if workload.HasQuotaReservation(got) {
		t.Fatal("retrying replacement should have its quota reservation released")
	}
	if cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadRequeued); cond == nil || cond.Reason != kueue.WorkloadEvictedByAdmissionCheck {
		t.Fatalf("retrying replacement should carry the Requeued condition from the eviction, got %v", cond)
	}
	if diff := cmp.Diff(retrying.Obj().Status.AdmissionChecks, got.Status.AdmissionChecks, cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime")); diff != "" {
		t.Errorf("admission check state must be preserved (-want,+got):\n%s", diff)
	}
	if err := clnt.Get(ctx, client.ObjectKeyFromObject(predecessor.Obj()), got); err != nil || !workload.IsAdmitted(got) || workload.IsFinished(got) {
		t.Fatalf("predecessor must stay admitted, err=%v admitted=%t finished=%t", err, workload.IsAdmitted(got), workload.IsFinished(got))
	}
}

func TestRejectedScaleUpOf(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	three := workload.PodSetsCounts{kueue.DefaultPodSetName: 3}
	record := func(name, replaces, finishedReason string, count int) kueue.Workload {
		w := utiltestingapi.MakeWorkload(name, testJobObject.Namespace).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, count).Request(corev1.ResourceCPU, "1").Obj())
		if replaces != "" {
			w = w.Annotation(WorkloadSliceReplacementFor, string(workload.NewReference(testJobObject.Namespace, replaces)))
		}
		if finishedReason != "" {
			w = w.Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: finishedReason, LastTransitionTime: metav1.NewTime(now)})
		}
		return *w.Obj()
	}
	admitted := record("wl-1", "", "", 1)
	tests := map[string]struct {
		gate      bool
		workloads []kueue.Workload
		want      string
	}{
		"gate disabled": {
			workloads: []kueue.Workload{admitted, record("wl-2", "wl-1", WorkloadSliceScaleUpRejected, 3)},
		},
		"rejected replacement of the admitted slice for the same size": {
			gate:      true,
			workloads: []kueue.Workload{admitted, record("wl-2", "wl-1", WorkloadSliceScaleUpRejected, 3)},
			want:      "wl-2",
		},
		"different size": {
			gate:      true,
			workloads: []kueue.Workload{admitted, record("wl-2", "wl-1", WorkloadSliceScaleUpRejected, 4)},
		},
		"replaces another slice": {
			gate:      true,
			workloads: []kueue.Workload{admitted, record("wl-2", "wl-0", WorkloadSliceScaleUpRejected, 3)},
		},
		"finished for another reason": {
			gate:      true,
			workloads: []kueue.Workload{admitted, record("wl-2", "wl-1", kueue.WorkloadSliceReplaced, 3)},
		},
		"not finished": {
			gate:      true,
			workloads: []kueue.Workload{admitted, record("wl-2", "wl-1", "", 3)},
		},
		// The name is taken until the object is gone; keep holding.
		"being deleted still holds": {
			gate: true,
			workloads: func() []kueue.Workload {
				deleting := record("wl-2", "wl-1", WorkloadSliceScaleUpRejected, 3)
				deleting.DeletionTimestamp = new(metav1.NewTime(now))
				deleting.Finalizers = []string{kueue.ResourceInUseFinalizerName}
				return []kueue.Workload{admitted, deleting}
			}(),
			want: "wl-2",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, tc.gate)
			var got string
			if wl := RejectedScaleUpOf(&admitted, three, tc.workloads); wl != nil {
				got = wl.Name
			}
			if got != tc.want {
				t.Errorf("RejectedScaleUpOf() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatPodSetCounts(t *testing.T) {
	if got, want := formatPodSetCounts(workload.PodSetsCounts{"workers": 3, "head": 1}), "head=1,workers=3"; got != want {
		t.Errorf("formatPodSetCounts() = %q, want %q", got, want)
	}
}

func TestReplacementSupersedes(t *testing.T) {
	now := time.Now()
	wl := func() *utiltestingapi.WorkloadWrapper { return utiltestingapi.MakeWorkload("wl", "ns") }
	reserved := func() *utiltestingapi.WorkloadWrapper {
		return wl().ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now)
	}
	admitted := reserved().AdmittedAt(true, now).Obj()
	tests := map[string]struct {
		gate        bool
		replacement *kueue.Workload
		predecessor *kueue.Workload
		want        bool
	}{
		"gate off: quota reservation is enough":                {replacement: reserved().Obj(), predecessor: admitted, want: true},
		"gate off: evicted":                                    {replacement: reserved().EvictedAt(now).Obj(), predecessor: admitted},
		"no quota":                                             {gate: true, replacement: wl().Obj(), predecessor: admitted},
		"finished":                                             {gate: true, replacement: reserved().AdmittedAt(true, now).FinishedAt(now).Obj(), predecessor: admitted},
		"quota only, admitted predecessor":                     {gate: true, replacement: reserved().Obj(), predecessor: admitted},
		"quota only, unknown predecessor":                      {gate: true, replacement: reserved().Obj()},
		"quota only, predecessor never admitted":               {gate: true, replacement: reserved().Obj(), predecessor: reserved().Obj(), want: true},
		"evicted before admission, never-admitted predecessor": {gate: true, replacement: reserved().EvictedAt(now).Obj(), predecessor: reserved().Obj()},
		"admitted":               {gate: true, replacement: admitted, predecessor: admitted, want: true},
		"admitted, then evicted": {gate: true, replacement: reserved().AdmittedAt(true, now).EvictedAt(now).Obj(), predecessor: admitted, want: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission, tc.gate)
			if got := ReplacementSupersedes(tc.replacement, tc.predecessor); got != tc.want {
				t.Errorf("ReplacementSupersedes() = %t, want %t", got, tc.want)
			}
		})
	}
}
