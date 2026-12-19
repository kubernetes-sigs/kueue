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

package multikueue

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestReconcile(t *testing.T) {
	admissionChecksResource := schema.GroupResource{Group: kueue.SchemeGroupVersion.Group, Resource: "admissionchecks"}
	errStatusUpdateNotFound := apierrors.NewNotFound(admissionChecksResource, "ac1")
	errStatusUpdateConflict := apierrors.NewConflict(admissionChecksResource, "ac1", errors.New("the object has been modified"))

	cases := map[string]struct {
		checks       []kueue.AdmissionCheck
		clusters     []kueue.MultiKueueCluster
		reconcileFor string
		configs      []kueue.MultiKueueConfig
		// statusUpdateErr is returned by every AdmissionCheck status update.
		statusUpdateErr error

		wantChecks []kueue.AdmissionCheck
		wantError  error
	}{
		"missing admissioncheck": {
			reconcileFor: "missing-ac",
		},
		"missing config": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "BadConfig",
						Message:            `Cannot load the AdmissionChecks parameters: multikueueconfigs.kueue.x-k8s.io "config1" not found`,
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"unmanaged": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName("not-multikueue").
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName("not-multikueue").
					Obj(),
			},
		},
		"missing cluster": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			configs: []kueue.MultiKueueConfig{
				*utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "NoUsableClusters",
						Message:            "Missing clusters: [worker1]",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"inactive cluster": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			configs: []kueue.MultiKueueConfig{
				*utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
			},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					Active(metav1.ConditionFalse, "ByTest", "by test", 1).
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "NoUsableClusters",
						Message:            "Inactive clusters: [worker1]",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"all clusters missing or inactive": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			configs: []kueue.MultiKueueConfig{
				*utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1", "worker2", "worker3").Obj(),
			},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					Active(metav1.ConditionFalse, "ByTest", "by test", 1).
					Obj(),
				*utiltestingapi.MakeMultiKueueCluster("worker2").
					Active(metav1.ConditionFalse, "ByTest", "by test", 1).
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "NoUsableClusters",
						Message:            "Missing clusters: [worker3], Inactive clusters: [worker1 worker2]",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"partially active": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			configs: []kueue.MultiKueueConfig{
				*utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1", "worker2", "worker3").Obj(),
			},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					Active(metav1.ConditionFalse, "ByTest", "by test", 1).
					Obj(),
				*utiltestingapi.MakeMultiKueueCluster("worker2").
					Active(metav1.ConditionTrue, "ByTest", "by test", 1).
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "SomeActiveClusters",
						Message:            "Missing clusters: [worker3], Inactive clusters: [worker1]",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"active": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			configs: []kueue.MultiKueueConfig{
				*utiltestingapi.MakeMultiKueueConfig("config1").Clusters("worker1").Obj(),
			},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					Active(metav1.ConditionTrue, "ByTest", "by test", 1).
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "Active",
						Message:            `The admission check is active`,
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"updates observed generation after changing to an equally active config": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
					Generation(2).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "Active",
						Message:            "The admission check is active",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
			configs: []kueue.MultiKueueConfig{
				*utiltestingapi.MakeMultiKueueConfig("config2").Clusters("worker1").Obj(),
			},
			clusters: []kueue.MultiKueueCluster{
				*utiltestingapi.MakeMultiKueueCluster("worker1").
					Active(metav1.ConditionTrue, "ByTest", "by test", 1).
					Obj(),
			},
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config2").
					Generation(2).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "Active",
						Message:            "The admission check is active",
						ObservedGeneration: 2,
					}).
					Obj(),
			},
		},
		"status update that fails with NotFound is ignored": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			statusUpdateErr: errStatusUpdateNotFound,
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
		},
		"status update that fails with Conflict is returned": {
			reconcileFor: "ac1",
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Generation(1).
					Obj(),
			},
			statusUpdateErr: errStatusUpdateConflict,
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("ac1").
					ControllerName(kueue.MultiKueueControllerName).
					Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", "config1").
					Obj(),
			},
			wantError: errStatusUpdateConflict,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := getClientBuilder(ctx)
			if tc.statusUpdateErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
						return tc.statusUpdateErr
					},
				})
			}

			builder = builder.WithLists(
				&kueue.AdmissionCheckList{Items: tc.checks},
				&kueue.MultiKueueConfigList{Items: tc.configs},
				&kueue.MultiKueueClusterList{Items: tc.clusters},
			)

			for _, ac := range tc.checks {
				builder = builder.WithStatusSubresource(ac.DeepCopy())
			}

			c := builder.Build()

			helper, _ := admissioncheck.NewMultiKueueStoreHelper(c)
			reconciler := newACReconciler(c, helper, nil)

			_, gotErr := reconciler.Reconcile(ctx, reconcile.Request{Name: tc.reconcileFor})
			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			checks := &kueue.AdmissionCheckList{}
			listErr := c.List(ctx, checks)

			if listErr != nil {
				t.Errorf("unexpected list checks error: %s", listErr)
			}

			if diff := cmp.Diff(tc.wantChecks, checks.Items, cmpopts.EquateEmpty(),
				cmpopts.IgnoreTypes(metav1.ObjectMeta{}),
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
				cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type })); diff != "" {
				t.Errorf("unexpected controllers (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueueAdmissionChecksChanged(t *testing.T) {
	oldQueue := utiltestingapi.MakeClusterQueue("cq").AdmissionChecks("ac1").Obj()
	cases := map[string]struct {
		queue *kueue.ClusterQueue
		want  bool
	}{
		"quota change": {queue: utiltestingapi.MakeClusterQueue("cq").AdmissionChecks("ac1").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("cpu", "2").Obj()).Obj()},
		"retargeted": {queue: utiltestingapi.MakeClusterQueue("cq").AdmissionChecks("ac2").Obj(), want: true},
		"unlinked":   {queue: utiltestingapi.MakeClusterQueue("cq").Obj(), want: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := clusterQueueAdmissionChecksChanged(event.UpdateEvent{ObjectOld: oldQueue, ObjectNew: tc.queue}); got != tc.want {
				t.Errorf("clusterQueueAdmissionChecksChanged() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestClusterQueueWatchIgnoresInvalidObjects(t *testing.T) {
	queue := utiltestingapi.MakeClusterQueue("cq").AdmissionChecks("ac1").Obj()
	cases := map[string]client.Object{
		"nil object":       nil,
		"nil ClusterQueue": (*kueue.ClusterQueue)(nil),
		"wrong type":       &kueue.AdmissionCheck{},
	}
	for name, obj := range cases {
		t.Run(name, func(t *testing.T) {
			if got := admissionChecksForClusterQueue(t.Context(), obj); len(got) != 0 {
				t.Errorf("unexpected requests for invalid object: %v", got)
			}
			if clusterQueueAdmissionChecksChanged(event.UpdateEvent{ObjectOld: obj, ObjectNew: queue}) {
				t.Error("accepted update with invalid old object")
			}
			if clusterQueueAdmissionChecksChanged(event.UpdateEvent{ObjectOld: queue, ObjectNew: obj}) {
				t.Error("accepted update with invalid new object")
			}
		})
	}
}
