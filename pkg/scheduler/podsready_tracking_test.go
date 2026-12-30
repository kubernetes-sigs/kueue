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

package scheduler

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp/cmpopts"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
)

// ignoreInitialPodsReady ignores the PodsReady=False condition that the
// scheduler sets with each quota reservation. TestPrepareWorkloadPodsReady
// covers it.
var ignoreInitialPodsReady = cmpopts.IgnoreSliceElements(func(c metav1.Condition) bool {
	return c.Type == kueue.WorkloadPodsReady && c.Status == metav1.ConditionFalse && c.Reason == kueue.WorkloadWaitForStart
})

func TestPrepareWorkloadPodsReady(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ready := metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue, Reason: kueue.WorkloadStarted, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}
	reserved := metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue, Reason: "QuotaReserved", LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}
	cases := map[string]struct {
		disable    bool
		conditions []metav1.Condition
		wantReason string
	}{
		"new reservation":                            {wantReason: kueue.WorkloadWaitForStart},
		"new reservation resets a stale True":        {conditions: []metav1.Condition{ready}, wantReason: kueue.WorkloadWaitForStart},
		"second pass keeps PodsReady=True":           {conditions: []metav1.Condition{ready, reserved}, wantReason: kueue.WorkloadStarted},
		"readiness not tracked, condition is absent": {disable: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.DisableWaitForPodsReady, tc.disable)
			s := &Scheduler{clock: testingclock.NewFakeClock(now)}
			wl := &kueue.Workload{Status: kueue.WorkloadStatus{Conditions: tc.conditions}}
			s.prepareWorkload(logr.Discard(), wl, &schdcache.ClusterQueueSnapshot{}, &kueue.Admission{ClusterQueue: "cq"})
			if !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadAdmitted) && !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadQuotaReserved) {
				t.Fatal("quota not reserved")
			}
			got := ""
			if c := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady); c != nil {
				got = c.Reason
			}
			if got != tc.wantReason {
				t.Errorf("PodsReady reason: want %q, got %q", tc.wantReason, got)
			}
		})
	}
}
