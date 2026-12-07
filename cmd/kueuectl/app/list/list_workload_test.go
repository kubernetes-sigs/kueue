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
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/resource"
	fakediscovery "k8s.io/client-go/discovery/fake"
	restfake "k8s.io/client-go/rest/fake"
	kubetesting "k8s.io/client-go/testing"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	visibility "sigs.k8s.io/kueue/apis/visibility/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func TestWorkloadCmd(t *testing.T) {
	testStartTime := time.Now()

	testCases := map[string]struct {
		ns                     string
		apiResourceLists       []*metav1.APIResourceList
		pendingWorkloads       []visibility.PendingWorkload
		pendingSummaryNotFound bool
		objs                   []runtime.Object
		args                   []string
		mapperKinds            []schema.GroupVersionKind
		job                    []runtime.Object
		// forbiddenLocalQueues makes Get on these LocalQueues return Forbidden.
		forbiddenLocalQueues  []string
		listPages             []runtime.Object
		wantAuxiliaryGetCalls map[string]int
		wantOut               string
		wantOutErr            string
		wantErr               string
	}{
		"should print workload list with namespace filter": {
			ns: "ns1",
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", "ns1").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", "ns2").
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with localqueue filter": {
			args: []string{"--localqueue", "lq1"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with localqueue filter (short flag)": {
			args: []string{"-q", "lq1"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with clusterqueue filter": {
			args: []string{"--clusterqueue", "cq1"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print pending workload list with clusterqueue filter resolved through localqueue": {
			args: []string{"--clusterqueue", "cq1", "--status", "pending"},
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeLocalQueue("lq2", metav1.NamespaceDefault).ClusterQueue("cq2").Obj(),
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j3", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
						Reason: "Admitted",
					}).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should not read localqueues of workloads excluded by other filters": {
			args: []string{"--localqueue", "lq1", "--clusterqueue", "cq1"},
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			forbiddenLocalQueues: []string{"lq2"},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with clusterqueue filter (short flag)": {
			args: []string{"-c", "cq1"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with all status flag": {
			args: []string{"--status", "all"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j3", "test-uid").
					Queue("lq3").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq3").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl4", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j4", "test-uid").
					Queue("lq4").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq4").Obj()).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)),
						},
						{
							Type:               kueue.WorkloadFinished,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl5", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j5", "test-uid").
					Queue("lq5").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq5").Obj()).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)),
						},
						{
							Type:               kueue.WorkloadFinished,
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS     POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                    60m
wl2               j2         lq2          cq2            ADMITTED                       60m         120m
wl3               j3         lq3          cq3            PENDING                                    120m
wl4               j4         lq4          cq4            FINISHED                       60m         3h
wl5               j5         lq5          cq5            ADMITTED                       120m        3h
`,
		},
		"should print workload list with only admitted and finished status flags": {
			args: []string{"--status", "admitted", "--status", "finished"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j3", "test-uid").
					Queue("lq3").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq3").Obj()).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)),
						},
						{
							Type:               kueue.WorkloadFinished,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS     POSITION IN QUEUE   EXEC TIME   AGE
wl2               j2         lq2          cq2            ADMITTED                       60m         120m
wl3               j3         lq3          cq3            FINISHED                       60m         3h
`,
		},
		"should print workload list with only pending filter": {
			args: []string{"--status", "pending"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:   kueue.WorkloadFinished,
							Status: metav1.ConditionTrue,
						},
					}...).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with only quotareserved filter": {
			args: []string{"--status", "quotareserved"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:   kueue.WorkloadQuotaReserved,
							Status: metav1.ConditionTrue,
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:   kueue.WorkloadQuotaReserved,
							Status: metav1.ConditionFalse,
						},
					}...).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS          POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            QUOTARESERVED                                   60m
`,
		},
		"should print workload list with only admitted filter": {
			args: []string{"--status", "admitted"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
					}...).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS     POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            ADMITTED                       60m         60m
`,
		},
		"should print workload list with only finished status filter": {
			args: []string{"--status", "finished"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
						{
							Type:               kueue.WorkloadFinished,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Truncate(time.Second)),
						},
					}...).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Conditions([]metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)),
						},
						{
							Type:               kueue.WorkloadFinished,
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.NewTime(testStartTime.Truncate(time.Second)),
						},
					}...).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS     POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            FINISHED                       60m         60m
`,
		},
		"should print workload list with label selector filter": {
			args: []string{"--selector", "key=value1"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Label("key", "value1").
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Label("key", "value2").
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with label selector filter (short flag)": {
			args: []string{"-l", "key=value1"},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1*time.Hour).Truncate(time.Second)).
					Label("key", "value1").
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2*time.Hour).Truncate(time.Second)).
					Label("key", "value2").
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with Job types": {
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "",
						},
					},
				},
				{
					GroupVersion: "ray.io/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "rayjob",
							Kind:         "RayJob",
							Group:        "ray.io",
						},
					},
				}, {
					GroupVersion: "kubeflow.org/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "pytorchjob",
							Kind:         "PyTorchJob",
							Group:        "kubeflow.org",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).
					OwnerReference(kftraining.SchemeGroupVersion.WithKind(kftraining.PyTorchJobKind), "j3", "test-uid").
					Queue("lq3").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq3").Obj()).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE                  JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job                       j1         lq1          cq1            PENDING                                   60m
wl2    rayjob.ray.io             j2         lq2          cq2            PENDING                                   120m
wl3    pytorchjob.kubeflow....   j3         lq3          cq3            PENDING                                   3h
`,
		},
		"should print sorted job types and names for a workload with multiple owners": {
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "pod",
							Kind:         "Pod",
							Group:        "",
						},
					},
				},
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod-c", "pod-uid-c").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-a", "job-uid-a").
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod-b", "pod-uid-b").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME              LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job, pod   job-a, pod-b, pod-c   lq1          cq1            PENDING                                   60m
`,
		},
		"should print workload list with resource filter": {
			args: []string{"--for", "job.batch/job-test"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(kftraining.SchemeGroupVersion.WithKind(kftraining.PyTorchJobKind), "job-test", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.Job{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid"),
				},
			},
			wantOut: `NAME   JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job.batch   job-test   lq1          cq1            PENDING                                   120m
`,
		},
		"should print workload list with resource filter and composable jobs": {
			args: []string{"--for", "pod/pod-test-1"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
				{
					GroupVersion: "v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "pod",
							Kind:         "Pod",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod-test-1", "pod-test-uid-1").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				corev1.SchemeGroupVersion.WithKind("Pod"),
			},
			job: []runtime.Object{
				testingpod.MakePod("pod-test", metav1.NamespaceDefault).
					UID("pod-test-uid-1").
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME     LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl2    pod        pod-test-1   lq2          cq2            PENDING                                   3h
`,
		},
		"should print workload list with custom resource filter": {
			args: []string{"--for", "rayjob/job-test"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "ray.io/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "rayjob",
							Kind:         "RayJob",
							Group:        "ray.io",
						},
					},
				},
				{
					GroupVersion: "kubeflow.org/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "pytorchjob",
							Kind:         "PyTorchJob",
							Group:        "kubeflow.org",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid-1").
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "job-test", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid-2").
					OwnerReference(kftraining.SchemeGroupVersion.WithKind(kftraining.PyTorchJobKind), "job-test", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				rayv1.GroupVersion.WithKind("RayJob"),
			},
			job: []runtime.Object{
				&rayv1.RayJob{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid-1"),
				},
			},
			wantOut: `NAME   JOB TYPE        JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    rayjob.ray.io   job-test   lq1          cq1            PENDING                                   120m
`,
		},
		"should print workload list with full resource filter": {
			args: []string{"--for", "rayjob.ray.io/job-test"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "ray.io/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "rayjob",
							Kind:         "RayJob",
							Group:        "ray.io",
						},
					},
				},
				{
					GroupVersion: "kubeflow.org/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "pytorchjob",
							Kind:         "PyTorchJob",
							Group:        "kubeflow.org",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid-1").
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "job-test", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid-2").
					OwnerReference(kftraining.SchemeGroupVersion.WithKind(kftraining.PyTorchJobKind), "job-test", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-3 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				rayv1.GroupVersion.WithKind("RayJob"),
			},
			job: []runtime.Object{
				&rayv1.RayJob{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid-1"),
				},
			},
			wantOut: `NAME   JOB TYPE        JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    rayjob.ray.io   job-test   lq1          cq1            PENDING                                   120m
`,
		},
		"should print workload list with position in queue": {
			pendingWorkloads: []visibility.PendingWorkload{
				{
					Name:                   "wl1",
					Namespace:              metav1.NamespaceDefault,
					Priority:               10,
					LocalQueueName:         "lq1",
					PositionInClusterQueue: 11,
					PositionInLocalQueue:   12,
				},
				{
					Name:                   "wl2",
					Namespace:              metav1.NamespaceDefault,
					Priority:               20,
					LocalQueueName:         "lq2",
					PositionInClusterQueue: 21,
					PositionInLocalQueue:   22,
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
				utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
					OwnerReference(rayv1.GroupVersion.WithKind("RayJob"), "j2", "test-uid").
					Queue("lq2").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq2").Obj()).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         lq1          cq1            PENDING   12                              60m
wl2               j2         lq2          cq2            PENDING   22                              120m
`,
		},
		"should reuse auxiliary resources across workload list pages": {
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{{
						SingularName: "job",
						Kind:         "Job",
						Group:        "batch",
					}},
				},
			},
			pendingWorkloads: []visibility.PendingWorkload{
				{Name: "wl1", Namespace: metav1.NamespaceDefault, LocalQueueName: "lq1", PositionInLocalQueue: 1},
				{Name: "wl2", Namespace: metav1.NamespaceDefault, LocalQueueName: "lq1", PositionInLocalQueue: 2},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", metav1.NamespaceDefault).ClusterQueue("cq1").Obj(),
			},
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "uid1").
							Queue("lq1").
							Active(true).
							Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j2", "uid2").
							Queue("lq1").
							Active(true).
							Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
			},
			wantOut: `NAME   JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job.batch   j1         lq1          cq1            PENDING   1                               120m
wl2    job.batch   j2         lq1          cq1            PENDING   2                               60m
`,
			wantAuxiliaryGetCalls: map[string]int{
				"localqueues":   1,
				"clusterqueues": 1,
				"discovery":     1,
			},
		},
		"should use namespace-qualified local queue cache keys across workload list pages": {
			args: []string{"-A"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{{
						SingularName: "job",
						Kind:         "Job",
						Group:        "batch",
					}},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns-a").ClusterQueue("cq-a").Obj(),
				utiltestingapi.MakeLocalQueue("lq1", "ns-b").ClusterQueue("cq-b").Obj(),
			},
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", "ns-a").
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", "uid1").
							Queue("lq1").
							Active(true).
							Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl2", "ns-b").
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j2", "uid2").
							Queue("lq1").
							Active(true).
							Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
			},
			wantOut: `NAMESPACE   NAME   JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
ns-a        wl1    job.batch   j1         lq1          cq-a           PENDING                                   120m
ns-b        wl2    job.batch   j2         lq1          cq-b           PENDING                                   60m
`,
			wantAuxiliaryGetCalls: map[string]int{
				"localqueues":   2,
				"clusterqueues": 2,
				"discovery":     1,
			},
		},
		"should reuse NotFound auxiliary resources across workload list pages": {
			pendingSummaryNotFound: true,
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
							OwnerReference(schema.GroupVersion{Group: "missing.example", Version: "v1"}.WithKind("MissingJob"), "j1", "uid1").
							Queue("missing-lq").
							Active(true).
							Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
							Obj(),
						*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
							OwnerReference(schema.GroupVersion{Group: "missing.example", Version: "v1"}.WithKind("MissingJob"), "j2", "uid2").
							Queue("lq2").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("missing-cq").Obj()).
							Creation(testStartTime.Add(-110 * time.Minute).Truncate(time.Second)).
							Obj(),
					},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).
							OwnerReference(schema.GroupVersion{Group: "missing.example", Version: "v1"}.WithKind("MissingJob"), "j3", "uid3").
							Queue("missing-lq").
							Active(true).
							Creation(testStartTime.Add(-100 * time.Minute).Truncate(time.Second)).
							Obj(),
						*utiltestingapi.MakeWorkload("wl4", metav1.NamespaceDefault).
							OwnerReference(schema.GroupVersion{Group: "missing.example", Version: "v1"}.WithKind("MissingJob"), "j4", "uid4").
							Queue("lq2").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("missing-cq").Obj()).
							Creation(testStartTime.Add(-90 * time.Minute).Truncate(time.Second)).
							Obj(),
					},
				},
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1               j1         missing-lq                  PENDING                                   120m
wl2               j2         lq2          missing-cq     PENDING                                   110m
wl3               j3         missing-lq                  PENDING                                   100m
wl4               j4         lq2          missing-cq     PENDING                                   90m
`,
			wantAuxiliaryGetCalls: map[string]int{
				"localqueues":   1,
				"clusterqueues": 1,
				"discovery":     1,
			},
		},
		"should print a single yaml document across pages": {
			args: []string{"-o", "yaml"},
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items:    []kueue.Workload{{Name: "wl1", Namespace: metav1.NamespaceDefault}},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{{Name: "wl2", Namespace: metav1.NamespaceDefault}},
				},
			},
			wantOut: `apiVersion: kueue.x-k8s.io/v1beta2
items:
- metadata:
    name: wl1
    namespace: default
  spec:
    podSets: null
  status: {}
- metadata:
    name: wl2
    namespace: default
  spec:
    podSets: null
  status: {}
kind: WorkloadList
metadata: {}
`,
		},
		"should list an owner-referenced workload when the job uid label is missing": {
			args: []string{"--for", "job.batch/job-test", "-l", "app=foo"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label("app", "foo").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.Job{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid"),
				},
			},
			wantOut: `NAME   JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job.batch   job-test   lq1          cq1            PENDING                                   120m
`,
		},
		"should list each workload once when the job uid search spans pages": {
			args: []string{"--for", "job.batch/job-test"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			// wl2 is on the second page. The last page is empty, which must not
			// start the owner-reference fallback that would list wl1 again from objs.
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
							Label(constants.JobUIDLabel, "job-test-uid").
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
							Queue("lq1").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
							Condition(metav1.Condition{
								Type:   kueue.WorkloadQuotaReserved,
								Status: metav1.ConditionFalse,
								Reason: "Pending",
							}).
							Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
				&kueue.WorkloadList{
					Continue: "page3",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
							Label(constants.JobUIDLabel, "job-test-uid").
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
							Queue("lq1").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
							Condition(metav1.Condition{
								Type:   kueue.WorkloadQuotaReserved,
								Status: metav1.ConditionFalse,
								Reason: "Pending",
							}).
							Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
				&kueue.WorkloadList{},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: "Pending",
					}).
					Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.Job{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid"),
				},
			},
			wantOut: `NAME   JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job.batch   job-test   lq1          cq1            PENDING                                   120m
wl2    job.batch   job-test   lq1          cq1            PENDING                                   60m
`,
		},
		"should list each workload once when the owner-reference fallback spans pages": {
			args: []string{"--for", "job.batch/job-test"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			// The job uid search finds nothing, so the fallback lists the
			// remaining pages and keeps the Workloads owned by job-test.
			listPages: []runtime.Object{
				&kueue.WorkloadList{},
				&kueue.WorkloadList{
					Continue: "page2",
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
							Queue("lq1").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
							Condition(metav1.Condition{
								Type:   kueue.WorkloadQuotaReserved,
								Status: metav1.ConditionFalse,
								Reason: "Pending",
							}).
							Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
							Queue("lq1").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
							Condition(metav1.Condition{
								Type:   kueue.WorkloadQuotaReserved,
								Status: metav1.ConditionFalse,
								Reason: "Pending",
							}).
							Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.Job{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid"),
				},
			},
			wantOut: `NAME   JOB TYPE    JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1    job.batch   job-test   lq1          cq1            PENDING                                   120m
wl2    job.batch   job-test   lq1          cq1            PENDING                                   60m
`,
		},
		"should keep the job uid search when its empty first page has a continue token": {
			args: []string{"--for", "job.batch/job-test"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			// The first page is empty but has a continue token, so the job uid
			// search must go on. wl1 has no owner reference, so the fallback
			// would drop it.
			listPages: []runtime.Object{
				&kueue.WorkloadList{
					Continue: "page2",
				},
				&kueue.WorkloadList{
					Items: []kueue.Workload{
						*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
							Label(constants.JobUIDLabel, "job-test-uid").
							Queue("lq1").
							Active(true).
							Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
							Condition(metav1.Condition{
								Type:   kueue.WorkloadQuotaReserved,
								Status: metav1.ConditionFalse,
								Reason: "Pending",
							}).
							Creation(testStartTime.Add(-2 * time.Hour).Truncate(time.Second)).
							Obj(),
					},
				},
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.Job{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid"),
				},
			},
			wantOut: `NAME   JOB TYPE   JOB NAME   LOCALQUEUE   CLUSTERQUEUE   STATUS    POSITION IN QUEUE   EXEC TIME   AGE
wl1                          lq1          cq1            PENDING                                   120m
`,
		},
		"should finish when the selector already contains the job uid label": {
			args: []string{"--for", "job.batch/job-test", "-l", "app=foo," + constants.JobUIDLabel + "=job-test-uid"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label("app", "foo").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.Job{
					Name:      "job-test",
					Namespace: "default",
					UID:       types.UID("job-test-uid"),
				},
			},
			wantOutErr: fmt.Sprintf("No resources found in %s namespace.\n", metav1.NamespaceDefault),
		},
		"should fail with invalid status value": {
			args:    []string{"--status", "unknown"},
			wantErr: `invalid status value (unknown). Must be "all", "pending", "quotareserved", "admitted" or "finished"`,
		},
		"should fail with invalid --for format without slash": {
			args:        []string{"--for", "job"},
			mapperKinds: []schema.GroupVersionKind{batchv1.SchemeGroupVersion.WithKind("Job")},
			wantErr:     "invalid value 'job' used in --for flag; value must be in the format TYPE[.API-GROUP]/NAME",
		},
		"should fail with invalid --for format with trailing slash": {
			args:        []string{"--for", "job/"},
			mapperKinds: []schema.GroupVersionKind{batchv1.SchemeGroupVersion.WithKind("Job")},
			wantErr:     "invalid value 'job/' used in --for flag; value must be in the format TYPE[.API-GROUP]/NAME",
		},
		"should fail with invalid --for format with multiple slashes": {
			args:        []string{"--for", "job/test/extra"},
			mapperKinds: []schema.GroupVersionKind{batchv1.SchemeGroupVersion.WithKind("Job")},
			wantErr:     "arguments in resource/name form may not have more than one slash",
		},
		"should print not found error and no workloads with missing resource filter target": {
			args: []string{"--for", "job.batch/missing-job"},
			apiResourceLists: []*metav1.APIResourceList{
				{
					GroupVersion: "batch/v1",
					APIResources: []metav1.APIResource{
						{
							SingularName: "job",
							Kind:         "Job",
							Group:        "batch",
						},
					},
				},
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
					Label(constants.JobUIDLabel, "job-test-uid").
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-test", "job-test-uid").
					Queue("lq1").
					Active(true).
					Admission(utiltestingapi.MakeAdmission("cq1").Obj()).
					Creation(testStartTime.Add(-1 * time.Hour).Truncate(time.Second)).
					Obj(),
			},
			mapperKinds: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
			},
			job: []runtime.Object{
				&batchv1.JobList{},
			},
			wantOutErr: fmt.Sprintf("No resources found in %s namespace.\n", metav1.NamespaceDefault),
		},
		"should print not found error": {
			wantOutErr: fmt.Sprintf("No resources found in %s namespace.\n", metav1.NamespaceDefault),
		},
		"should print not found error with all-namespaces filter": {
			args:       []string{"-A"},
			wantOutErr: "No resources found\n",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			clientset := fake.NewSimpleClientset(tc.objs...)
			auxiliaryGetCalls := make(map[string]int)
			if len(tc.listPages) > 0 {
				prependPagedListReactor(clientset, "workloads", tc.listPages)
			}

			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)
			if len(tc.ns) > 0 {
				tcg.WithNamespace(tc.ns)
			}

			if len(tc.mapperKinds) != 0 {
				mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{})
				for _, k := range tc.mapperKinds {
					mapper.Add(k, apimeta.RESTScopeNamespace)
				}
				tcg.WithRESTMapper(mapper)
			}

			if len(tc.job) != 0 {
				scheme := runtime.NewScheme()
				if err := rayv1.AddToScheme(scheme); err != nil {
					t.Errorf("Unexpected error\n%s", err)
				}
				if err := batchv1.AddToScheme(scheme); err != nil {
					t.Errorf("Unexpected error\n%s", err)
				}
				if err := corev1.AddToScheme(scheme); err != nil {
					t.Errorf("Unexpected error\n%s", err)
				}

				codec := serializer.NewCodecFactory(scheme).LegacyCodec(scheme.PrioritizedVersionsAllGroups()...)

				tcg.WithRESTClient(&restfake.RESTClient{
					NegotiatedSerializer: resource.UnstructuredPlusDefaultContentConfig().NegotiatedSerializer,
					Resp: &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(runtime.EncodeOrDie(codec, tc.job[0]))),
					},
				})
			}

			// `SimpleClientset` not allow to add `PendingWorkloadsSummary` objects,
			// because of `PendingWorkload` resources not implement `runtime.Object`.
			// Default `Reaction` handle all verbs and resources, so need to add on
			// head of chain.
			if len(tc.forbiddenLocalQueues) > 0 {
				clientset.PrependReactor("get", "localqueues", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
					name := action.(kubetesting.GetAction).GetName()
					if slices.Contains(tc.forbiddenLocalQueues, name) {
						return true, nil, apierrors.NewForbidden(kueue.Resource("localqueues"), name, nil)
					}
					return false, nil, nil
				})
			}

			clientset.PrependReactor("get", "localqueues", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
				auxiliaryGetCalls["localqueues"]++
				return false, nil, nil
			})

			clientset.PrependReactor("get", "clusterqueues", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
				auxiliaryGetCalls["clusterqueues"]++
				if tc.pendingSummaryNotFound {
					return true, nil, apierrors.NewNotFound(kueue.Resource("clusterqueues"), action.(kubetesting.GetAction).GetName())
				}
				obj := &visibility.PendingWorkloadsSummary{Items: tc.pendingWorkloads}
				return true, obj, err
			})
			clientset.Discovery().(*fakediscovery.FakeDiscovery).Resources = tc.apiResourceLists

			fc := testingclock.NewFakeClock(testStartTime)
			cmd := NewWorkloadCmd(tcg, streams, fc)
			cmd.SetArgs(tc.args)

			gotErr := cmd.Execute()
			var gotErrStr string
			if gotErr != nil {
				gotErrStr = gotErr.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErrStr); diff != "" {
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

			if tc.wantAuxiliaryGetCalls != nil {
				for _, action := range clientset.Discovery().(*fakediscovery.FakeDiscovery).Actions() {
					if action.GetVerb() == "get" && action.GetResource().Resource == "resource" {
						auxiliaryGetCalls["discovery"]++
					}
				}
				if diff := cmp.Diff(tc.wantAuxiliaryGetCalls, auxiliaryGetCalls); diff != "" {
					t.Errorf("Unexpected auxiliary API get calls (-want/+got)\n%s", diff)
				}
			}
		})
	}
}

func TestWorkloadFilter(t *testing.T) {
	ownerUID := types.UID("job-uid-1")

	testCases := map[string]struct {
		options  *WorkloadOptions
		ownerUID *types.UID
		in       *kueue.WorkloadList
		want     *kueue.WorkloadList
		wantCap  int
	}{
		"shouldn't filter when no filters are set": {
			options: &WorkloadOptions{},
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Queue("lq1").Obj(),
					*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Queue("lq2").Obj(),
				},
			},
			want: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Queue("lq1").Obj(),
					*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Queue("lq2").Obj(),
				},
			},
			wantCap: 2,
		},
		"shouldn't filter when status is all": {
			options: &WorkloadOptions{
				StatusesFilter: sets.New(workloadStatusAll),
			},
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Queue("lq1").Obj(),
					*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Queue("lq2").Obj(),
				},
			},
			want: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Queue("lq1").Obj(),
					*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Queue("lq2").Obj(),
				},
			},
			wantCap: 2,
		},
		"should filter by localqueue and preserve list capacity": {
			options: &WorkloadOptions{
				LocalQueueFilter: "lq1",
			},
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Queue("lq1").Obj(),
					*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).Queue("lq2").Obj(),
					*utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).Queue("lq2").Obj(),
					*utiltestingapi.MakeWorkload("wl4", metav1.NamespaceDefault).Queue("lq2").Obj(),
					*utiltestingapi.MakeWorkload("wl5", metav1.NamespaceDefault).Queue("lq2").Obj(),
				},
			},
			want: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).Queue("lq1").Obj(),
				},
			},
			wantCap: 5,
		},
		"should filter by status and owner reference": {
			options: &WorkloadOptions{
				StatusesFilter: sets.New(workloadStatusPending),
			},
			ownerUID: &ownerUID,
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
						OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", string(ownerUID)).
						Obj(),
					*utiltestingapi.MakeWorkload("wl2", metav1.NamespaceDefault).
						OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j2", "other-uid").
						Obj(),
					*utiltestingapi.MakeWorkload("wl3", metav1.NamespaceDefault).
						OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", string(ownerUID)).
						Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).
						Obj(),
				},
			},
			want: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl1", metav1.NamespaceDefault).
						OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "j1", string(ownerUID)).
						Obj(),
				},
			},
			wantCap: 3,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			tc.options.filterList(tc.in, tc.ownerUID)
			if diff := cmp.Diff(tc.want, tc.in); diff != "" {
				t.Errorf("Unexpected result (-want/+got):\n%s", diff)
			}
			if cap(tc.in.Items) != tc.wantCap {
				t.Errorf("Unexpected capacity: got %d, want %d", cap(tc.in.Items), tc.wantCap)
			}
		})
	}
}

func TestWorkloadForUnexpectedObjectType(t *testing.T) {
	streams, _, out, outErr := genericiooptions.NewTestIOStreams()
	clientset := fake.NewSimpleClientset()
	tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{})
	mapper.Add(batchv1.SchemeGroupVersion.WithKind("Job"), meta.RESTScopeNamespace)
	tcg.WithRESTMapper(mapper)

	scheme := runtime.NewScheme()
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	codecFactory := serializer.NewCodecFactory(scheme)
	codec := codecFactory.LegacyCodec(batchv1.SchemeGroupVersion)
	tcg.WithRESTClient(&restfake.RESTClient{
		NegotiatedSerializer: codecFactory.WithoutConversion(),
		Resp: &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(runtime.EncodeOrDie(codec, &batchv1.Job{
				Name:      "job-test",
				Namespace: metav1.NamespaceDefault,
			}))),
		},
	})

	cmd := NewWorkloadCmd(tcg, streams, testingclock.NewFakeClock(time.Now()))
	cmd.SetArgs([]string{"--for", "job/job-test"})

	err := cmd.Execute()
	if diff := cmp.Diff("unexpected type *v1.Job", func() string {
		if err == nil {
			return ""
		}
		return err.Error()
	}()); diff != "" {
		t.Errorf("Unexpected error (-want/+got)\n%s", diff)
	}
	if out.Len() != 0 {
		t.Errorf("Expected empty stdout, got %q", out.String())
	}
	if outErr.Len() != 0 {
		t.Errorf("Expected empty stderr, got %q", outErr.String())
	}
}
