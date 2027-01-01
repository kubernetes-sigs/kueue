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

package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/recorder"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func TestCreatePredicate(t *testing.T) {
	cases := map[string]struct {
		object client.Object
		want   bool
	}{
		"non-workload (ClusterQueue) passes through": {
			object: &kueue.ClusterQueue{},
			want:   true,
		},
		"pending workload does not trigger reconcile": {
			object: utiltestingapi.MakeWorkload("wl-pending", "default").Obj(),
			want:   false,
		},
		// Simulates a workload admitted during the informer watch gap that
		// appears for the first time via a relist-driven Create event.
		"admitted workload triggers reconcile (relist scenario)": {
			object: utiltestingapi.MakeWorkload("wl-admitted", "default").
				Admission(&kueue.Admission{ClusterQueue: "test-cq"}).
				AdmittedAt(true, time.Now().Add(-time.Second)).
				Obj(),
			want: true,
		},
		"admitted-and-finished workload does not trigger reconcile": {
			object: utiltestingapi.MakeWorkload("wl-finished", "default").
				Admission(&kueue.Admission{ClusterQueue: "test-cq"}).
				AdmittedAt(true, time.Now().Add(-time.Second)).
				Finished().
				Obj(),
			want: false,
		},
	}

	// recorder.New() creates a non-running recorder;
	// RecordWorkloadState() is a no-op when running == false.
	rec := recorder.New(time.Minute)
	r := &reconciler{
		admissionTime: map[types.UID]time.Time{},
		recorder:      rec,
		clock:         behavioral.RealClock,
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := r.Create(event.CreateEvent{Object: tc.object})
			if got != tc.want {
				t.Errorf("Create() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReconcilePartialPreemption(t *testing.T) {
	cases := map[string]struct {
		count         int32
		retainedCount *int32
		wantCount     int32
		wantCPU       string
	}{
		"shrinks to the retained count":                            {count: 4, retainedCount: ptr.To[int32](2), wantCount: 2, wantCPU: "100m"},
		"leaves an assignment already at the retained count alone": {count: 2, retainedCount: ptr.To[int32](2), wantCount: 2, wantCPU: "200m"},
		"leaves an assignment without a pending request alone":     {count: 4, retainedCount: nil, wantCount: 4, wantCPU: "200m"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			psa := kueue.PodSetAssignment{
				Name:          kueue.DefaultPodSetName,
				Count:         ptr.To(tc.count),
				ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
			}
			if tc.retainedCount != nil {
				psa.PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: tc.retainedCount}
			}
			wl := utiltestingapi.MakeWorkload("wl", "default").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).
					PartialPreemptionMinRetainedCount(1).Obj()).
				Admission(&kueue.Admission{
					ClusterQueue:      "test-cq",
					PodSetAssignments: []kueue.PodSetAssignment{psa},
				}).Obj()

			cl := utiltesting.NewClientBuilder().
				WithObjects(wl).
				WithStatusSubresource(wl).
				WithInterceptorFuncs(interceptor.Funcs{
					// The fake client does not handle the merge patch for slice
					// fields; the object already carries the mutation.
					Patch: func(ctx context.Context, clnt client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
						return clnt.Update(ctx, obj)
					},
				}).
				Build()
			r := &reconciler{
				client: cl,
				clock:  behavioral.RealClock,
			}

			if _, err := r.reconcilePartialPreemption(ctx, wl.DeepCopy(), time.Minute); err != nil {
				t.Fatalf("reconcilePartialPreemption() error = %v", err)
			}

			var got kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &got); err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			gotPsa := got.Status.Admission.PodSetAssignments[0]
			if gotPsa.Count == nil || *gotPsa.Count != tc.wantCount {
				t.Errorf("count = %v, want %d", gotPsa.Count, tc.wantCount)
			}
			if cpu := gotPsa.ResourceUsage[corev1.ResourceCPU]; cpu.String() != tc.wantCPU {
				t.Errorf("cpu = %s, want %s", cpu.String(), tc.wantCPU)
			}
		})
	}
}
