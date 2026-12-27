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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubetesting "k8s.io/client-go/testing"

	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/dryrun"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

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
		strategy     dryrun.Strategy
		patchErr     error
		printErr     error
		wantReadOnly bool
		wantPatches  []patchRequest
		wantPrinted  []runtime.Object
		wantErr      error
	}{
		"client dry run prints the local change without writing to the API": {
			strategy:     dryrun.Client,
			wantReadOnly: true,
			wantPrinted:  []runtime.Object{utiltestingapi.MakeWorkload("wl", "ns").Active(false).Obj()},
		},
		"patch failure returns the error without printing": {
			patchErr:    patchErr,
			wantPatches: []patchRequest{{PatchType: types.MergePatchType, Patch: deactivatePatch}},
			wantErr:     patchErr,
		},
		"server dry run prints the server response and returns the printer error": {
			strategy: dryrun.Server,
			wantPatches: []patchRequest{{
				PatchType: types.MergePatchType,
				DryRun:    []string{metav1.DryRunAll},
				Patch:     deactivatePatch,
			}},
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
				if tc.wantReadOnly && !action.Matches("get", "workloads") {
					t.Errorf("Expected only workload reads, got %s %s", action.GetVerb(), action.GetResource())
				}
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
