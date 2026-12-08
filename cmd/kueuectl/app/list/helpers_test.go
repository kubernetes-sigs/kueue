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

	"github.com/google/go-cmp/cmp"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestDecodeResourceTypeName(t *testing.T) {
	testGVK := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{})
	mapper.Add(testGVK, apimeta.RESTScopeNamespace)

	testCases := map[string]struct {
		input     string
		wantGVK   schema.GroupVersionKind
		wantName  string
		wantFound bool
		wantErr   string
	}{
		"valid resource/name": {
			input:     "job/my-job",
			wantGVK:   testGVK,
			wantName:  "my-job",
			wantFound: true,
		},
		"valid resource.group/name": {
			input:     "job.batch/my-job",
			wantGVK:   testGVK,
			wantName:  "my-job",
			wantFound: true,
		},
		"missing slash": {
			input:     "job",
			wantFound: false,
		},
		"trailing slash (missing name)": {
			input:     "job/",
			wantFound: false,
		},
		"leading slash (missing resource)": {
			input:     "/my-job",
			wantFound: false,
		},
		"only slash": {
			input:     "/",
			wantFound: false,
		},
		"empty string": {
			input:     "",
			wantFound: false,
		},
		"multiple slashes": {
			input:     "job/my-job/extra",
			wantFound: false,
			wantErr:   "arguments in resource/name form may not have more than one slash",
		},
		"unknown resource": {
			input:     "unknown/my-job",
			wantFound: false,
			wantErr:   "no matches for /, Resource=unknown",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotGVK, gotName, gotFound, gotErr := decodeResourceTypeName(mapper, tc.input)

			var gotErrStr string
			if gotErr != nil {
				gotErrStr = gotErr.Error()
			}

			if diff := cmp.Diff(tc.wantErr, gotErrStr); diff != "" {
				t.Errorf("Unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantGVK, gotGVK); diff != "" {
				t.Errorf("Unexpected GVK (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantName, gotName); diff != "" {
				t.Errorf("Unexpected name (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantFound, gotFound); diff != "" {
				t.Errorf("Unexpected found (-want/+got):\n%s", diff)
			}
		})
	}
}
