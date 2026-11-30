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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
)

func TestNewAndParseLocalQueueReference(t *testing.T) {
	cases := map[string]struct {
		namespace string
		name      kueue.LocalQueueName
		wantRef   LocalQueueReference
	}{
		"basic": {
			namespace: "team-a",
			name:      "lq",
			wantRef:   "team-a/lq",
		},
		"default queue name": {
			namespace: "ns",
			name:      constants.DefaultLocalQueueName,
			wantRef:   "ns/default",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotRef := NewLocalQueueReference(tc.namespace, tc.name)
			if gotRef != tc.wantRef {
				t.Errorf("NewLocalQueueReference()=%q, want %q", gotRef, tc.wantRef)
			}

			gotNS, gotName, err := ParseLocalQueueReference(gotRef)
			if err != nil {
				t.Fatalf("ParseLocalQueueReference(%q) unexpected error: %v", gotRef, err)
			}
			if gotNS != tc.namespace || gotName != tc.name {
				t.Errorf("ParseLocalQueueReference()=(%q,%q), want (%q,%q)", gotNS, gotName, tc.namespace, tc.name)
			}

			mustNS, mustName := MustParseLocalQueueReference(gotRef)
			if mustNS != tc.namespace || mustName != tc.name {
				t.Errorf("MustParseLocalQueueReference()=(%q,%q), want (%q,%q)", mustNS, mustName, tc.namespace, tc.name)
			}
		})
	}
}

func TestParseLocalQueueReferenceInvalid(t *testing.T) {
	cases := []LocalQueueReference{
		"",
		"only-namespace",
		"too/many/parts",
	}
	for _, ref := range cases {
		t.Run(string(ref), func(t *testing.T) {
			_, _, err := ParseLocalQueueReference(ref)
			if err == nil {
				t.Fatalf("ParseLocalQueueReference(%q) want error, got nil", ref)
			}
		})
	}
}

func TestMustParseLocalQueueReferencePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("MustParseLocalQueueReference() did not panic on invalid ref")
		}
	}()
	MustParseLocalQueueReference("invalid")
}

func TestKeyHelpers(t *testing.T) {
	lq := &kueue.LocalQueue{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-lq",
			Namespace: "ns1",
		},
	}
	if got, want := Key(lq), LocalQueueReference("ns1/user-lq"); got != want {
		t.Errorf("Key()=%q, want %q", got, want)
	}

	wl := &kueue.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns2",
		},
		Spec: kueue.WorkloadSpec{
			QueueName: "wl-lq",
		},
	}
	if got, want := KeyFromWorkload(wl), LocalQueueReference("ns2/wl-lq"); got != want {
		t.Errorf("KeyFromWorkload()=%q, want %q", got, want)
	}

	if got, want := DefaultQueueKey("ns3"), NewLocalQueueReference("ns3", constants.DefaultLocalQueueName); got != want {
		t.Errorf("DefaultQueueKey()=%q, want %q", got, want)
	}
}
