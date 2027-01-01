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

package workload

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/metrics/testutil"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestCreate(t *testing.T) {
	owner := &corev1.Pod{}
	owner.Name = "test-owner"
	owner.Namespace = metav1.NamespaceDefault
	owner.UID = "test-owner-uid"
	ownerKey := types.NamespacedName{Name: owner.Name, Namespace: owner.Namespace}
	wlName := "test-wl"

	alreadyExistsErr := apierrors.NewAlreadyExists(kueue.Resource("workloads"), wlName)
	invalidErr := apierrors.NewInvalid(
		schema.GroupKind{Group: kueue.Resource("workloads").Group, Kind: "Workload"},
		wlName,
		field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), "bad", "invalid podSet")},
	)
	forbiddenErr := apierrors.NewForbidden(
		kueue.Resource("workloads"),
		wlName,
		errors.New("preferred topology is not supported"),
	)
	transientErr := apierrors.NewServiceUnavailable("API server overloaded")

	const (
		maxEventMessageLength  = 1024
		truncatedMessageSuffix = " ..."
	)
	oversizedErr := apierrors.NewForbidden(
		kueue.Resource("workloads"),
		wlName,
		errors.New(strings.Repeat("x", maxEventMessageLength)),
	)
	oversizedMessage := fmt.Sprintf("Failed to create Workload: %v", oversizedErr)
	truncatedOversizedMessage := oversizedMessage[:maxEventMessageLength-len(truncatedMessageSuffix)] + truncatedMessageSuffix

	tests := map[string]struct {
		objs        []client.Object
		createErr   error
		wantCreated bool
		wantErr     error
		wantEvents  []utiltesting.EventRecord
	}{
		"creates workload and emits CreatedWorkload event": {
			wantCreated: true,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       ownerKey,
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedWorkload,
					Message:   fmt.Sprintf("Created Workload: %s/%s", metav1.NamespaceDefault, wlName),
				},
			},
		},
		"ignores AlreadyExists error without emitting event": {
			createErr:   alreadyExistsErr,
			wantCreated: false,
			wantEvents:  []utiltesting.EventRecord{},
		},
		"ignores AlreadyExists error when the owner owns the existing Workload": {
			objs: []client.Object{
				utiltestingapi.MakeWorkload(wlName, metav1.NamespaceDefault).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), owner.Name, string(owner.UID)).
					Obj(),
			},
			createErr:   alreadyExistsErr,
			wantCreated: false,
			wantEvents:  []utiltesting.EventRecord{},
		},
		"emits FailedCreateWorkload warning when the owner does not own the existing Workload": {
			objs: []client.Object{
				utiltestingapi.MakeWorkload(wlName, metav1.NamespaceDefault).Obj(),
			},
			createErr:   alreadyExistsErr,
			wantCreated: false,
			wantErr:     errWorkloadNotOwned,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       ownerKey,
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v: Pod default/test-owner, Workload default/%s", errWorkloadNotOwned, wlName),
				},
			},
		},
		"emits FailedCreateWorkload warning on invalid error": {
			createErr:   invalidErr,
			wantCreated: false,
			wantErr:     invalidErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       ownerKey,
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v", invalidErr),
				},
			},
		},
		"emits FailedCreateWorkload warning on forbidden error": {
			createErr:   forbiddenErr,
			wantCreated: false,
			wantErr:     forbiddenErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       ownerKey,
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v", forbiddenErr),
				},
			},
		},
		"emits FailedCreateWorkload warning on transient error": {
			createErr:   transientErr,
			wantCreated: false,
			wantErr:     transientErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       ownerKey,
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v", transientErr),
				},
			},
		},
		"truncates oversized FailedCreateWorkload event message": {
			createErr:   oversizedErr,
			wantCreated: false,
			wantErr:     oversizedErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       ownerKey,
					EventType: corev1.EventTypeWarning,
					Reason:    ReasonFailedCreateWorkload,
					Message:   truncatedOversizedMessage,
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithObjects(tc.objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if tc.createErr != nil {
							return tc.createErr
						}
						return c.Create(ctx, obj, opts...)
					},
				}).
				Build()
			recorder := &utiltesting.EventRecorder{}
			wl := utiltestingapi.MakeWorkload(wlName, metav1.NamespaceDefault).Obj()

			gotCreated, gotErr := Create(ctx, cl, recorder, owner, "Pod", wl, nil, nil, nil)
			if gotCreated != tc.wantCreated {
				t.Errorf("Create() created = %v, want %v", gotCreated, tc.wantCreated)
			}
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected events (-want,+got):\n%s", diff)
			}

			stored := &kueue.Workload{}
			getErr := cl.Get(ctx, client.ObjectKeyFromObject(wl), stored)
			if tc.wantCreated && getErr != nil {
				t.Errorf("Expected Workload to be created, got error: %v", getErr)
			}
			if !tc.wantCreated && len(tc.objs) == 0 && !apierrors.IsNotFound(getErr) {
				t.Errorf("Expected Workload not to be created, got error: %v", getErr)
			}
		})
	}
}

func TestRecordWorkloadCreationLatency(t *testing.T) {
	var (
		testJobName        = "test-job"
		testLocalQueueName = kueue.LocalQueueName("test-lq")
	)

	makeOwner := func() client.Object {
		obj := &corev1.Pod{}
		obj.Name = testJobName
		obj.Namespace = metav1.NamespaceDefault
		obj.UID = types.UID(testJobName)
		return obj
	}
	recordLQ := func(fn func()) { fn() }

	testCases := map[string]struct {
		jobKind                   string
		job                       client.Object
		recordLocalQueueMetrics   func(func())
		expectedLatency           float64
		expectedLocalQueueLatency *float64
	}{
		"LeaderWorkerSet": {
			jobKind:                   "LeaderWorkerSet",
			job:                       makeOwner(),
			recordLocalQueueMetrics:   recordLQ,
			expectedLatency:           5.0,
			expectedLocalQueueLatency: new(5.0),
		},
		"GenericJob": {
			jobKind:                   "Job",
			job:                       makeOwner(),
			recordLocalQueueMetrics:   recordLQ,
			expectedLatency:           5.0,
			expectedLocalQueueLatency: new(5.0),
		},
		"StatefulSet": {
			jobKind:                   "StatefulSet",
			job:                       makeOwner(),
			recordLocalQueueMetrics:   recordLQ,
			expectedLatency:           5.0,
			expectedLocalQueueLatency: new(5.0),
		},
		"unknown LocalQueue": {
			jobKind:                 "Job",
			job:                     makeOwner(),
			recordLocalQueueMetrics: func(func()) {},
			expectedLatency:         5.0,
		},
		"nil LocalQueue metrics recorder": {
			jobKind:         "Job",
			job:             makeOwner(),
			expectedLatency: 5.0,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			metrics.WorkloadCreationLatency.Reset()
			metrics.LocalQueueWorkloadCreationLatency.Reset()

			baseTime := time.Now().Truncate(time.Second)
			jobCreationTime := baseTime.Add(-5 * time.Second)

			tc.job.SetCreationTimestamp(metav1.NewTime(jobCreationTime))

			wl := utiltestingapi.MakeWorkload("job-test-job", metav1.NamespaceDefault).Queue(testLocalQueueName).Obj()
			wl.CreationTimestamp = metav1.NewTime(baseTime)

			// Absence is checked by collecting the series; WithLabelValues would create it.
			lqLabels := map[string]string{"name": string(testLocalQueueName), "namespace": metav1.NamespaceDefault}

			tc.job.SetGeneration(2)
			recordWorkloadCreationLatency(t.Context(), tc.job, tc.jobKind, wl, tc.recordLocalQueueMetrics, nil, nil)
			if count, err := testutil.GetHistogramMetricCount(metrics.WorkloadCreationLatency.WithLabelValues(tc.jobKind, roletracker.RoleStandalone)); err != nil || count != 0 {
				t.Errorf("Expecting metric count 0 for generation > 1, got count %d, err %v", count, err)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueWorkloadCreationLatency, lqLabels); len(got) != 0 {
				t.Errorf("Expecting no LocalQueue series for generation > 1, got %v", got)
			}

			tc.job.SetGeneration(1)
			recordWorkloadCreationLatency(t.Context(), tc.job, tc.jobKind, wl, tc.recordLocalQueueMetrics, nil, nil)

			val, err := testutil.GetHistogramMetricValue(metrics.WorkloadCreationLatency.WithLabelValues(tc.jobKind, roletracker.RoleStandalone))
			if err != nil {
				t.Fatalf("Failed to get histogram metric value: %v", err)
			}
			if val != tc.expectedLatency {
				t.Errorf("Expecting metric value %f, got %f", tc.expectedLatency, val)
			}
			if tc.expectedLocalQueueLatency == nil {
				if got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueWorkloadCreationLatency, lqLabels); len(got) != 0 {
					t.Errorf("Expecting no LocalQueue series, got %v", got)
				}
			} else {
				lqVal, err := testutil.GetHistogramMetricValue(metrics.LocalQueueWorkloadCreationLatency.WithLabelValues(
					string(testLocalQueueName), metav1.NamespaceDefault, tc.jobKind, roletracker.RoleStandalone))
				if err != nil {
					t.Fatalf("Failed to get LocalQueue histogram metric value: %v", err)
				}
				if lqVal != *tc.expectedLocalQueueLatency {
					t.Errorf("Expecting LocalQueue metric value %f, got %f", *tc.expectedLocalQueueLatency, lqVal)
				}
			}
		})
	}
}
