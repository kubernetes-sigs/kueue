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

package preemption

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

const pdbTestNamespace = "ns"

var podGVK = corev1.SchemeGroupVersion.WithKind("Pod")

// makePDB returns a PodDisruptionBudget selecting app=<app> that allows the
// given number of disruptions, with its status current.
func makePDB(app string, allowed int32) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		Name: app, Namespace: pdbTestNamespace, Generation: 1,
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
		},
		Status: policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: allowed},
	}
}

func makeAppPod(name, app string) *corev1.Pod {
	return testingpod.MakePod(name, pdbTestNamespace).Label("app", app).UID(name).Obj()
}

// makePodWorkload returns a Workload owned by the named Pods, as the Pod
// integration creates it.
func makePodWorkload(name string, priority int32, pods ...string) *workload.Info {
	wl := utiltestingapi.MakeWorkload(name, pdbTestNamespace).Priority(priority)
	for _, pod := range pods {
		wl.OwnerReference(podGVK, pod, pod)
	}
	return workload.NewInfo(logr.Discard(), wl.Obj())
}

func pdbKey(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: pdbTestNamespace, Name: name}
}

func TestPDBBudgets(t *testing.T) {
	stale := makePDB("stale", 3)
	stale.Generation = 2

	nilSelector := makePDB("nil-selector", 0)
	nilSelector.Spec.Selector = nil

	everything := makePDB("everything", 0)
	everything.Spec.Selector = &metav1.LabelSelector{}

	terminating := makeAppPod("terminating", "web")
	terminating.Finalizers = []string{"test"}
	terminating.DeletionTimestamp = new(metav1.Now())

	cases := map[string]struct {
		objs []client.Object
		// listErr is returned when listing PodDisruptionBudgets.
		listErr error
		wl      *workload.Info
		want    pdbUsage
		// wantWithin is withinBudget before consuming anything.
		wantWithin bool
	}{
		"a pod selected by a PDB with budget": {
			objs:       []client.Object{makePDB("web", 1), makeAppPod("web-1", "web")},
			wl:         makePodWorkload("wl", 0, "web-1"),
			want:       pdbUsage{pdbKey("web"): 1},
			wantWithin: true,
		},
		"a pod selected by a PDB without budget": {
			objs:       []client.Object{makePDB("web", 0), makeAppPod("web-1", "web")},
			wl:         makePodWorkload("wl", 0, "web-1"),
			want:       pdbUsage{pdbKey("web"): 1},
			wantWithin: false,
		},
		"a PDB with stale status has no budget": {
			objs:       []client.Object{stale, makeAppPod("stale-1", "stale")},
			wl:         makePodWorkload("wl", 0, "stale-1"),
			want:       pdbUsage{pdbKey("stale"): 1},
			wantWithin: false,
		},
		"a pod group needs budget for each of its pods": {
			objs:       []client.Object{makePDB("web", 1), makeAppPod("web-1", "web"), makeAppPod("web-2", "web")},
			wl:         makePodWorkload("wl", 0, "web-1", "web-2"),
			want:       pdbUsage{pdbKey("web"): 2},
			wantWithin: false,
		},
		"a pod selected by two PDBs needs budget in both": {
			objs:       []client.Object{makePDB("web", 1), everything, makeAppPod("web-1", "web")},
			wl:         makePodWorkload("wl", 0, "web-1"),
			want:       pdbUsage{pdbKey("web"): 1, pdbKey("everything"): 1},
			wantWithin: false,
		},
		"a PDB with a nil selector selects no pods": {
			objs:       []client.Object{nilSelector, makeAppPod("web-1", "web")},
			wl:         makePodWorkload("wl", 0, "web-1"),
			wantWithin: true,
		},
		"a terminating pod is not counted": {
			objs:       []client.Object{makePDB("web", 0), terminating},
			wl:         makePodWorkload("wl", 0, "terminating"),
			wantWithin: true,
		},
		"a pod missing from the cache is not counted": {
			objs:       []client.Object{makePDB("web", 0)},
			wl:         makePodWorkload("wl", 0, "gone"),
			wantWithin: true,
		},
		"a pod that was recreated with the same name is not counted": {
			objs: []client.Object{
				makePDB("web", 0),
				testingpod.MakePod("web-1", pdbTestNamespace).Label("app", "web").UID("other").Obj(),
			},
			wl:         makePodWorkload("wl", 0, "web-1"),
			wantWithin: true,
		},
		"a workload not owned by pods has no PDB": {
			objs: []client.Object{makePDB("web", 0), makeAppPod("web-1", "web")},
			wl: workload.NewInfo(logr.Discard(), utiltestingapi.MakeWorkload("wl", pdbTestNamespace).
				OwnerReference(corev1.SchemeGroupVersion.WithKind("ConfigMap"), "web-1", "web-1").Obj()),
			wantWithin: true,
		},
		"a failed PDB list is treated as no PDB": {
			objs:       []client.Object{makePDB("web", 0), makeAppPod("web-1", "web")},
			listErr:    errors.New("boom"),
			wl:         makePodWorkload("wl", 0, "web-1"),
			wantWithin: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			builder := utiltesting.NewClientBuilder().WithObjects(tc.objs...)
			if tc.listErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*policyv1.PodDisruptionBudgetList); ok {
							return tc.listErr
						}
						return c.List(ctx, list, opts...)
					},
				})
			}
			budgets := newPDBBudgets(utiltesting.NewLogger(t), builder.Build())

			got := budgets.usage(ctx, tc.wl)
			if len(got) != len(tc.want) {
				t.Fatalf("usage() = %v, want %v", got, tc.want)
			}
			for pdb, pods := range tc.want {
				if got[pdb] != pods {
					t.Errorf("usage()[%v] = %d, want %d", pdb, got[pdb], pods)
				}
			}
			if within := budgets.withinBudget(ctx, tc.wl); within != tc.wantWithin {
				t.Errorf("withinBudget() = %v, want %v", within, tc.wantWithin)
			}
		})
	}
}

func TestPDBBudgetsConsumeAndReset(t *testing.T) {
	ctx := t.Context()
	cl := utiltesting.NewClientBuilder().WithObjects(
		makePDB("web", 1), makeAppPod("web-1", "web"), makeAppPod("web-2", "web"),
	).Build()
	budgets := newPDBBudgets(utiltesting.NewLogger(t), cl)
	first := makePodWorkload("first", 0, "web-1")
	second := makePodWorkload("second", 0, "web-2")

	if !budgets.withinBudget(ctx, second) {
		t.Fatal("second is over budget before anything was consumed")
	}
	budgets.consume(ctx, first)
	if budgets.withinBudget(ctx, second) {
		t.Error("second is within budget after first used the only disruption")
	}
	budgets.consume(ctx, second)
	if got := budgets.remainingFor(pdbKey("web")); got != -1 {
		t.Errorf("remaining budget = %d, want -1", got)
	}
	budgets.reset()
	if !budgets.withinBudget(ctx, second) {
		t.Error("second is over budget after reset")
	}
}
