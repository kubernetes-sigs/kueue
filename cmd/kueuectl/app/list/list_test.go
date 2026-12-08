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

package list

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	"github.com/spf13/cobra"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	kubetesting "k8s.io/client-go/testing"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestListCmd(t *testing.T) {
	testStartTime := time.Now()

	testCases := map[string]struct {
		ns      string
		objs    []runtime.Object
		args    []string
		wantOut string
		wantErr error
	}{
		"should reject a positional argument for clusterqueue": {
			args:    []string{"clusterqueue", "cq1"},
			wantErr: cmpopts.AnyError,
		},
		"should reject a positional argument for localqueue": {
			args:    []string{"localqueue", "lq1"},
			wantErr: cmpopts.AnyError,
		},
		"should reject a positional argument for workload": {
			args:    []string{"workload", "wl1"},
			wantErr: cmpopts.AnyError,
		},
		"should reject a positional argument for resourceflavor": {
			args:    []string{"resourceflavor", "rf1"},
			wantErr: cmpopts.AnyError,
		},
		"should print local queue list with all namespaces": {
			args: []string{"localqueue", "--all-namespaces"},
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					PendingWorkloads(1).
					AdmittedWorkloads(1).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeLocalQueue("lq2", "ns2").
					ClusterQueue("cq2").
					PendingWorkloads(2).
					AdmittedWorkloads(2).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAMESPACE   NAME   CLUSTERQUEUE   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
ns1         lq1    cq1            1                   1                    false    60m
ns2         lq2    cq2            2                   2                    false    120m
`,
		},
		"should print local queue list with all namespaces (short command and flag)": {
			args: []string{"lq", "-A"},
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					PendingWorkloads(1).
					AdmittedWorkloads(1).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeLocalQueue("lq2", "ns2").
					ClusterQueue("cq2").
					PendingWorkloads(2).
					AdmittedWorkloads(2).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAMESPACE   NAME   CLUSTERQUEUE   PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
ns1         lq1    cq1            1                   1                    false    60m
ns2         lq2    cq2            2                   2                    false    120m
`,
		},
		"should print cluster queue list": {
			args: []string{"clusterqueue"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Cohort("cohort1").
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Cohort("cohort2").
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   0                   0                    true     60m
cq2    cohort2   0                   0                    false    120m
`,
		},
		"should print workload list with all namespaces": {
			args: []string{"workload", "--all-namespaces"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", "ns1").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", "ns2").
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAMESPACE   NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
ns1         wl1               j1         lq1          cq1            PENDING                                   60m
ns2         wl2               j2         lq2          cq2            PENDING                                   120m
`,
		},
		"should print workload list with all namespaces (short command and flag)": {
			args: []string{"kwl", "-A"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", "ns1").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", "ns2").
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAMESPACE   NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
ns1         wl1               j1         lq1          cq1            PENDING                                   60m
ns2         wl2               j2         lq2          cq2            PENDING                                   120m
`,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(fake.NewSimpleClientset(tc.objs...))
			if len(tc.ns) > 0 {
				tcg.WithNamespace(tc.ns)
			}

			fc := testingclock.NewFakeClock(testStartTime)

			cmd := NewListCmd(tcg, streams, fc)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetArgs(tc.args)

			gotErr := cmd.Execute()
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			gotOut := out.String()
			if diff := cmp.Diff(tc.wantOut, gotOut); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}

			if got := outErr.String(); got != "" {
				t.Errorf("Unexpected stderr output: %q", got)
			}
		})
	}
}

// prependPagedListReactor makes List calls for the resource return the given
// pages in order, simulating server-side pagination.
func prependPagedListReactor(clientset *fake.Clientset, resource string, pages []runtime.Object) {
	var page int
	clientset.PrependReactor("list", resource, func(kubetesting.Action) (bool, runtime.Object, error) {
		if page >= len(pages) {
			return false, nil, nil
		}
		obj := pages[page]
		page++
		return true, obj, nil
	})
}

func TestListFlagCompletions(t *testing.T) {
	tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(fake.NewSimpleClientset())
	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	fc := testingclock.NewFakeClock(time.Now())

	cmd := NewListCmd(tcg, streams, fc)

	testCases := map[string]struct {
		subCmd        string
		flagName      string
		wantComps     []string
		wantDirective cobra.ShellCompDirective
	}{
		"clusterqueue active completion": {
			subCmd:        "clusterqueue",
			flagName:      "active",
			wantComps:     []string{"true", "false"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"localqueue active completion": {
			subCmd:        "localqueue",
			flagName:      "active",
			wantComps:     []string{"true", "false"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"workload status completion": {
			subCmd:        "workload",
			flagName:      "status",
			wantComps:     []string{"all", "pending", "quotareserved", "admitted", "finished"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"clusterqueue output completion": {
			subCmd:        "clusterqueue",
			flagName:      "output",
			wantComps:     genericclioptions.NewPrintFlags("").AllowedFormats(),
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"localqueue output completion": {
			subCmd:        "localqueue",
			flagName:      "output",
			wantComps:     genericclioptions.NewPrintFlags("").AllowedFormats(),
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"workload output completion": {
			subCmd:        "workload",
			flagName:      "output",
			wantComps:     genericclioptions.NewPrintFlags("").AllowedFormats(),
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"resourceflavor output completion": {
			subCmd:        "resourceflavor",
			flagName:      "output",
			wantComps:     genericclioptions.NewPrintFlags("").AllowedFormats(),
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"pods output completion": {
			subCmd:        "pods",
			flagName:      "output",
			wantComps:     append(genericclioptions.NewPrintFlags("").AllowedFormats(), "wide"),
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			sub, _, err := cmd.Find([]string{tc.subCmd})
			if err != nil {
				t.Fatalf("Failed to find subcommand %s: %v", tc.subCmd, err)
			}
			fn, found := sub.GetFlagCompletionFunc(tc.flagName)
			if !found || fn == nil {
				t.Fatalf("No completion function registered for %s on %s", tc.flagName, tc.subCmd)
			}
			comps, directive := fn(sub, nil, "")
			if diff := cmp.Diff(tc.wantComps, comps); diff != "" {
				t.Errorf("Unexpected completions for %s on %s (-want/+got):\n%s", tc.flagName, tc.subCmd, diff)
			}
			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive for %s on %s (-want/+got):\n%s", tc.flagName, tc.subCmd, diff)
			}
		})
	}
}
