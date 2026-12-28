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

package options

import (
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	kubetesting "k8s.io/client-go/testing"

	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/dryrun"
	kueuectltesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestUpdateWorkloadActivationOptionsComplete(t *testing.T) {
	t.Run("completes options with valid flags", func(t *testing.T) {
		streams, _, _, _ := genericiooptions.NewTestIOStreams()
		opts := NewUpdateWorkloadActivationOptions(streams, "resumed", true)
		cmd := &cobra.Command{Use: "workload"}
		cmd.Flags().String("dry-run", "client", "")
		genericclioptions.NewPrintFlags("resumed").AddFlags(cmd)

		tcg := kueuectltesting.NewTestClientGetter().WithNamespace("ns1")
		if err := opts.Complete(tcg, cmd, []string{"wl1"}); err != nil {
			t.Fatalf("Complete() returned unexpected error: %v", err)
		}

		want := &UpdateWorkloadActivationOptions{
			Active:           true,
			DryRunStrategy:   dryrun.Client,
			Name:             "wl1",
			Namespace:        "ns1",
			EnforceNamespace: true,
		}
		if diff := cmp.Diff(want, opts, cmpopts.IgnoreFields(UpdateWorkloadActivationOptions{}, "PrintFlags", "Client", "PrintObj", "IOStreams")); diff != "" {
			t.Errorf("Unexpected completed options (-want/+got):\n%s", diff)
		}
		if opts.Client == nil || opts.PrintObj == nil {
			t.Fatal("expected Client and PrintObj to be initialized")
		}
	})

	t.Run("returns error on invalid dry-run flag", func(t *testing.T) {
		streams, _, _, _ := genericiooptions.NewTestIOStreams()
		opts := NewUpdateWorkloadActivationOptions(streams, "stopped", false)
		cmd := &cobra.Command{Use: "workload"}
		cmd.Flags().String("dry-run", "bogus", "")

		tcg := kueuectltesting.NewTestClientGetter().WithNamespace("ns1")
		err := opts.Complete(tcg, cmd, []string{"wl1"})
		var gotErr string
		if err != nil {
			gotErr = err.Error()
		}
		if diff := cmp.Diff(`invalid dry-run value (bogus). Must be "none", "server", or "client"`, gotErr); diff != "" {
			t.Errorf("Unexpected error (-want/+got):\n%s", diff)
		}
	})
}

func TestUpdateWorkloadActivationOptionsRun(t *testing.T) {
	type patchRequest struct {
		PatchType types.PatchType
		DryRun    []string
		Patch     map[string]any
	}
	deactivatePatch := map[string]any{"spec": map[string]any{"active": false}}
	patchErr := errors.New("patch failed")
	printErr := errors.New("print failed")
	serverResult := utiltestingapi.MakeWorkload("wl", "ns").Active(false).Annotation("source", "server").Obj()

	testCases := map[string]struct {
		strategy    dryrun.Strategy
		patchErr    error
		printErr    error
		wantPatches []patchRequest
		wantPrinted []runtime.Object
		wantErr     error
	}{
		"client dry run prints the local change without sending a patch": {
			strategy:    dryrun.Client,
			wantPrinted: []runtime.Object{utiltestingapi.MakeWorkload("wl", "ns").Active(false).Obj()},
		},
		"patch failure returns the error without printing": {
			patchErr:    patchErr,
			wantPatches: []patchRequest{{PatchType: types.MergePatchType, Patch: deactivatePatch}},
			wantErr:     patchErr,
		},
		"server dry run prints the server response": {
			strategy: dryrun.Server,
			wantPatches: []patchRequest{{
				PatchType: types.MergePatchType,
				DryRun:    []string{metav1.DryRunAll},
				Patch:     deactivatePatch,
			}},
			wantPrinted: []runtime.Object{serverResult},
		},
		"returns the printer error": {
			wantPatches: []patchRequest{{PatchType: types.MergePatchType, Patch: deactivatePatch}},
			printErr:    printErr,
			wantPrinted: []runtime.Object{serverResult},
			wantErr:     printErr,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			wl := utiltestingapi.MakeWorkload("wl", "ns").Active(true).Obj()
			clientset := fake.NewSimpleClientset(wl)
			clientset.PrependReactor("patch", "workloads", func(kubetesting.Action) (bool, runtime.Object, error) {
				if tc.patchErr != nil {
					return true, nil, tc.patchErr
				}
				return true, serverResult.DeepCopy(), nil
			})

			var printed []runtime.Object
			opts := UpdateWorkloadActivationOptions{
				Name:           wl.Name,
				Namespace:      wl.Namespace,
				Active:         false,
				DryRunStrategy: tc.strategy,
				Client:         clientset.KueueV1beta2(),
				PrintObj: func(obj runtime.Object, _ io.Writer) error {
					printed = append(printed, obj)
					return tc.printErr
				},
			}
			err := opts.Run(t.Context())
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantPrinted, printed); diff != "" {
				t.Errorf("Unexpected printed workloads (-want/+got):\n%s", diff)
			}

			var gotPatches []patchRequest
			for _, action := range clientset.Actions() {
				if pa, ok := action.(kubetesting.PatchActionImpl); ok {
					req := patchRequest{PatchType: pa.GetPatchType(), DryRun: pa.GetPatchOptions().DryRun}
					if err := json.Unmarshal(pa.GetPatch(), &req.Patch); err != nil {
						t.Fatalf("Decoding workload patch: %v", err)
					}
					gotPatches = append(gotPatches, req)
				}
			}
			if diff := cmp.Diff(tc.wantPatches, gotPatches); diff != "" {
				t.Errorf("Unexpected patches (-want/+got):\n%s", diff)
			}
		})
	}
}
