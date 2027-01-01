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

package completion

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestWorkloadNameCompletionFunc(t *testing.T) {
	testCases := map[string]struct {
		ns            string
		status        *bool
		toComplete    string
		objs          []runtime.Object
		listPages     []runtime.Object
		args          []string
		wantNames     []string
		wantDirective cobra.ShellCompDirective
	}{
		"should return workload names": {
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Active(true).Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Active(false).Obj(),
			},
			wantNames:     []string{"wl1", "wl2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return active workload names": {
			status: new(true),
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Active(true).Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Active(false).Obj(),
			},
			wantNames:     []string{"wl1"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return inactive workload names": {
			status: new(false),
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Active(true).Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Active(false).Obj(),
			},
			wantNames:     []string{"wl2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should filter workload names": {
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Active(true).Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Active(false).Obj(),
			},
			args:          []string{"wl2"},
			wantNames:     []string{"wl1"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return inactive workload names from later pages": {
			status: new(false),
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Active(true).Obj(),
					},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Active(false).Obj(),
					},
				},
			},
			wantNames:     []string{"wl2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return workload names with the typed prefix from later pages": {
			toComplete: "b",
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("a-wl", metav1.NamespaceDefault).Active(true).Obj(),
					},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("b-wl", metav1.NamespaceDefault).Active(true).Obj(),
					},
				},
			},
			wantNames:     []string{"b-wl"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tc.objs...)
			prependListPages(&clientset.Fake, "workloads", tc.listPages)
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)
			if len(tc.ns) > 0 {
				tcg.WithNamespace(tc.ns)
			}

			complFn := WorkloadNameFunc(tcg, tc.status)
			names, directive := complFn(&cobra.Command{}, tc.args, tc.toComplete)
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("Unexpected names (-want/+got)\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestClusterQueueNameCompletionFunc(t *testing.T) {
	testCases := map[string]struct {
		ns            string
		status        *bool
		toComplete    string
		objs          []runtime.Object
		listPages     []runtime.Object
		args          []string
		wantNames     []string
		wantDirective cobra.ShellCompDirective
	}{
		"should return active cluster queue names": {
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeClusterQueue("cq2").StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeClusterQueue("cq3").StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			wantNames:     []string{"cq1", "cq2", "cq3"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return cluster queue names": {
			status: new(true),
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeClusterQueue("cq2").StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeClusterQueue("cq3").StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			wantNames:     []string{"cq1"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return inactive cluster queue names": {
			status: new(false),
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeClusterQueue("cq2").StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeClusterQueue("cq3").StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			wantNames:     []string{"cq2", "cq3"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return cluster queue names when positional args are present, as in flag completion": {
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeClusterQueue("cq2").StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeClusterQueue("cq3").StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			args:          []string{"my-lq"},
			wantNames:     []string{"cq1", "cq2", "cq3"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return inactive cluster queue names from later pages": {
			status: new(false),
			listPages: []runtime.Object{
				&kueue.ClusterQueueList{
					Continue: "page2",
					Items: []kueue.ClusterQueue{
						*utiltestingapi.MakeClusterQueue("cq1").StopPolicy(kueue.None).Obj(),
					},
				},
				&kueue.ClusterQueueList{
					Items: []kueue.ClusterQueue{
						*utiltestingapi.MakeClusterQueue("cq2").StopPolicy(kueue.Hold).Obj(),
					},
				},
			},
			wantNames:     []string{"cq2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tc.objs...)
			prependListPages(&clientset.Fake, "clusterqueues", tc.listPages)
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)
			if len(tc.ns) > 0 {
				tcg.WithNamespace(tc.ns)
			}

			complFn := ClusterQueueNameFunc(tcg, tc.status)
			names, directive := complFn(&cobra.Command{}, tc.args, tc.toComplete)
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("Unexpected names (-want/+got)\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestLocalQueueNameCompletionFunc(t *testing.T) {
	testCases := map[string]struct {
		ns            string
		status        *bool
		toComplete    string
		objs          []runtime.Object
		listPages     []runtime.Object
		args          []string
		wantNames     []string
		wantDirective cobra.ShellCompDirective
	}{
		"should return local queue names": {
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeLocalQueue("lq2", metav1.NamespaceDefault).StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeLocalQueue("lq3", metav1.NamespaceDefault).StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			wantNames:     []string{"lq1", "lq2", "lq3"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return active local queue names": {
			status: new(true),
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeLocalQueue("lq2", metav1.NamespaceDefault).StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeLocalQueue("lq3", metav1.NamespaceDefault).StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			wantNames:     []string{"lq1"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return inactive local queue names": {
			status: new(false),
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).StopPolicy(kueue.None).Obj(),
				utiltestingapi.MakeLocalQueue("lq2", metav1.NamespaceDefault).StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeLocalQueue("lq3", metav1.NamespaceDefault).StopPolicy(kueue.HoldAndDrain).Obj(),
			},
			wantNames:     []string{"lq2", "lq3"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return local queue names when positional args are present, as in flag completion": {
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).Obj(),
				utiltestingapi.MakeLocalQueue("lq2", metav1.NamespaceDefault).Obj(),
			},
			args:          []string{"wl1"},
			wantNames:     []string{"lq1", "lq2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return inactive local queue names from later pages": {
			status: new(false),
			listPages: []runtime.Object{
				&kueue.LocalQueueList{
					Continue: "page2",
					Items: []kueue.LocalQueue{
						*utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).StopPolicy(kueue.None).Obj(),
					},
				},
				&kueue.LocalQueueList{
					Items: []kueue.LocalQueue{
						*utiltestingapi.MakeLocalQueue("lq2", metav1.NamespaceDefault).StopPolicy(kueue.Hold).Obj(),
					},
				},
			},
			wantNames:     []string{"lq2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tc.objs...)
			prependListPages(&clientset.Fake, "localqueues", tc.listPages)
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)
			if len(tc.ns) > 0 {
				tcg.WithNamespace(tc.ns)
			}

			complFn := LocalQueueNameFunc(tcg, tc.status)
			names, directive := complFn(&cobra.Command{}, tc.args, tc.toComplete)
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("Unexpected names (-want/+got)\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestSingleArgCompletionFunc(t *testing.T) {
	testCases := map[string]struct {
		args          []string
		wantNames     []string
		wantDirective cobra.ShellCompDirective
	}{
		"should delegate when no positional args are present": {
			wantNames:     []string{"cq1", "cq2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"shouldn't return names once a positional arg is present": {
			args:          []string{"cq1"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			inner := func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
				return []string{"cq1", "cq2"}, cobra.ShellCompDirectiveNoFileComp
			}
			names, directive := SingleArg(inner)(&cobra.Command{}, tc.args, "")
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("Unexpected names (-want/+got)\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestCohortNameCompletionFunc(t *testing.T) {
	testCases := map[string]struct {
		toComplete    string
		objs          []runtime.Object
		listPages     []runtime.Object
		wantNames     []string
		wantDirective cobra.ShellCompDirective
	}{
		"should return cohort names": {
			objs: []runtime.Object{
				utiltestingapi.MakeCohort("cohort1").Obj(),
				utiltestingapi.MakeCohort("cohort2").Obj(),
			},
			wantNames:     []string{"cohort1", "cohort2"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"should return cohort names with the typed prefix from later pages": {
			toComplete: "b",
			listPages: []runtime.Object{
				&kueue.CohortList{
					Continue: "page2",
					Items: []kueue.Cohort{
						*utiltestingapi.MakeCohort("a-cohort").Obj(),
					},
				},
				&kueue.CohortList{
					Items: []kueue.Cohort{
						*utiltestingapi.MakeCohort("b-cohort").Obj(),
					},
				},
			},
			wantNames:     []string{"b-cohort"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tc.objs...)
			prependListPages(&clientset.Fake, "cohorts", tc.listPages)
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)
			complFn := CohortNameFunc(tcg)
			names, directive := complFn(&cobra.Command{}, nil, tc.toComplete)
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("Unexpected names (-want/+got)\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestNamespaceNameCompletionFunc(t *testing.T) {
	testCases := map[string]struct {
		toComplete    string
		listPages     []runtime.Object
		wantNames     []string
		wantDirective cobra.ShellCompDirective
	}{
		"should return namespace names with the typed prefix from later pages": {
			toComplete: "b",
			listPages: []runtime.Object{
				&corev1.NamespaceList{
					Continue: "page2",
					Items:    []corev1.Namespace{*utiltesting.MakeNamespace("a-ns")},
				},
				&corev1.NamespaceList{
					Items: []corev1.Namespace{*utiltesting.MakeNamespace("b-ns")},
				},
			},
			wantNames:     []string{"b-ns"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			clientset := k8sfake.NewClientset()
			prependListPages(&clientset.Fake, "namespaces", tc.listPages)
			tcg := cmdtesting.NewTestClientGetter().WithK8sClientset(clientset)
			names, directive := NamespaceNameFunc(tcg)(&cobra.Command{}, nil, tc.toComplete)
			if diff := cmp.Diff(tc.wantNames, names); diff != "" {
				t.Errorf("Unexpected names (-want/+got)\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestCompletionLimitAcrossPages(t *testing.T) {
	page1 := &kueue.WorkloadList{Continue: "page2"}
	page2 := &kueue.WorkloadList{Continue: "page3"}
	var wantNames []string
	for i := range 120 {
		name := fmt.Sprintf("wl%03d", i)
		page := page1
		if i >= 60 {
			page = page2
		}
		page.Items = append(page.Items, *utiltestingapi.MakeWorkload(name, metav1.NamespaceDefault).Obj())
		if i < 100 {
			wantNames = append(wantNames, name)
		}
	}
	clientset := fake.NewSimpleClientset()
	prependListPages(&clientset.Fake, "workloads", []runtime.Object{page1, page2})
	tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)

	names, directive := WorkloadNameFunc(tcg, nil)(&cobra.Command{}, nil, "")
	if diff := cmp.Diff(wantNames, names); diff != "" {
		t.Errorf("Unexpected names (-want/+got)\n%s", diff)
	}
	if diff := cmp.Diff(cobra.ShellCompDirectiveNoFileComp, directive); diff != "" {
		t.Errorf("Unexpected directive (-want/+got)\n%s", diff)
	}
	// The limit is reached on the second page, so the third is not requested.
	if diff := cmp.Diff(2, len(clientset.Actions())); diff != "" {
		t.Errorf("Unexpected number of list requests (-want/+got)\n%s", diff)
	}
}

// prependListPages makes List calls for resource return the given pages in
// order. Each request must pass the continue token of the previous page.
func prependListPages(clientset *kubetesting.Fake, resource string, pages []runtime.Object) {
	var page int
	var wantContinue string
	clientset.PrependReactor("list", resource, func(action kubetesting.Action) (bool, runtime.Object, error) {
		if page >= len(pages) {
			return false, nil, nil
		}
		listAction, ok := action.(kubetesting.ListActionImpl)
		if !ok {
			return true, nil, fmt.Errorf("expected ListActionImpl, got %T", action)
		}
		if gotContinue := listAction.GetListOptions().Continue; gotContinue != wantContinue {
			return true, nil, fmt.Errorf("list continue = %q, want %q", gotContinue, wantContinue)
		}
		obj := pages[page]
		page++
		list, err := apimeta.ListAccessor(obj)
		if err != nil {
			return true, nil, err
		}
		wantContinue = list.GetContinue()
		return true, obj, nil
	})
}
