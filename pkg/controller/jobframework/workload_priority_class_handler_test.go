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

package jobframework

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
)

func TestWorkloadPriorityClassHandlerCreate(t *testing.T) {
	cases := map[string]struct {
		jobs            []client.Object
		isInInitialList bool
		wantRequests    []reconcile.Request
	}{
		"a created class enqueues the Jobs that name it": {
			jobs: []client.Object{
				testingjob.MakeJob("job-a", "ns-a").WorkloadPriorityClass("high").Obj(),
				testingjob.MakeJob("job-b", "ns-b").WorkloadPriorityClass("high").Obj(),
				testingjob.MakeJob("job-low", "ns-a").WorkloadPriorityClass("low").Obj(),
				testingjob.MakeJob("job-none", "ns-a").Obj(),
			},
			wantRequests: []reconcile.Request{
				{Namespace: "ns-a", Name: "job-a"},
				{Namespace: "ns-b", Name: "job-b"},
			},
		},
		"a class from the initial list enqueues nothing": {
			jobs:            []client.Object{testingjob.MakeJob("job-a", "ns-a").WorkloadPriorityClass("high").Obj()},
			isInInitialList: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().WithObjects(tc.jobs...).Build()
			h := NewWorkloadPriorityClassHandler(cl, batchv1.SchemeGroupVersion.WithKind("Job"), nil)
			q := &utiltesting.MockTypedRateLimitingInterface{}

			h.Create(ctx, event.CreateEvent{
				Object:          utiltestingapi.MakeWorkloadPriorityClass("high").Obj(),
				IsInInitialList: tc.isInInitialList,
			}, q)

			sortRequests := cmpopts.SortSlices(func(a, b reconcile.Request) bool { return a.String() < b.String() })
			if diff := cmp.Diff(tc.wantRequests, q.Items, sortRequests); diff != "" {
				t.Errorf("Unexpected reconcile requests (-want,+got):\n%s", diff)
			}
		})
	}
}
