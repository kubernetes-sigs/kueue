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
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

type nodeObservationReader struct {
	client.Reader
	list func(*corev1.NodeList, *metav1.ListOptions)
}

func (r nodeObservationReader) List(_ context.Context, list client.ObjectList, options ...client.ListOption) error {
	opts := (&client.ListOptions{}).ApplyOptions(options)
	r.list(list.(*corev1.NodeList), opts.AsListOptions())
	return nil
}

func TestWaitForNodeFailureQuota(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.NonTASNodeFailureRecovery, true)
	now := time.Now().Truncate(time.Second)
	failedSince := metav1.NewTime(now.Add(-time.Minute))
	for name, tc := range map[string]struct {
		observation string
		nodeReady   corev1.ConditionStatus
		deadline    time.Time
		wantWait    bool
	}{
		"usage from before failure keeps the workload pending": {
			observation: "100", nodeReady: corev1.ConditionTrue, deadline: now.Add(time.Minute), wantWait: true,
		},
		"an observation of the failed node allows normal assignment": {
			observation: "101", nodeReady: corev1.ConditionUnknown, deadline: now.Add(time.Minute),
		},
		"spec quota fallback keeps the workload pending": {
			deadline: now.Add(time.Minute), wantWait: true,
		},
		"expiry of the ordinary recovery deadline allows fallback": {
			deadline: now,
		},
	} {
		t.Run(name, func(t *testing.T) {
			wl := utiltestingapi.MakeWorkload("job", "default").Obj()
			wl.Status.NodeFailureRecovery = &kueue.NodeFailureRecoveryStatus{
				NodeName: "worker", NodeUID: "worker-uid", FailedSince: failedSince,
				RecoveryDeadline: metav1.NewTime(tc.deadline),
			}
			cq := &schdcache.ClusterQueueSnapshot{}
			if tc.observation != "" {
				cq.LocalCapacityObservation = &kueue.LocalCapacityObservation{
					ProviderUID: "provider", NodeListResourceVersion: tc.observation,
				}
			}
			var listCalled bool
			s := Scheduler{
				clock: clocktesting.NewFakeClock(now),
				nodeFailureRecoveryAPIReader: nodeObservationReader{list: func(list *corev1.NodeList, opts *metav1.ListOptions) {
					listCalled = true
					if opts.ResourceVersion != tc.observation || opts.ResourceVersionMatch != metav1.ResourceVersionMatchExact {
						t.Fatalf("Node list request = %+v, want exact version %q", opts, tc.observation)
					}
					list.ResourceVersion = opts.ResourceVersion
					node := testingnode.MakeNode("worker").StatusConditions(corev1.NodeCondition{
						Type: corev1.NodeReady, Status: tc.nodeReady, LastTransitionTime: failedSince,
					}).Obj()
					node.UID = "worker-uid"
					list.Items = []corev1.Node{*node}
				}},
			}
			e := &entry{
				clusterQueueSnapshot: cq,
			}
			e.Info = *workload.NewInfo(logr.Discard(), wl)
			if got := s.waitForNodeFailureQuota(t.Context(), logr.Discard(), e); got != tc.wantWait {
				t.Errorf("waitForNodeFailureQuota() = %t, want %t", got, tc.wantWait)
			}
			if want := tc.observation != ""; listCalled != want {
				t.Errorf("Node list called = %t, want %t", listCalled, want)
			}
			if tc.wantWait && (e.retryAt == nil || !e.retryAt.After(now) || e.retryAt.After(tc.deadline)) {
				t.Errorf("retryAt = %v, want after %v and at or before %v", e.retryAt, now, tc.deadline)
			}
		})
	}
}
