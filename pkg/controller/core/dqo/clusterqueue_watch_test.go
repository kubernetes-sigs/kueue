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

package dqo

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestClusterQueueEventHandler(t *testing.T) {
	cq := utiltestingapi.MakeClusterQueue("queue").UID("original").Generation(1)
	inSource := cq.Clone().Cohort("child")
	inDestination := cq.Clone().Cohort("destination").Generation(2)
	firstOwner := utiltestingapi.MakeEffectiveQuotaStatus().Name("former-owner")
	secondOwner := utiltestingapi.MakeEffectiveQuotaStatus().Name("new-owner").APIGroup("")
	externalOwner := utiltestingapi.MakeEffectiveQuotaStatus().Name("former-owner").APIGroup("example.com")
	objects := []client.Object{
		utiltestingapi.MakeCohort("child").Parent("parent").Obj(),
		utiltestingapi.MakeCohort("parent").Parent("implicit").Obj(),
		utiltestingapi.MakeCohort("destination").Parent("implicit").Obj(),
		utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj(),
		utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("direct").SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "queue").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("child").SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "child").
			Condition(metav1.Condition{
				Type: kueuealpha.DynamicQuotaOrchestratorDistributed, Status: metav1.ConditionFalse,
				Reason: kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
			}).Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("parent").SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "parent").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("implicit-root").SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "implicit").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("destination").SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "destination").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("former-owner").SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "elsewhere").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("new-owner").SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "other-queue").Obj(),
		utiltestingalpha.MakeDynamicQuotaOrchestrator("discovery-only").Obj(),
	}
	allDistributing := []string{"child", "destination", "direct", "former-owner", "implicit-root", "new-owner", "parent"}
	cases := map[string]struct {
		oldCQ, newCQ *kueue.ClusterQueue
		eventKind    string
		failGet      string
		failList     bool
		want         []string
		wantLists    int
	}{
		"direct root and all ancestors with overlapping owner": {
			oldCQ:     inSource.Clone().EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("child").Obj()).Obj(),
			newCQ:     inSource.Clone().Generation(2).EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("child").Obj()).Obj(),
			want:      []string{"child", "direct", "implicit-root", "parent"},
			wantLists: 1,
		},
		"cross-tree move with owner rooted elsewhere": {
			oldCQ:     inSource.Clone().EffectiveQuotaStatus(firstOwner.Obj()).Obj(),
			newCQ:     inDestination.Clone().EffectiveQuotaStatus(firstOwner.Obj()).Obj(),
			want:      []string{"child", "destination", "direct", "former-owner", "implicit-root", "parent"},
			wantLists: 1,
		},
		"owner appears without generation change or Cohort": {
			oldCQ:     cq.Obj(),
			newCQ:     cq.Clone().EffectiveQuotaStatus(secondOwner.Obj()).Obj(),
			want:      []string{"direct", "new-owner"},
			wantLists: 1,
		},
		"owner changes without generation change": {
			oldCQ:     cq.Clone().EffectiveQuotaStatus(firstOwner.Obj()).Obj(),
			newCQ:     cq.Clone().EffectiveQuotaStatus(secondOwner.Obj()).Obj(),
			want:      []string{"direct", "former-owner", "new-owner"},
			wantLists: 1,
		},
		"owner releases without generation change": {
			oldCQ:     cq.Clone().EffectiveQuotaStatus(firstOwner.Obj()).Obj(),
			newCQ:     cq.Obj(),
			want:      []string{"direct", "former-owner"},
			wantLists: 1,
		},
		"external same-name owner releases and wakes blocked subtree": {
			oldCQ:     inSource.Clone().EffectiveQuotaStatus(externalOwner.Obj()).Obj(),
			newCQ:     inSource.Obj(),
			want:      []string{"child", "direct", "implicit-root", "parent"},
			wantLists: 1,
		},
		"owner without distribution configuration": {
			oldCQ:     cq.Obj(),
			newCQ:     cq.Clone().EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("discovery-only").Obj()).Obj(),
			want:      []string{"direct"},
			wantLists: 1,
		},
		"unrelated status update is filtered": {
			oldCQ: cq.Obj(),
			newCQ: cq.Clone().PendingWorkloads(1).Obj(),
		},
		"create broadcasts": {
			eventKind: "create",
			newCQ:     cq.Obj(),
			want:      allDistributing,
			wantLists: 1,
		},
		"delete broadcasts": {
			eventKind: "delete",
			oldCQ:     cq.Obj(),
			want:      allDistributing,
			wantLists: 1,
		},
		"generic broadcasts": {
			eventKind: "generic",
			newCQ:     cq.Obj(),
			want:      allDistributing,
			wantLists: 1,
		},
		"UID change broadcasts": {
			oldCQ:     cq.Obj(),
			newCQ:     cq.Clone().UID("replacement").Generation(2).Obj(),
			want:      allDistributing,
			wantLists: 1,
		},
		"cycle on old path broadcasts": {
			oldCQ:     cq.Clone().Cohort("cycle-a").Obj(),
			newCQ:     inDestination.Obj(),
			want:      allDistributing,
			wantLists: 1,
		},
		"read error on new path broadcasts": {
			oldCQ:     inSource.Obj(),
			newCQ:     inDestination.Obj(),
			failGet:   "destination",
			want:      allDistributing,
			wantLists: 1,
		},
		"list error does not enqueue": {
			oldCQ:     inSource.Obj(),
			newCQ:     inDestination.Obj(),
			failList:  true,
			wantLists: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			listCalls := 0
			cl := utiltesting.NewClientBuilder().WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if key.Name == tc.failGet {
							return errors.New("getting Cohort failed")
						}
						return cl.Get(ctx, key, obj, opts...)
					},
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						listCalls++
						if tc.failList {
							return errors.New("listing DynamicQuotaOrchestrators failed")
						}
						return cl.List(ctx, list, opts...)
					},
				}).Build()
			h := NewReconciler(cl).clusterQueueEventHandler()
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			switch tc.eventKind {
			case "create":
				h.Create(ctx, event.CreateEvent{Object: tc.newCQ}, q)
			case "delete":
				h.Delete(ctx, event.DeleteEvent{Object: tc.oldCQ, DeleteStateUnknown: true}, q)
			case "generic":
				h.Generic(ctx, event.GenericEvent{Object: tc.newCQ}, q)
			default:
				e := event.UpdateEvent{ObjectOld: tc.oldCQ, ObjectNew: tc.newCQ}
				if participantUpdatePredicate.Update(e) {
					h.Update(ctx, e, q)
				}
			}
			var got []string
			for q.Len() > 0 {
				req, _ := q.Get()
				got = append(got, req.Name)
				q.Done(req)
			}
			slices.Sort(got)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Queued DQOs mismatch (-want +got):\n%s", diff)
			}
			if listCalls != tc.wantLists {
				t.Errorf("Client List called %d times, want %d", listCalls, tc.wantLists)
			}
		})
	}
}
