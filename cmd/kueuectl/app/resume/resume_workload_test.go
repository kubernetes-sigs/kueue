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

package resume

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	kubetesting "k8s.io/client-go/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestWorkloadCompletionStopsAfterFirstArgument(t *testing.T) {
	clientGetter := cmdtesting.NewTestClientGetter().WithKueueClientset(fake.NewSimpleClientset(
		utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Active(false).Obj(),
		utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Active(false).Obj(),
	))
	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	cmd := NewWorkloadCmd(clientGetter, streams)

	names, directive := cmd.ValidArgsFunction(cmd, []string{"wl1"}, "")
	if len(names) != 0 {
		t.Errorf("Unexpected names: %v", names)
	}
	if directive != cobra.ShellCompDirectiveNoFileComp {
		t.Errorf("Unexpected directive: %v", directive)
	}
}

func TestResumeOutputFlagCompletion(t *testing.T) {
	clientGetter := cmdtesting.NewTestClientGetter().WithKueueClientset(fake.NewSimpleClientset())
	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	cmd := NewResumeCmd(clientGetter, streams)

	for _, subCmd := range []string{"clusterqueue", "localqueue", "workload"} {
		t.Run(subCmd, func(t *testing.T) {
			sub, _, err := cmd.Find([]string{subCmd})
			if err != nil {
				t.Fatalf("Failed to find subcommand %s: %v", subCmd, err)
			}
			fn, found := sub.GetFlagCompletionFunc("output")
			if !found || fn == nil {
				t.Fatalf("No completion function registered for output flag on %s", subCmd)
			}
			comps, directive := fn(sub, nil, "")
			if diff := cmp.Diff(genericclioptions.NewPrintFlags("").AllowedFormats(), comps); diff != "" {
				t.Errorf("Unexpected completions for output on %s (-want/+got):\n%s", subCmd, diff)
			}
			if directive != cobra.ShellCompDirectiveNoFileComp {
				t.Errorf("Unexpected directive for output on %s: %v", subCmd, directive)
			}
		})
	}
}

func TestWorkloadCmd(t *testing.T) {
	testCases := map[string]struct {
		ns              string
		objs            []runtime.Object
		args            []string
		wantOut         string
		wantOutErr      string
		wantErr         error
		wantWorkloads   []kueue.Workload
		wantPatchDryRun []string
	}{
		"resume workload": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", "ns1").
					Active(false).
					Obj(),
			},
			args:    []string{"wl1"},
			wantOut: "workload.kueue.x-k8s.io/wl1 resumed\n",
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "ns1").
					Active(true).
					Obj(),
			},
		},
		"resume workload with client dry run": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", "ns1").
					Active(false).
					Obj(),
			},
			args:    []string{"wl1", "--dry-run=client"},
			wantOut: "workload.kueue.x-k8s.io/wl1 resumed (client dry run)\n",
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "ns1").
					Active(false).
					Obj(),
			},
		},
		"resume workload with server dry run": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", "ns1").
					Active(false).
					Obj(),
			},
			args:    []string{"wl1", "--dry-run=server"},
			wantOut: "workload.kueue.x-k8s.io/wl1 resumed (server dry run)\n",
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "ns1").
					Active(false).
					Obj(),
			},
			wantPatchDryRun: []string{metav1.DryRunAll},
		},
		"resume workload not found": {
			ns:         "ns1",
			args:       []string{"nonexistent"},
			wantOutErr: "Error: workloads.kueue.x-k8s.io \"nonexistent\" not found\n",
			wantErr:    apierrors.NewNotFound(kueue.Resource("workloads"), "nonexistent"),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			clientset := fake.NewSimpleClientset(tc.objs...)
			clientset.PrependReactor("patch", "workloads", func(action kubetesting.Action) (bool, runtime.Object, error) {
				patchAction := action.(kubetesting.PatchActionImpl)
				if slices.Contains(patchAction.GetPatchOptions().DryRun, metav1.DryRunAll) {
					obj, err := clientset.Tracker().Get(patchAction.GetResource(), patchAction.GetNamespace(), patchAction.GetName())
					return true, obj, err
				}
				return false, nil, nil
			})

			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)
			if len(tc.ns) > 0 {
				tcg.WithNamespace(tc.ns)
			}

			cmd := NewWorkloadCmd(tcg, streams)
			flags.AddDryRunFlag(cmd)
			cmd.SetOut(out)
			cmd.SetErr(outErr)
			cmd.SetArgs(tc.args)

			gotErr := cmd.Execute()
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			gotOut := out.String()
			if diff := cmp.Diff(tc.wantOut, gotOut); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}

			gotOutErr := outErr.String()
			if diff := cmp.Diff(tc.wantOutErr, gotOutErr); diff != "" {
				t.Errorf("Unexpected error output (-want/+got)\n%s", diff)
			}

			if len(tc.wantPatchDryRun) > 0 {
				var patchAction *kubetesting.PatchActionImpl
				for _, action := range clientset.Actions() {
					if pa, ok := action.(kubetesting.PatchActionImpl); ok {
						patchAction = &pa
						break
					}
				}
				if patchAction == nil {
					t.Fatal("Expected patch action, got none")
				}
				if diff := cmp.Diff(tc.wantPatchDryRun, patchAction.GetPatchOptions().DryRun); diff != "" {
					t.Errorf("Unexpected PatchOptions.DryRun (-want/+got)\n%s", diff)
				}
			}

			gotWorkloadList, err := clientset.KueueV1beta2().Workloads(metav1.NamespaceAll).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to list workloads: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloadList.Items, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
				t.Errorf("Unexpected workloads (-want/+got)\n%s", diff)
			}
		})
	}
}
