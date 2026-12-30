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
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
)

func TestMultiKueueAdapterSyncJob(t *testing.T) {
	dsKey := types.NamespacedName{Name: testDS, Namespace: testNS}
	errRejected := apierrors.NewForbidden(
		disaggregatedsetv1.GroupVersion.WithResource("disaggregatedsets").GroupResource(), testDS, errors.New("rejected"))
	errAlreadyExists := apierrors.NewAlreadyExists(
		disaggregatedsetv1.GroupVersion.WithResource("disaggregatedsets").GroupResource(), testDS)
	errUnavailable := apierrors.NewServiceUnavailable("worker unavailable")

	baseDS := testingds.MakeDisaggregatedSet(testDS, testNS).Queue("lq").Slices(2)
	prefill := testingds.MakeRole("prefill").Replicas(2)
	decode := testingds.MakeRole("decode").WithLeader().Size(3)
	managerDS := baseDS.Clone().UID("manager-uid").Roles(prefill, decode)
	// The worker assigns its own UID to the remote copy.
	workerDS := baseDS.Clone().UID("worker-uid").
		Label(kueue.MultiKueueOriginLabel, "origin1").
		Annotation(kueue.MultiKueueOriginUIDAnnotation, "manager-uid")
	unchangedWorkerDS := workerDS.Clone().Roles(prefill, decode)

	withMaxConcurrentSlices := func(ds *disaggregatedsetv1.DisaggregatedSet) *disaggregatedsetv1.DisaggregatedSet {
		ds.Spec.RolloutStrategy = &disaggregatedsetv1.DisaggregatedSetRolloutStrategy{
			MaxConcurrentSlices: new(intstr.FromInt32(1)),
		}
		return ds
	}

	withSlicesCanary := func(ds *disaggregatedsetv1.DisaggregatedSet, percent int32) *disaggregatedsetv1.DisaggregatedSet {
		ds.Spec.RolloutStrategy = &disaggregatedsetv1.DisaggregatedSetRolloutStrategy{
			Canary: &disaggregatedsetv1.DisaggregatedSetCanary{
				Dimension: disaggregatedsetv1.CanaryDimensionSlices,
				Percent:   new(percent),
			},
		}
		return ds
	}

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		managerDS    *disaggregatedsetv1.DisaggregatedSet
		workerDS     *disaggregatedsetv1.DisaggregatedSet
		// concurrentWorkerDS is created on the worker just before the adapter
		// creates the remote DisaggregatedSet.
		concurrentWorkerDS *disaggregatedsetv1.DisaggregatedSet
		// createErr is returned by every create on the worker.
		createErr error
		// rolesPatchErr is returned by every patch of the roles on the worker.
		rolesPatchErr error
		// slicesPatchErr is returned by every patch on the worker that changes the
		// slices without the rollout strategy.
		slicesPatchErr error
		wantErr        error
		// slice is the index of the slice whose Workload is synced.
		slice        int32
		wantWorkerDS *disaggregatedsetv1.DisaggregatedSet
	}{
		"creates the remote DisaggregatedSet": {
			managerDS:    managerDS.Clone().RoleStatus("prefill", 1).Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().UID("").Obj(),
		},
		"does not copy the annotations of the manager DisaggregatedSet controller": {
			managerDS: managerDS.Clone().
				Annotation(disaggregatedsetv1.RevisionHashVersionAnnotationKey, disaggregatedsetv1.RevisionHashVersion).
				Annotation(disaggregatedsetv1.MaxUnavailableAnnotationKey, `{"prefill":1}`).
				Annotation(disaggregatedsetv1.AutoComputeDomainAnnotationKey, "enabled").
				Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().UID("").
				Annotation(disaggregatedsetv1.AutoComputeDomainAnnotationKey, "enabled").
				Obj(),
		},
		"tolerates a remote DisaggregatedSet created for another slice": {
			managerDS:          managerDS.Clone().Obj(),
			concurrentWorkerDS: unchangedWorkerDS.Clone().Obj(),
			createErr:          errAlreadyExists,
			wantWorkerDS:       unchangedWorkerDS.Clone().Obj(),
		},
		"syncs a remote DisaggregatedSet created for another slice from an older spec": {
			managerDS: baseDS.Clone().UID("manager-uid").Slices(3).
				Roles(prefill.Clone().Image("new"), decode).Obj(),
			concurrentWorkerDS: unchangedWorkerDS.Clone().Obj(),
			createErr:          errAlreadyExists,
			wantWorkerDS:       workerDS.Clone().Slices(3).Roles(prefill.Clone().Image("new"), decode).Obj(),
		},
		"retries when another DisaggregatedSet with the same name is created concurrently": {
			managerDS:          managerDS.Clone().UID("new-manager-uid").Obj(),
			concurrentWorkerDS: unchangedWorkerDS.Clone().Obj(),
			createErr:          errAlreadyExists,
			wantErr:            errAlreadyExists,
			wantWorkerDS:       unchangedWorkerDS.Clone().Obj(),
		},
		"fails when the worker rejects the create": {
			managerDS: managerDS.Clone().Obj(),
			createErr: errUnavailable,
			wantErr:   errUnavailable,
		},
		"fails when the local DisaggregatedSet is missing": {
			wantErr: apierrors.NewNotFound(disaggregatedsetv1.GroupVersion.WithResource("disaggregatedsets").GroupResource(), testDS),
		},
		"keeps an unchanged remote DisaggregatedSet": {
			managerDS:    managerDS.Clone().Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().Obj(),
		},
		"removes slices from the remote DisaggregatedSet": {
			managerDS:    managerDS.Clone().Slices(1).Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().Slices(1).Obj(),
		},
		"adds slices to the remote DisaggregatedSet": {
			managerDS:    managerDS.Clone().Slices(3).Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().Slices(3).Obj(),
		},
		"copies a changed template together with the rollout strategy": {
			managerDS: withMaxConcurrentSlices(baseDS.Clone().UID("manager-uid").
				Roles(prefill.Clone().Image("new"), decode.Clone().Image("new")).Obj()),
			workerDS: unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: withMaxConcurrentSlices(workerDS.Clone().
				Roles(prefill.Clone().Image("new"), decode.Clone().Image("new")).Obj()),
		},
		"does not copy the role replicas": {
			managerDS: baseDS.Clone().UID("manager-uid").
				Roles(prefill.Clone().Replicas(0), decode.Clone().Replicas(0)).Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().Obj(),
		},
		"does not copy the spec when the roles differ": {
			managerDS:    baseDS.Clone().UID("manager-uid").Roles(prefill.Clone().Image("new")).Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().Obj(),
		},
		"scales the slices but keeps the templates with MultiKueueRemoteSpecSync disabled": {
			featureGates: map[featuregate.Feature]bool{features.MultiKueueRemoteSpecSync: false},
			managerDS: baseDS.Clone().UID("manager-uid").Slices(3).
				Roles(prefill.Clone().Image("new"), decode).Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			wantWorkerDS: unchangedWorkerDS.Clone().Slices(3).Obj(),
		},
		"scales the slices when the worker rejects the templates": {
			managerDS: baseDS.Clone().UID("manager-uid").Slices(1).
				Roles(prefill.Clone().Image("new"), decode).Obj(),
			workerDS:      unchangedWorkerDS.Clone().Obj(),
			rolesPatchErr: errRejected,
			wantWorkerDS:  unchangedWorkerDS.Clone().Slices(1).Obj(),
		},
		"scales the slices together with the canary that LWS requires to be finished first": {
			managerDS:      withSlicesCanary(managerDS.Clone().Slices(3).Obj(), 100),
			workerDS:       withSlicesCanary(unchangedWorkerDS.Clone().Obj(), 50),
			slicesPatchErr: errRejected,
			wantWorkerDS:   withSlicesCanary(unchangedWorkerDS.Clone().Slices(3).Obj(), 100),
		},
		"tolerates a worker that rejects the slices with MultiKueueRemoteSpecSync disabled": {
			featureGates:   map[featuregate.Feature]bool{features.MultiKueueRemoteSpecSync: false},
			managerDS:      withSlicesCanary(managerDS.Clone().Slices(3).Obj(), 100),
			workerDS:       withSlicesCanary(unchangedWorkerDS.Clone().Obj(), 50),
			slicesPatchErr: errRejected,
			wantWorkerDS:   withSlicesCanary(unchangedWorkerDS.Clone().Obj(), 50),
		},
		"fails for the slice that a worker rejecting the slices lacks": {
			featureGates:   map[featuregate.Feature]bool{features.MultiKueueRemoteSpecSync: false},
			managerDS:      withSlicesCanary(managerDS.Clone().Slices(3).Obj(), 100),
			workerDS:       withSlicesCanary(unchangedWorkerDS.Clone().Obj(), 50),
			slicesPatchErr: errRejected,
			slice:          2,
			wantErr:        errSliceNotOnWorker,
			wantWorkerDS:   withSlicesCanary(unchangedWorkerDS.Clone().Obj(), 50),
		},
		"tolerates the Workload of a slice that is scaled down": {
			managerDS:    managerDS.Clone().Slices(1).Obj(),
			workerDS:     unchangedWorkerDS.Clone().Obj(),
			slice:        1,
			wantWorkerDS: unchangedWorkerDS.Clone().Slices(1).Obj(),
		},
		"deletes the remote DisaggregatedSet of an earlier one with the same name": {
			managerDS: managerDS.Clone().UID("new-manager-uid").Obj(),
			workerDS:  unchangedWorkerDS.Clone().Obj(),
			wantErr:   errStaleRemote,
		},
		"retries when the worker is unavailable": {
			managerDS: baseDS.Clone().UID("manager-uid").
				Roles(prefill.Clone().Image("new"), decode).Obj(),
			workerDS:      unchangedWorkerDS.Clone().Obj(),
			rolesPatchErr: errUnavailable,
			wantErr:       errUnavailable,
			wantWorkerDS:  unchangedWorkerDS.Clone().Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)

			managerBuilder := utiltesting.NewClientBuilder(disaggregatedsetv1.AddToScheme)
			if tc.managerDS != nil {
				managerBuilder = managerBuilder.WithObjects(tc.managerDS)
			}
			workerBuilder := utiltesting.NewClientBuilder(disaggregatedsetv1.AddToScheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if tc.concurrentWorkerDS != nil {
							if err := c.Create(ctx, tc.concurrentWorkerDS.DeepCopy()); err != nil {
								return err
							}
						}
						if tc.createErr != nil {
							return tc.createErr
						}
						return c.Create(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						data, err := patch.Data(obj)
						if err != nil {
							return err
						}
						if tc.rolesPatchErr != nil && bytes.Contains(data, []byte(`"roles"`)) {
							return tc.rolesPatchErr
						}
						if tc.slicesPatchErr != nil && bytes.Contains(data, []byte(`"slices"`)) && !bytes.Contains(data, []byte(`"rolloutStrategy"`)) {
							return tc.slicesPatchErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			if tc.workerDS != nil {
				workerBuilder = workerBuilder.WithObjects(tc.workerDS)
			}
			workerClient := workerBuilder.Build()

			deferred, err := (&multiKueueAdapter{}).SyncJob(ctx, managerBuilder.Build(), workerClient, dsKey, GetWorkloadName("manager-uid", testDS, tc.slice), "origin1")
			if !errors.Is(err, tc.wantErr) && (!apierrors.IsNotFound(tc.wantErr) || !apierrors.IsNotFound(err)) {
				t.Errorf("Unexpected error: want %v, got %v", tc.wantErr, err)
			}
			if deferred {
				t.Error("Unexpected deferred sync")
			}

			var gotWorkerDS *disaggregatedsetv1.DisaggregatedSet
			got := &disaggregatedsetv1.DisaggregatedSet{}
			if err := workerClient.Get(ctx, dsKey, got); err == nil {
				gotWorkerDS = got
			} else if !apierrors.IsNotFound(err) {
				t.Fatalf("Could not get the remote DisaggregatedSet: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkerDS, gotWorkerDS,
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
			); diff != "" {
				t.Errorf("Unexpected remote DisaggregatedSet (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterDeleteRemoteObject(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	dsKey := types.NamespacedName{Name: testDS, Namespace: testNS}
	workerClient := utiltesting.NewClientBuilder(disaggregatedsetv1.AddToScheme).
		WithObjects(testingds.MakeDisaggregatedSet(testDS, testNS).Obj()).
		Build()
	// The second delete finds no object.
	for range 2 {
		if err := (&multiKueueAdapter{}).DeleteRemoteObject(ctx, nil, workerClient, dsKey); err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		if err := workerClient.Get(ctx, dsKey, &disaggregatedsetv1.DisaggregatedSet{}); !apierrors.IsNotFound(err) {
			t.Fatalf("Expected the remote DisaggregatedSet to be deleted, got error: %v", err)
		}
	}
}

func TestMultiKueueAdapterWorkloads(t *testing.T) {
	const originUID = "manager-uid"
	remoteDS := testingds.MakeDisaggregatedSet(testDS, testNS).UID("worker-uid").
		Label(kueue.MultiKueueOriginLabel, "origin1").
		Annotation(kueue.MultiKueueOriginUIDAnnotation, originUID)
	defaultedSlices := remoteDS.Clone().Roles(testingds.MakeRole("prefill")).Obj()
	defaultedSlices.Spec.Slices = nil

	cases := map[string]struct {
		obj      runtime.Object
		wantKeys []types.NamespacedName
		wantErr  error
	}{
		"one Workload per slice, named after the manager UID": {
			obj: remoteDS.Clone().Slices(2).Roles(testingds.MakeRole("prefill")).Obj(),
			wantKeys: []types.NamespacedName{
				{Name: GetWorkloadName(originUID, testDS, 0), Namespace: testNS},
				{Name: GetWorkloadName(originUID, testDS, 1), Namespace: testNS},
			},
		},
		"slices unset": {
			obj:      defaultedSlices,
			wantKeys: []types.NamespacedName{{Name: GetWorkloadName(originUID, testDS, 0), Namespace: testNS}},
		},
		"every role scaled to zero": {
			obj: remoteDS.Clone().Slices(2).Roles(testingds.MakeRole("prefill").Replicas(0)).Obj(),
		},
		"no origin UID": {
			obj:     testingds.MakeDisaggregatedSet(testDS, testNS).Obj(),
			wantErr: errMissingOriginUID,
		},
		"another kind": {
			obj:     &kueue.Workload{},
			wantErr: errNotDisaggregatedSet,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			adapter := &multiKueueAdapter{}
			gotKeys, err := adapter.WorkloadKeysFor(tc.obj)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantKeys, gotKeys, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected keys (-want,+got):\n%s", diff)
			}
			if tc.wantErr != nil {
				return
			}
			c := utiltesting.NewClientBuilder(disaggregatedsetv1.AddToScheme).WithRuntimeObjects(tc.obj).Build()
			gotCount, err := adapter.GetExpectedWorkloadCount(ctx, c, types.NamespacedName{Name: testDS, Namespace: testNS})
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if diff := cmp.Diff(len(tc.wantKeys), gotCount); diff != "" {
				t.Errorf("Unexpected Workload count (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterGetWorkloadIndex(t *testing.T) {
	cases := map[string]struct {
		wl   *kueue.Workload
		want int
	}{
		"slice index": {
			wl:   utiltestingapi.MakeWorkload("wl", testNS).Annotation(controllerconstants.ComponentWorkloadIndexAnnotation, "3").Obj(),
			want: 3,
		},
		"invalid index": {
			wl:   utiltestingapi.MakeWorkload("wl", testNS).Annotation(controllerconstants.ComponentWorkloadIndexAnnotation, "x").Obj(),
			want: -1,
		},
		"no annotation": {
			wl:   utiltestingapi.MakeWorkload("wl", testNS).Obj(),
			want: -1,
		},
		"nil Workload": {
			want: -1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, (&multiKueueAdapter{}).GetWorkloadIndex(tc.wl)); diff != "" {
				t.Errorf("Unexpected index (-want,+got):\n%s", diff)
			}
		})
	}
}
