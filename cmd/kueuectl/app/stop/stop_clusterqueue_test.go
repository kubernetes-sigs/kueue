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

func TestClusterQueueCmd(t *testing.T) {
	testCases := map[string]struct {
		objs              []runtime.Object
		args              []string
		wantOut           string
		wantOutErr        string
		wantErr           error
		wantClusterQueues []kueue.ClusterQueue
		wantPatchDryRun   []string
	}{
		"stop clusterqueue (HoldAndDrain by default)": {
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"cq1"},
			wantOut: "clusterqueue.kueue.x-k8s.io/cq1 stopped\n",
			wantClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.HoldAndDrain).
					Obj(),
			},
		},
		"stop clusterqueue with keep-already-running (Hold)": {
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"cq1", "--keep-already-running"},
			wantOut: "clusterqueue.kueue.x-k8s.io/cq1 stopped\n",
			wantClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.Hold).
					Obj(),
			},
		},
		"stop clusterqueue with client dry run": {
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"cq1", "--dry-run=client"},
			wantOut: "clusterqueue.kueue.x-k8s.io/cq1 stopped (client dry run)\n",
			wantClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
		},
		"stop clusterqueue with server dry run": {
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			args:    []string{"cq1", "--dry-run=server"},
			wantOut: "clusterqueue.kueue.x-k8s.io/cq1 stopped (server dry run)\n",
			wantClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq1").
					StopPolicy(kueue.None).
					Obj(),
			},
			wantPatchDryRun: []string{metav1.DryRunAll},
		},
		"stop clusterqueue not found": {
			args:       []string{"nonexistent"},
			wantOutErr: "Error: clusterqueues.kueue.x-k8s.io \"nonexistent\" not found\n",
			wantErr:    apierrors.NewNotFound(kueue.Resource("clusterqueues"), "nonexistent"),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			clientset := fake.NewSimpleClientset(tc.objs...)
			clientset.PrependReactor("patch", "clusterqueues", func(action kubetesting.Action) (bool, runtime.Object, error) {
				patchAction := action.(kubetesting.PatchActionImpl)
				if slices.Contains(patchAction.GetPatchOptions().DryRun, metav1.DryRunAll) {
					obj, err := clientset.Tracker().Get(patchAction.GetResource(), patchAction.GetNamespace(), patchAction.GetName())
					return true, obj, err
				}
				return false, nil, nil
			})

			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)

			cmd := NewClusterQueueCmd(tcg, streams)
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

			gotClusterQueueList, err := clientset.KueueV1beta2().ClusterQueues().List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to list clusterqueues: %v", err)
			}
			if diff := cmp.Diff(tc.wantClusterQueues, gotClusterQueueList.Items, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
				t.Errorf("Unexpected clusterqueues (-want/+got)\n%s", diff)
			}
		})
	}
}
