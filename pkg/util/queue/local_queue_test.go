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

package queue

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestNewLocalQueueReference(t *testing.T) {
	cases := map[string]struct {
		namespace string
		name      kueue.LocalQueueName
		want      LocalQueueReference
	}{
		"basic": {
			namespace: "team-a",
			name:      "lq",
			want:      "team-a/lq",
		},
		"default queue name": {
			namespace: "ns",
			name:      constants.DefaultLocalQueueName,
			want:      "ns/default",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := NewLocalQueueReference(tc.namespace, tc.name)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("NewLocalQueueReference(%q, %q) mismatch (-want,+got):\n%s", tc.namespace, tc.name, diff)
			}
		})
	}
}

func TestParseLocalQueueReference(t *testing.T) {
	cases := map[string]struct {
		ref           LocalQueueReference
		wantNamespace string
		wantName      kueue.LocalQueueName
		wantErr       error
	}{
		"valid": {
			ref:           "team-a/lq",
			wantNamespace: "team-a",
			wantName:      "lq",
		},
		"empty": {
			ref:     "",
			wantErr: ErrInvalidLocalQueueReference,
		},
		"missing separator": {
			ref:     "only-namespace",
			wantErr: ErrInvalidLocalQueueReference,
		},
		"too many parts": {
			ref:     "too/many/parts",
			wantErr: ErrInvalidLocalQueueReference,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotNamespace, gotName, err := ParseLocalQueueReference(tc.ref)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ParseLocalQueueReference(%q) error mismatch (-want,+got):\n%s", tc.ref, diff)
			}
			if diff := cmp.Diff(tc.wantNamespace, gotNamespace); diff != "" {
				t.Errorf("ParseLocalQueueReference(%q) namespace mismatch (-want,+got):\n%s", tc.ref, diff)
			}
			if diff := cmp.Diff(tc.wantName, gotName); diff != "" {
				t.Errorf("ParseLocalQueueReference(%q) name mismatch (-want,+got):\n%s", tc.ref, diff)
			}
		})
	}
}

func TestMustParseLocalQueueReference(t *testing.T) {
	cases := map[string]struct {
		ref           LocalQueueReference
		wantNamespace string
		wantName      kueue.LocalQueueName
		wantPanic     bool
	}{
		"valid": {
			ref:           "team-a/lq",
			wantNamespace: "team-a",
			wantName:      "lq",
		},
		"invalid": {
			ref:       "invalid",
			wantPanic: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.wantPanic {
				defer func() {
					if recover() == nil {
						t.Fatalf("MustParseLocalQueueReference(%q) did not panic", tc.ref)
					}
				}()
				MustParseLocalQueueReference(tc.ref)
				return
			}

			gotNamespace, gotName := MustParseLocalQueueReference(tc.ref)
			if diff := cmp.Diff(tc.wantNamespace, gotNamespace); diff != "" {
				t.Errorf("MustParseLocalQueueReference(%q) namespace mismatch (-want,+got):\n%s", tc.ref, diff)
			}
			if diff := cmp.Diff(tc.wantName, gotName); diff != "" {
				t.Errorf("MustParseLocalQueueReference(%q) name mismatch (-want,+got):\n%s", tc.ref, diff)
			}
		})
	}
}

func TestKey(t *testing.T) {
	lq := utiltestingapi.MakeLocalQueue("user-lq", "ns1").Obj()
	want := LocalQueueReference("ns1/user-lq")
	got := Key(lq)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Key() mismatch (-want,+got):\n%s", diff)
	}
}

func TestKeyFromWorkload(t *testing.T) {
	wl := utiltestingapi.MakeWorkload("wl", "ns2").Queue("wl-lq").Obj()
	want := LocalQueueReference("ns2/wl-lq")
	got := KeyFromWorkload(wl)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("KeyFromWorkload() mismatch (-want,+got):\n%s", diff)
	}
}

func TestDefaultQueueKey(t *testing.T) {
	want := LocalQueueReference("ns3/default")
	got := DefaultQueueKey("ns3")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("DefaultQueueKey() mismatch (-want,+got):\n%s", diff)
	}
}
