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
	"cmp"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
	list func(context.Context, *corev1.NodeList, *metav1.ListOptions) error
}

func (r nodeObservationReader) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	opts := (&client.ListOptions{}).ApplyOptions(options)
	return r.list(ctx, list.(*corev1.NodeList), opts.AsListOptions())
}

func TestWaitForNodeFailureQuota(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	failedSince := metav1.NewTime(now.Add(-time.Minute))
	for name, tc := range map[string]struct {
		observation  string
		nodeReady    corev1.ConditionStatus
		nodeUID      string
		providerUID  string
		nodeMissing  bool
		readerError  error
		readerStalls bool
		gateOff      bool
		deadline     time.Time
		wantWait     bool
	}{
		"usage from before failure keeps the workload pending": {
			observation: "100", nodeReady: corev1.ConditionTrue, deadline: now.Add(time.Minute), wantWait: true,
		},
		"an observation of the failed node allows normal assignment": {
			observation: "101", nodeReady: corev1.ConditionUnknown, deadline: now.Add(time.Minute),
		},
		"a different provider can confirm the same failure": {
			observation: "101", nodeReady: corev1.ConditionUnknown, providerUID: "new-provider", deadline: now.Add(time.Minute),
		},
		"a healthy predecessor with the same name keeps the workload pending": {
			observation: "100", nodeReady: corev1.ConditionTrue, nodeUID: "old-worker-uid", deadline: now.Add(time.Minute), wantWait: true,
		},
		"a replacement with the same name leaves confirmation to the ordinary timeout": {
			observation: "102", nodeReady: corev1.ConditionTrue, nodeUID: "new-worker-uid", deadline: now.Add(time.Minute), wantWait: true,
		},
		"an unhealthy predecessor with a matching transition cannot confirm another UID": {
			observation: "100", nodeReady: corev1.ConditionUnknown, nodeUID: "old-worker-uid", deadline: now.Add(time.Minute), wantWait: true,
		},
		"a snapshot without the node does not establish when it disappeared": {
			observation: "100", nodeMissing: true, deadline: now.Add(time.Minute), wantWait: true,
		},
		"an API error keeps the workload pending": {
			observation: "101", readerError: errors.New("snapshot unavailable"), deadline: now.Add(time.Minute), wantWait: true,
		},
		"a stalled API read is bounded by the recovery deadline": {
			observation: "101", readerStalls: true, deadline: now.Add(25 * time.Millisecond), wantWait: true,
		},
		"disabling the gate ignores persisted recovery state": {
			observation: "100", nodeReady: corev1.ConditionTrue, gateOff: true, deadline: now.Add(time.Minute),
		},
		"spec quota fallback keeps the workload pending": {
			deadline: now.Add(time.Minute), wantWait: true,
		},
		"expiry of the ordinary recovery deadline allows fallback": {
			deadline: now,
		},
	} {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.NonTASNodeFailureRecovery, !tc.gateOff)
			wl := utiltestingapi.MakeWorkload("job", "default").Obj()
			wl.Status.NodeFailureRecovery = &kueue.NodeFailureRecoveryStatus{
				NodeName: "worker", NodeUID: "worker-uid", FailedSince: failedSince,
				RecoveryDeadline: metav1.NewTime(tc.deadline),
			}
			cq := &schdcache.ClusterQueueSnapshot{}
			if tc.observation != "" {
				cq.LocalCapacityObservation = &kueue.LocalCapacityObservation{
					ProviderUID: cmp.Or(tc.providerUID, "provider"), NodeListResourceVersion: tc.observation,
				}
			}
			var listCalled bool
			s := Scheduler{
				clock: clocktesting.NewFakeClock(now),
				nodeFailureRecoveryAPIReader: nodeObservationReader{list: func(ctx context.Context, list *corev1.NodeList, opts *metav1.ListOptions) error {
					listCalled = true
					if opts.ResourceVersion != tc.observation || opts.ResourceVersionMatch != metav1.ResourceVersionMatchExact {
						t.Fatalf("Node list request = %+v, want exact version %q", opts, tc.observation)
					}
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) > min(2*time.Second, tc.deadline.Sub(now)) {
						t.Fatalf("Node list has no bounded request deadline: %v", deadline)
					}
					if tc.readerStalls {
						<-ctx.Done()
						return ctx.Err()
					}
					if tc.readerError != nil {
						return tc.readerError
					}
					list.ResourceVersion = opts.ResourceVersion
					if tc.nodeMissing {
						return nil
					}
					node := testingnode.MakeNode("worker").StatusConditions(corev1.NodeCondition{
						Type: corev1.NodeReady, Status: tc.nodeReady, LastTransitionTime: failedSince,
					}).Obj()
					node.UID = types.UID(cmp.Or(tc.nodeUID, "worker-uid"))
					list.Items = []corev1.Node{*node}
					return nil
				}},
			}
			e := &entry{
				clusterQueueSnapshot: cq,
			}
			e.Info = *workload.NewInfo(logr.Discard(), wl)
			if got := s.waitForNodeFailureQuota(t.Context(), logr.Discard(), e); got != tc.wantWait {
				t.Errorf("waitForNodeFailureQuota() = %t, want %t", got, tc.wantWait)
			}
			if want := tc.observation != "" && !tc.gateOff; listCalled != want {
				t.Errorf("Node list called = %t, want %t", listCalled, want)
			}
			if tc.wantWait && (e.retryAt == nil || !e.retryAt.After(now) || e.retryAt.After(tc.deadline)) {
				t.Errorf("retryAt = %v, want after %v and at or before %v", e.retryAt, now, tc.deadline)
			}
		})
	}
}
