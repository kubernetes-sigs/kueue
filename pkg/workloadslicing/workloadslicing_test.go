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
	"reflect"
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
	type args struct {
		object metav1.Object
	}
	tests := map[string]struct {
		args args
		want bool
	}{
		"NilObject": {},
		"NilAnnotation": {
			args: args{
				object: &batchv1.Job{},
			},
		},
		"EmptyAnnotation": {
			args: args{
				object: &batchv1.Job{
					Annotations: map[string]string{},
				},
			},
		},
		"Enabled": {
			args: args{
				object: &batchv1.Job{
					Annotations: map[string]string{
						EnabledAnnotationKey: EnabledAnnotationValue,
					},
				},
			},
			want: true,
		},
		"NotEnabled": {
			args: args{
				object: &batchv1.Job{
					Annotations: map[string]string{
						EnabledAnnotationKey: "True", // <-- value is case sensitive.
					},
				},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Always false when feature is disabled.
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, false)
			if got := Enabled(tt.args.object); got {
				t.Error("Enabled() = true, want false when feature is not enabled")
			}
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
			if got := Enabled(tt.args.object); got != tt.want {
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
	type args struct {
		wl *kueue.Workload
	}
	testReference := workload.NewReference("test", "test")
	tests := map[string]struct {
		args args
		want *workload.Reference
	}{
		"NilAnnotations": {
			args: args{
				wl: &kueue.Workload{},
			},
		},
		"EmptyAnnotations": {
			args: args{
				wl: &kueue.Workload{
					Annotations: make(map[string]string),
				},
			},
		},
		"Found": {
			args: args{
				wl: &kueue.Workload{
					Annotations: map[string]string{WorkloadSliceReplacementFor: string(testReference)},
				},
			},
			want: &testReference,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(ReplacementForKey(tt.args.wl), tt.want); diff != "" {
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
	type args struct {
		clnt         client.Client
		jobObject    client.Object
		jobObjectGVK schema.GroupVersionKind
	}

	// test "constants".
	now := time.Now()
	errListWorkloads := errors.New("list workloads failed")

	// test cases.
	tests := map[string]struct {
		args    args
		want    []kueue.Workload
		wantErr error
	}{
		"ListFailure": {
			args: args{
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
			},
			wantErr: errListWorkloads,
		},
		"EmptyList": {
			args: args{
				clnt:         testWorkloadClientBuilder().Build(),
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: []kueue.Workload{},
		},
		"SortedAndFiltered": {
			args: args{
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
			},
			want: []kueue.Workload{
				*testWorkload("test-1", testJobObject.Name, testJobObject.UID, now.Add(-time.Minute)).ResourceVersion("100").Obj(),
				*testWorkload("test-2", testJobObject.Name, testJobObject.UID, now).ResourceVersion("200").Obj(),
			},
		},
		"TwoActiveWorkloads_WithoutTimestampCollision": {
			args: args{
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
			},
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
			args: args{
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
			},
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
			args: args{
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
			},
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
			got, err := FindNotFinishedWorkloads(ctx, tt.args.clnt, tt.args.jobObject, tt.args.jobObjectGVK)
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
	type args struct {
		clnt         client.Client
		jobPodSets   []kueue.PodSet
		jobObject    client.Object
		jobObjectGVK schema.GroupVersionKind
		// clock replaces the shared clock, so the case can check how far a retry advanced it.
		clock *testingclock.FakeClock
	}
	type want struct {
		workload          *kueue.Workload
		compatible        bool
		error             error
		finishedWorkloads map[string]string
		deletedWorkloads  []string
		// activeWorkloads maps the name of a workload to its spec.active after the call.
		// Workloads that are not listed are not checked.
		activeWorkloads map[string]bool
		// clockAdvance is how far the call advanced args.clock, which must be set.
		clockAdvance time.Duration
		// errorIsConflict is whether the call fails with a Conflict from the API server, instead of error.
		errorIsConflict bool
		// deletingWorkloads lists the workloads whose deletion started after the call, when it is not nil.
		deletingWorkloads []string
	}
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)
	fiveMinutesAgo := now.Add(-5 * time.Minute)
	testWorkload := utiltestingapi.MakeWorkload("", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, "")

	errTest := errors.New("test error")

	// probeSlice and probeFor build a slice of the job and its pending scale-up probe for the probe cancellation cases.
	probeSlice := func() *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
			OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
			ResourceVersion("1").
			Creation(fiveMinutesAgo).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj())
	}
	probeFor := func(count int) *kueue.Workload {
		return utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
			OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
			ResourceVersion("1").
			Creation(now).
			Annotation(WorkloadSliceReplacementFor, string(workload.Key(probeSlice().Obj()))).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, count).Request(corev1.ResourceCPU, "1").Obj()).
			Obj()
	}
	// deletingProbe is the pending probe of size count after its deletion was requested with its finalizer kept.
	deletingProbe := func(count int) *kueue.Workload {
		wl := probeFor(count)
		wl.Finalizers = []string{kueue.ResourceInUseFinalizerName}
		wl.DeletionTimestamp = &metav1.Time{Time: now}
		return wl
	}
	// probeArgs is a job that asks for count Pods, with slice and a pending probe of that size.
	probeArgs := func(slice *utiltestingapi.WorkloadWrapper, count int) args {
		return args{
			clnt:         testWorkloadClientBuilder().WithObjects(slice.Clone().Obj(), probeFor(count)).Build(),
			jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, count).Request(corev1.ResourceCPU, "1").Obj()},
			jobObject:    testJobObject,
			jobObjectGVK: testJobGVK,
		}
	}
	deactivatedReservedSlice := probeSlice().Active(false).SimpleReserveQuota("default", "default", now).AdmittedAt(true, now)
	deactivatedEvictedSlice := deactivatedReservedSlice.Clone().EvictedAt(now)
	deactivatedReleasedSlice := probeSlice().Active(false).EvictedAt(now)
	activeReleasedSlice := probeSlice().EvictedAt(now)
	// deactivatedReplacement is the slice that replaces probeSlice, deactivated before probeSlice was finished.
	deactivatedReplacement := utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		ResourceVersion("1").
		Creation(now).
		Annotation(WorkloadSliceReplacementFor, string(workload.Key(probeSlice().Obj()))).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
		Active(false)
	deactivatedReservedReplacement := deactivatedReplacement.Clone().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now)
	// legacyAdmission has no assignment count, as for a workload admitted before the field was added.
	legacyAdmission := utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "3").Obj()).Obj()
	legacyAdmission.PodSetAssignments[0].Count = nil
	// kueueDeactivatedSlice was deactivated by Kueue, which sets the DeactivationTarget condition before spec.active.
	kueueDeactivatedSlice := deactivatedReservedSlice.Clone().Condition(metav1.Condition{
		Type:    kueue.WorkloadDeactivationTarget,
		Status:  metav1.ConditionTrue,
		Reason:  kueue.WorkloadRequeuingLimitExceeded,
		Message: "exceeding the maximum number of re-queuing retries",
	})
	// kueueEvictedSlice was evicted after Kueue deactivated it, and still holds its quota.
	kueueEvictedSlice := deactivatedReservedSlice.Clone().Condition(metav1.Condition{
		Type:    kueue.WorkloadEvicted,
		Status:  metav1.ConditionTrue,
		Reason:  "DeactivatedDueToRequeuingLimitExceeded",
		Message: "The workload is deactivated due to exceeding the maximum number of re-queuing retries",
	})
	// replacement replaced the slice of probeSlice with 4 Pods, and reserved quota.
	replacement := utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		ResourceVersion("1").
		Creation(now).
		Annotation(WorkloadSliceReplacementFor, string(workload.Key(probeSlice().Obj()))).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
		SimpleReserveQuota("default", "default", now)
	reservedReplacement := replacement.Clone().AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending})
	admittedReplacement := replacement.Clone().AdmittedAt(true, now)
	// replacementDeactivationCause is the DeactivationTarget condition that a replacement takes over from a slice that Kueue deactivated.
	replacementDeactivationCause := metav1.Condition{
		Type:    kueue.WorkloadDeactivationTarget,
		Status:  metav1.ConditionTrue,
		Reason:  kueue.WorkloadRequeuingLimitExceeded,
		Message: "the deactivation of the workload slice that it replaces",
	}
	jobPodSetsOf4 := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()}
	errConflict := apierrors.NewConflict(kueue.Resource("workloads"), testJobObject.Name+"-1", errTest)

	tests := map[string]struct {
		args args
		want want
	}{
		"FailedListWorkloads": {
			args: args{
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
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				error:      errTest,
				compatible: true,
			},
		},
		// No workloads.
		"NoWorkloadSlices": {
			args: args{
				clnt:         testWorkloadClientBuilder().Build(),
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
			},
		},
		// One workload.
		"OneWorkloadSlice_IncompatibleWithJob": {
			args: args{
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
		},
		"OneWorkloadSlice_CurrentWorkload": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
						Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				compatible: true,
			},
		},
		"OneWorkloadSlice_ReservedQuota_ScaleUp": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
						Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
			},
		},
		"OneWorkloadSlice_ReservedQuota_ScaleUp_MultiplePodSets": {
			args: args{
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
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
			},
		},
		"OneWorkloadSlice_ReservedQuota_ScaleDown": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
						Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
					Obj(),
			},
		},
		"OneWorkloadSlice_ReservedQuota_ScaleDown_MultiplePodSets": {
			args: args{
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
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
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
		},
		"OneWorkloadSlice_UnreservedQuota_ScaleUp": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
						Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		"OneWorkloadSlice_UnreservedQuota_ScaleDown": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
						Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		"OneWorkloadSlice_UpdateFailure": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
						Obj()).WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						return errTest
					}}).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				error:      errTest,
				compatible: true,
			},
		},
		//
		"TwoWorkloads_BothUnreserved_NewIsCurrent": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				finishedWorkloads: map[string]string{
					testJobObject.Name + "-1": kueue.WorkloadFinishedReasonOutOfSync,
				},
			},
		},
		"TwoWorkloads_BothUnreserved_NewIsCurrent_FailureToPatchOldSliceStatus": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				error:      errTest,
				compatible: true,
			},
		},
		"TwoWorkloads_NewIsIncompatible": {
			args: args{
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
		},
		"TwoWorkloads_BothWithReservedQuota": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				finishedWorkloads: map[string]string{
					testJobObject.Name + "-1": kueue.WorkloadFinishedReasonOutOfSync,
				},
			},
		},
		"TwoWorkloads_OldWithReservedQuotaAndEvicted_NewWithoutQuotaReservation": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj(), now).
					EvictedAt(now).Obj(),
			},
		},
		"TwoWorkloadSlices_NewIsUnreservedAndCurrent": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		"TwoWorkloadSlices_NewIsUnreservedAndOutOfSync_ScaleUp": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("2").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		"TwoWorkloadSlices_NewIsUnreservedAndOutOfSync_ScaleDown": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("2").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		"TwoWorkloadSlices_NewIsUnreservedAndOutOfSync_UpdateFailure": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				error:      errTest,
				compatible: true,
			},
		},
		"TwoWorkloads_OldWithReservedQuota_NewWithReplacementAnnotationAndQuota": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.NewReference(testJobObject.Namespace, testJobObject.Name+"-1"))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj()).Obj(), now).
					Obj(),
				finishedWorkloads: map[string]string{
					testJobObject.Name + "-1": kueue.WorkloadSliceReplaced,
				},
			},
		},
		//
		"MoreThanTwoWorkloadSlices": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{{Name: kueue.DefaultPodSetName, Count: 3}},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: testWorkload.Clone().
					Name(testJobObject.Name + "-3").
					ResourceVersion("102").
					Creation(fiveMinutesAgo.Add(2 * time.Second)).
					PodSets(kueue.PodSet{Name: kueue.DefaultPodSetName, Count: 3}).
					Obj(),
				finishedWorkloads: map[string]string{
					testJobObject.Name + "-1": kueue.WorkloadFinishedReasonOutOfSync,
					testJobObject.Name + "-2": kueue.WorkloadFinishedReasonOutOfSync,
				},
			},
		},
		// The origin still reserves quota while eviction is pending, so it is returned
		// to the job reconciler until an admitted replacement takes over its Pods.
		"EvictedOriginWithReservedReplacement_ReplacementNotAdmitted": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
					Obj(),
			},
		},
		// Once the replacement is admitted, it takes over the origin's Pods, so the
		// origin is finished with a "SliceReplaced" reason and the replacement is selected.
		"EvictedOriginWithReservedReplacement_ReplacementAdmitted": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).
					Obj(),
				finishedWorkloads: map[string]string{
					testJobObject.Name + "-1": kueue.WorkloadSliceReplaced,
				},
			},
		},
		// An admitted replacement that was itself evicted no longer owns the origin's Pods,
		// so it must not replace the origin: the origin is returned and stays unfinished.
		"EvictedOriginWithReservedReplacement_ReplacementAdmittedAndEvicted": {
			args: args{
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
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(fiveMinutesAgo).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).
					Obj(),
			},
		},
		// A deactivated slice keeps its pending scale-up probe out of the quota it releases.
		"DeactivatedSliceWithReservedQuota_PendingProbeDeleted": {
			args: probeArgs(deactivatedEvictedSlice, 3),
			want: want{compatible: true, workload: deactivatedEvictedSlice.Obj(), deletedWorkloads: []string{testJobObject.Name + "-2"}},
		},
		// Before the deactivated slice is evicted, it is not scaled up into a new probe either.
		"DeactivatedSliceNotYetEvicted_PendingProbeDeletedAndNotRecreated": {
			args: probeArgs(deactivatedReservedSlice, 6),
			want: want{compatible: true, workload: deactivatedReservedSlice.Obj(), deletedWorkloads: []string{testJobObject.Name + "-2"}},
		},
		// After the deactivated slice released its quota, it is kept unfinished so it can be reactivated.
		"DeactivatedSliceWithoutQuota_PendingProbeDeleted": {
			args: probeArgs(deactivatedReleasedSlice, 3),
			want: want{compatible: true, workload: deactivatedReleasedSlice.Obj(), deletedWorkloads: []string{testJobObject.Name + "-2"}},
		},
		// A slice evicted while active, for example by preemption, keeps its pending probe.
		// The probe is admitted later in its place.
		"EvictedActiveSliceWithoutQuota_PendingProbeKept": {
			args: probeArgs(activeReleasedSlice, 3),
			want: want{
				compatible:        true,
				workload:          probeFor(3),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			},
		},
		// The finalizer of a probe whose deletion started cannot be removed, so the error is returned and the reconcile is retried.
		"DeletedProbe_FinalizerRemovalFails": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedEvictedSlice.Clone().Obj(), deletingProbe(3)).
					WithInterceptorFuncs(interceptor.Funcs{
						Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								return errTest
							}
							return c.Update(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{compatible: true, error: errTest},
		},
		// A probe whose deletion started is gone before its finalizer is removed, for example after a concurrent reconcile removed it.
		"DeletedProbe_GoneBeforeFinalizerRemoval": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedEvictedSlice.Clone().Obj(), deletingProbe(3)).
					WithInterceptorFuncs(interceptor.Funcs{
						Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								concurrent := &kueue.Workload{}
								if err := c.Get(ctx, client.ObjectKeyFromObject(obj), concurrent); err != nil {
									return err
								}
								concurrent.Finalizers = nil
								if err := c.Update(ctx, concurrent); err != nil {
									return err
								}
							}
							return c.Update(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{compatible: true, workload: deactivatedEvictedSlice.Obj(), deletedWorkloads: []string{testJobObject.Name + "-2"}},
		},
		// The pending probe of a deactivated slice is gone before it is deleted, for example after a concurrent reconcile deleted it.
		"DeactivatedSlice_PendingProbeGoneBeforeDelete": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedEvictedSlice.Clone().Obj(), probeFor(3)).
					WithInterceptorFuncs(interceptor.Funcs{
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								if err := c.Delete(ctx, obj.DeepCopyObject().(client.Object)); err != nil {
									return err
								}
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{compatible: true, workload: deactivatedEvictedSlice.Obj(), deletedWorkloads: []string{testJobObject.Name + "-2"}},
		},
		// An admitted slice without an assignment count runs all the Pods of its PodSet, so it is current.
		"AdmittedSliceWithoutAssignmentCount_Current": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(probeSlice().ReserveQuotaAt(legacyAdmission, now).AdmittedAt(true, now).Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload:   probeSlice().ReserveQuotaAt(legacyAdmission, now).AdmittedAt(true, now).Obj(),
			},
		},
		"DeactivatedSliceWithoutAssignmentCount_Current": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(probeSlice().Active(false).ReserveQuotaAt(legacyAdmission, now).AdmittedAt(true, now).Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload:   probeSlice().Active(false).ReserveQuotaAt(legacyAdmission, now).AdmittedAt(true, now).Obj(),
			},
		},
		// A deactivated slice that holds no quota reservation is resized in place, as an active one is.
		// No new slice is created, so nothing takes quota while the slice is deactivated.
		"DeactivatedSliceWithoutQuota_ScaleUp_UpdatedInPlace": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(deactivatedReleasedSlice.Clone().Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: deactivatedReleasedSlice.Clone().
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		// A deactivated slice that still holds its quota reservation is scaled down in place, as an active one is.
		"DeactivatedSliceWithReservedQuota_ScaleDown_UpdatedInPlace": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(deactivatedReservedSlice.Clone().Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: deactivatedReservedSlice.Clone().
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		// A deactivated slice whose pod sets differ from the job's is reported as incompatible, as an active one is.
		"DeactivatedSlice_IncompatibleWithJob": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(deactivatedReservedSlice.Clone().Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet("different-name", 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
		},
		// A deactivated slice admitted with fewer Pods than it asks for does not get the full scale-up probe until it is reactivated.
		"DeactivatedPartiallyAdmittedSlice_NoFullScaleUpProbe": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().
						Active(false).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(2).Obj()).Obj(), now).
						AdmittedAt(true, now).
						Obj()).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: probeSlice().
					Active(false).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("default").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
		},
		// The deactivated replacement holds no quota reservation, so it is resized in place, as an active one is.
		"TwoWorkloadSlices_ReplacementDeactivatedWithoutQuota_UpdatedInPlace": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					deactivatedReplacement.Clone().Obj()).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: deactivatedReplacement.Clone().
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
		},
		// The deactivated replacement is selected, and it is scaled down in place, as an active one is.
		"TwoWorkloadSlices_ReplacementDeactivated_ScaleDown_UpdatedInPlace": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					deactivatedReservedReplacement.Clone().Obj()).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: deactivatedReservedReplacement.Clone().
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			},
		},
		// The deactivated replacement is selected, and its pod sets differ from the job's, so it is reported as incompatible, as an active one is.
		"TwoWorkloadSlices_ReplacementDeactivated_IncompatibleWithJob": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					deactivatedReservedReplacement.Clone().Obj()).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet("different-name", 4).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			},
		},
		// The slice that replaced its predecessor is deactivated before the predecessor was finished, for example after that finish failed.
		// The deactivated slice is selected, and it is not scaled up to the job's 6 Pods until it is reactivated.
		"TwoWorkloadSlices_ReplacementDeactivated_NotScaledUp": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						Creation(now).
						Annotation(WorkloadSliceReplacementFor, string(workload.Key(probeSlice().Obj()))).
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
						SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).
						Active(false).
						Obj()).
					Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
					OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
					ResourceVersion("1").
					Creation(now).
					Annotation(WorkloadSliceReplacementFor, string(workload.Key(probeSlice().Obj()))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
					SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).
					Active(false).
					Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			},
		},
		// The slice was deactivated by a user after the scheduler picked its replacement, and the replacement was admitted.
		// The slice is finished as replaced, so the replacement becomes the job's workload and is deactivated first.
		"DeactivatedSlice_ReplacementAdmittedAfterDeactivation_ReplacementDeactivated": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Active(false).ResourceVersion("3").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// The replacement reserved quota before its admission checks passed.
		"DeactivatedSlice_ReplacementReservedBeforeAdmissionChecks_ReplacementDeactivated": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(deactivatedReservedSlice.Clone().Obj(), reservedReplacement.Clone().Obj()).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: reservedReplacement.Clone().Active(false).ResourceVersion("3").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// Kueue deactivated the slice, so the replacement is deactivated with the same cause.
		// The afterDeactivatedByKueue retention policy then applies to the replacement.
		"KueueDeactivatedSlice_ReplacementTakesOverTheCause": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(kueueDeactivatedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Condition(replacementDeactivationCause).Active(false).ResourceVersion("4").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// The slice that Kueue deactivated was already evicted, which consumed its DeactivationTarget condition.
		"KueueEvictedSlice_ReplacementTakesOverTheCause": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(kueueEvictedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Condition(replacementDeactivationCause).Active(false).ResourceVersion("4").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// The replacement was admitted while its slice was active, so the slice is finished and the replacement keeps running.
		"ActiveSlice_ReplacementAdmitted_ReplacementKeptActive": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					admittedReplacement.Clone().Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:        true,
				workload:          admittedReplacement.Clone().Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": true},
			},
		},
		// The slice was finished as replaced before it was deactivated, so its deactivation has no effect on the replacement.
		"SliceFinishedBeforeDeactivation_ReplacementKeptActive": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					deactivatedReservedSlice.Clone().Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: kueue.WorkloadSliceReplaced}).Obj(),
					admittedReplacement.Clone().Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:        true,
				workload:          admittedReplacement.Clone().Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": true},
			},
		},
		// The workload controller evicts the slice after the replacement is deactivated and before the slice is finished.
		// The finish then fails with Conflict, and is retried from a current copy, so the replacement does not stay deactivated next to an unfinished slice.
		"DeactivatedSlice_EvictedDuringHandoff_SliceFinishedFromCurrentCopy": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							evicted := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, evicted); err != nil {
								return err
							}
							if !workload.IsEvicted(evicted) {
								evicted.Status.Conditions = append(evicted.Status.Conditions, metav1.Condition{
									Type:               kueue.WorkloadEvicted,
									Status:             metav1.ConditionTrue,
									Reason:             kueue.WorkloadDeactivated,
									Message:            "The workload is deactivated",
									LastTransitionTime: metav1.NewTime(now),
								})
								if err := c.Status().Update(ctx, evicted); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Active(false).ResourceVersion("3").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// The current copy of the slice cannot be read after the finish failed with Conflict, so the error is returned and the reconcile is retried.
		// The replacement is already deactivated, so the retry finishes the slice without deactivating anything again.
		"DeactivatedSlice_EvictedDuringHandoff_RereadFails": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							evicted := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, evicted); err != nil {
								return err
							}
							if !workload.IsEvicted(evicted) {
								evicted.Status.Conditions = append(evicted.Status.Conditions, metav1.Condition{
									Type:               kueue.WorkloadEvicted,
									Status:             metav1.ConditionTrue,
									Reason:             kueue.WorkloadDeactivated,
									Message:            "The workload is deactivated",
									LastTransitionTime: metav1.NewTime(now),
								})
								if err := c.Status().Update(ctx, evicted); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key.Name == testJobObject.Name+"-1" {
								return errTest
							}
							return c.Get(ctx, key, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// An earlier reconcile deactivated the replacement but did not finish the slice, and both were evicted since.
		// The slice is finished, so the replacement stays the job's workload, and its reactivation requeues the job.
		"DeactivatedSlice_ReplacementDeactivatedAndEvicted_SliceFinished": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					deactivatedEvictedSlice.Clone().Obj(),
					admittedReplacement.Clone().Active(false).EvictedAt(now).Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:        true,
				workload:          admittedReplacement.Clone().Active(false).EvictedAt(now).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// The job asks for 6 Pods, more than the replacement's 4.
		// The replacement is deactivated during normalization, so it is returned as it is, and not scaled up into a new slice.
		"DeactivatedSlice_ReplacementDeactivatedDuringNormalization_NotScaledUp": {
			args: args{
				clnt:         testWorkloadClientBuilder().WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Active(false).ResourceVersion("3").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// A deactivated replacement that holds no quota is being deleted, and the job asks for 6 Pods.
		// It holds no quota, so it is removed as a cancelled probe before the slices are classified; it is not resized in place.
		// The active slice stays, and the job is scaled up again with a new slice.
		"DeletingDeactivatedReplacementWithoutQuota_RemovedNotResized": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
						OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
						ResourceVersion("1").
						Creation(now).
						Annotation(WorkloadSliceReplacementFor, string(workload.Key(probeSlice().Obj()))).
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
						Active(false).Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				).Build(),
				jobPodSets:   []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()},
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
			},
		},
		// The DeactivationTarget condition that carries Kueue's cause cannot be written, so nothing else is written.
		"KueueDeactivatedSlice_DeactivationTargetWriteFails_ReplacementKeptActive": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(kueueDeactivatedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							wl := &kueue.Workload{}
							if err := utiltesting.DecodeApplyConfiguration(obj, wl); err != nil {
								return err
							}
							if wl.Name == testJobObject.Name+"-2" {
								return errTest
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": true},
			},
		},
		// The finish of the slice fails with an error other than Conflict after the handover, so it is returned at once, without a retry.
		"DeactivatedSlice_FinishFailsAfterHandover_NotRetried": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							return errTest
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// Every finish of the slice fails with Conflict, so it is tried 5 times, 10ms, 20ms, 40ms and 80ms apart, and then the Conflict is returned.
		"DeactivatedSlice_FinishConflictsRepeatedly_RetriesExhausted": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							return errConflict
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:      true,
				error:           errConflict,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
				clockAdvance:    150 * time.Millisecond,
			},
		},
		// The slice that a deactivated replacement replaces cannot be finished, so the error is returned and nothing else is done.
		"DeactivatedSlice_ReplacementAlreadyDeactivated_FinishFails": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedEvictedSlice.Clone().Obj(), admittedReplacement.Clone().Active(false).EvictedAt(now).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							return errTest
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
			},
		},
		// A user reactivates the slice after the job reconciler confirmed its deactivation, and before the replacement is deactivated.
		// The finish of the slice then fails with Conflict, and the retry reads the slice as active.
		// The handover stops: the slice is not finished and stays the job's workload.
		// The replacement deactivated for the handover is deleted, so the next replacement can take its name.
		// Its finalizer is kept, and it is returned, so the job reconciler stops the job and removes the finalizer, as for any deleted workload.
		"DeactivatedSlice_ReactivatedDuringHandover_SliceKept": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Active(false).DeletionTimestamp(now).ResourceVersion("3").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				clockAdvance:      10 * time.Millisecond,
				deletingWorkloads: []string{testJobObject.Name + "-2"},
			},
		},
		// The workload controller evicts the replacement after the handover deactivated it, before the stopped handover deletes it.
		// The deletion then fails with Conflict, and is retried from a current copy.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementEvictedBeforeItsCancellation_SliceKept": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								replacement := &kueue.Workload{}
								if err := c.Get(ctx, client.ObjectKeyFromObject(obj), replacement); err != nil {
									return err
								}
								if !workload.IsEvicted(replacement) {
									replacement.Status.Conditions = append(replacement.Status.Conditions, metav1.Condition{
										Type:               kueue.WorkloadEvicted,
										Status:             metav1.ConditionTrue,
										Reason:             kueue.WorkloadDeactivated,
										Message:            "The workload is deactivated",
										LastTransitionTime: metav1.NewTime(now),
									})
									if err := c.Status().Update(ctx, replacement); err != nil {
										return err
									}
								}
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Active(false).Condition(metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionTrue,
					Reason:             kueue.WorkloadDeactivated,
					Message:            "The workload is deactivated",
					LastTransitionTime: metav1.NewTime(now),
				}).DeletionTimestamp(now).ResourceVersion("4").Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				clockAdvance:    20 * time.Millisecond,
			},
		},
		// A user reactivates the replacement too, before the stopped handover deletes it.
		// The deletion fails with Conflict, and the current copy is active, so the replacement is left as the user set it.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementReactivatedBeforeItsCancellation_BothKept": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								replacement := &kueue.Workload{}
								if err := c.Get(ctx, client.ObjectKeyFromObject(obj), replacement); err != nil {
									return err
								}
								if !workload.IsActive(replacement) {
									replacement.Spec.Active = new(true)
									if err := c.Update(ctx, replacement); err != nil {
										return err
									}
								}
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:        true,
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": true},
				clockAdvance:      20 * time.Millisecond,
				deletingWorkloads: []string{},
			},
		},
		// The stopped handover cannot delete the replacement, so the error is returned and the reconcile is retried.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementDeletionFails": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								return errTest
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				clockAdvance:    10 * time.Millisecond,
			},
		},
		// The replacement is gone before the stopped handover deletes it, so there is nothing left to cancel.
		// The slice stays the job's workload and is scaled up again with a new slice.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementGoneBeforeItsCancellation": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								gone := &kueue.Workload{}
								if err := c.Get(ctx, client.ObjectKeyFromObject(obj), gone); err != nil {
									return err
								}
								gone.Finalizers = nil
								if err := c.Update(ctx, gone); err != nil {
									return err
								}
								if err := c.Delete(ctx, gone); err != nil {
									return err
								}
								return apierrors.NewNotFound(kueue.Resource("workloads"), obj.GetName())
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     10 * time.Millisecond,
			},
		},
		// Every deletion of the replacement fails with Conflict, so it is tried 5 times and then the Conflict is returned.
		// The clock advances 10ms for the retry of the slice's finish, and 150ms for the retries of the deletion.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementDeletionConflictsRepeatedly": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								return errConflict
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:      true,
				error:           errConflict,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				clockAdvance:    160 * time.Millisecond,
			},
		},
		// A deactivated replacement is being deleted, for example after a stopped handover cancelled it, or after a user deleted it.
		// It does not take over the slice: it is returned first, so the job reconciler stops the job and removes its finalizer.
		"DeactivatedReplacementBeingDeleted_ReturnedFirst": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).EvictedAt(now).Obj(),
					admittedReplacement.Clone().Active(false).Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				workload:        admittedReplacement.Clone().Active(false).Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
			},
		},
		// An earlier reconcile deactivated the replacement, and a user reactivates the slice before the slice is finished.
		// The handover stops: the slice stays the job's workload, and the deactivated replacement is deleted.
		"DeactivatedSlice_ReplacementAlreadyDeactivated_ReactivatedBeforeFinish_SliceKept": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedEvictedSlice.Clone().Obj(), admittedReplacement.Clone().Active(false).EvictedAt(now).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							slice := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, slice); err != nil {
								return err
							}
							if !workload.IsActive(slice) {
								slice.Spec.Active = new(true)
								if err := c.Update(ctx, slice); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				workload:         deactivatedEvictedSlice.Clone().Active(true).ResourceVersion("2").Obj(),
				deletedWorkloads: []string{testJobObject.Name + "-2"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     10 * time.Millisecond,
			},
		},
		// The slice has a chain of two replacements, and a user reactivates it during its handover.
		// Both replacements are deactivated and deleted with their finalizers kept, so neither takes over the slice later.
		// The first one is returned, so the job reconciler stops the job and removes its finalizer.
		"DeactivatedSlice_ChainOfReplacements_ReactivatedDuringHandover_ChainCancelled": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(),
						admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj(),
						admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Name(testJobObject.Name+"-3").
							Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj(),
					).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Active(false).DeletionTimestamp(now).ResourceVersion("3").
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false, testJobObject.Name + "-3": false},
				deletingWorkloads: []string{testJobObject.Name + "-2", testJobObject.Name + "-3"},
				clockAdvance:      10 * time.Millisecond,
			},
		},
		// The second replacement of the chain cannot be deactivated before its deletion, so the error is returned and the reconcile is retried.
		// The chain is cancelled from its end, so the first replacement is not deleted yet, and still links the chain to the slice.
		"DeactivatedSlice_ChainOfReplacements_ReactivatedDuringHandover_SecondDeactivationFails": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(),
						admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj(),
						admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Name(testJobObject.Name+"-3").
							Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj(),
					).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if obj.GetName() == testJobObject.Name+"-3" {
								return errTest
							}
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:        true,
				error:             errTest,
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false, testJobObject.Name + "-3": true},
				deletingWorkloads: []string{},
				clockAdvance:      10 * time.Millisecond,
			},
		},
		// The slice is reactivated before its eviction, and the deactivated replacement was already evicted.
		// After the stopped handover deletes the replacement, the replacement is not returned as the job's evicted workload.
		"DeactivatedSliceNotYetEvicted_ReplacementAlreadyDeactivated_ReactivatedBeforeFinish_SliceScaledUp": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Active(false).EvictedAt(now).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							slice := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, slice); err != nil {
								return err
							}
							if !workload.IsActive(slice) {
								slice.Spec.Active = new(true)
								if err := c.Update(ctx, slice); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     10 * time.Millisecond,
			},
		},
		// A user deletes an active replacement, which keeps its finalizer until the job reconciler releases it as usual.
		"ActiveReplacementBeingDeleted_FinalizerKept": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				workload:        admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				activeWorkloads: map[string]bool{testJobObject.Name + "-2": true},
			},
		},
		// A user deletes an active replacement while the slice it replaces is not finished yet.
		// The replacement still replaces the slice, so the slice is finished as usual, and the replacement is returned with its deletion timestamp.
		"ActiveReplacementBeingDeleted_SliceFinished": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:        true,
				workload:          admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				finishedWorkloads: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": true},
			},
		},
		// The next reconcile after the stopped handover of a chain, once the job reconciler removed the first replacement.
		// The second replacement is deactivated and being deleted, so it is returned, and the slice is not finished.
		"ReactivatedSlice_CancelledSecondReplacementBeingDeleted_ReturnedFirst": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					admittedReplacement.Clone().Name(testJobObject.Name+"-3").Active(false).Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).
						Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Name(testJobObject.Name+"-3").Active(false).Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).
					Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj(),
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-3": false},
			},
		},
		// The cache has not observed the deletion of the cancelled replacement when the job reconciler reads it again.
		// The replacement is still returned as being deleted, and the reactivated slice is not finished.
		"DeactivatedSliceNotYetEvicted_ReplacementAlreadyDeactivated_ReactivatedBeforeFinish_DeletionNotInCache": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Active(false).Finalizers(kueue.ResourceInUseFinalizerName).Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							slice := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, slice); err != nil {
								return err
							}
							if !workload.IsActive(slice) {
								slice.Spec.Active = new(true)
								if err := c.Update(ctx, slice); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if err := c.Get(ctx, key, obj, opts...); err != nil {
								return err
							}
							obj.SetDeletionTimestamp(nil)
							return nil
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:        true,
				workload:          admittedReplacement.Clone().Active(false).Finalizers(kueue.ResourceInUseFinalizerName).DeletionTimestamp(now).Obj(),
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				deletingWorkloads: []string{testJobObject.Name + "-2"},
				clockAdvance:      10 * time.Millisecond,
			},
		},
		// The second replacement of a chain is gone before the stopped handover deactivates it, so it counts as cancelled.
		"DeactivatedSlice_ChainOfReplacements_SecondReplacementGoneBeforeItsCancellation": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj(), admittedReplacement.Clone().Name(testJobObject.Name+"-3").Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if obj.GetName() == testJobObject.Name+"-3" {
								gone := &kueue.Workload{}
								if err := c.Get(ctx, client.ObjectKeyFromObject(obj), gone); err != nil {
									return err
								}
								gone.Finalizers = nil
								if err := c.Update(ctx, gone); err != nil {
									return err
								}
								if err := c.Delete(ctx, gone); err != nil {
									return err
								}
								return apierrors.NewNotFound(kueue.Resource("workloads"), obj.GetName())
							}
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible: true,
				workload: admittedReplacement.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Active(false).
					Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).DeletionTimestamp(now).ResourceVersion("3").Obj(),
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				deletingWorkloads: []string{testJobObject.Name + "-2"},
				clockAdvance:      10 * time.Millisecond,
			},
		},
		// The deletion of the cancelled replacement fails with Conflict, and the replacement is gone when it is read again.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementGoneAfterDeletionConflict": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								return errConflict
							}
							return c.Delete(ctx, obj, opts...)
						},
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key.Name == testJobObject.Name+"-2" {
								if err := c.Delete(ctx, obj); err != nil {
									return err
								}
								return apierrors.NewNotFound(kueue.Resource("workloads"), key.Name)
							}
							return c.Get(ctx, key, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     20 * time.Millisecond,
			},
		},
		// The deletion of the cancelled replacement fails with Conflict, and the replacement cannot be read again, so the error is returned.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementCannotBeReadAfterDeletionConflict": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							if obj.GetName() == testJobObject.Name+"-2" {
								return errConflict
							}
							return c.Delete(ctx, obj, opts...)
						},
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key.Name == testJobObject.Name+"-2" {
								return errTest
							}
							return c.Get(ctx, key, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				clockAdvance:    20 * time.Millisecond,
			},
		},
		// Three deactivated slices that hold quota name each other as the slice they replace, which closes a cycle, and one of them is reactivated.
		// Collecting the slices to cancel stops at the reactivated slice, so the stopped handover ends.
		"DeactivatedSlicesInACycle_OneReactivatedBeforeFinish_Ends": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(
						deactivatedReservedSlice.Clone().Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-3").Obj(),
						admittedReplacement.Clone().Active(false).Obj(),
						admittedReplacement.Clone().Name(testJobObject.Name+"-3").Active(false).Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj(),
					).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							slice := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, slice); err != nil {
								return err
							}
							if !workload.IsActive(slice) {
								slice.Spec.Active = new(true)
								if err := c.Update(ctx, slice); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2", testJobObject.Name + "-3"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     10 * time.Millisecond,
			},
		},
		// Both deactivated replacements of a chain name a slice to finish, and the slice is reactivated before it is finished.
		// The stopped handover cancels both, and the first replacement is not handed over again in the same reconcile.
		"DeactivatedSlice_ChainOfDeactivatedReplacements_ReactivatedBeforeFinish_ChainCancelled": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Active(false).Obj(), admittedReplacement.Clone().Name(testJobObject.Name+"-3").Active(false).Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							slice := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKey{Namespace: testJobObject.Namespace, Name: testJobObject.Name + "-1"}, slice); err != nil {
								return err
							}
							if !workload.IsActive(slice) {
								slice.Spec.Active = new(true)
								if err := c.Update(ctx, slice); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2", testJobObject.Name + "-3"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     10 * time.Millisecond,
			},
		},
		// The stopped handover of a chain cancels both replacements, which have no finalizer and are gone at once.
		// Normalization keeps the slice, and does not hand over the cancelled replacements in the same reconcile.
		"DeactivatedSlice_ChainOfReplacements_ReactivatedDuringHandover_ChainGone": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj(), admittedReplacement.Clone().Name(testJobObject.Name+"-3").Annotation(WorkloadSliceReplacementFor, testJobObject.Namespace+"/"+testJobObject.Name+"-2").Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2", testJobObject.Name + "-3"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
				clockAdvance:     10 * time.Millisecond,
			},
		},
		// A handover marked the replacement, and the replacement and the slice are both active again before the slice was finished.
		// The handover started, so the slice is kept and the marked replacement is cancelled, whatever the state of the replacement.
		"ReactivatedSliceAndMarkedActiveReplacement_SliceKept": {
			args: args{
				clnt: testWorkloadClientBuilder().WithObjects(
					probeSlice().SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).Obj(),
					admittedReplacement.Clone().Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(probeSlice().Obj()))).Obj(),
				).Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:       true,
				deletedWorkloads: []string{testJobObject.Name + "-2"},
				activeWorkloads:  map[string]bool{testJobObject.Name + "-1": true},
			},
		},
		// The replacement is marked for the handover, and then cannot be deactivated, so the slice is not finished.
		// The mark stays on the active replacement, which does not count as handed over while it is active.
		"DeactivatedSlice_ReplacementDeactivationFailsAfterMark_SliceNotFinished": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if wl, ok := obj.(*kueue.Workload); ok && wl.Name == testJobObject.Name+"-2" && !workload.IsActive(wl) {
								return errTest
							}
							return c.Patch(ctx, obj, patch, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": true},
			},
		},
		// The slice is deleted and created again under the same name, deactivated, while its finish is in flight, so the finish fails with Conflict.
		// The current copy has another UID, so the retry does not finish the new slice, and the reconcile is retried from a fresh list.
		"DeactivatedSlice_RecreatedDuringItsFinish_NewSliceNotFinished": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							wl := &kueue.Workload{}
							if err := utiltesting.DecodeApplyConfiguration(obj, wl); err != nil {
								return err
							}
							current := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(wl), current); err != nil {
								return err
							}
							if wl.Name == testJobObject.Name+"-1" && current.UID != "recreated" {
								if err := c.Delete(ctx, current); err != nil {
									return err
								}
								if err := c.Create(ctx, probeSlice().UID("recreated").ResourceVersion("").Active(false).Obj()); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Apply(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:      true,
				errorIsConflict: true,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
				clockAdvance:    10 * time.Millisecond,
			},
		},
		// The cancelled replacement is deleted and created again under the same name, deactivated, while its deletion is in flight, so the deletion fails with Conflict.
		// The current copy has another UID, so the original counts as gone, and the new replacement is not deleted.
		"DeactivatedSlice_ReactivatedDuringHandover_ReplacementRecreatedDuringItsCancellation_NewReplacementKept": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if err := c.Patch(ctx, obj, patch, opts...); err != nil {
								return err
							}
							if obj.GetName() != testJobObject.Name+"-1" {
								return nil
							}
							reactivated := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
								return err
							}
							reactivated.Spec.Active = new(true)
							return c.Update(ctx, reactivated)
						},
						Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
							current := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
								return err
							}
							if obj.GetName() == testJobObject.Name+"-2" && current.UID != "recreated" {
								if err := c.Delete(ctx, current); err != nil {
									return err
								}
								if err := c.Create(ctx, admittedReplacement.Clone().UID("recreated").ResourceVersion("").Active(false).Obj()); err != nil {
									return err
								}
								return apierrors.NewConflict(kueue.Resource("workloads"), obj.GetName(), errTest)
							}
							return c.Delete(ctx, obj, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
				clock:        testingclock.NewFakeClock(now),
			},
			want: want{
				compatible:        true,
				activeWorkloads:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
				deletingWorkloads: []string{},
				clockAdvance:      20 * time.Millisecond,
			},
		},
		// The deactivated slice cannot be confirmed as current, so the replacement is not deactivated and the slice is not finished.
		"DeactivatedSlice_ConfirmationFails_ReplacementKeptActive": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if obj.GetName() == testJobObject.Name+"-1" {
								return errTest
							}
							return c.Patch(ctx, obj, patch, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": true},
			},
		},
		// The replacement cannot be marked for the handover, so it is not deactivated, and the slice is not finished.
		"DeactivatedSlice_ReplacementMarkFails_SliceNotFinished": {
			args: args{
				clnt: testWorkloadClientBuilder().
					WithObjects(deactivatedReservedSlice.Clone().Obj(), admittedReplacement.Clone().Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if wl, ok := obj.(*kueue.Workload); ok && wl.Name == testJobObject.Name+"-2" && workload.IsActive(wl) {
								return errTest
							}
							return c.Patch(ctx, obj, patch, opts...)
						},
					}).
					Build(),
				jobPodSets:   jobPodSetsOf4,
				jobObject:    testJobObject,
				jobObjectGVK: testJobGVK,
			},
			want: want{
				compatible:      true,
				error:           errTest,
				activeWorkloads: map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": true},
			},
		},
	}
	// workload.SetDeactivationTarget leaves the condition time to apimeta.SetStatusCondition, which takes it from the wall clock.
	// A slow run can then put that time more than a second after now, so it is not compared.
	// The times of the other conditions are still compared.
	ignoreDeactivationTargetTime := cmp.FilterPath(func(p cmp.Path) bool {
		if field, ok := p.Last().(cmp.StructField); !ok || field.Name() != "LastTransitionTime" {
			return false
		}
		x, y := p.Index(-2).Values()
		if !x.IsValid() || !y.IsValid() || !x.CanInterface() || !y.CanInterface() {
			return false
		}
		condX, okX := reflect.TypeAssert[metav1.Condition](x)
		condY, okY := reflect.TypeAssert[metav1.Condition](y)
		return okX && okY && condX.Type == kueue.WorkloadDeactivationTarget && condY.Type == kueue.WorkloadDeactivationTarget
	}, cmp.Ignore())
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clk := fakeClock
			if tt.args.clock != nil {
				clk = tt.args.clock
			}
			manager := Manager{Client: tt.args.clnt, Clock: clk}
			gotWorkload, gotCompatible, gotError := manager.EnsureWorkloadSlices(ctx, tt.args.jobPodSets, tt.args.jobObject, tt.args.jobObjectGVK)
			if tt.want.errorIsConflict {
				if !apierrors.IsConflict(gotError) {
					t.Errorf("EnsureWorkloadSlices() error = %v, want a Conflict", gotError)
				}
			} else if diff := cmp.Diff(tt.want.error, gotError, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("EnsureWorkloadSlices() error (-want,+got):\n%s", diff)
				return
			}
			if tt.args.clock != nil {
				if gotAdvance := tt.args.clock.Since(now); gotAdvance != tt.want.clockAdvance {
					t.Errorf("EnsureWorkloadSlices() advanced the clock by %v, want %v", gotAdvance, tt.want.clockAdvance)
				}
			}
			// The fake client stamps a deletion with the wall clock, so only whether a deletion timestamp is set is compared.
			if diff := cmp.Diff(tt.want.workload, gotWorkload,
				cmpopts.EquateApproxTime(time.Second),
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "DeletionTimestamp"),
				ignoreDeactivationTargetTime,
			); diff != "" {
				t.Errorf("EnsureWorkloadSlices() (-want,+got):\n%s", diff)
			}
			if tt.want.workload != nil && gotWorkload != nil && tt.want.workload.DeletionTimestamp.IsZero() != gotWorkload.DeletionTimestamp.IsZero() {
				t.Errorf("EnsureWorkloadSlices() returned a workload with deletion timestamp %v, want one set: %v", gotWorkload.DeletionTimestamp, !tt.want.workload.DeletionTimestamp.IsZero())
			}
			if gotCompatible != tt.want.compatible {
				t.Errorf("EnsureWorkloadSlices() compatible = %v, want %v", gotCompatible, tt.want.compatible)
			}
			var workloads kueue.WorkloadList
			if err := tt.args.clnt.List(ctx, &workloads); err != nil {
				t.Fatalf("Failed to list workloads: %v", err)
			}
			gotFinished := make(map[string]string)
			for _, wl := range workloads.Items {
				if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished); cond != nil && cond.Status == metav1.ConditionTrue {
					gotFinished[wl.Name] = cond.Reason
				}
			}
			if diff := cmp.Diff(tt.want.finishedWorkloads, gotFinished, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("EnsureWorkloadSlices() finished workloads (-want,+got):\n%s", diff)
			}
			for _, name := range tt.want.deletedWorkloads {
				if slices.ContainsFunc(workloads.Items, func(wl kueue.Workload) bool { return wl.Name == name }) {
					t.Errorf("EnsureWorkloadSlices() workload %q was not deleted", name)
				}
			}
			if tt.want.deletingWorkloads != nil {
				var gotDeleting []string
				for _, wl := range workloads.Items {
					if !wl.DeletionTimestamp.IsZero() {
						gotDeleting = append(gotDeleting, wl.Name)
					}
				}
				if diff := cmp.Diff(tt.want.deletingWorkloads, gotDeleting, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("EnsureWorkloadSlices() workloads being deleted (-want,+got):\n%s", diff)
				}
			}
			if tt.want.activeWorkloads != nil {
				gotActive := make(map[string]bool)
				for _, wl := range workloads.Items {
					gotActive[wl.Name] = workload.IsActive(&wl)
				}
				if diff := cmp.Diff(tt.want.activeWorkloads, gotActive); diff != "" {
					t.Errorf("EnsureWorkloadSlices() spec.active of the workloads (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

// TestEnsureWorkloadSlicesAcrossReconciles covers handovers that span reconciles.
// Each case injects failures into the first reconcile only.
// Between reconciles, the user reactivates the slice if the case says so, and the job reconciler removes the finalizer of each workload being deleted, as it does for a deleted workload.
func TestEnsureWorkloadSlicesAcrossReconciles(t *testing.T) {
	now := time.Now()
	errTest := errors.New("test error")
	slice := utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		Creation(now.Add(-5*time.Minute)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
		SimpleReserveQuota("default", "default", now).AdmittedAt(true, now)
	replacement := utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		Creation(now).
		Finalizers(kueue.ResourceInUseFinalizerName).
		Annotation(WorkloadSliceReplacementFor, string(workload.Key(slice.Obj()))).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
		SimpleReserveQuota("default", "default", now).AdmittedAt(true, now)
	secondReplacement := replacement.Clone().Name(testJobObject.Name+"-3").
		Annotation(WorkloadSliceReplacementFor, string(workload.Key(replacement.Obj()))).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "1").Obj())
	jobPodSets := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()}

	cases := map[string]struct {
		workloads []client.Object
		// failApplyOf and failPatchOf name the workloads whose status apply or patch fails in the first reconcile.
		failApplyOf string
		failPatchOf string
		// reactivateAfterConfirmation reactivates the slice right after the first reconcile confirms its deactivation.
		reactivateAfterConfirmation bool
		// reactivateBetweenReconciles reactivates the slice after the first reconcile.
		reactivateBetweenReconciles bool
		// deactivateAfterTargetOf deactivates the named workload right after a status write sets its DeactivationTarget condition, as the workload controller does.
		deactivateAfterTargetOf string
		// failDeactivationOf names the workload whose patch to spec.active=false fails in the first reconcile, which leaves it marked and active.
		failDeactivationOf string
		wantFirstError     error
		// wantFirstConflict is whether the first reconcile fails with a Conflict from the API server.
		wantFirstConflict bool
		wantFinished      map[string]string
		wantActive        map[string]bool
	}{
		// The first reconcile deactivates the replacement and fails to finish the slice, and then the user reactivates the slice.
		// The next reconcile reads the mark of the handover on the replacement, stops the handover, and cancels the replacement.
		"slice reactivated after a reconcile that deactivated its replacement and failed to finish it is kept": {
			workloads:                   []client.Object{slice.Clone().Active(false).Obj(), replacement.Clone().Obj()},
			failApplyOf:                 testJobObject.Name + "-1",
			reactivateBetweenReconciles: true,
			wantFirstError:              errTest,
			wantActive:                  map[string]bool{testJobObject.Name + "-1": true},
		},
		// Kueue deactivated the slice, so the replacement first gets a DeactivationTarget condition.
		// The workload controller acts on it and deactivates the replacement before the handover does, so the handover's own deactivation fails with Conflict.
		// The replacement is marked before that condition is written, so after the user reactivates the slice, the next reconcile still stops the handover.
		"slice reactivated after the workload controller deactivated its replacement first is kept": {
			workloads: []client.Object{
				slice.Clone().Active(false).Condition(metav1.Condition{
					Type:    kueue.WorkloadDeactivationTarget,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadRequeuingLimitExceeded,
					Message: "exceeding the maximum number of re-queuing retries",
				}).Obj(),
				replacement.Clone().Obj(),
			},
			deactivateAfterTargetOf:     testJobObject.Name + "-2",
			reactivateBetweenReconciles: true,
			wantFirstConflict:           true,
			wantActive:                  map[string]bool{testJobObject.Name + "-1": true},
		},
		// The first reconcile marks the replacement and fails to deactivate it, so it stays active and marked.
		// The handover started, so after the user reactivates the slice, the next reconcile keeps the slice and cancels the replacement.
		"slice reactivated after a reconcile that only marked its replacement is kept": {
			workloads:                   []client.Object{slice.Clone().Active(false).Obj(), replacement.Clone().Obj()},
			failDeactivationOf:          testJobObject.Name + "-2",
			reactivateBetweenReconciles: true,
			wantFirstError:              errTest,
			wantActive:                  map[string]bool{testJobObject.Name + "-1": true},
		},
		// The first reconcile only marks the replacement, and the slice stays deactivated.
		// The next reconcile resumes the handover: it deactivates the replacement and finishes the slice.
		"handover that only marked the replacement resumes while the slice stays deactivated": {
			workloads:          []client.Object{slice.Clone().Active(false).Obj(), replacement.Clone().Obj()},
			failDeactivationOf: testJobObject.Name + "-2",
			wantFirstError:     errTest,
			wantFinished:       map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			wantActive:         map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
		},
		// Kueue deactivated the slice, so the first reconcile marks the replacement and sets its DeactivationTarget condition, and then fails to deactivate it.
		// The replacement stays active, marked, and with a pending deactivation target; the next reconcile still keeps the reactivated slice.
		"slice reactivated after a reconcile that marked its replacement and set its deactivation target is kept": {
			workloads: []client.Object{
				slice.Clone().Active(false).Condition(metav1.Condition{
					Type:    kueue.WorkloadDeactivationTarget,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadRequeuingLimitExceeded,
					Message: "exceeding the maximum number of re-queuing retries",
				}).Obj(),
				replacement.Clone().Obj(),
			},
			failDeactivationOf:          testJobObject.Name + "-2",
			reactivateBetweenReconciles: true,
			wantFirstError:              errTest,
			wantActive:                  map[string]bool{testJobObject.Name + "-1": true},
		},
		// Kueue deactivated the slice, and the first reconcile completes every write on the replacement but fails to finish the slice.
		"slice reactivated after a reconcile that deactivated its replacement for a Kueue deactivation and failed to finish it is kept": {
			workloads: []client.Object{
				slice.Clone().Active(false).Condition(metav1.Condition{
					Type:    kueue.WorkloadDeactivationTarget,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadRequeuingLimitExceeded,
					Message: "exceeding the maximum number of re-queuing retries",
				}).Obj(),
				replacement.Clone().Obj(),
			},
			failApplyOf:                 testJobObject.Name + "-1",
			reactivateBetweenReconciles: true,
			wantFirstError:              errTest,
			wantActive:                  map[string]bool{testJobObject.Name + "-1": true},
		},
		// A user deactivated the replacement, which carries no mark, while the slice was not finished.
		// The slice is finished as replaced, as before, and the deactivated replacement becomes the job's workload.
		"slice whose replacement a user deactivated is finished": {
			workloads:    []client.Object{slice.Clone().Obj(), replacement.Clone().Active(false).Obj()},
			wantFinished: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			wantActive:   map[string]bool{testJobObject.Name + "-1": true, testJobObject.Name + "-2": false},
		},
		// The first reconcile stops the handover of a chain and fails to deactivate the second replacement.
		// The chain is cancelled from its end, so the first replacement still links the second one to the slice, and the next reconcile cancels both.
		"chain whose cancellation failed half way is cancelled by the next reconcile": {
			workloads:                   []client.Object{slice.Clone().Active(false).Obj(), replacement.Clone().Obj(), secondReplacement.Clone().Obj()},
			failPatchOf:                 testJobObject.Name + "-3",
			reactivateAfterConfirmation: true,
			wantFirstError:              errTest,
			wantActive:                  map[string]bool{testJobObject.Name + "-1": true},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			firstReconcile := true
			confirmed := false
			clnt := testWorkloadClientBuilder().
				WithObjects(tc.workloads...).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						wl := &kueue.Workload{}
						if err := utiltesting.DecodeApplyConfiguration(obj, wl); err != nil {
							return err
						}
						if firstReconcile && wl.Name == tc.failApplyOf {
							return errTest
						}
						if err := c.SubResource(subResourceName).Apply(ctx, obj, opts...); err != nil {
							return err
						}
						if !firstReconcile || wl.Name != tc.deactivateAfterTargetOf || !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadDeactivationTarget) {
							return nil
						}
						deactivated := &kueue.Workload{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(wl), deactivated); err != nil {
							return err
						}
						deactivated.Spec.Active = new(false)
						return c.Update(ctx, deactivated)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if firstReconcile && obj.GetName() == tc.failPatchOf {
							return errTest
						}
						if wl, ok := obj.(*kueue.Workload); ok && firstReconcile && wl.Name == tc.failDeactivationOf && !workload.IsActive(wl) {
							return errTest
						}
						if err := c.Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
						if !tc.reactivateAfterConfirmation || confirmed || obj.GetName() != testJobObject.Name+"-1" {
							return nil
						}
						confirmed = true
						reactivated := &kueue.Workload{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
							return err
						}
						reactivated.Spec.Active = new(true)
						return c.Update(ctx, reactivated)
					},
				}).
				Build()
			manager := Manager{Client: clnt, Clock: testingclock.NewFakeClock(now)}

			_, _, err := manager.EnsureWorkloadSlices(ctx, jobPodSets, testJobObject, testJobGVK)
			if tc.wantFirstConflict {
				if !apierrors.IsConflict(err) {
					t.Fatalf("First EnsureWorkloadSlices() error = %v, want a Conflict", err)
				}
			} else if diff := cmp.Diff(tc.wantFirstError, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("First EnsureWorkloadSlices() error (-want,+got):\n%s", diff)
			}
			firstReconcile = false
			if tc.reactivateBetweenReconciles {
				reactivated := &kueue.Workload{}
				if err := clnt.Get(ctx, client.ObjectKeyFromObject(tc.workloads[0]), reactivated); err != nil {
					t.Fatalf("Getting the slice: %v", err)
				}
				reactivated.Spec.Active = new(true)
				if err := clnt.Update(ctx, reactivated); err != nil {
					t.Fatalf("Reactivating the slice: %v", err)
				}
			}

			// Each later reconcile hands at most one workload being deleted to the job reconciler, so the chain needs one per replacement.
			for range len(tc.workloads) {
				if _, _, err := manager.EnsureWorkloadSlices(ctx, jobPodSets, testJobObject, testJobGVK); err != nil {
					t.Fatalf("EnsureWorkloadSlices() error = %v", err)
				}
				var deleting kueue.WorkloadList
				if err := clnt.List(ctx, &deleting); err != nil {
					t.Fatalf("Listing workloads: %v", err)
				}
				for i := range deleting.Items {
					if wl := &deleting.Items[i]; !wl.DeletionTimestamp.IsZero() {
						if err := workload.RemoveFinalizer(ctx, clnt, wl); err != nil {
							t.Fatalf("Removing the finalizer of %s: %v", wl.Name, err)
						}
					}
				}
			}

			var workloads kueue.WorkloadList
			if err := clnt.List(ctx, &workloads); err != nil {
				t.Fatalf("Listing workloads: %v", err)
			}
			gotFinished := make(map[string]string)
			gotActive := make(map[string]bool)
			for i := range workloads.Items {
				wl := &workloads.Items[i]
				gotActive[wl.Name] = workload.IsActive(wl)
				if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished); cond != nil && cond.Status == metav1.ConditionTrue {
					gotFinished[wl.Name] = cond.Reason
				}
			}
			if diff := cmp.Diff(tc.wantFinished, gotFinished, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Finished workloads (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantActive, gotActive); diff != "" {
				t.Errorf("spec.active of the remaining workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestEnsureWorkloadSlicesEvictedMarkedReplacement covers a replacement that a handover marked and failed to deactivate, and that is then evicted while it holds quota.
// The handover must be stopped or resumed before the job reconciler releases the quota of the replacement.
// Between reconciles, the job reconciler acts on the workload it was handed: it removes the finalizer of a workload being deleted, and releases the quota of an evicted one.
// The replacement is the same in each case unless the case sets its own.
func TestEnsureWorkloadSlicesEvictedMarkedReplacement(t *testing.T) {
	now := time.Now()
	slice := utiltestingapi.MakeWorkload(testJobObject.Name+"-1", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		Creation(now.Add(-5*time.Minute)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
		SimpleReserveQuota("default", "default", now).AdmittedAt(true, now)
	replacement := utiltestingapi.MakeWorkload(testJobObject.Name+"-2", testJobObject.Namespace).
		OwnerReference(testJobGVK, testJobObject.Name, string(testJobObject.UID)).
		Creation(now).
		Finalizers(kueue.ResourceInUseFinalizerName).
		Annotation(WorkloadSliceReplacementFor, string(workload.Key(slice.Obj()))).
		Annotation(WorkloadSliceDeactivatedForHandover, string(workload.Key(slice.Obj()))).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
		SimpleReserveQuota("default", "default", now).AdmittedAt(true, now).
		EvictedAt(now)
	jobPodSets := []kueue.PodSet{*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()}

	cases := map[string]struct {
		sliceActive  bool
		replacement  *utiltestingapi.WorkloadWrapper
		wantFinished map[string]string
		wantActive   map[string]bool
	}{
		// The user reactivated the slice, so the replacement is cancelled, as in a stopped handover.
		// Finished as out of sync instead, it would keep the name that the job's next replacement takes.
		"replacement of a reactivated slice is cancelled": {
			sliceActive: true,
			wantActive:  map[string]bool{testJobObject.Name + "-1": true},
		},
		// The slice stays deactivated, so the handover resumes: the replacement is deactivated, and the slice is finished.
		"handover to a replacement of a deactivated slice resumes": {
			wantFinished: map[string]string{testJobObject.Name + "-1": kueue.WorkloadSliceReplaced},
			wantActive:   map[string]bool{testJobObject.Name + "-1": false, testJobObject.Name + "-2": false},
		},
		// A stopped handover cancelled the replacement, and the user deactivated the slice again before the replacement was gone.
		// The cancelled replacement replaces nothing, so the slice is not finished as replaced by it.
		"cancelled replacement of a slice deactivated again does not resume the handover": {
			replacement: replacement.Clone().Active(false).DeletionTimestamp(now),
			wantActive:  map[string]bool{testJobObject.Name + "-1": false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			caseReplacement := replacement
			if tc.replacement != nil {
				caseReplacement = tc.replacement
			}
			clnt := testWorkloadClientBuilder().WithObjects(slice.Clone().Active(tc.sliceActive).Obj(), caseReplacement.Clone().Obj()).Build()
			manager := Manager{Client: clnt, Clock: testingclock.NewFakeClock(now)}

			for range 2 {
				got, _, err := manager.EnsureWorkloadSlices(ctx, jobPodSets, testJobObject, testJobGVK)
				if err != nil {
					t.Fatalf("EnsureWorkloadSlices() error = %v", err)
				}
				if got == nil {
					continue
				}
				handed := &kueue.Workload{}
				if err := clnt.Get(ctx, client.ObjectKeyFromObject(got), handed); err != nil {
					t.Fatalf("Getting the workload handed to the job reconciler: %v", err)
				}
				switch {
				case !handed.DeletionTimestamp.IsZero():
					if err := workload.RemoveFinalizer(ctx, clnt, handed); err != nil {
						t.Fatalf("Removing the finalizer of %s: %v", handed.Name, err)
					}
				case workload.IsEvicted(handed) && workload.HasQuotaReservation(handed):
					workload.UnsetQuotaReservationWithCondition(handed, "Pending", "Evicted by test", now)
					if err := clnt.Status().Update(ctx, handed); err != nil {
						t.Fatalf("Releasing the quota of %s: %v", handed.Name, err)
					}
				}
			}

			var workloads kueue.WorkloadList
			if err := clnt.List(ctx, &workloads); err != nil {
				t.Fatalf("Listing workloads: %v", err)
			}
			gotFinished := make(map[string]string)
			gotActive := make(map[string]bool)
			for i := range workloads.Items {
				wl := &workloads.Items[i]
				gotActive[wl.Name] = workload.IsActive(wl)
				if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished); cond != nil && cond.Status == metav1.ConditionTrue {
					gotFinished[wl.Name] = cond.Reason
				}
			}
			if diff := cmp.Diff(tc.wantFinished, gotFinished, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Finished workloads (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantActive, gotActive); diff != "" {
				t.Errorf("spec.active of the remaining workloads (-want,+got):\n%s", diff)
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

	type want struct {
		survivor     string
		keptAdmitted string
		deleted      string
		error        error
	}

	tests := map[string]struct {
		partialScaleUp    bool
		partialPreemption bool
		workloads         []kueue.Workload
		want              want
	}{
		"two admitted, keep newest": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*admitted(utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
			},
			want: want{survivor: "wl-b"},
		},
		"admitted + pending replacement, keep replacement": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			want: want{survivor: "wl-b", keptAdmitted: "wl-a"},
		},
		"evicted admitted + pending, keep pending and finish evicted": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).
					EvictedAt(now).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			want: want{survivor: "wl-b"},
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
			want: want{survivor: "wl-b"},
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
			want: want{survivor: "wl-b"},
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
			want: want{survivor: "wl-b"},
		},
		"all non-admitted non-evicted, keep newest": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			want: want{survivor: "wl-b"},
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
			want: want{survivor: ""},
		},
		"admitted + pending without replacement annotation, keep admitted": {
			workloads: []kueue.Workload{
				*admitted(utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now.Add(-time.Minute)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			want: want{survivor: "wl-a"},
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
			want: want{survivor: "wl-c", keptAdmitted: "wl-a"},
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
			want: want{survivor: "wl-d", keptAdmitted: "wl-c"},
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
			want: want{survivor: "wl-d", keptAdmitted: "wl-c"},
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
			want: want{survivor: "wl-a", deleted: "wl-b"},
		},
		"two pending slices created in the same second": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
				*utiltestingapi.MakeWorkload("wl-b", "ns").ResourceVersion("1").Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
			},
			want: want{survivor: "wl-b"},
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
			if diff := cmp.Diff(tc.want.error, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("normalizeActiveSlices() error (-want,+got):\n%s", diff)
			}
			gotName := ""
			if survivor != nil {
				gotName = survivor.Name
			}
			if gotName != tc.want.survivor {
				t.Errorf("normalizeActiveSlices() survivor = %q, want %q", gotName, tc.want.survivor)
			}

			for i := range tc.workloads {
				wl := &kueue.Workload{}
				err := clnt.Get(ctx, client.ObjectKeyFromObject(&tc.workloads[i]), wl)
				if tc.workloads[i].Name == tc.want.deleted {
					if !apierrors.IsNotFound(err) {
						t.Errorf("cancelled workload %q should be deleted, get error = %v", tc.workloads[i].Name, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("failed to get workload %s: %v", tc.workloads[i].Name, err)
				}
				kept := wl.Name == tc.want.survivor || wl.Name == tc.want.keptAdmitted
				if !kept && !workload.IsFinished(wl) {
					t.Errorf("workload %q should be finished but is not", wl.Name)
				}
			}
		})
	}
}

// TestNormalizeActiveSlicesDeletesWithdrawnReplacement covers the deletion of a scale-up replacement withdrawn by a pending partial preemption of its predecessor.
// The deletion is conditioned on the copy that was read, so it fails and a replacement admitted after that read keeps its finalizer.
// Removing the finalizer before the delete request would leave nothing to protect the reservation.
// A replacement that is already gone needs no deletion.
func TestNormalizeActiveSlicesDeletesWithdrawnReplacement(t *testing.T) {
	cases := map[string]struct {
		// beforeDelete runs on the stored replacement right before the deletion request reaches the fake API server.
		beforeDelete func(ctx context.Context, c client.WithWatch, replacement *kueue.Workload) error
		wantConflict bool
		// wantKept is whether the replacement still exists, admitted and protected, after the call.
		wantKept bool
	}{
		"ReplacementAdmittedBeforeDeletion": {
			beforeDelete: func(ctx context.Context, c client.WithWatch, replacement *kueue.Workload) error {
				replacement.Status.Admission = utiltestingapi.MakeAdmission("cq").Obj()
				return c.Status().Update(ctx, replacement)
			},
			wantConflict: true,
			wantKept:     true,
		},
		"ReplacementGoneBeforeDeletion": {
			beforeDelete: func(ctx context.Context, c client.WithWatch, replacement *kueue.Workload) error {
				replacement.Finalizers = nil
				if err := c.Update(ctx, replacement); err != nil {
					return err
				}
				return c.Delete(ctx, replacement)
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			now := time.Now()
			admission := utiltestingapi.MakeAdmission("cq").PodSets(
				utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Count(3).Obj(),
			).Obj()
			admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: new(int32(1))}
			predecessor := utiltestingapi.MakeWorkload("wl-a", "ns").
				Creation(now.Add(-time.Minute)).
				Annotation(constants.PartialPreemptionAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(admission, now).
				Obj()
			replacement := utiltestingapi.MakeWorkload("wl-b", "ns").
				Creation(now).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Annotation(WorkloadSliceReplacementFor, "ns/wl-a").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").Obj()).
				Obj()
			testSchema := runtime.NewScheme()
			_ = kueue.AddToScheme(testSchema)
			hookRan := false
			clnt := fake.NewClientBuilder().
				WithScheme(testSchema).
				WithStatusSubresource(&kueue.Workload{}).
				WithObjects(predecessor, replacement).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if !hookRan && obj.GetName() == replacement.Name {
							hookRan = true
							stored := &kueue.Workload{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
								return err
							}
							if err := tc.beforeDelete(ctx, c, stored); err != nil {
								return err
							}
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).
				Build()
			var read kueue.WorkloadList
			if err := clnt.List(ctx, &read); err != nil {
				t.Fatalf("Listing workloads: %v", err)
			}

			_, err := normalizeActiveSlices(ctx, clnt, testingclock.NewFakeClock(now), sortAndFilterNotFinishedWorkloads(read.Items))
			if !hookRan {
				t.Fatal("normalizeActiveSlices() did not request the deletion of the withdrawn replacement")
			}
			if gotConflict := apierrors.IsConflict(err); gotConflict != tc.wantConflict || (!gotConflict && err != nil) {
				t.Errorf("normalizeActiveSlices() error = %v, want a Conflict: %v", err, tc.wantConflict)
			}
			got := &kueue.Workload{}
			err = clnt.Get(ctx, client.ObjectKeyFromObject(replacement), got)
			if !tc.wantKept {
				if !apierrors.IsNotFound(err) {
					t.Errorf("Getting the replacement returned %v, want NotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Getting the replacement: %v", err)
			}
			if got.Status.Admission == nil || !got.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(got, kueue.ResourceInUseFinalizerName) {
				t.Errorf("The admitted replacement lost its protection: admission %v, deletionTimestamp %v, finalizers %v", got.Status.Admission, got.DeletionTimestamp, got.Finalizers)
			}
		})
	}
}

func TestFinishReplacedWorkloadSlices(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	errFinishTest := errors.New("test error")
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
		// wantInactive lists the workloads whose spec.active is false after the call.
		wantInactive []string
		// wantCallerInactive is whether the copy of the replacement that the caller passed is deactivated.
		wantCallerInactive bool
		// reactivateAfterPatch reactivates the named workload right after the first patch of it reaches the fake API server.
		reactivateAfterPatch string
		// failPatchOf names the workload whose patch fails with errFinishTest.
		failPatchOf string
		wantErr     error
	}{
		// The replacement cannot be deactivated, so the error is returned and the predecessor is not finished.
		"handover error is returned": {
			workloads:    []*kueue.Workload{old.Clone().Active(false).Obj(), admitted.Obj()},
			failPatchOf:  "new",
			wantErr:      errFinishTest,
			wantInactive: []string{"old"},
		},
		"single slice": {workloads: []*kueue.Workload{old.Obj()}},
		// The predecessor was deactivated after the scheduler picked the replacement, and the replacement was admitted.
		// The replacement becomes the job's workload, so it is deactivated before the predecessor is finished.
		"admitted replacement of a deactivated predecessor is deactivated": {
			workloads:          []*kueue.Workload{old.Clone().Active(false).Obj(), admitted.Obj()},
			wantFinished:       []string{"old"},
			wantInactive:       []string{"old", "new"},
			wantCallerInactive: true,
		},
		// The deactivation is carried down the chain before any slice in it is finished.
		// The list returns "last" and "mid" before "old", so the order of the list is not that order.
		"deactivation of the first slice in a chain reaches the last replacement": {
			workloads: []*kueue.Workload{
				old.Clone().Active(false).Obj(),
				admitted.Clone().Name("mid").Obj(),
				admitted.Clone().Name("last").
					Annotation(WorkloadSliceReplacementFor, "ns/mid").Obj(),
			},
			wantFinished: []string{"old", "mid"},
			wantInactive: []string{"old", "mid", "last"},
		},
		// An earlier reconcile deactivated the replacement but did not finish the predecessor, and both were evicted since.
		"predecessor of a deactivated and evicted replacement is finished": {
			workloads:          []*kueue.Workload{old.Clone().Active(false).EvictedAt(now).Obj(), admitted.Clone().Active(false).EvictedAt(now).Obj()},
			wantFinished:       []string{"old"},
			wantInactive:       []string{"old", "new"},
			wantCallerInactive: true,
		},
		// A user reactivates the predecessor after its deactivation was confirmed, and before it is finished.
		// The job refers to the newest prebuilt slice by name, so the predecessor is finished anyway, and the replacement stays deactivated.
		"predecessor reactivated during the handover is still finished": {
			workloads:            []*kueue.Workload{old.Clone().Active(false).Obj(), admitted.Obj()},
			reactivateAfterPatch: "old",
			wantFinished:         []string{"old"},
			wantInactive:         []string{"new"},
			wantCallerInactive:   true,
		},
		// The oldest slice of a deactivated chain names a slice that is not listed, and the list returns the chain in reverse order: "a", "m", then "x".
		// The ordering stops at the slice that is not listed, so "x" comes first, and its deactivation reaches the last replacement "a".
		"deactivation reaches the end of a chain listed in reverse order whose oldest slice names an unlisted slice": {
			workloads: []*kueue.Workload{
				admitted.Clone().Name("x").Active(false).Annotation(WorkloadSliceReplacementFor, "ns/gone").Obj(),
				admitted.Clone().Name("m").Annotation(WorkloadSliceReplacementFor, "ns/x").Obj(),
				admitted.Clone().Name("a").Annotation(WorkloadSliceReplacementFor, "ns/m").Obj(),
			},
			wantFinished: []string{"x", "m"},
			wantInactive: []string{"x", "m", "a"},
		},
		// References that form a cycle name no first slice, so the ordering stops after as many steps as there are slices.
		"slice that names itself as the slice it replaces": {
			workloads: []*kueue.Workload{
				admitted.Clone().Name("self").Annotation(WorkloadSliceReplacementFor, "ns/self").Obj(),
			},
			wantFinished: []string{"self"},
		},
		"slices that name each other as the slice they replace": {
			workloads: []*kueue.Workload{
				admitted.Clone().Name("a").Annotation(WorkloadSliceReplacementFor, "ns/b").Obj(),
				admitted.Clone().Name("b").Annotation(WorkloadSliceReplacementFor, "ns/c").Obj(),
				admitted.Clone().Name("c").Annotation(WorkloadSliceReplacementFor, "ns/a").Obj(),
			},
			wantFinished: []string{"a", "b", "c"},
		},
		// A slice that is already finished as replaced is not deactivating anything.
		"deactivation of an already finished predecessor is ignored": {
			workloads:    []*kueue.Workload{old.Clone().Active(false).Condition(finished(kueue.WorkloadSliceReplaced)).Obj(), admitted.Obj()},
			wantInactive: []string{"old"},
		},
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
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == tc.failPatchOf {
							return errFinishTest
						}
						if err := c.Patch(ctx, obj, patch, opts...); err != nil || obj.GetName() != tc.reactivateAfterPatch {
							return err
						}
						tc.reactivateAfterPatch = ""
						reactivated := &kueue.Workload{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(obj), reactivated); err != nil {
							return err
						}
						reactivated.Spec.Active = new(true)
						return c.Update(ctx, reactivated)
					},
				}).
				Build()
			clk := testingclock.NewFakeClock(now)
			caller := pending.Clone().Obj()

			if diff := cmp.Diff(tc.wantErr, FinishReplacedWorkloadSlices(ctx, cl, clk, caller), cmpopts.EquateErrors()); diff != "" {
				t.Errorf("FinishReplacedWorkloadSlices() error (-want,+got):\n%s", diff)
			}
			if gotCallerInactive := !workload.IsActive(caller); gotCallerInactive != tc.wantCallerInactive {
				t.Errorf("The copy of the caller is inactive: %v, want %v", gotCallerInactive, tc.wantCallerInactive)
			}

			wantFinished := sets.New(tc.wantFinished...)
			gotInactive := sets.New[string]()
			for _, o := range objects {
				want := o.(*kueue.Workload)
				got := &kueue.Workload{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(want), got); err != nil {
					t.Fatal(err)
				}
				if !workload.IsActive(got) {
					gotInactive.Insert(got.Name)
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
			if diff := cmp.Diff(sets.New(tc.wantInactive...), gotInactive); diff != "" {
				t.Errorf("Inactive workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestReplacedWorkloadSlice(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	type args struct {
		wl   *workload.Info
		snap *schdcache.Snapshot
	}
	type want struct {
		wl      *workload.Info
		targets []*preemption.Target
	}

	tests := map[string]struct {
		featureGates map[featuregate.Feature]bool
		args         args
		want         want
	}{
		"FeatureNotEnabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"EdgeCase_WorkloadIsNil": {},
		"EdgeCase_SnapshotIsNil": {
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").Obj()),
			},
		},
		"WorkloadWithoutReplacementAnnotation": {
			args: args{
				wl:   workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").Obj()),
				snap: &schdcache.Snapshot{},
			},
		},
		"ReplacedWorkloadIsNotFound_MissingClusterQueue": {
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-new", "default").
					Annotation(WorkloadSliceReplacementFor, "test-old").
					Obj()),
				snap: &schdcache.Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*schdcache.CohortSnapshot{},
						map[kueue.ClusterQueueReference]*schdcache.ClusterQueueSnapshot{}),
				},
			},
		},
		"EdgeCase_ReplacedWorkloadIsNotFound_NotInClusterQueue": {
			args: args{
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
		},
		"ReplacedWorkloadIsFound": {
			args: args{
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
			},
			want: want{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-old", "default").Obj()),
				targets: []*preemption.Target{
					{WorkloadInfo: workload.NewInfo(log, utiltestingapi.MakeWorkload("test-old", "default").Obj())},
				},
			},
		},
		"CrossNamespaceReplacementIsRejected": {
			args: args{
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
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tt.featureGates)
			targets, wl := ReplacedWorkloadSlice(tt.args.wl, tt.args.snap)
			if diff := cmp.Diff(tt.want.targets, targets, cmpopts.IgnoreUnexported(preemption.Target{})); diff != "" {
				t.Errorf("ReplacedWorkloadSlice() targets (+want,-got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.want.wl, wl); diff != "" {
				t.Errorf("ReplacedWorkloadSlice() workload (+want,-got):\n%s", diff)
			}
		})
	}
}

func TestPendingReplacementOfDeactivatedSlice(t *testing.T) {
	probe := utiltestingapi.MakeWorkload("test-new", "default").
		Annotation(WorkloadSliceReplacementFor, "default/test-old").
		Obj()
	activePredecessor := utiltestingapi.MakeWorkload("test-old", "default").Obj()
	deactivatedPredecessor := utiltestingapi.MakeWorkload("test-old", "default").Active(false).Obj()

	tests := map[string]struct {
		featureGates map[featuregate.Feature]bool
		wl           *kueue.Workload
		objects      []client.Object
		want         bool
		// wantNoRead is whether the predecessor must not be read.
		wantNoRead bool
	}{
		// With the gate off, the scheduler admits the probe as before, even if its predecessor is deactivated.
		"FeatureNotEnabled_DeactivatedPredecessor": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			wl:           probe,
			objects:      []client.Object{deactivatedPredecessor},
		},
		"WorkloadWithoutReplacementAnnotation": {
			wl:      utiltestingapi.MakeWorkload("test-new", "default").Obj(),
			objects: []client.Object{deactivatedPredecessor},
		},
		"PredecessorNotFound": {
			wl: probe,
		},
		// A reference without a namespace separator names no workload, so nothing is read.
		"MalformedReplacementIsIgnored": {
			wl: utiltestingapi.MakeWorkload("test-new", "default").
				Annotation(WorkloadSliceReplacementFor, "default").
				Obj(),
			objects:    []client.Object{utiltestingapi.MakeWorkload("default", "default").Active(false).Obj()},
			wantNoRead: true,
		},
		"CrossNamespaceReplacementIsIgnored": {
			wl: utiltestingapi.MakeWorkload("test-new", "other-ns").
				Annotation(WorkloadSliceReplacementFor, "default/test-old").
				Obj(),
			objects: []client.Object{deactivatedPredecessor},
		},
		"ActivePredecessor": {
			wl:      probe,
			objects: []client.Object{activePredecessor},
		},
		"DeactivatedPredecessor": {
			wl:      probe,
			objects: []client.Object{deactivatedPredecessor},
			want:    true,
		},
		// A replacement that already holds a reservation was admitted against the predecessor, for example before a second pass.
		"ReservedReplacementOfDeactivatedPredecessor": {
			wl:      utiltestingapi.MakeWorkload("test-new", "default").Annotation(WorkloadSliceReplacementFor, "default/test-old").SimpleReserveQuota("default", "default", time.Now()).Obj(),
			objects: []client.Object{deactivatedPredecessor},
		},
		// A replaced predecessor holds no quota, so its deactivation must not block the slice that replaced it.
		"DeactivatedFinishedPredecessor": {
			wl: probe,
			objects: []client.Object{
				utiltestingapi.MakeWorkload("test-old", "default").
					Active(false).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadFinished,
						Status: metav1.ConditionTrue,
						Reason: kueue.WorkloadSliceReplaced,
					}).
					Obj(),
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tt.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			reads := 0
			clnt := testWorkloadClientBuilder().
				WithObjects(tt.objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						reads++
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()
			got, err := PendingReplacementOfDeactivatedSlice(ctx, clnt, tt.wl)
			if err != nil {
				t.Fatalf("PendingReplacementOfDeactivatedSlice() error = %v", err)
			}
			if tt.wantNoRead && reads != 0 {
				t.Errorf("PendingReplacementOfDeactivatedSlice() read %d workloads, want none", reads)
			}
			if got != tt.want {
				t.Errorf("PendingReplacementOfDeactivatedSlice() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestReplacesDeactivatedSlice covers what sets it apart from PendingReplacementOfDeactivatedSlice: it also holds for a replacement that reserved quota.
// The cases that it shares are in TestPendingReplacementOfDeactivatedSlice.
func TestReplacesDeactivatedSlice(t *testing.T) {
	errTest := errors.New("test error")
	reservedReplacement := utiltestingapi.MakeWorkload("test-new", "default").
		Annotation(WorkloadSliceReplacementFor, "default/test-old").
		SimpleReserveQuota("default", "default", time.Now()).
		Obj()

	tests := map[string]struct {
		objects []client.Object
		getErr  error
		want    bool
		wantErr error
	}{
		"ReservedReplacementOfDeactivatedPredecessor": {
			objects: []client.Object{utiltestingapi.MakeWorkload("test-old", "default").Active(false).Obj()},
			want:    true,
		},
		"ReservedReplacementOfActivePredecessor": {
			objects: []client.Object{utiltestingapi.MakeWorkload("test-old", "default").Obj()},
		},
		"ReservedReplacementOfDeactivatedFinishedPredecessor": {
			objects: []client.Object{
				utiltestingapi.MakeWorkload("test-old", "default").
					Active(false).
					Condition(metav1.Condition{Type: kueue.WorkloadFinished, Status: metav1.ConditionTrue, Reason: kueue.WorkloadSliceReplaced}).
					Obj(),
			},
		},
		"PredecessorCannotBeRead": {
			objects: []client.Object{utiltestingapi.MakeWorkload("test-old", "default").Active(false).Obj()},
			getErr:  errTest,
			wantErr: errTest,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clnt := testWorkloadClientBuilder().
				WithObjects(tt.objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tt.getErr != nil {
							return tt.getErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()
			got, err := ReplacesDeactivatedSlice(ctx, clnt, reservedReplacement)
			if diff := cmp.Diff(tt.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ReplacesDeactivatedSlice() error (-want,+got):\n%s", diff)
			}
			if got != tt.want {
				t.Errorf("ReplacesDeactivatedSlice() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestScaledDown(t *testing.T) {
	type args struct {
		oldCounts workload.PodSetsCounts
		newCounts workload.PodSetsCounts
	}
	tests := map[string]struct {
		args args
		want bool
	}{
		"EmptyCounts": {},
		"OnePodSetScaledDown": {
			args: args{
				oldCounts: workload.PodSetsCounts{
					"foo": 3,
					"bar": 5,
				},
				newCounts: workload.PodSetsCounts{
					"foo": 3,
					"bar": 4,
				},
			},
			want: true,
		},
		"AllPodSetsScaledDown": {
			args: args{
				oldCounts: workload.PodSetsCounts{
					"foo": 3,
					"bar": 5,
				},
				newCounts: workload.PodSetsCounts{
					"foo": 2,
					"bar": 4,
				},
			},
			want: true,
		},
		"OnePodSetScaledDownAndOnePodSetScaledUp": {
			args: args{
				oldCounts: workload.PodSetsCounts{
					"foo": 3,
					"bar": 5,
				},
				newCounts: workload.PodSetsCounts{
					"foo": 2,
					"bar": 6,
				},
			},
		},
		// Edge cases.
		"ExtraneousPodSetScaledUp": {
			args: args{
				oldCounts: workload.PodSetsCounts{
					"foo": 3,
					"bar": 5,
				},
				newCounts: workload.PodSetsCounts{
					"foo": 2,
					"baz": 6, // <-- extraneous
				},
			},
			want: true,
		},
		"ExtraneousPodSetScaledDown": {
			args: args{
				oldCounts: workload.PodSetsCounts{
					"foo": 3,
					"bar": 5,
				},
				newCounts: workload.PodSetsCounts{
					"foo": 2,
					"baz": 1, // <-- extraneous
				},
			},
			want: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := ScaledDown(tt.args.oldCounts, tt.args.newCounts); got != tt.want {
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
