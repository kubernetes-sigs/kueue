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

package stop

import (
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	kubetesting "k8s.io/client-go/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestLocalQueueCmd(t *testing.T) {
	testCases := map[string]struct {
		ns              string
		objs            []runtime.Object
		args            []string
		wantOut         string
		wantOutErr      string
		wantErr         error
		wantLocalQueues []kueue.LocalQueue
		wantPatchDryRun []string
	}{
		"stop localqueue (HoldAndDrain by default)": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"lq1"},
			wantOut: "localqueue.kueue.x-k8s.io/lq1 stopped\n",
			wantLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.HoldAndDrain).
					Obj(),
			},
		},
		"stop localqueue with keep-already-running (Hold)": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"lq1", "--keep-already-running"},
			wantOut: "localqueue.kueue.x-k8s.io/lq1 stopped\n",
			wantLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.Hold).
					Obj(),
			},
		},
		"stop localqueue with client dry run": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"lq1", "--dry-run=client"},
			wantOut: "localqueue.kueue.x-k8s.io/lq1 stopped (client dry run)\n",
			wantLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
		},
		"stop localqueue with server dry run": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"lq1", "--dry-run=server"},
			wantOut: "localqueue.kueue.x-k8s.io/lq1 stopped (server dry run)\n",
			wantLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq1", "ns1").
					ClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			wantPatchDryRun: []string{metav1.DryRunAll},
		},
		"stop localqueue not found": {
			ns:         "ns1",
			args:       []string{"nonexistent"},
			wantOutErr: "Error: localqueues.kueue.x-k8s.io \"nonexistent\" not found\n",
			wantErr:    apierrors.NewNotFound(kueue.Resource("localqueues"), "nonexistent"),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			clientset := fake.NewSimpleClientset(tc.objs...)
			clientset.PrependReactor("patch", "localqueues", func(action kubetesting.Action) (bool, runtime.Object, error) {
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

			cmd := NewLocalQueueCmd(tcg, streams)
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

			gotLocalQueueList, err := clientset.KueueV1beta2().LocalQueues(metav1.NamespaceAll).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to list localqueues: %v", err)
			}
			if diff := cmp.Diff(tc.wantLocalQueues, gotLocalQueueList.Items, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
				t.Errorf("Unexpected localqueues (-want/+got)\n%s", diff)
			}
		})
	}
}
