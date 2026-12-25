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

package policy

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestCandidatesOrderingLocalQueueFSUsage(t *testing.T) {
	now := time.Now()
	_, baseLog := utiltesting.ContextWithLog(t)
	baseWl := utiltestingapi.MakeWorkload("wl", "default").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now)

	type logEntry struct {
		Msg    string   `json:"msg"`
		UsageA *float64 `json:"usageA,omitempty"`
		UsageB *float64 `json:"usageB,omitempty"`
	}

	cases := map[string]struct {
		afsEnabled bool
		nameA      string
		lqA        kueue.LocalQueueName
		prioA      int32
		usageA     *float64
		nameB      string
		lqB        kueue.LocalQueueName
		prioB      int32
		usageB     *float64
		want       int
		wantLogs   []logEntry
	}{
		"equal usage values with distinct pointers fall back to priority without logging": {
			afsEnabled: true,
			nameA:      "wl-a",
			lqA:        "lq-a",
			prioA:      1,
			usageA:     new(0.5),
			nameB:      "wl-b",
			lqB:        "lq-b",
			prioB:      10,
			usageB:     new(0.5),
			want:       -1,
			wantLogs:   nil,
		},
		"equal usage values and equal priority fall back to UID without logging": {
			afsEnabled: true,
			nameA:      "wl-b",
			lqA:        "lq-a",
			prioA:      5,
			usageA:     new(0.5),
			nameB:      "wl-a",
			lqB:        "lq-b",
			prioB:      5,
			usageB:     new(0.5),
			want:       1,
			wantLogs:   nil,
		},
		"unequal usage values order higher usage first and log dereferenced floats": {
			afsEnabled: true,
			nameA:      "wl-a",
			lqA:        "lq-a",
			prioA:      10,
			usageA:     new(0.25),
			nameB:      "wl-b",
			lqB:        "lq-b",
			prioB:      1,
			usageB:     new(0.75),
			want:       1,
			wantLogs: []logEntry{{
				Msg:    "Comparing workloads by LocalQueue fair sharing usage",
				UsageA: new(0.25),
				UsageB: new(0.75),
			}},
		},
		"different usage pointers ignored when AFS is disabled": {
			afsEnabled: false,
			nameA:      "wl-a",
			lqA:        "lq-a",
			prioA:      10,
			usageA:     new(0.25),
			nameB:      "wl-b",
			lqB:        "lq-b",
			prioB:      1,
			usageB:     new(0.75),
			want:       1,
			wantLogs:   nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			wlA := baseWl.Clone().Name(tc.nameA).UID(types.UID(tc.nameA)).Queue(tc.lqA).Priority(tc.prioA).Obj()
			infoA := workload.NewInfo(baseLog, wlA)
			infoA.LocalQueueFSUsage = tc.usageA

			wlB := baseWl.Clone().Name(tc.nameB).UID(types.UID(tc.nameB)).Queue(tc.lqB).Priority(tc.prioB).Obj()
			infoB := workload.NewInfo(baseLog, wlB)
			infoB.LocalQueueFSUsage = tc.usageB

			var gotLogs []logEntry
			log := funcr.NewJSON(func(obj string) {
				var entry logEntry
				if err := json.Unmarshal([]byte(obj), &entry); err != nil {
					t.Fatalf("Failed to unmarshal log line %q: %v", obj, err)
				}
				gotLogs = append(gotLogs, entry)
			}, funcr.Options{Verbosity: 5})

			got := CandidatesOrdering(log, tc.afsEnabled, infoA, infoB, "cq", now)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected CandidatesOrdering() result (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantLogs, gotLogs); diff != "" {
				t.Errorf("Unexpected V(5) logs (-want,+got):\n%s", diff)
			}
		})
	}
}
