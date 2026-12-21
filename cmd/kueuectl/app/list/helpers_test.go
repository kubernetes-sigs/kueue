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
	"fmt"
	"io"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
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

func TestPagedListPrinter(t *testing.T) {
	testCases := map[string]struct {
		merge       bool
		pages       []runtime.Object
		wantPrinted []runtime.Object
		wantErr     error
	}{
		"merge disabled prints each page as it arrives": {
			merge: false,
			pages: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1", Continue: "tok1", RemainingItemCount: new(int64(5))},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}}},
				},
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "2"},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}}},
				},
			},
			wantPrinted: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1", Continue: "tok1", RemainingItemCount: new(int64(5))},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}}},
				},
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "2"},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}}},
				},
			},
		},
		"merge enabled with single page clears pagination metadata and prints once": {
			merge: true,
			pages: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1", Continue: "tok1", RemainingItemCount: new(int64(5))},
					Items: []kueue.Workload{
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}},
					},
				},
			},
			wantPrinted: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1"},
					Items: []kueue.Workload{
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}},
					},
				},
			},
		},
		"merge enabled with multiple pages merges items once on last page": {
			merge: true,
			pages: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1", Continue: "tok1", RemainingItemCount: new(int64(5))},
					Items: []kueue.Workload{
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}},
					},
				},
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "2", Continue: "tok2"},
				},
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "3"},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-3"}}},
				},
			},
			wantPrinted: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1"},
					Items: []kueue.Workload{
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "wl-3"}},
					},
				},
			},
		},
		"merge enabled with non-list first page returns error": {
			merge: true,
			pages: []runtime.Object{
				&kueue.Workload{ObjectMeta: metav1.ObjectMeta{Name: "not-a-list"}},
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "2"},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-2"}}},
				},
			},
			wantErr: cmpopts.AnyError,
		},
		"merge enabled with non-list subsequent page returns error": {
			merge: true,
			pages: []runtime.Object{
				&kueue.WorkloadList{
					ListMeta: metav1.ListMeta{ResourceVersion: "1", Continue: "tok1", RemainingItemCount: new(int64(5))},
					Items:    []kueue.Workload{{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}}},
				},
				&kueue.Workload{ObjectMeta: metav1.ObjectMeta{Name: "not-a-list"}},
			},
			wantErr: cmpopts.AnyError,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			pager := newPagedListPrinter(tc.merge)
			var printed []runtime.Object
			printer := func(obj runtime.Object, _ io.Writer) error {
				printed = append(printed, obj.DeepCopyObject())
				return nil
			}

			var gotErr error
			for i, page := range tc.pages {
				lastPage := i == len(tc.pages)-1
				if err := pager.printPage(page, lastPage, printer, io.Discard); err != nil {
					gotErr = err
					break
				}
			}

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantPrinted, printed); diff != "" {
				t.Errorf("unexpected printed objects (-want/+got):\n%s", diff)
			}
		})
	}
}

func BenchmarkPagedListPrinter(b *testing.B) {
	const (
		numPages = 20
		pageSize = 100
	)
	basePages := make([]*kueue.WorkloadList, numPages)
	for p := range numPages {
		items := make([]kueue.Workload, pageSize)
		for i := range pageSize {
			items[i] = kueue.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("wl-%d-%d", p, i),
					Namespace: "default",
				},
			}
		}
		cont := ""
		if p < numPages-1 {
			cont = fmt.Sprintf("token-%d", p)
		}
		basePages[p] = &kueue.WorkloadList{
			ListMeta: metav1.ListMeta{Continue: cont},
			Items:    items,
		}
	}

	noopPrinter := func(_ runtime.Object, _ io.Writer) error { return nil }

	b.ReportAllocs()
	for b.Loop() {
		pager := newPagedListPrinter(true)
		for p := range numPages {
			// Shallow-copy page metadata and slice header so the first page can be mutated each iteration.
			page := &kueue.WorkloadList{
				ListMeta: basePages[p].ListMeta,
				Items:    basePages[p].Items,
			}
			if err := pager.printPage(page, p == numPages-1, noopPrinter, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	}
}
