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
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestClusterQueueRun(t *testing.T) {
	testStartTime := time.Now()

	testCases := map[string]struct {
		ns         string
		objs       []runtime.Object
		listPages  []runtime.Object
		args       []string
		wantOut    string
		wantOutErr string
		wantErr    error
	}{
		"should print active cluster queue list": {
			args: []string{"--active", "true"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   1                   2                    true     60m
`,
		},
		"should print inactive cluster queue list": {
			args: []string{"--active", "false"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq2    cohort2   3                   4                    false    120m
`,
		},
		"should print cluster queue list filtered by cohort": {
			args: []string{"--cohort", "cohort1"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   1                   2                    true     60m
`,
		},
		"should print no resources found with non-matching cohort": {
			args: []string{"--cohort", "non-existent-cohort"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
			},
			wantOutErr: "No resources found\n",
		},
		"should print cluster queue list filtered by cohort and active=true": {
			args: []string{"--cohort", "cohort1", "--active=true"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq3").
					Creation(testStartTime.Add(-3*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(5).
					AdmittedWorkloads(6).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq4").
					Creation(testStartTime.Add(-4*time.Hour).Truncate(time.Second)).
					PendingWorkloads(7).
					AdmittedWorkloads(8).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   1                   2                    true     60m
`,
		},
		"should print cluster queue list filtered by cohort and active=false": {
			args: []string{"--cohort", "cohort1", "--active=false"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq3").
					Creation(testStartTime.Add(-3*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(5).
					AdmittedWorkloads(6).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq4").
					Creation(testStartTime.Add(-4*time.Hour).Truncate(time.Second)).
					PendingWorkloads(7).
					AdmittedWorkloads(8).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq2    cohort1   3                   4                    false    120m
`,
		},
		"should print cluster queue list with label selector": {
			args: []string{"--selector", "key=value1"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Label("key", "value1").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Label("key", "value2").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   1                   2                    true     60m
`,
		},
		"should print cluster queue list with label selector (short flag)": {
			args: []string{"-l", "key=value1"},
			objs: []runtime.Object{
				utiltestingapi.MakeClusterQueue("cq1").
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Cohort("cohort1").
					PendingWorkloads(1).
					AdmittedWorkloads(2).
					Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "", "").
					Label("key", "value1").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq2").
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Cohort("cohort2").
					PendingWorkloads(3).
					AdmittedWorkloads(4).
					Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "", "").
					Label("key", "value2").
					Obj(),
			},
			wantOut: `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   1                   2                    true     60m
`,
		},
		"should print not found error": {
			wantOutErr: "No resources found\n",
		},
		"should print a single yaml document across pages": {
			args: []string{"-o", "yaml"},
			listPages: []runtime.Object{
				&kueue.ClusterQueueList{
					Continue: "page2",
					Items:    []kueue.ClusterQueue{{Name: "a"}},
				},
				&kueue.ClusterQueueList{
					Items: []kueue.ClusterQueue{{Name: "b"}},
				},
			},
			wantOut: `apiVersion: kueue.x-k8s.io/v1beta2
items:
- metadata:
    name: a
  spec: {}
  status:
    admittedWorkloads: 0
    pendingWorkloads: 0
    reservingWorkloads: 0
- metadata:
    name: b
  spec: {}
  status:
    admittedWorkloads: 0
    pendingWorkloads: 0
    reservingWorkloads: 0
kind: ClusterQueueList
metadata: {}
`,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			clientset := fake.NewSimpleClientset(tc.objs...)
			if len(tc.listPages) > 0 {
				prependPagedListReactor(clientset, "clusterqueues", tc.listPages)
			}
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)

			cmd := NewClusterQueueCmd(tcg, streams, testingclock.NewFakeClock(testStartTime))
			cmd.SetArgs(tc.args)

			gotErr := cmd.Execute()
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			gotOut := out.String()
			if diff := cmp.Diff(tc.wantOut, gotOut); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}

			gotOutErr := outErr.String()
			if diff := cmp.Diff(tc.wantOutErr, gotOutErr); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestClusterQueueOptionsComplete(t *testing.T) {
	testCases := map[string]struct {
		envValue  string
		wantLimit int64
		wantErr   string
	}{
		"should use the default limit": {
			wantLimit: listlimit.DefaultListRequestLimit,
		},
		"should use the limit from the env var": {
			envValue:  "5",
			wantLimit: 5,
		},
		"should return an error for an invalid limit env var": {
			envValue: "invalid",
			wantErr:  `invalid list request limit: KUEUECTL_LIST_REQUEST_LIMIT="invalid" must be a non-negative integer`,
		},
		"should allow zero limit env var to disable pagination": {
			envValue:  "0",
			wantLimit: 0,
		},
		"should return an error for a negative limit env var": {
			envValue: "-1",
			wantErr:  `invalid list request limit: KUEUECTL_LIST_REQUEST_LIMIT="-1" must be a non-negative integer`,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.envValue != "" {
				t.Setenv(listlimit.KueuectlListRequestLimitEnvName, tc.envValue)
			}

			streams, _, _, _ := genericiooptions.NewTestIOStreams()
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(fake.NewSimpleClientset())
			o := NewClusterQueueOptions(streams, testingclock.NewFakeClock(time.Now()))

			gotErr := o.Complete(tcg)
			var gotErrStr string
			if gotErr != nil {
				gotErrStr = gotErr.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErrStr); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			if tc.wantErr == "" && o.Limit != tc.wantLimit {
				t.Errorf("Unexpected limit: got %d, want %d", o.Limit, tc.wantLimit)
			}
		})
	}
}
