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

package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	utilindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/dra"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func TestAdmittedNotReadyWorkload(t *testing.T) {
	now := time.Now()
	minuteAgo := now.Add(-time.Minute)
	fakeClock := testingclock.NewFakeClock(now)

	testCases := map[string]struct {
		workload            kueue.Workload
		waitForPodsReady    *waitForPodsReadyConfig
		featureGates        map[featuregate.Feature]bool
		wantUnderlyingCause kueue.EvictionUnderlyingCause
		wantRecheckAfter    time.Duration
	}{
		"workload without Admitted condition; not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{},
		},
		"gate off ignores an expired scheduling deadline from a previous configuration": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
			},
			workload: *utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), minuteAgo).
				AdmittedAt(true, minuteAgo).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(minuteAgo)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(minuteAgo.Add(time.Second))}).
				Obj(),
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(time.Second)},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"workload with Admitted=True, no PodsReady; counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"workload with Admitted=True, no PodsReady, but no timeout configured; not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
		},
		"workload with Admitted=True, no PodsReady; timeout exceeded": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-7 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    0,
		},
		"with reason WorkloadWaitForPodsReadyStart; workload with Admitted=True, PodsReady=False; counting since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"with reason PodsReady; workload with Admitted=True, PodsReady=False; counting since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             "PodsReady",
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"workload with Admitted=True, PodsReady=False, Reason=WorkloadWaitForPodsReadyRecovery": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForRecovery,
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{recoveryTimeout: new(3 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForRecovery,
			wantRecheckAfter:    3 * time.Minute,
		},
		"workload with Admitted=True, PodsReady=False, Reason=WorkloadWaitForPodsReadyRecovery, recoveryTimeout not configured": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForRecovery,
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady: &waitForPodsReadyConfig{recoveryTimeout: nil},
		},
		"workload with Admitted=Unknown; not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionUnknown,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady: &waitForPodsReadyConfig{timeout: 5 * time.Minute},
		},
		"workload with Admitted=False, not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionUnknown,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady: &waitForPodsReadyConfig{timeout: 5 * time.Minute},
		},
		"workload with Admitted=True, PodsReady=True; not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady: &waitForPodsReadyConfig{timeout: 5 * time.Minute},
		},
		"PodsReady=False/WaitForScheduling with a delayed observation; counting unscheduledTimeout since admission": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    0,
		},
		"PodsReady=False/WaitForScheduling with a current PodsScheduled=False; unscheduledTimeout exceeded": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-4 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    0,
		},
		"PodsReady=False/WaitForScheduling with a current PodsScheduled=False; the scheduling deadline is capped at admitted.LastTransitionTime + timeout": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-4 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-30 * time.Second)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-30 * time.Second)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(6 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    time.Minute,
		},
		"PodsReady=False/WaitForScheduling with a current PodsScheduled=False; unscheduledTimeout not configured; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WaitForScheduling without PodsScheduled; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WaitForScheduling with a PodsScheduled=False left over from a previous admission; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WaitForScheduling with a PodsScheduled=False transitioned in the same second as the admission; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WaitForScheduling with a PodsScheduled=False reset by the tracker; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    2 * time.Minute,
		},
		"PodsReady=False/WaitForScheduling with a current PodsScheduled=Unknown; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionUnknown,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    2 * time.Minute,
		},
		"PodsReady=False/WaitForScheduling with a current PodsScheduled=True; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionTrue,
							Reason:             kueue.WorkloadAllRequiredPodsScheduled,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    2 * time.Minute,
		},
		"PodsReady=False/WaitForStart with a current PodsScheduled=False; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-4 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    time.Minute,
		},
		"without PodsReady with a current PodsScheduled=False; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-4 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    time.Minute,
		},
		"with the legacy reason PodsReady and a current PodsScheduled=False; counting timeout since admitted.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-4 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             "PodsReady",
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    time.Minute,
		},
		"PodsReady=False/WaitForRecovery with a current PodsScheduled=False; counting recoveryTimeout since PodsReady.LastTransitionTime": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForRecovery,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-9 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, recoveryTimeout: new(3 * time.Minute), unscheduledTimeout: new(2 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForRecovery,
			wantRecheckAfter:    2 * time.Minute,
		},
		"PodsReady=False/WaitForRecovery with a current PodsScheduled=False; recoveryTimeout not configured; not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForRecovery,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-9 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady: &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
		},
		"PodsReady=True with a current PodsScheduled=False; not counting": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionTrue,
							Reason:             kueue.WorkloadStarted,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(now.Add(-9 * time.Minute)),
						},
					},
				},
			},
			waitForPodsReady: &waitForPodsReadyConfig{timeout: 5 * time.Minute, unscheduledTimeout: new(2 * time.Minute)},
		},
		"PodsReady=False/WaitForScheduling with a current PodsScheduled=False and the maximum durations; no overflow": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsScheduled,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForScheduling,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: math.MaxInt64, unscheduledTimeout: new(time.Duration(math.MaxInt64))},
			wantUnderlyingCause: kueue.WorkloadWaitForScheduling,
			wantRecheckAfter:    math.MaxInt64 - 3*time.Minute,
		},
		"PodsReady=False/WaitForStart with the maximum timeout; no overflow": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(now.Add(-3 * time.Minute)),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: math.MaxInt64},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    math.MaxInt64 - 3*time.Minute,
		},
		"PodsReady=False/WaitForRecovery with annotation timeout only; recoveryTimeout defaults to cluster-level configuration": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			workload: kueue.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						controllerconstants.WaitForPodsReadyAnnotation: `{"timeoutSeconds": 300}`,
					},
				},
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForRecovery,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{recoveryTimeout: new(5 * time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForRecovery,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WaitForStart with spec recovery timeout only; start timeout defaults to cluster-level configuration": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			workload: *utiltestingapi.MakeWorkload("wl", "ns").
				WaitForPodsReady(&kueue.WaitForPodsReady{RecoveryTimeoutSeconds: new(int64(120))}).
				Admission(&kueue.Admission{}).
				AdmittedAt(true, minuteAgo).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadPodsReady,
					Status:             metav1.ConditionFalse,
					Reason:             kueue.WorkloadWaitForStart,
					LastTransitionTime: metav1.NewTime(minuteAgo),
				}).
				Obj(),
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, recoveryTimeout: new(time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WaitForRecovery with spec recovery timeout only": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			workload: *utiltestingapi.MakeWorkload("wl", "ns").
				WaitForPodsReady(&kueue.WaitForPodsReady{RecoveryTimeoutSeconds: new(int64(120))}).
				Admission(&kueue.Admission{}).
				AdmittedAt(true, minuteAgo).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadPodsReady,
					Status:             metav1.ConditionFalse,
					Reason:             kueue.WorkloadWaitForRecovery,
					LastTransitionTime: metav1.NewTime(minuteAgo),
				}).
				Obj(),
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 5 * time.Minute, recoveryTimeout: new(time.Minute)},
			wantUnderlyingCause: kueue.WorkloadWaitForRecovery,
			wantRecheckAfter:    time.Minute,
		},
		"Stale workload level wait for pods ready has no effect": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: false,
				features.DisableWaitForPodsReady:       true,
			},
			workload: *utiltestingapi.MakeWorkload("wl", "ns").
				WaitForPodsReady(&kueue.WaitForPodsReady{TimeoutSeconds: new(int64(300))}).
				Admission(&kueue.Admission{}).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadAdmitted,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(minuteAgo),
				}).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadPodsReady,
					Status:             metav1.ConditionFalse,
					Reason:             kueue.WorkloadWaitForStart,
					LastTransitionTime: metav1.NewTime(minuteAgo),
				}).
				Obj(),
			waitForPodsReady:    nil,
			wantUnderlyingCause: "",
			wantRecheckAfter:    0,
		},
		"PodsReady=False/WorkloadWaitForStart with spec timeout only": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			workload: kueue.Workload{
				Spec: kueue.WorkloadSpec{
					WaitForPodsReady: &kueue.WaitForPodsReady{TimeoutSeconds: new(int64(300))},
				},
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 1 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		"PodsReady=False/WorkloadWaitForStart with annotation timeout only": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			workload: kueue.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						controllerconstants.WaitForPodsReadyAnnotation: `{"timeoutSeconds": 300}`,
					},
				},
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 1 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
		// Both the spec and the legacy annotation are set to different timeouts; the spec takes
		// precedence. The spec's 300s yields a 4m recheck, whereas the annotation's 60s (or the
		// cluster-level 1m) would yield 0, so the expectation proves the spec wins.
		"PodsReady=False/WorkloadWaitForStart with spec and annotation; spec takes precedence": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			workload: kueue.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						controllerconstants.WaitForPodsReadyAnnotation: `{"timeoutSeconds": 60}`,
					},
				},
				Spec: kueue.WorkloadSpec{
					WaitForPodsReady: &kueue.WaitForPodsReady{TimeoutSeconds: new(int64(300))},
				},
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{},
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadAdmitted,
							Status:             metav1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
						{
							Type:               kueue.WorkloadPodsReady,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadWaitForStart,
							LastTransitionTime: metav1.NewTime(minuteAgo),
						},
					},
				},
			},
			waitForPodsReady:    &waitForPodsReadyConfig{timeout: 1 * time.Minute},
			wantUnderlyingCause: kueue.WorkloadWaitForStart,
			wantRecheckAfter:    4 * time.Minute,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			wRec := WorkloadReconciler{waitForPodsReady: tc.waitForPodsReady, clock: fakeClock}
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			underlyingCause, recheckAfter := wRec.admittedNotReadyWorkload(ctx, &tc.workload)

			if tc.wantRecheckAfter != recheckAfter {
				t.Errorf("Unexpected recheckAfter, want=%v, got=%v", tc.wantRecheckAfter, recheckAfter)
			}
			if tc.wantUnderlyingCause != underlyingCause {
				t.Errorf("Unexpected underlyingCause, want=%v, got=%v", tc.wantUnderlyingCause, underlyingCause)
			}
		})
	}
}

func TestSyncCheckStates(t *testing.T) {
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)
	cases := map[string]struct {
		states               []kueue.AdmissionCheckState
		list                 []kueue.AdmissionCheckReference
		wantStates           []kueue.AdmissionCheckState
		wantChange           bool
		ignoreTransitionTime bool
	}{
		"nil conditions, nil list": {},
		"add to nil conditions": {
			list:       []kueue.AdmissionCheckReference{"ac1", "ac2"},
			wantChange: true,
			wantStates: []kueue.AdmissionCheckState{
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
				{
					Name:  "ac2",
					State: kueue.CheckStatePending,
				},
			},
			ignoreTransitionTime: true,
		},
		"add and remove": {
			states: []kueue.AdmissionCheckState{
				{
					Name:  "ac0",
					State: kueue.CheckStatePending,
				},
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
			},
			list:       []kueue.AdmissionCheckReference{"ac1", "ac2"},
			wantChange: true,
			wantStates: []kueue.AdmissionCheckState{
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
				{
					Name:  "ac2",
					State: kueue.CheckStatePending,
				},
			},
			ignoreTransitionTime: true,
		},
		"cleanup": {
			states: []kueue.AdmissionCheckState{
				{
					Name:  "ac0",
					State: kueue.CheckStatePending,
				},
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
			},
			wantChange: true,
		},
		"preserve conditions data": {
			states: []kueue.AdmissionCheckState{
				{
					Name:    "ac0",
					State:   kueue.CheckStateReady,
					Message: "Message one",
				},
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
			},
			list:       []kueue.AdmissionCheckReference{"ac0", "ac1"},
			wantChange: false,
			wantStates: []kueue.AdmissionCheckState{
				{
					Name:    "ac0",
					State:   kueue.CheckStateReady,
					Message: "Message one",
				},
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotStates, gotShouldChange := syncAdmissionCheckConditions(tc.states, sets.New(tc.list...), fakeClock)

			if tc.wantChange != gotShouldChange {
				t.Errorf("Unexpected should change, want=%v", tc.wantChange)
			}

			var opts cmp.Options
			if tc.ignoreTransitionTime {
				opts = append(opts, cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"))
			}
			if diff := cmp.Diff(tc.wantStates, gotStates, opts...); diff != "" {
				t.Errorf("Unexpected conditions, (want-/got+): %s", diff)
			}
		})
	}
}

var (
	workloadCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(
			kueue.Workload{}, "TypeMeta", "ObjectMeta.ResourceVersion",
		),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.RequeueState{}, "RequeueAt"),
		cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
	}

	pendingWorkloadsCmpOpts = cmp.Options{
		cmpopts.IgnoreFields(workload.Info{},
			"Obj", "FlavorScanState", "LocalQueueFSUsage", "SecondPassIteration",
			"LastEvaluatedGeneration", "SchedulingHash", "NominationMapping",
		),
		cmp.Comparer(resources.Equal),
	}
)

type reconcileTestCase struct {
	featureGates map[featuregate.Feature]bool

	// Set to true to simulate a terminating ClusterQueue or LocalQueue.
	// The setup helper will attach a finalizer and delete the object,
	// which automatically populates its DeletionTimestamp in the fake client.
	shouldDeleteCQ bool
	shouldDeleteLQ bool

	workload                  *kueue.Workload
	additionalObjects         []client.Object
	cq                        *kueue.ClusterQueue
	lq                        *kueue.LocalQueue
	patchErr                  error
	listErr                   error
	wantPendingWorkloads      map[kueue.ClusterQueueReference]map[workload.Reference]*workload.Info
	wantWorkload              *kueue.Workload
	wantWorkloadUseMergePatch *kueue.Workload // workload version to compensate for the difference between use of Apply and Merge patch in FakeClient
	wantError                 error
	wantErrorMsg              string
	wantEvents                []utiltesting.EventRecord
	wantResult                reconcile.Result
	reconcilerOpts            []Option
	beforeReconcile           func(context.Context, client.Client, *qcache.Manager)
	verify                    func(t *testing.T, qManager *qcache.Manager, cqName kueue.ClusterQueueReference)
}

func TestPendingEventsPreserveAssumedReservation(t *testing.T) {
	cases := map[string]struct {
		tasEnabled bool
		create     bool
	}{
		"pending update with TAS enabled":  {tasEnabled: true},
		"pending create with TAS enabled":  {tasEnabled: true, create: true},
		"pending update with TAS disabled": {},
		"pending create with TAS disabled": {create: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, tc.tasEnabled)
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().Build()
			cache := schdcache.New(cl)
			queues := qcache.NewManagerForUnitTests(cl, cache,
				qcache.WithPreemptionExpectations(preemptexpectations.New()))
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{})
			cq := utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).Obj()
			setupClusterQueue(ctx, t, cl, queues, cache, cq, false)
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue to scheduler cache: %v", err)
			}
			setupLocalQueue(ctx, t, cl, queues, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)
			pending := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Request(corev1.ResourceCPU, "2").Obj()
			assumed := (&utiltestingapi.WorkloadWrapper{Workload: *pending.DeepCopy()}).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").Obj()).Obj(), time.Now()).Obj()
			if !cache.AddOrUpdateWorkload(ctx, log, assumed) {
				t.Fatal("adding scheduler assumption")
			}
			if tc.create {
				r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: pending})
			} else {
				updated := pending.DeepCopy()
				updated.Annotations = map[string]string{"test": "pending update"}
				r.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: pending, ObjectNew: updated})
			}
			if !cache.IsAdded(*workload.NewInfo(log, assumed)) {
				t.Fatal("stale pending event removed assumed reservation")
			}
			usage, err := cache.Usage(cq)
			if err != nil {
				t.Fatalf("reading quota usage: %v", err)
			}
			if usage.ReservingWorkloads != 1 || len(usage.ReservedResources) != 1 ||
				len(usage.ReservedResources[0].Resources) != 1 || !usage.ReservedResources[0].Resources[0].Total.Equal(resource.MustParse("2")) {
				t.Fatalf("pending event changed assumed quota: %+v", usage)
			}
		})
	}
}

func TestUpdateElasticWorkloadWithClearedAdmission(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithTAS, true)
	now := time.Now().Truncate(time.Second)
	oldWl := utiltestingapi.MakeWorkload("wl", "ns").
		Annotation(constants.ElasticJobAnnotation, "true").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("main").Count(1).TopologyAssignment(
				utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"node"}, 1).Obj()).Obj(),
			).Obj(),
		).Obj(), now).
		AdmittedAt(true, now).Obj()
	newWl := oldWl.DeepCopy()
	newWl.Status.Admission = nil
	apimeta.RemoveStatusCondition(&newWl.Status.Conditions, kueue.WorkloadQuotaReserved)

	cl := utiltesting.NewClientBuilder().Build()
	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache)
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{})
	ctx, _ := utiltesting.ContextWithLog(t)
	updated := reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: oldWl, ObjectNew: newWl})

	if !updated {
		t.Fatal("Update rejected an elastic workload with cleared admission")
	}
}

func TestUpdateRequeuesAfterTopologyAssignmentShrinks(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	originalAssignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
		Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 2).Obj(),
			utiltestingapi.MakeTopologyDomainAssignment([]string{"n2"}, 2).Obj()).Obj()
	shrunkAssignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
		Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"n2"}, 2).Obj()).Obj()
	cases := map[string]struct {
		assignment   *kueue.TopologyAssignment
		count        int
		elasticTAS   bool
		wantRequeued bool
	}{
		"topology reservation shrinks": {
			assignment:   shrunkAssignment,
			count:        2,
			elasticTAS:   true,
			wantRequeued: true,
		},
		"topology reservation is cleared": {
			elasticTAS:   true,
			wantRequeued: true,
		},
		"topology reservation is unchanged": {
			assignment: originalAssignment,
			count:      2,
			elasticTAS: true,
		},
		"elastic TAS is disabled": {
			assignment: shrunkAssignment,
			count:      2,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithTAS, tc.elasticTAS)
			ctx, log := utiltesting.ContextWithLog(t)
			waiter := utiltestingapi.MakeWorkload("waiter", "ns").Queue("lq").Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), waiter).
				WithIndex(&corev1.LimitRange{}, utilindexer.LimitRangeHasContainerOrPodType, utilindexer.IndexLimitRangeHasContainerOrPodType).Build()
			cqCache := schdcache.New(cl)
			qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, nil,
				qcache.WithPreemptionExpectations(preemptexpectations.New()))
			reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{})
			setupClusterQueue(ctx, t, cl, qManager, cqCache, utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(), false)
			setupLocalQueue(ctx, t, cl, qManager, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)

			holder := utiltestingapi.MakeWorkload("holder", "ns").Queue("lq").
				Annotation(constants.ElasticJobAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet("main", tc.count).Obj())
			oldWl := holder.Clone().ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
				utiltestingapi.MakePodSetAssignment("main").Count(4).TopologyAssignment(originalAssignment).Obj(),
			).Obj(), now).AdmittedAt(true, now).Obj()
			if err := qManager.AddOrUpdateWorkload(ctx, log, holder.Obj()); err != nil {
				t.Fatalf("Could not add holder: %v", err)
			}
			reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: holder.Obj(), ObjectNew: oldWl})
			requeuer.ProcessRequeues(ctx)

			if err := qManager.AddOrUpdateWorkload(ctx, log, waiter); err != nil {
				t.Fatalf("Could not add waiter: %v", err)
			}
			heads := qManager.Heads(ctx)
			if len(heads) != 1 {
				t.Fatalf("Got %d queue heads, want 1", len(heads))
			}
			qManager.RequeueWorkload(ctx, &heads[0].Info, qcache.RequeueReasonNoFit, qcache.QuotaReservedReasonWaitingForQuota)
			if !workloadRefInDump(qManager.DumpInadmissible(), "cq", workload.Key(waiter)) {
				t.Fatal("Waiter was not placed in the inadmissible queue")
			}

			// Only the topology assignment changes; no count, reclaim, or priority event can wake the waiter.
			newWl := oldWl.DeepCopy()
			newWl.Status.Admission.PodSetAssignments[0].TopologyAssignment = tc.assignment
			reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: oldWl, ObjectNew: newWl})
			requeuer.ProcessRequeues(ctx)
			if got := workloadRefInDump(qManager.Dump(), "cq", workload.Key(waiter)); got != tc.wantRequeued {
				t.Errorf("Waiter in active queue = %v, want %v", got, tc.wantRequeued)
			}
		})
	}
}

// Deleting an assumed Workload after its LocalQueue must still request its
// ClusterQueue, or the finalizer stays until an unrelated event. A Workload
// moved to another LocalQueue after the assumption must request both queues.
func TestDeleteAssumedWorkloadRequestsClusterQueue(t *testing.T) {
	cases := map[string]struct {
		localQueueDeleted bool
		movedToQueue      kueue.LocalQueueName
		wantCQs           []kueue.ClusterQueueReference
		wantLQs           []kueue.LocalQueueName
	}{
		"LocalQueue present": {
			wantCQs: []kueue.ClusterQueueReference{"cq"},
			wantLQs: []kueue.LocalQueueName{"lq"},
		},
		"LocalQueue deleted": {
			localQueueDeleted: true,
			wantCQs:           []kueue.ClusterQueueReference{"cq"},
			wantLQs:           []kueue.LocalQueueName{"lq"},
		},
		"Workload moved to another LocalQueue": {
			movedToQueue: "other-lq",
			wantCQs:      []kueue.ClusterQueueReference{"cq", "other-cq"},
			wantLQs:      []kueue.LocalQueueName{"lq", "other-lq"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().Build()
			cache := schdcache.New(cl)
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithPreemptionExpectations(preemptexpectations.New()))
			setupClusterQueue(ctx, t, cl, queues, cache, utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(), false)
			setupClusterQueue(ctx, t, cl, queues, cache, utiltestingapi.MakeClusterQueue("other-cq").Active(metav1.ConditionTrue).Obj(), false)
			if !tc.localQueueDeleted {
				setupLocalQueue(ctx, t, cl, queues, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)
			}
			setupLocalQueue(ctx, t, cl, queues, utiltestingapi.MakeLocalQueue("other-lq", "ns").ClusterQueue("other-cq").Obj(), false)
			lqReconciler := NewLocalQueueReconciler(cl, queues, cache)
			cqReconciler := NewClusterQueueReconciler(cl, queues, cache)
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{},
				WithPreemptionExpectations(preemptexpectations.New()), WithWorkloadUpdateWatchers(lqReconciler, cqReconciler))
			// Watchers send into buffered channels before returning, so a non-blocking drain collects every request.
			requested := func() (cqs []kueue.ClusterQueueReference, lqs []kueue.LocalQueueName) {
				for {
					select {
					case e := <-cqReconciler.nonCQObjectUpdateCh:
						cqs = slices.AppendSeq(cqs, e.Object)
					case e := <-lqReconciler.wlUpdateCh:
						lqs = append(lqs, e.Object.(*kueue.Workload).Spec.QueueName)
					default:
						return cqs, lqs
					}
				}
			}
			pending := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Request(corev1.ResourceCPU, "1")
			if !cache.AddOrUpdateWorkload(ctx, log, pending.Clone().SimpleReserveQuota("cq", "rf", time.Now()).Obj()) {
				t.Fatal("adding scheduler assumption")
			}
			deleted := pending.Obj()
			if tc.movedToQueue != "" {
				deleted = pending.Clone().Queue(tc.movedToQueue).Obj()
				r.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: pending.Obj(), ObjectNew: deleted})
				requested()
			}

			r.handleDelete(ctx, event.TypedDeleteEvent[*kueue.Workload]{Object: deleted})

			if !cache.ClusterQueueEmpty("cq") {
				t.Fatal("deleted workload is still in the cache")
			}
			gotCQs, gotLQs := requested()
			if diff := cmp.Diff(tc.wantCQs, gotCQs); diff != "" {
				t.Errorf("requested ClusterQueues (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantLQs, gotLQs); diff != "" {
				t.Errorf("requested LocalQueues (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestUpdateSkipsRequeueForOnHoldWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	oldWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
		AdmittedAt(true, now).
		Obj()
	newWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadQuotaReserved,
			Status:  metav1.ConditionFalse,
			Reason:  kueue.WorkloadOnHold,
			Message: "StatefulSet scaled to zero; workload on hold",
		}).
		Obj()

	cl := utiltesting.NewClientBuilder().Build()
	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder)

	ctx, _ := utiltesting.ContextWithLog(t)

	setupClusterQueue(ctx, t, cl, qManager, cqCache, utiltestingapi.MakeClusterQueue("cq").Obj(), false)
	setupLocalQueue(ctx, t, cl, qManager, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)

	if got := reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: oldWl,
		ObjectNew: newWl,
	}); !got {
		t.Fatalf("Update() = %v, want true", got)
	}

	if pending := qManager.PendingWorkloadsInfo("cq"); len(pending) != 0 {
		t.Fatalf("expected no workloads in pending queue, got %d", len(pending))
	}

	fakeClock.Step(time.Second)

	headsCtx, headsCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer headsCancel()
	go qManager.CleanUpOnContext(headsCtx)

	if heads := qManager.Heads(headsCtx); len(heads) != 0 {
		t.Fatalf("expected no second-pass workloads, got %d", len(heads))
	}
}

func TestUpdateRemovesStaleQueueEntryForOnHoldWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	oldWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		Request(corev1.ResourceCPU, "1").
		Obj()
	newWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		Request(corev1.ResourceCPU, "1").
		Condition(metav1.Condition{
			Type:    kueue.WorkloadQuotaReserved,
			Status:  metav1.ConditionFalse,
			Reason:  kueue.WorkloadOnHold,
			Message: "StatefulSet scaled to zero; workload on hold",
		}).
		Obj()

	cl := utiltesting.NewClientBuilder().Build()
	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock),
		qcache.WithPreemptionExpectations(preemptexpectations.New()))
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder)

	ctx, log := utiltesting.ContextWithLog(t)

	setupClusterQueue(ctx, t, cl, qManager, cqCache, utiltestingapi.MakeClusterQueue("cq").Obj(), false)
	setupLocalQueue(ctx, t, cl, qManager, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)

	if err := qManager.AddOrUpdateWorkload(ctx, log, oldWl); err != nil {
		t.Fatalf("AddOrUpdateWorkload() error = %v", err)
	}
	if pending := qManager.PendingWorkloadsInfo("cq"); len(pending) != 1 {
		t.Fatalf("expected one pending workload before update, got %d", len(pending))
	}

	if got := reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: oldWl,
		ObjectNew: newWl,
	}); !got {
		t.Fatalf("Update() = %v, want true", got)
	}

	if pending := qManager.PendingWorkloadsInfo("cq"); len(pending) != 0 {
		t.Fatalf("expected no workloads in pending queue, got %d", len(pending))
	}
}

func TestUpdateRemovesStaleQueueEntryForDeletingWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	oldWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		Request(corev1.ResourceCPU, "1").
		Finalizers("example.com/finalizer").
		Obj()
	newWl := oldWl.DeepCopy()
	newWl.DeletionTimestamp = new(metav1.NewTime(now))

	cl := utiltesting.NewClientBuilder().Build()
	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithPreemptionExpectations(preemptexpectations.New()))
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{})

	ctx, log := utiltesting.ContextWithLog(t)
	setupClusterQueue(ctx, t, cl, qManager, cqCache, utiltestingapi.MakeClusterQueue("cq").Obj(), false)
	setupLocalQueue(ctx, t, cl, qManager, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)

	if err := qManager.AddOrUpdateWorkload(ctx, log, oldWl); err != nil {
		t.Fatalf("AddOrUpdateWorkload() error = %v", err)
	}
	if pending := qManager.PendingWorkloadsInfo("cq"); len(pending) != 1 {
		t.Fatalf("expected one pending workload before update, got %d", len(pending))
	}

	if got := reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: oldWl,
		ObjectNew: newWl,
	}); !got {
		t.Fatalf("handleUpdate() = %v, want true", got)
	}

	if pending := qManager.PendingWorkloadsInfo("cq"); len(pending) != 0 {
		t.Fatalf("expected no workloads in pending queue, got %d", len(pending))
	}
}

func TestUpdateSkipsRequeueForDeletingWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	cases := map[string]struct {
		oldWl *kueue.Workload
	}{
		"admitted to pending": {
			oldWl: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(true).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmittedAt(true, now).
				Finalizers("example.com/finalizer").
				Obj(),
		},
		"quota reserved to pending": {
			oldWl: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(true).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Finalizers("example.com/finalizer").
				Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fakeClock := testingclock.NewFakeClock(now)
			newWl := utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(true).
				Finalizers("example.com/finalizer").
				DeletionTimestamp(now).
				Obj()

			cl := utiltesting.NewClientBuilder().Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache,
				qcache.WithClock(fakeClock),
				qcache.WithPreemptionExpectations(preemptexpectations.New()))
			reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{})

			ctx, log := utiltesting.ContextWithLog(t)
			setupClusterQueue(ctx, t, cl, qManager, cqCache, utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(), false)
			setupLocalQueue(ctx, t, cl, qManager, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)
			if !cqCache.AddOrUpdateWorkload(ctx, log, tc.oldWl) {
				t.Fatal("expected old workload to be added to scheduler cache")
			}

			if got := reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
				ObjectOld: tc.oldWl,
				ObjectNew: newWl,
			}); !got {
				t.Fatalf("handleUpdate() = %v, want true", got)
			}

			if !cqCache.ClusterQueueEmpty("cq") {
				t.Fatal("expected workload to be removed from scheduler cache")
			}

			if pending := qManager.PendingWorkloadsInfo("cq"); len(pending) != 0 {
				t.Fatalf("expected no workloads in pending queue, got %d", len(pending))
			}

			fakeClock.Step(time.Second)

			headsCtx, headsCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer headsCancel()
			go qManager.CleanUpOnContext(headsCtx)

			if heads := qManager.Heads(headsCtx); len(heads) != 0 {
				t.Fatalf("expected no queued or second-pass workloads, got %d", len(heads))
			}
		})
	}
}

func TestUpdateRequeuesInadmissibleWorkloads(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reserved := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now)
	admitted := reserved.Clone().AdmittedAt(true, now)
	elastic := admitted.Clone().Annotation(constants.ElasticJobAnnotation, "true")
	boosted := admitted.Clone().PodPriorityClassRef("pod-priority").Priority(100).PriorityBoost(10)

	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		oldWl, newWl *kueue.Workload
		wantRequeued int
	}{
		"reclaimable pods change on admitted workload": {
			oldWl: admitted.Obj(),
			newWl: admitted.Clone().
				ReclaimablePods(kueue.ReclaimablePod{Name: kueue.DefaultPodSetName, Count: 1}).
				Obj(),
			wantRequeued: 1,
		},
		"reclaimable pods change on workload with only quota reserved": {
			oldWl: reserved.Obj(),
			newWl: reserved.Clone().
				ReclaimablePods(kueue.ReclaimablePod{Name: kueue.DefaultPodSetName, Count: 1}).
				Obj(),
		},
		"elastic workload scales down": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: true},
			oldWl:        elastic.Obj(),
			newWl: elastic.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
				Obj(),
			wantRequeued: 1,
		},
		"elastic workload scales down with ElasticJobsViaWorkloadSlices disabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			oldWl:        elastic.Obj(),
			newWl: elastic.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
				Obj(),
		},
		"workload priority class value changes": {
			oldWl: admitted.Clone().
				WorkloadPriorityClassRef("wpc").
				Priority(100).
				Obj(),
			newWl: admitted.Clone().
				WorkloadPriorityClassRef("wpc").
				Priority(50).
				Obj(),
			wantRequeued: 1,
		},
		"pod priority class value changes": {
			oldWl: admitted.Clone().
				PodPriorityClassRef("pod-priority").
				Priority(100).
				Obj(),
			newWl: admitted.Clone().
				PodPriorityClassRef("pod-priority").
				Priority(50).
				Obj(),
		},
		"priority without priority class changes": {
			featureGates: map[featuregate.Feature]bool{features.PriorityBoost: true},
			oldWl: admitted.Clone().
				Priority(100).
				Obj(),
			newWl: admitted.Clone().
				Priority(50).
				Obj(),
			wantRequeued: 1,
		},
		"priority without priority class changes with PriorityBoost disabled": {
			featureGates: map[featuregate.Feature]bool{features.PriorityBoost: false},
			oldWl: admitted.Clone().
				Priority(100).
				Obj(),
			newWl: admitted.Clone().
				Priority(50).
				Obj(),
		},
		"priority boost decreases": {
			featureGates: map[featuregate.Feature]bool{features.PriorityBoost: true},
			oldWl:        boosted.Obj(),
			newWl: boosted.Clone().
				PriorityBoost(-10).
				Obj(),
			wantRequeued: 1,
		},
		"priority boost decreases with PriorityBoost disabled": {
			featureGates: map[featuregate.Feature]bool{features.PriorityBoost: false},
			oldWl:        boosted.Obj(),
			newWl: boosted.Clone().
				PriorityBoost(-10).
				Obj(),
		},
		"only base priority changes on boosted workload": {
			featureGates: map[featuregate.Feature]bool{features.PriorityBoost: true},
			oldWl:        boosted.Obj(),
			newWl: boosted.Clone().
				Priority(50).
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)
			pending := utiltestingapi.MakeWorkload("pending", "ns").Queue("lq").Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(
				utiltesting.MakeNamespaceWrapper("ns").Obj(), pending,
			).Build()
			cqCache := schdcache.New(cl)
			qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache,
				qcache.WithPreemptionExpectations(preemptexpectations.New()))
			reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{})
			setupClusterQueue(ctx, t, cl, qManager, cqCache,
				utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).Active(metav1.ConditionTrue).Obj(), false)
			setupLocalQueue(ctx, t, cl, qManager, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)

			queued := tc.oldWl.DeepCopy()
			queued.Status = kueue.WorkloadStatus{}
			if err := qManager.AddOrUpdateWorkload(ctx, log, queued); err != nil {
				t.Fatalf("adding the workload before quota reservation: %v", err)
			}
			reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: queued, ObjectNew: tc.oldWl})

			if err := qManager.AddOrUpdateWorkload(ctx, log, pending); err != nil {
				t.Fatalf("adding the pending workload: %v", err)
			}
			requeuer.ProcessRequeues(ctx)
			heads := qManager.Heads(ctx)
			if len(heads) != 1 || workload.Key(heads[0].Obj) != workload.Key(pending) {
				t.Fatalf("expected only the pending workload at the queue head, got %v", heads)
			}
			qManager.RequeueWorkload(ctx, &heads[0].Info, qcache.RequeueReasonGeneric, "")
			if !workloadRefInDump(qManager.DumpInadmissible(), "cq", workload.Key(pending)) {
				t.Fatal("expected the pending workload to be inadmissible before the update")
			}

			reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: tc.oldWl, ObjectNew: tc.newWl})
			if got := requeuer.ProcessRequeues(ctx); got != tc.wantRequeued {
				t.Errorf("requeued %d workloads, want %d", got, tc.wantRequeued)
			}
		})
	}
}

func TestUpdateSettlesAfsEntryPenalty(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lqKey := utilqueue.NewLocalQueueReference("ns", "lq")

	baseWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		Request(corev1.ResourceCPU, "4")
	// A reserved Workload's requests are read back from the admission rather than
	// from the PodSets, so the assignment carries them to keep the fixtures
	// realistic for the transitions under test.
	makeAdmission := func() *kueue.Admission {
		return utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "rf", "4").Obj()).
			Obj()
	}
	pending := baseWl.Clone().Obj()
	quotaReserved := baseWl.Clone().
		ReserveQuotaAt(makeAdmission(), now).
		Obj()
	admitted := baseWl.Clone().
		ReserveQuotaAt(makeAdmission(), now).
		AdmittedAt(true, now).
		Obj()
	deactivatedAdmitted := baseWl.Clone().
		Active(false).
		ReserveQuotaAt(makeAdmission(), now).
		AdmittedAt(true, now).
		Obj()
	deactivatedReserved := baseWl.Clone().
		Active(false).
		ReserveQuotaAt(makeAdmission(), now).
		Obj()
	finishedReserved := baseWl.Clone().
		ReserveQuotaAt(makeAdmission(), now).
		FinishedAt(now).
		Obj()

	cases := map[string]struct {
		oldWl              *kueue.Workload
		newWl              *kueue.Workload
		atQuotaReservation bool
		// Settlement is scoped to ClusterQueues that admit on usage, at both anchors.
		plainClusterQueue bool
		// wantFolded says whether the penalty moves into the consumed history;
		// wantPending says whether its record remains. A dropped record is neither.
		wantFolded  bool
		wantPending bool
	}{
		"Pending to Admitted settles the entry penalty": {
			oldWl:      pending,
			newWl:      admitted,
			wantFolded: true,
		},
		"QuotaReserved to Admitted settles the entry penalty": {
			oldWl:      quotaReserved,
			newWl:      admitted,
			wantFolded: true,
		},
		"Pending to QuotaReserved does not settle the entry penalty": {
			oldWl:       pending,
			newWl:       quotaReserved,
			wantPending: true,
		},
		"Admitted to Admitted does not settle the entry penalty again": {
			oldWl:       admitted,
			newWl:       admitted,
			wantPending: true,
		},
		"deactivation in the same event does not settle and keeps the record": {
			// The reservation is still held, so the penalty may yet settle if
			// the Workload is reactivated in place.
			oldWl:       quotaReserved,
			newWl:       deactivatedAdmitted,
			wantPending: true,
		},
		"at the quota-reservation anchor, Pending to QuotaReserved settles the entry penalty": {
			atQuotaReservation: true,
			oldWl:              pending,
			newWl:              quotaReserved,
			wantFolded:         true,
		},
		"at the quota-reservation anchor, Pending to Admitted settles it in the same event": {
			atQuotaReservation: true,
			oldWl:              pending,
			newWl:              admitted,
			wantFolded:         true,
		},
		"at the quota-reservation anchor, QuotaReserved to Admitted does not settle it again": {
			atQuotaReservation: true,
			oldWl:              quotaReserved,
			newWl:              admitted,
			wantPending:        true,
		},
		"at the quota-reservation anchor, deactivation in the same event does not settle and keeps the record": {
			atQuotaReservation: true,
			oldWl:              pending,
			newWl:              deactivatedAdmitted,
			wantPending:        true,
		},
		"at the quota-reservation anchor, reactivation in place settles the kept record": {
			// The anchor is the edge into holding quota while active, so the
			// Workload not charged when it was deactivated is charged here.
			atQuotaReservation: true,
			oldWl:              deactivatedReserved,
			newWl:              quotaReserved,
			wantFolded:         true,
		},
		"at the quota-reservation anchor, finishing in the same event drops the record instead of settling": {
			atQuotaReservation: true,
			oldWl:              pending,
			newWl:              finishedReserved,
		},
		"a ClusterQueue that does not admit on usage settles nothing at either anchor": {
			atQuotaReservation: true,
			plainClusterQueue:  true,
			oldWl:              pending,
			newWl:              quotaReserved,
			wantPending:        true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.AdmissionFairSharingAnchorAtQuotaReservation, tc.atQuotaReservation)
			afsConfig := &configapi.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: time.Second},
			}
			cl := utiltesting.NewClientBuilder().Build()
			recorder := &utiltesting.EventRecorder{}
			cqCache := schdcache.New(cl, schdcache.WithAdmissionFairSharing(afsConfig))
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithAdmissionFairSharing(afsConfig))
			reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder, WithAdmissionFairSharing(afsConfig))

			ctx, log := utiltesting.ContextWithLog(t)
			cqWrapper := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue)
			if !tc.plainClusterQueue {
				cqWrapper.AdmissionMode(kueue.UsageBasedAdmissionFairSharing)
			}
			cq := cqWrapper.Obj()
			setupClusterQueue(ctx, t, cl, qManager, cqCache, cq, false)
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
			setupLocalQueue(ctx, t, cl, qManager, lq, false)
			if err := cqCache.AddLocalQueue(lq); err != nil {
				t.Fatalf("couldn't add the local queue to the scheduler cache: %v", err)
			}

			// Seed the per-Workload penalty record the scheduler would have
			// pushed at assume time; the settlement folds exactly this record.
			seeded := afs.CalculateEntryPenalty(workload.NewInfo(log, tc.newWl).SumTotalRequests(), afsConfig)
			if len(seeded) == 0 {
				t.Fatal("the seeded penalty is empty, so the settlement would subtract nothing and every case would pass")
			}
			qManager.AfsUsageLedger.PushPenalty(lqKey, queueafs.WorkloadReference(workload.Key(tc.newWl)), seeded, time.Now())

			reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
				ObjectOld: tc.oldWl.DeepCopy(),
				ObjectNew: tc.newWl.DeepCopy(),
			})

			if hasPending := qManager.AfsUsageLedger.HasPendingPenalty(lqKey); hasPending != tc.wantPending {
				t.Errorf("HasPendingPenalty() = %t, want %t", hasPending, tc.wantPending)
			}
			entry, _ := qManager.AfsUsageLedger.Get(lqKey)
			cpu := entry.Usage.AsResourceList()[corev1.ResourceCPU]
			if folded := !cpu.IsZero(); folded != tc.wantFolded {
				t.Errorf("penalty folded into consumed usage = %t, want %t (consumed: %v)", folded, tc.wantFolded, entry.Usage)
			}
		})
	}
}

// The sampled usage is read outside the scheduler-cache lock while the scheduler
// keeps mutating the cache, which is why writes to it take the LocalQueue lock.
// This only fails under -race.
func TestAfsAccountedUsageReadRace(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	_, reconciler, ctx, log := setupAfsPenaltyTest(t, now)

	lqKey := utilqueue.NewLocalQueueReference("ns", "lq")
	cacheLq, err := reconciler.cache.GetCacheLocalQueue("cq", lqKey)
	if err != nil {
		t.Fatalf("the local queue is not in the scheduler cache: %v", err)
	}
	reserved := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Request(corev1.ResourceCPU, "4").
		SimpleReserveQuota("cq", "rf", now).
		Obj()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for range 10000 {
			reconciler.cache.AddOrUpdateWorkload(ctx, log, reserved)
			_ = reconciler.cache.DeleteWorkload(log, workload.Key(reserved))
		}
	})
	wg.Go(func() {
		<-start
		for range 10000 {
			afsAccountedUsage(reconciler.cache, "cq", cacheLq)
		}
	})
	close(start)
	wg.Wait()
}

// A Workload is charged one entry penalty per LocalQueue lifetime. Losing a
// reservation before admission and reserving again on the same LocalQueue
// must not settle a second penalty. Usage while holding quota is still
// accounted without an additional entry penalty.
func TestUpdateSettlesAfsEntryPenaltyPerReservation(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lqKey := utilqueue.NewLocalQueueReference("ns", "lq")

	baseWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Active(true).
		Request(corev1.ResourceCPU, "4")
	admission := utiltestingapi.MakeAdmission("cq").
		PodSets(utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "rf", "4").Obj()).
		Obj()
	pending := baseWl.Clone().Obj()
	quotaReserved := baseWl.Clone().ReserveQuotaAt(admission, now).Obj()
	wlRef := queueafs.WorkloadReference(workload.Key(quotaReserved))

	cases := map[string]struct {
		atQuotaReservation bool
		// The fake clock never advances, so every settlement decays with elapsed
		// zero and the consumed history holds exactly the settled penalties: half
		// of the 4 CPU request, from usageSamplingInterval == usageHalfLifeTime.
		wantAfterFirstMilli  int64
		wantAfterSecondMilli int64
		wantSettled          bool
	}{
		"the admitted anchor settles neither reservation": {},
		"the quota-reservation anchor settles once": {
			atQuotaReservation:   true,
			wantAfterFirstMilli:  2_000,
			wantAfterSecondMilli: 2_000,
			wantSettled:          true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.AdmissionFairSharingAnchorAtQuotaReservation, tc.atQuotaReservation)
			qManager, reconciler, ctx, log := setupAfsPenaltyTest(t, now)

			reserve := func() {
				// The penalty the scheduler pushes when it assumes the Workload.
				penalty := afs.CalculateEntryPenalty(
					workload.NewInfo(log, quotaReserved).SumTotalRequests(),
					reconciler.admissionFSConfig)
				qManager.AfsUsageLedger.PushPenalty(lqKey, wlRef, penalty, now)
				reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
					ObjectOld: pending.DeepCopy(),
					ObjectNew: quotaReserved.DeepCopy(),
				})
			}
			consumedMilli := func() int64 {
				entry, _ := qManager.AfsUsageLedger.Get(lqKey)
				cpu := entry.Usage.AsResourceList()[corev1.ResourceCPU]
				return cpu.MilliValue()
			}

			reserve()
			if got := consumedMilli(); got != tc.wantAfterFirstMilli {
				t.Errorf("after the first reservation: want %dm consumed, got %dm", tc.wantAfterFirstMilli, got)
			}

			// Preemption before admission, an AdmissionCheck returning Retry, or a
			// stopped ClusterQueue all take the reservation back while the Workload
			// stays active and eligible to reserve again.
			reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
				ObjectOld: quotaReserved.DeepCopy(),
				ObjectNew: pending.DeepCopy(),
			})
			entry, _ := qManager.AfsUsageLedger.Get(lqKey)
			if got := entry.HasSettledPenalty(wlRef); got != tc.wantSettled {
				t.Errorf("after reservation loss: HasSettledPenalty() = %t, want %t", got, tc.wantSettled)
			}
			reserve()
			if got := consumedMilli(); got != tc.wantAfterSecondMilli {
				t.Errorf("after the second reservation: want %dm consumed, got %dm", tc.wantAfterSecondMilli, got)
			}
		})
	}
}

func TestReconcile(t *testing.T) {
	errTest := errors.New("test error")
	_, log := utiltesting.ContextWithLog(t)
	// the clock is primarily used with second rounded times
	// use the current time trimmed.
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	onHoldWorkload := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
		Condition(metav1.Condition{
			Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
			Reason: kueue.WorkloadOnHold, Message: "StatefulSet is scaled to zero",
		})
	wantOnHoldWorkload := onHoldWorkload.Clone().Condition(metav1.Condition{
		Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
		Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
	}).Obj()

	cases := map[string]reconcileTestCase{
		"on-hold workload preserves its condition when the LocalQueue is missing": {
			workload:     onHoldWorkload.Clone().Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"on-hold workload preserves its condition when the LocalQueue is held": {
			workload:     onHoldWorkload.Clone().Obj(),
			cq:           utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").StopPolicy(kueue.Hold).Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"on-hold workload preserves its condition when the LocalQueue is draining": {
			workload:     onHoldWorkload.Clone().Obj(),
			cq:           utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").StopPolicy(kueue.HoldAndDrain).Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"on-hold workload preserves its condition when the ClusterQueue is missing": {
			workload:     onHoldWorkload.Clone().Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"on-hold workload preserves its condition when the ClusterQueue is inactive": {
			workload:     onHoldWorkload.Clone().Obj(),
			cq:           utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionFalse).Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"on-hold workload preserves its condition when the ClusterQueue is held": {
			workload:     onHoldWorkload.Clone().Obj(),
			cq:           utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).StopPolicy(kueue.Hold).Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"on-hold workload preserves its condition when the ClusterQueue is draining": {
			workload:     onHoldWorkload.Clone().Obj(),
			cq:           utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).StopPolicy(kueue.HoldAndDrain).Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: wantOnHoldWorkload.DeepCopy(),
		},
		"assign Admission Checks from ClusterQueue.spec.AdmissionCheckStrategy": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "flavor1", "1").
						Obj()).
					Obj(), now).
				Queue("queue").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(), *utiltestingapi.MakeFlavorQuotas("flavor2").Obj()).
				AdmissionCheckStrategy(
					*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "flavor1").Obj(),
					*utiltestingapi.MakeAdmissionCheckStrategyRule("ac2").Obj()).
				Obj(),
			lq: utiltestingapi.MakeLocalQueue("queue", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "flavor1", "1").
						Obj()).
					Obj(), now).
				Queue("queue").
				AdmissionChecks(
					kueue.AdmissionCheckState{
						Name:  "ac1",
						State: kueue.CheckStatePending,
					},
					kueue.AdmissionCheckState{
						Name:  "ac2",
						State: kueue.CheckStatePending,
					}).
				Obj(),
		},
		"assign Admission Checks from ClusterQueue.spec.AdmissionChecks": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "flavor1", "1").
						Obj()).
					Obj(), now).
				Queue("queue").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(), *utiltestingapi.MakeFlavorQuotas("flavor2").Obj()).
				AdmissionChecks("ac1", "ac2").
				Obj(),
			lq: utiltestingapi.MakeLocalQueue("queue", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "flavor1", "1").
						Obj()).
					Obj(), now).
				Queue("queue").
				AdmissionChecks(
					kueue.AdmissionCheckState{
						Name:  "ac1",
						State: kueue.CheckStatePending,
					},
					kueue.AdmissionCheckState{
						Name:  "ac2",
						State: kueue.CheckStatePending,
					}).
				Obj(),
		},
		"admit": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Condition(metav1.Condition{
					Type:    "Admitted",
					Status:  "True",
					Reason:  "Admitted",
					Message: "The workload is admitted",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: "Normal",
					Reason:    "Admitted",
					Message: fmt.Sprintf("Admitted by ClusterQueue q1, wait time since reservation was %.0fs",
						fakeClock.Since(metav1.NewTime(now).Time.Truncate(time.Second)).Seconds()),
				},
			},
		},
		"admit after waiting": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now.Add(-time.Minute)).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now.Add(-time.Minute)).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Condition(metav1.Condition{
					Type:    "Admitted",
					Status:  "True",
					Reason:  "Admitted",
					Message: "The workload is admitted",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: "Normal",
					Reason:    "Admitted",
					Message:   "Admitted by ClusterQueue q1, wait time since reservation was 60s",
				},
			},
		},
		"already admitted": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmittedAt(true, now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmittedAt(true, now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Obj(),
		},
		"remove finalizer for finished workload": {
			workload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				Condition(metav1.Condition{
					Type:   "Finished",
					Status: "True",
				}).
				DeletionTimestamp(now).
				Obj(),
			wantWorkload: nil,
		},
		"remove finalizer for deleted orphaned workload with FinishOrphanedWorkloads enabled": {
			workload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				DeletionTimestamp(now).
				Obj(),
			wantWorkload: nil,
		},
		"remove finalizer for deleted orphaned workload with FinishOrphanedWorkloads disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinishOrphanedWorkloads: false},
			workload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				DeletionTimestamp(now).
				Obj(),
			wantWorkload: nil,
		},
		"remove finalizer for orphaned workload with JobUID label and FinishOrphanedWorkloads enabled": {
			workload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				JobUID("job_uid").
				Obj(),
			wantWorkload: nil,
		},
		"remove finalizer for orphaned workload with JobUID label and FinishOrphanedWorkloads disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinishOrphanedWorkloads: false},
			workload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				JobUID("job_uid").
				Condition(metav1.Condition{
					Type:   "Finished",
					Status: "True",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				JobUID("job_uid").
				Condition(metav1.Condition{
					Type:   "Finished",
					Status: "True",
				}).
				Obj(),
		},
		"don't remove finalizer for owned finished workload": {
			workload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				Condition(metav1.Condition{
					Type:   "Finished",
					Status: "True",
				}).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "test-uid").
				DeletionTimestamp(now).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("unit-test", "ns").Finalizers(kueue.ResourceInUseFinalizerName).
				Condition(metav1.Condition{
					Type:   "Finished",
					Status: "True",
				}).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "test-uid").
				DeletionTimestamp(now).
				Obj(),
		},

		"admitted workload with max execution time": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				MaximumExecutionTimeSeconds(120).
				AdmittedAt(true, now.Add(-time.Minute)).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				MaximumExecutionTimeSeconds(120).
				AdmittedAt(true, now.Add(-time.Minute)).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Obj(),
			wantResult: reconcile.Result{RequeueAfter: time.Minute},
		},

		"admitted workload with max execution time - expired": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				MaximumExecutionTimeSeconds(60).
				AdmittedAt(true, now.Add(-2*time.Minute)).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				MaximumExecutionTimeSeconds(60).
				AdmittedAt(true, now.Add(-2*time.Minute)).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadDeactivationTarget,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadMaximumExecutionTimeExceeded,
					Message: "exceeding the maximum execution time",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: "Warning",
					Reason:    "MaximumExecutionTimeExceeded",
					Message:   "The maximum execution time (60s) exceeded",
				},
			},
		},
		// The state a Workload reaches once a max-execution-time deactivation has been carried
		// out: inactive, evicted, and with the DeactivationTarget already consumed. Re-targeting
		// it here would re-emit the warning on every reconcile.
		"should not re-target an already deactivated workload that exceeded the maximum execution time": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				MaximumExecutionTimeSeconds(60).
				AdmittedAt(true, now.Add(-2*time.Minute)).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated due to exceeding the maximum execution time",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				MaximumExecutionTimeSeconds(60).
				AdmittedAt(true, now.Add(-2*time.Minute)).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated due to exceeding the maximum execution time",
				}).
				Obj(),
		},
		"should handle finished workload logic for orphaned workloads when FinishOrphanedWorkloads enabled": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Finalizers(kueue.ResourceInUseFinalizerName).
				JobUID("job_uid").
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(
					&workloadRetentionConfig{
						afterFinished: new(behavioral.MediumTimeout),
					},
				),
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				JobUID("job_uid").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadFinishedReasonOwnerNotFound,
					Message: "The workload's owner no longer exists",
				}).
				Obj(),
			wantError: nil,
			wantResult: reconcile.Result{
				RequeueAfter: behavioral.MediumTimeout,
			},
		},
		"shouldn't handle finished workload logic for orphaned workloads on error when FinishOrphanedWorkloads enabled": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Finalizers(kueue.ResourceInUseFinalizerName).
				JobUID("job_uid").
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(
					&workloadRetentionConfig{
						afterFinished: new(behavioral.MediumTimeout),
					},
				),
			},
			patchErr: errTest,
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Finalizers(kueue.ResourceInUseFinalizerName).
				JobUID("job_uid").
				Obj(),
			wantError: errTest,
		},
		"shouldn't delete the workload because, object retention not configured": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(nil),
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
			wantError: nil,
		},
		"shouldn't try to delete the workload (no event emitted) because it is already being deleted by kubernetes, object retention configured": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{
						Time: now,
					},
				}).
				DeletionTimestamp(now).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(
					&workloadRetentionConfig{
						afterFinished: new(behavioral.MediumTimeout),
					},
				),
			},
			wantWorkload: nil,
			wantError:    nil,
		},
		"should remove finalizer from owned finished workload already being deleted, object retention configured": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{
						Time: now.Add(-2 * behavioral.MediumTimeout),
					},
				}).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				DeletionTimestamp(now).
				Finalizers(kueue.ResourceInUseFinalizerName, "example.com/finalizer").
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(
					&workloadRetentionConfig{
						afterFinished: new(behavioral.MediumTimeout),
					},
				),
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{
						Time: now.Add(-2 * behavioral.MediumTimeout),
					},
				}).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				DeletionTimestamp(now).
				Finalizers("example.com/finalizer").
				Obj(),
			wantError: nil,
		},
		"shouldn't try to delete the workload because the retention period hasn't elapsed yet, object retention configured": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:               kueue.WorkloadFinished,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(now.Add(-behavioral.Timeout)),
				}).
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(
					&workloadRetentionConfig{
						afterFinished: new(behavioral.MediumTimeout),
					},
				),
			},
			wantResult: reconcile.Result{
				RequeueAfter: behavioral.MediumTimeout - behavioral.Timeout,
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:               kueue.WorkloadFinished,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(now.Add(-behavioral.Timeout)),
				}).
				Obj(),
			wantError: nil,
		},
		"should delete the workload because the retention period has elapsed, object retention configured": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Condition(metav1.Condition{
					Type:               kueue.WorkloadFinished,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(now.Add(-2 * behavioral.MediumTimeout)),
				}).
				Obj(),
			reconcilerOpts: []Option{
				WithWorkloadRetention(
					&workloadRetentionConfig{
						afterFinished: new(behavioral.MediumTimeout),
					},
				),
			},
			wantWorkload: nil,
			wantEvents: []utiltesting.EventRecord{
				{
					Key: types.NamespacedName{
						Namespace: "ns",
						Name:      "wl",
					},
					EventType: corev1.EventTypeNormal,
					Reason:    "Deleted",
					Message:   "Deleted finished workload due to elapsed retention",
				},
			},
			wantError: nil,
		},
		"should remove states of preemption gates that are not in the spec": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegration: false},
			cq:           utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				PreemptionGates(
					kueue.PreemptionGate{
						Name: "synchronized",
					},
					kueue.PreemptionGate{
						Name: "desynchronized-status",
					}).
				PreemptionGateStates(
					kueue.PreemptionGateState{
						Name:               "synchronized",
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					},
					kueue.PreemptionGateState{
						Name:               "desynchronized-spec",
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					},
				).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				PreemptionGates(
					kueue.PreemptionGate{
						Name: "synchronized",
					},
					kueue.PreemptionGate{
						Name: "desynchronized-status",
					}).
				PreemptionGateStates(
					kueue.PreemptionGateState{
						Name:               "synchronized",
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					},
				).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSuspended,
					Message: "ClusterQueue cq is inactive",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantWorkloadUseMergePatch: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				PreemptionGates(
					kueue.PreemptionGate{
						Name: "synchronized",
					},
					kueue.PreemptionGate{
						Name: "desynchronized-status",
					}).
				PreemptionGateStates(
					kueue.PreemptionGateState{
						Name:               "synchronized",
						Position:           kueue.PreemptionGatePositionClosed,
						LastTransitionTime: metav1.NewTime(now),
					},
				).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSuspended,
					Message: "ClusterQueue cq is inactive",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantResult: reconcile.Result{},
		},
		"should not add states for preemption gates without one": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegration: false},
			cq:           utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq:           utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSuspended,
					Message: "ClusterQueue cq is inactive",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantResult: reconcile.Result{},
		},
		"workload that is deactivated should set QuotaReserved condition to Deactivated (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated",
				}).
				SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Deactivated", Count: 1}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated",
				}).
				SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Deactivated", Count: 1}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"workload that is reactivated should clear Deactivated condition and transition to PendingEvaluation (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(true).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(true).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"on-hold workload keeps its reason while admission is gated": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}).Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}).
				Condition(metav1.Condition{
					Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
				}).Obj(),
		},
		"on-hold workload keeps its reason after the admission gate is removed": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}).Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}).
				Condition(metav1.Condition{
					Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
				}).Obj(),
		},
		"on-hold workload keeps its reason with the admission-gate feature disabled": {
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}).Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadOnHold}).
				Condition(metav1.Condition{
					Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
				}).Obj(),
		},
		"workload with AdmissionGatedBy annotation should set QuotaReserved condition to AdmissionGated": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmissionGated,
					Message: "Admission is gated by: example.com/controller1",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "AdmissionGated",
					Message:   "Workload admission is gated by: example.com/controller1",
				},
			},
			reconcilerOpts: []Option{},
		},
		"workload with legacy Pending reason should transition to PendingEvaluation (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadPending, //nolint:staticcheck // SA1019: legacy reason
					Message: "Workload is pending",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"workload with granular PendingEvaluation reason should preserve it when queue is active (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"workload with granular PendingEvaluation reason should transition to Inadmissible when queue is missing (observability disabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: false,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadInadmissible,
					Message: "LocalQueue lq doesn't exist",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"workload with AdmissionGatedBy annotation removed should clear the gate and emit event": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmissionGated,
					Message: "Admission is gated by: example.com/controller1",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "AdmissionGatedBy cleared, waiting for quota reservation",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "AdmissionGateCleared",
					Message:   "Admission gate cleared, workload is now admissible",
				},
			},
			reconcilerOpts: []Option{},
		},
		"workload with multiple AdmissionGatedBy gates should remain gated": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmissionGated,
					Message: "Admission is gated by: example.com/controller1,example.com/controller2",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "AdmissionGated",
					Message:   "Workload admission is gated by: example.com/controller1,example.com/controller2",
				},
			},
			reconcilerOpts: []Option{},
		},
		"workload with AdmissionGatedBy should not be admitted even with quota reserved": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmissionGated,
					Message: "Admission is gated by: example.com/controller1",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantWorkloadUseMergePatch: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Annotation(constants.AdmissionGatedByAnnotation, "example.com/controller1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmissionGated,
					Message: "Admission is gated by: example.com/controller1",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "ns", Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "AdmissionGated",
					Message:   "Workload admission is gated by: example.com/controller1",
				},
			},
			reconcilerOpts: []Option{},
		},
		"workload without AdmissionGatedBy annotation and no gated condition should not be affected": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSuspended,
					Message: "ClusterQueue cq is inactive",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			reconcilerOpts: []Option{},
		},
		"workload with existing controller owner should not be finished": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Obj(),
			additionalObjects: []client.Object{
				&batchv1.Job{
					Name:      "ownername",
					Namespace: "ns",
					UID:       "owneruid",
				},
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonMisconfigured,
					Message: "LocalQueue  doesn't exist",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"inadmissible workload due to missing LocalQueue (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("non-existent-lq").
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("non-existent-lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonMisconfigured,
					Message: "LocalQueue non-existent-lq doesn't exist",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"inadmissible workload due to stopped ClusterQueue (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).StopPolicy(kueue.HoldAndDrain).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSuspended,
					Message: "ClusterQueue cq is inactive",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"inadmissible workload due to broken ClusterQueue namespace selector (observability enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			beforeReconcile: func(ctx context.Context, cl client.Client, _ *qcache.Manager) {
				cq := &kueue.ClusterQueue{}
				if err := cl.Get(ctx, types.NamespacedName{Name: "cq"}, cq); err != nil {
					panic(err)
				}
				cq.Spec.NamespaceSelector = &metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      "invalid-operator",
							Operator: "InvalOp",
						},
					},
				}
				if err := cl.Update(ctx, cq); err != nil {
					panic(err)
				}
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonMisconfigured,
					Message: `invalid namespace selector: "InvalOp" is not a valid label selector operator`,
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"newly created workload (initial reconcile, ExplicitStatus enabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"newly created workload (initial reconcile, ExplicitStatus disabled)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: false,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Obj(),
		},
		"reconcile bypassed workload when SchedulingEquivalenceHashing is enabled (stale status -> bypassed status)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			beforeReconcile: func(ctx context.Context, cl client.Client, qManager *qcache.Manager) {
				wl := &kueue.Workload{}
				if err := cl.Get(ctx, types.NamespacedName{Name: "wl", Namespace: "ns"}, wl); err != nil {
					panic(err)
				}
				qManager.Heads(ctx) // Pop from active heap
				wInfo := workload.NewInfo(log, wl)
				qManager.RequeueWorkload(ctx, wInfo, qcache.RequeueReasonNoFit, qcache.QuotaReservedReasonWaitingForQuota)
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
					Message: "Bypassed scheduling evaluation because an equivalent workload recently failed",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"reconcile bypassed workload when SchedulingEquivalenceHashing is enabled and UnadmittedWorkloadsExplicitStatus is disabled (no status stamped on creation)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: false,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			beforeReconcile: func(ctx context.Context, cl client.Client, qManager *qcache.Manager) {
				wl := &kueue.Workload{}
				if err := cl.Get(ctx, types.NamespacedName{Name: "wl", Namespace: "ns"}, wl); err != nil {
					panic(err)
				}
				qManager.Heads(ctx) // Pop from active heap
				wInfo := workload.NewInfo(log, wl)
				qManager.RequeueWorkload(ctx, wInfo, qcache.RequeueReasonNoFit, qcache.QuotaReservedReasonWaitingForQuota)
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Obj(),
		},
		"reconcile bypassed workload when SchedulingEquivalenceHashing is enabled (keep detailed scheduler message)": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
					Message: "insufficient CPU in ClusterQueue cq",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			beforeReconcile: func(ctx context.Context, cl client.Client, qManager *qcache.Manager) {
				wl := &kueue.Workload{}
				if err := cl.Get(ctx, types.NamespacedName{Name: "wl", Namespace: "ns"}, wl); err != nil {
					panic(err)
				}
				qManager.Heads(ctx) // Pop from active heap
				wInfo := workload.NewInfo(log, wl)
				qManager.RequeueWorkload(ctx, wInfo, qcache.RequeueReasonNoFit, qcache.QuotaReservedReasonWaitingForQuota)
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
					Message: "insufficient CPU in ClusterQueue cq",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"reconcile workload preserving SimulationFailed reason": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSimulationFailed,
					Message: "insufficient capacity to fit workload",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonSimulationFailed,
					Message: "insufficient capacity to fit workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"reconcile bypassed workload when SchedulingEquivalenceHashing is disabled (stale status remains pending)": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulingEquivalenceHashing:      false,
				features.UnadmittedWorkloadsObservability:  true,
				features.UnadmittedWorkloadsExplicitStatus: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			beforeReconcile: func(ctx context.Context, cl client.Client, qManager *qcache.Manager) {
				wl := &kueue.Workload{}
				if err := cl.Get(ctx, types.NamespacedName{Name: "wl", Namespace: "ns"}, wl); err != nil {
					panic(err)
				}
				qManager.Heads(ctx) // Pop from active heap
				wInfo := workload.NewInfo(log, wl)
				qManager.RequeueWorkload(ctx, wInfo, qcache.RequeueReasonNoFit, qcache.QuotaReservedReasonWaitingForQuota)
			},
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Workload is pending evaluation in the scheduling queue",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"evicted ownerless unadmitted workload by AdmissionCheck releases quota with Requeued=False": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:       "check",
					State:      kueue.CheckStatePending,
					RetryCount: new(int32(1)),
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:       "check",
					State:      kueue.CheckStatePending,
					RetryCount: new(int32(1)),
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantWorkloadUseMergePatch: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:       "check",
					State:      kueue.CheckStatePending,
					RetryCount: new(int32(1)),
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"evicted ownerless unadmitted workload by Preemption releases quota with Requeued=True": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantWorkloadUseMergePatch: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "Preempted to accommodate a higher priority Workload",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"evicted ownerless unadmitted workload by Deactivated releases quota with Requeued=False": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated + "DueTo" + kueue.WorkloadEvictedByAdmissionCheck,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated + "DueTo" + kueue.WorkloadEvictedByAdmissionCheck,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadDeactivated + "DueTo" + kueue.WorkloadEvictedByAdmissionCheck,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
			wantWorkloadUseMergePatch: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated + "DueTo" + kueue.WorkloadEvictedByAdmissionCheck,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadDeactivated + "DueTo" + kueue.WorkloadEvictedByAdmissionCheck,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				}).
				Obj(),
		},
		"evicted ownerless unadmitted workload consumes DeactivationTarget before releasing quota": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadDeactivationTarget,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "AdmissionCheck in Rejected state",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Active(false).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadDeactivated + "DueTo" + kueue.WorkloadEvictedByAdmissionCheck,
					Message: "The workload is deactivated due to AdmissionCheck in Rejected state",
				}).
				Obj(),
		},
		"evicted ownerless admitted workload keeps quota reservation": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted",
				}).
				Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted",
				}).
				Obj(),
		},
		"evicted owned unadmitted workload keeps quota reservation and is not promoted to Admitted": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "flavor1", "1").
						Obj()).
					Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").Obj()).
				AdmissionChecks("check").
				Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "ownername", "owneruid").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "flavor1", "1").
						Obj()).
					Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "check",
					State: kueue.CheckStateReady,
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByAdmissionCheck,
					Message: "Evicted due to AdmissionCheck in Retry state",
				}).
				Obj(),
		},
		"evicted workload with non-controller owner reference keeps quota reservation": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod-0", "pod-uid").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted",
				}).
				Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
			lq: utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(),
			wantWorkload: utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "pod-0", "pod-uid").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPreemption,
					Message: "Preempted",
				}).
				Obj(),
		},
	}
	runReconcileTestCases(t, cases, fakeClock)
}

func runReconcileTestCases(t *testing.T, cases map[string]reconcileTestCase, fakeClock *testingclock.FakeClock) {
	scenarios := []map[featuregate.Feature]bool{
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for name, tc := range cases {
		for _, scenario := range scenarios {
			// Skip scenarios where the test case overrides the scenario's feature gate value
			// to avoid running duplicate tests and misreporting the gate values in the subtest name.
			skip := false
			for fg, val := range tc.featureGates {
				if scenarioVal, exists := scenario[fg]; exists && scenarioVal != val {
					skip = true
					break
				}
			}
			if skip {
				continue
			}

			t.Run(fmt.Sprintf("%s WorkloadRequestUseMergePatch enabled: %t, UnadmittedWorkloadsObservability enabled: %t",
				name, scenario[features.WorkloadRequestUseMergePatch], scenario[features.UnadmittedWorkloadsObservability]), func(t *testing.T) {
				fgMap := maps.Clone(scenario)
				maps.Copy(fgMap, tc.featureGates)
				features.SetFeatureGatesDuringTest(t, fgMap)

				testWl := tc.workload.DeepCopy()
				if _, ok := tc.featureGates[features.UnadmittedWorkloadsObservability]; !ok && !features.Enabled(features.UnadmittedWorkloadsObservability) {
					testWl.Status.Conditions = utiltesting.AdjustConditionsForDisabledObservabilityInWorkloadController(
						testWl.Status.Conditions,
						apimeta.IsStatusConditionTrue(tc.workload.Status.Conditions, kueue.WorkloadAdmitted),
					)
				}
				objs := []client.Object{testWl}
				if testWl.Namespace != "" {
					objs = append(objs, &corev1.Namespace{
						Name: testWl.Namespace,
					})
				}
				objs = append(objs, tc.additionalObjects...)

				// Create a stub owner object so that the FinishOrphanedWorkloads
				// check does not incorrectly mark them as orphaned.
				// Skip when the case provides the owner in additionalObjects.
				if ref := metav1.GetControllerOf(testWl); ref != nil && !slices.ContainsFunc(tc.additionalObjects, func(o client.Object) bool {
					return o.GetUID() == ref.UID
				}) {
					objs = append(objs, &batchv1.Job{
						Name:      ref.Name,
						Namespace: testWl.Namespace,
						UID:       ref.UID,
					})
				}

				clientBuilder := utiltesting.NewClientBuilder().
					WithObjects(objs...).
					WithStatusSubresource(objs...).
					WithIndex(&corev1.LimitRange{}, utilindexer.LimitRangeHasContainerOrPodType, utilindexer.IndexLimitRangeHasContainerOrPodType).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							if tc.patchErr != nil {
								return tc.patchErr
							}
							return client.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							if tc.patchErr != nil {
								return tc.patchErr
							}
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, client, subResourceName, applyConf, opts...)
						},
						List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if tc.listErr != nil {
								if _, ok := list.(*resourcev1.ResourceSliceList); ok {
									return tc.listErr
								}
							}
							return c.List(ctx, list, opts...)
						},
					})
				if features.Enabled(features.KueueDRAIntegrationExtendedResource) {
					clientBuilder = clientBuilder.WithIndex(&resourcev1.DeviceClass{}, utilindexer.DeviceClassExtendedResourceNameIndex, utilindexer.IndexDeviceClassExtendedResourceName)
				}
				cl := clientBuilder.Build()
				recorder := &utiltesting.EventRecorder{}

				cqCache := schdcache.New(cl)
				var draCache *dra.ExtendedResourceCache
				if features.Enabled(features.KueueDRAIntegration) {
					draCache = setupDRACache(objs)
				}
				queueOptions := []qcache.Option{qcache.WithPreemptionExpectations(preemptexpectations.New())}
				if draCache != nil {
					queueOptions = append(queueOptions, qcache.WithDRABackedResources(draCache))
				}
				qManager := qcache.NewManagerForUnitTests(cl, cqCache, queueOptions...)
				reconcilerOpts := tc.reconcilerOpts
				if draCache != nil {
					reconcilerOpts = append(reconcilerOpts, WithDRABackedResources(draCache))
				}
				reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder, reconcilerOpts...)
				if features.Enabled(features.KueueDRAIntegration) {
					qManager.SetDRAReconcileChannel(reconciler.GetDRAReconcileChannel())
				}
				// use a fake clock with jitter = 0 to be able to assert on the requeueAt.
				reconciler.clock = fakeClock

				ctxWithLogger, _ := utiltesting.ContextWithLog(t)
				ctx, ctxCancel := context.WithCancel(ctxWithLogger)
				defer ctxCancel()

				if tc.cq != nil {
					setupClusterQueue(ctx, t, cl, qManager, cqCache, tc.cq, tc.shouldDeleteCQ)
				}

				if tc.lq != nil {
					setupLocalQueue(ctx, t, cl, qManager, tc.lq, tc.shouldDeleteLQ)
				}

				if tc.beforeReconcile != nil {
					tc.beforeReconcile(ctx, cl, qManager)
				}

				gotResult, gotError := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(testWl)})

				// wantError and wantErrorMsg are checked independently, so a case can
				// assert both causes of a joined error.
				if tc.wantError != nil && !errors.Is(gotError, tc.wantError) {
					t.Errorf("unexpected error: want %v, got %v", tc.wantError, gotError)
				}
				if tc.wantErrorMsg != "" && (gotError == nil || !strings.Contains(gotError.Error(), tc.wantErrorMsg)) {
					t.Errorf("expected error containing %q, got %v", tc.wantErrorMsg, gotError)
				}
				if tc.wantError == nil && tc.wantErrorMsg == "" && gotError != nil {
					t.Errorf("unexpected error: %v", gotError)
				}

				if diff := cmp.Diff(tc.wantResult, gotResult); diff != "" {
					t.Errorf("unexpected reconcile result (-want/+got):\n%s", diff)
				}

				if tc.wantWorkload != nil {
					gotWorkload := &kueue.Workload{}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(testWl), gotWorkload); err != nil {
						if !apierrors.IsNotFound(err) {
							t.Fatalf("Could not get Workloads after reconcile: %v", err)
						}
						t.Fatalf("expected workload to persist")
					}

					var wantWl *kueue.Workload
					if features.Enabled(features.WorkloadRequestUseMergePatch) && tc.wantWorkloadUseMergePatch != nil {
						wantWl = tc.wantWorkloadUseMergePatch.DeepCopy()
					} else {
						wantWl = tc.wantWorkload.DeepCopy()
					}

					if !features.Enabled(features.UnadmittedWorkloadsObservability) {
						wantWl.Status.Conditions = utiltesting.AdjustConditionsForDisabledObservabilityInWorkloadController(
							wantWl.Status.Conditions,
							apimeta.IsStatusConditionTrue(tc.workload.Status.Conditions, kueue.WorkloadAdmitted),
						)
					}

					if diff := cmp.Diff(wantWl, gotWorkload, workloadCmpOpts...); diff != "" {
						t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
					}
				}
				wantEvents := slices.Clone(tc.wantEvents)
				if !features.Enabled(features.UnadmittedWorkloadsObservability) {
					for i := range wantEvents {
						if wantEvents[i].Reason == kueue.WorkloadDRAResourcesUnresolved {
							wantEvents[i].Reason = kueue.WorkloadInadmissible
						}
					}
				}
				if diff := cmp.Diff(wantEvents, recorder.RecordedEvents); diff != "" {
					t.Errorf("unexpected events (-want/+got):\n%s", diff)
				}

				if tc.wantPendingWorkloads != nil {
					gotPendingWorkloads := make(map[kueue.ClusterQueueReference]map[workload.Reference]*workload.Info)
					for _, cqName := range qManager.GetClusterQueueNames() {
						for _, wlInfo := range qManager.PendingWorkloadsInfo(cqName) {
							if gotPendingWorkloads[cqName] == nil {
								gotPendingWorkloads[cqName] = make(map[workload.Reference]*workload.Info)
							}
							gotPendingWorkloads[cqName][workload.Key(wlInfo.Obj)] = wlInfo
						}
					}
					if diff := cmp.Diff(tc.wantPendingWorkloads, gotPendingWorkloads, pendingWorkloadsCmpOpts...); diff != "" {
						t.Errorf("unexpected pending workloads (-want,+got):\n%s", diff)
					}
				}

				if tc.verify != nil {
					cqName, found := qManager.ClusterQueueFromLocalQueue(utilqueue.KeyFromWorkload(testWl))
					if !found {
						t.Fatalf("LocalQueue not found in queue manager - workload should have been queued")
					}
					tc.verify(t, qManager, cqName)
				}
			})
		}
	}
}

func TestReconcileSyncAdmissionChecks(t *testing.T) {
	cases := map[string]struct {
		wl         kueue.Workload
		cq         kueue.ClusterQueue
		wantChecks []kueue.AdmissionCheckState
	}{
		"no checks in cq": {
			wl: *utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			cq: *utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Obj(),
				).Obj(),
		},
		"add checks from cq": {
			wl: *utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			cq: *utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Obj(),
				).AdmissionChecks("ac1", "ac2").Obj(),
			wantChecks: []kueue.AdmissionCheckState{
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
				{
					Name:  "ac2",
					State: kueue.CheckStatePending,
				},
			},
		},
		"add only checks covering all flavors to unadmitted wl from cq with strategy": {
			wl: *utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			cq: *utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Obj(),
				).AdmissionCheckStrategy(
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "flavor1").Obj(),
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac2").Obj(),
			).Obj(),
			wantChecks: []kueue.AdmissionCheckState{
				{
					Name:  "ac2",
					State: kueue.CheckStatePending,
				},
			},
		},
		"add checks to admitted wl from cq with strategy": {
			wl: *utiltestingapi.MakeWorkload("wl", "ns").
				Admission(&kueue.Admission{
					ClusterQueue: "cq",
					PodSetAssignments: []kueue.PodSetAssignment{
						{
							Name: "p1",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flavor1",
							},
						},
					},
				}).Obj(),
			cq: *utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Obj(),
				).AdmissionCheckStrategy(
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1", "flavor1").Obj(),
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac2", "flavor2").Obj(),
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac3").Obj(),
			).Obj(),
			wantChecks: []kueue.AdmissionCheckState{
				{
					Name:  "ac1",
					State: kueue.CheckStatePending,
				},
				{
					Name:  "ac3",
					State: kueue.CheckStatePending,
				},
			},
		},
		"keep only existing valid checks": {
			wl: *utiltestingapi.MakeWorkload("wl", "ns").
				AdmissionChecks(
					kueue.AdmissionCheckState{
						Name:  "ac1",
						State: kueue.CheckStateReady,
					},
					kueue.AdmissionCheckState{
						Name:  "ac3",
						State: kueue.CheckStateReady,
					},
				).Obj(),
			cq: *utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Obj(),
				).AdmissionCheckStrategy(
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1").Obj(),
				*utiltestingapi.MakeAdmissionCheckStrategyRule("ac2").Obj(),
			).Obj(),
			wantChecks: []kueue.AdmissionCheckState{
				{
					Name:  "ac1",
					State: kueue.CheckStateReady,
				},
				{
					Name:  "ac2",
					State: kueue.CheckStatePending,
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			clientBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})

			cl := clientBuilder.Build()
			recorder := &utiltesting.EventRecorder{}
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)

			reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder)

			ctxWithLogger, _ := utiltesting.ContextWithLog(t)
			ctx, ctxCancel := context.WithCancel(ctxWithLogger)
			defer ctxCancel()

			if _, _, err := reconciler.reconcileSyncAdmissionChecks(ctx, &tc.wl, &tc.cq); err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			if diff := cmp.Diff(tc.wantChecks, tc.wl.Status.AdmissionChecks, cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime")); diff != "" {
				t.Errorf("Incorrect admission checks (-want,+got):\n%s", diff)
			}
		})
	}
}

func setupClusterQueue(ctx context.Context, t *testing.T, cl client.Client, qManager *qcache.Manager, cqCache *schdcache.Cache, cq *kueue.ClusterQueue, shouldDelete bool) {
	t.Helper()
	testCq := cq.DeepCopy()
	// DeletionTimestamp cannot be directly set during creation. We simulate it by deleting the object with a finalizer.
	if shouldDelete && len(testCq.Finalizers) == 0 {
		testCq.Finalizers = []string{"testing-finalizer"}
	}
	if err := cl.Create(ctx, testCq); err != nil {
		t.Fatalf("couldn't create the cluster queue: %v", err)
	}
	if err := qManager.AddClusterQueue(ctx, testCq); err != nil {
		t.Fatalf("couldn't add the cluster queue to the cache: %v", err)
	}
	isActive := apimeta.IsStatusConditionTrue(testCq.Status.Conditions, kueue.ClusterQueueActive)
	if isActive || shouldDelete {
		if err := cqCache.AddClusterQueue(ctx, testCq); err != nil {
			t.Fatalf("couldn't add the cluster queue to the scheduler cache: %v", err)
		}
	}
	if shouldDelete {
		if err := cl.Delete(ctx, testCq); err != nil {
			t.Fatalf("couldn't delete the cluster queue: %v", err)
		}
	}
}

func setupLocalQueue(ctx context.Context, t *testing.T, cl client.Client, qManager *qcache.Manager, lq *kueue.LocalQueue, shouldDelete bool) {
	t.Helper()
	testLq := lq.DeepCopy()
	// DeletionTimestamp cannot be directly set during creation. We simulate it by deleting the object with a finalizer.
	if shouldDelete && len(testLq.Finalizers) == 0 {
		testLq.Finalizers = []string{"testing-finalizer"}
	}
	if err := cl.Create(ctx, testLq); err != nil {
		t.Fatalf("couldn't create the local queue: %v", err)
	}
	if err := qManager.AddLocalQueue(ctx, testLq); err != nil {
		t.Fatalf("couldn't add the local queue to the cache: %v", err)
	}
	if shouldDelete {
		if err := cl.Delete(ctx, testLq); err != nil {
			t.Fatalf("couldn't delete the local queue: %v", err)
		}
	}
}

func workloadRefInDump(dump map[kueue.ClusterQueueReference][]workload.Reference, cqName kueue.ClusterQueueReference, wlRef workload.Reference) bool {
	return slices.Contains(dump[cqName], wlRef)
}

func setupDRACache(objs []client.Object) *dra.ExtendedResourceCache {
	draCache := dra.NewExtendedResourceCache()
	for _, obj := range objs {
		if dc, ok := obj.(*resourcev1.DeviceClass); ok {
			if dc.Spec.ExtendedResourceName != nil {
				draCache.Add(corev1.ResourceName(*dc.Spec.ExtendedResourceName), dc.Name)
			}
		}
	}
	return draCache
}

func TestUpdateAfsConsumedUsage(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	afsConfig := &configapi.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
	}

	// With halfLifeTime == samplingInterval the entry penalty is half of the
	// request, so the 4 CPU workload settles a 2 CPU penalty.
	cases := map[string]struct {
		initialEntry        *queueafs.UsageLedgerEntry
		wantCPUMilli        int64
		wantStatusAccounted bool
		// wantLastUpdate defaults to now when zero.
		wantLastUpdate time.Time
	}{
		"creates a penalty-only entry on a cache miss": {
			// StatusAccounted must start false so the LocalQueue seed can still
			// merge the persisted history into this entry.
			wantCPUMilli:        2_000,
			wantStatusAccounted: false,
		},
		"folds into an existing entry and preserves StatusAccounted": {
			initialEntry: &queueafs.UsageLedgerEntry{
				Usage:           queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}),
				LastUpdate:      now,
				StatusAccounted: true,
			},
			wantCPUMilli:        10_000,
			wantStatusAccounted: true,
		},
		"clamps a future LastUpdate and keeps the timestamp monotonic": {
			// A concurrent writer stamped a LastUpdate later than now. The
			// elapsed time must clamp to 0 so alpha stays within [0, 1]: the old
			// usage is kept verbatim and only the 2 CPU penalty folds in (8+2=10),
			// instead of the negative-elapsed path inflating it. The stored
			// timestamp stays monotonic at the later value rather than rewinding.
			initialEntry: &queueafs.UsageLedgerEntry{
				Usage:           queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}),
				LastUpdate:      now.Add(5 * time.Minute),
				StatusAccounted: true,
			},
			wantCPUMilli:        10_000,
			wantStatusAccounted: true,
			wantLastUpdate:      now.Add(5 * time.Minute),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fakeClock := testingclock.NewFakeClock(now)
			cl := utiltesting.NewClientBuilder().Build()
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock), qcache.WithAdmissionFairSharing(afsConfig))
			reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{}, WithAdmissionFairSharing(afsConfig))
			reconciler.clock = fakeClock

			ctx, log := utiltesting.ContextWithLog(t)
			cq := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj()
			setupClusterQueue(ctx, t, cl, qManager, cqCache, cq, false)
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
			setupLocalQueue(ctx, t, cl, qManager, lq, false)
			if err := cqCache.AddLocalQueue(lq); err != nil {
				t.Fatalf("couldn't add the local queue to the scheduler cache: %v", err)
			}

			wl := utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "4").
				SimpleReserveQuota("cq", "rf", now).
				AdmittedAt(true, now).
				Obj()

			lqKey := utilqueue.KeyFromWorkload(wl)
			if tc.initialEntry != nil {
				qManager.AfsUsageLedger.Update(lqKey, func(queueafs.UsageLedgerEntry, bool) queueafs.UsageLedgerEntry {
					return *tc.initialEntry
				})
			}
			// The settlement folds this Workload's recorded penalty, so seed the
			// push the scheduler would have done at assume time: half of the 4 CPU
			// request under halfLifeTime == samplingInterval.
			qManager.AfsUsageLedger.PushPenalty(lqKey, queueafs.WorkloadReference(workload.Key(wl)),
				queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}), now)

			reconciler.updateAfsConsumedUsage(log, wl)

			gotEntry, found := qManager.AfsUsageLedger.Get(lqKey)
			if !found {
				t.Fatal("expected an AfsUsageLedger entry after settlement")
			}
			gotCPU := gotEntry.Usage.AsResourceList()[corev1.ResourceCPU]
			if gotCPU.MilliValue() != tc.wantCPUMilli {
				t.Errorf("unexpected consumed CPU: want %dm, got %dm", tc.wantCPUMilli, gotCPU.MilliValue())
			}
			wantLastUpdate := tc.wantLastUpdate
			if wantLastUpdate.IsZero() {
				wantLastUpdate = now
			}
			if !gotEntry.LastUpdate.Equal(wantLastUpdate) {
				t.Errorf("unexpected LastUpdate: want %v, got %v", wantLastUpdate, gotEntry.LastUpdate)
			}
			if gotEntry.StatusAccounted != tc.wantStatusAccounted {
				t.Errorf("unexpected StatusAccounted: want %t, got %t", tc.wantStatusAccounted, gotEntry.StatusAccounted)
			}
		})
	}
}

// The usage the consumed history decays towards must be read at the accounting
// anchor. Settling at quota reservation while sampling admitted usage would decay
// a check-gated Workload's cost away while it still holds quota.
func TestUpdateAfsConsumedUsageReadsAnchoredUsage(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	cases := map[string]struct {
		atQuotaReservation bool
		// Both reads are scoped the same way, so the settlement here samples
		// admitted usage for a ClusterQueue that does not admit on usage.
		plainClusterQueue bool
		wantCPUMilli      int64
	}{
		"the admitted anchor does not count a Workload that only reserved quota": {
			wantCPUMilli: 0,
		},
		"the quota-reservation anchor counts it": {
			atQuotaReservation: true,
			wantCPUMilli:       2_000,
		},
		"the quota-reservation anchor does not count it for a ClusterQueue that does not admit on usage": {
			atQuotaReservation: true,
			plainClusterQueue:  true,
			wantCPUMilli:       0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.AdmissionFairSharingAnchorAtQuotaReservation, tc.atQuotaReservation)
			qManager, reconciler, ctx, log := setupAfsPenaltyTestFor(t, now, !tc.plainClusterQueue)

			reserved := utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				Request(corev1.ResourceCPU, "4").
				SimpleReserveQuota("cq", "rf", now).
				Obj()
			if !reconciler.cache.AddOrUpdateWorkload(ctx, log, reserved) {
				t.Fatal("couldn't add the quota-reserving workload to the scheduler cache")
			}

			// One half-life of decay gives live usage weight 0.5. A fresh entry
			// weights it zero, which would make the two anchors indistinguishable.
			lqKey := utilqueue.KeyFromWorkload(reserved)
			qManager.AfsUsageLedger.SetForTest(lqKey, corev1.ResourceList{}, now.Add(-5*time.Minute))

			// No penalty is recorded, so the settlement folds nothing and the
			// resulting entry is the decayed usage alone.
			reconciler.updateAfsConsumedUsage(log, reserved)

			gotEntry, found := qManager.AfsUsageLedger.Get(lqKey)
			if !found {
				t.Fatal("expected an AfsUsageLedger entry after settlement")
			}
			gotCPU := gotEntry.Usage.AsResourceList()[corev1.ResourceCPU]
			if gotCPU.MilliValue() != tc.wantCPUMilli {
				t.Errorf("unexpected consumed CPU: want %dm, got %dm", tc.wantCPUMilli, gotCPU.MilliValue())
			}
		})
	}
}

// setupAfsPenaltyTest builds the shared fixture for the AFS penalty-lifecycle
// tests: an active ClusterQueue "cq" admitting on usage, with LocalQueue ns/lq
// registered in both caches, and a reconciler with AFS enabled and a fake clock
// at now.
func setupAfsPenaltyTest(t *testing.T, now time.Time) (*qcache.Manager, *WorkloadReconciler, context.Context, logr.Logger) {
	t.Helper()
	return setupAfsPenaltyTestFor(t, now, true)
}

// setupAfsPenaltyTestFor builds the same fixture with a ClusterQueue that either
// admits on usage or does not, to cover both sides of the anchor's scoping.
func setupAfsPenaltyTestFor(t *testing.T, now time.Time, admitsOnUsage bool) (*qcache.Manager, *WorkloadReconciler, context.Context, logr.Logger) {
	t.Helper()
	afsConfig := &configapi.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
	}
	fakeClock := testingclock.NewFakeClock(now)
	cl := utiltesting.NewClientBuilder().Build()
	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock),
		qcache.WithAdmissionFairSharing(afsConfig),
		qcache.WithPreemptionExpectations(preemptexpectations.New()))
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{},
		WithAdmissionFairSharing(afsConfig), WithPreemptionExpectations(preemptexpectations.New()))
	reconciler.clock = fakeClock

	ctx, log := utiltesting.ContextWithLog(t)
	cqWrapper := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue)
	if admitsOnUsage {
		cqWrapper.AdmissionMode(kueue.UsageBasedAdmissionFairSharing)
	}
	cq := cqWrapper.Obj()
	setupClusterQueue(ctx, t, cl, qManager, cqCache, cq, false)
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	setupLocalQueue(ctx, t, cl, qManager, lq, false)
	if err := cqCache.AddLocalQueue(lq); err != nil {
		t.Fatalf("couldn't add the local queue to the scheduler cache: %v", err)
	}
	return qManager, reconciler, ctx, log
}

// A Workload deleted between its penalty push and its settlement must have its
// pending penalty dropped, not settled: the penalty never reaches the consumed
// history, and it stops inflating the LocalQueue's fair-sharing usage.
func TestDeleteSubtractsPendingAfsEntryPenalty(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	qManager, reconciler, _, _ := setupAfsPenaltyTest(t, now)

	wl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Request(corev1.ResourceCPU, "4").
		SimpleReserveQuota("cq", "rf", now).
		Obj()
	lqKey := utilqueue.KeyFromWorkload(wl)
	qManager.AfsUsageLedger.PushPenalty(lqKey, queueafs.WorkloadReference(workload.Key(wl)),
		queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}), now)

	reconciler.handleDelete(t.Context(), event.TypedDeleteEvent[*kueue.Workload]{Object: wl})

	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("deleting a quota-reserved workload left its entry penalty pending: %v",
			qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}
	if entry, found := qManager.AfsUsageLedger.Get(lqKey); found {
		if gotCPU := entry.Usage.AsResourceList()[corev1.ResourceCPU]; !gotCPU.IsZero() {
			t.Errorf("deletion settled the penalty into consumed usage instead of dropping it: got %s CPU", gotCPU.String())
		}
	}
}

// Transitions that make settlement unreachable must drop the pending record,
// while eviction on the same LocalQueue keeps it (penalty policy unchanged).
func TestUpdateDropsUnsettleableAfsEntryPenalty(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	baseWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Request(corev1.ResourceCPU, "4")
	quotaReserved := baseWl.Clone().SimpleReserveQuota("cq", "rf", now).Obj()

	cases := map[string]struct {
		oldWl *kueue.Workload
		newWl *kueue.Workload
		// wantPendingOn maps a LocalQueue key to whether a penalty must still
		// be pending there after the update.
		wantPendingOn map[utilqueue.LocalQueueReference]bool
	}{
		"moving to another LocalQueue drops the record under the previous one": {
			oldWl: baseWl.Clone().Obj(),
			newWl: baseWl.Clone().Queue("lq2").Obj(),
			wantPendingOn: map[utilqueue.LocalQueueReference]bool{
				"ns/lq": false, "ns/lq2": false,
			},
		},
		"deactivation with the reservation gone drops the record": {
			oldWl:         quotaReserved,
			newWl:         baseWl.Clone().Active(false).Obj(),
			wantPendingOn: map[utilqueue.LocalQueueReference]bool{"ns/lq": false},
		},
		"deactivation that keeps the reservation keeps the record": {
			// Reactivated in place, the Workload can reach Admitted without a
			// new scheduler assume, so its penalty must still be settleable.
			oldWl:         quotaReserved,
			newWl:         baseWl.Clone().Active(false).SimpleReserveQuota("cq", "rf", now).Obj(),
			wantPendingOn: map[utilqueue.LocalQueueReference]bool{"ns/lq": true},
		},
		"finishing without admission drops the record": {
			oldWl:         quotaReserved,
			newWl:         baseWl.Clone().Finished().Obj(),
			wantPendingOn: map[utilqueue.LocalQueueReference]bool{"ns/lq": false},
		},
		"eviction back to pending on the same LocalQueue keeps the record": {
			oldWl:         quotaReserved,
			newWl:         baseWl.Clone().Obj(),
			wantPendingOn: map[utilqueue.LocalQueueReference]bool{"ns/lq": true},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			qManager, reconciler, _, _ := setupAfsPenaltyTest(t, now)
			qManager.AfsUsageLedger.PushPenalty("ns/lq", queueafs.WorkloadReference(workload.Key(tc.oldWl)),
				queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}), now)

			reconciler.handleUpdate(t.Context(), event.TypedUpdateEvent[*kueue.Workload]{
				ObjectOld: tc.oldWl.DeepCopy(),
				ObjectNew: tc.newWl.DeepCopy(),
			})

			for lqKey, wantPending := range tc.wantPendingOn {
				if got := qManager.AfsUsageLedger.HasPendingPenalty(lqKey); got != wantPending {
					t.Errorf("HasPendingPenalty(%q) = %t, want %t (peek: %v)",
						lqKey, got, wantPending, qManager.AfsUsageLedger.PeekPenalty(lqKey))
				}
			}
			// The subtraction must not materialize an entry for an untracked queue.
			if _, found := qManager.AfsUsageLedger.Get("ns/lq2"); found {
				t.Error("the update created a ledger entry for a LocalQueue that had none")
			}
		})
	}
}

// Settling twice for the same Workload must fold its penalty exactly once: the
// first settlement consumes the record, so the second finds nothing to fold.
func TestRepeatedAfsSettlementFoldsPenaltyOnce(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	qManager, reconciler, _, log := setupAfsPenaltyTest(t, now)

	wl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Request(corev1.ResourceCPU, "4").
		SimpleReserveQuota("cq", "rf", now).
		AdmittedAt(true, now).
		Obj()
	lqKey := utilqueue.KeyFromWorkload(wl)
	qManager.AfsUsageLedger.PushPenalty(lqKey, queueafs.WorkloadReference(workload.Key(wl)),
		queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}), now)

	reconciler.updateAfsConsumedUsage(log, wl)
	reconciler.updateAfsConsumedUsage(log, wl)

	entry, found := qManager.AfsUsageLedger.Get(lqKey)
	if !found {
		t.Fatal("expected an AfsUsageLedger entry after settlement")
	}
	if gotCPU := entry.Usage.AsResourceList()[corev1.ResourceCPU]; gotCPU.MilliValue() != 2_000 {
		t.Errorf("consumed CPU after settling twice = %dm, want 2000m (folded once)", gotCPU.MilliValue())
	}
	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("penalty still pending after settlement: %v", qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}
	if !entry.HasSettledPenalty(queueafs.WorkloadReference(workload.Key(wl))) {
		t.Error("expected the Workload identity to be retained after settlement")
	}
}

// Admit → evict → re-admit must not fold a second entry penalty for the same
// Workload and LocalQueue. Settlement used to drop the Workload identity, so a
// later re-push was treated as a new charge.
func TestAdmitEvictReadmitDoesNotDoubleChargeAfsEntryPenalty(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lqKey := utilqueue.NewLocalQueueReference("ns", "lq")

	makeWl := func() *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload("wl", "ns").
			Queue("lq").
			Active(true).
			Request(corev1.ResourceCPU, "4")
	}
	makeAdmission := func() *kueue.Admission {
		return utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "rf", "4").Obj()).
			Obj()
	}
	pending := makeWl().Obj()
	admitted := makeWl().
		ReserveQuotaAt(makeAdmission(), now).
		AdmittedAt(true, now).
		Obj()

	afsConfig := &configapi.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: time.Second},
	}
	fakeClock := testingclock.NewFakeClock(now)
	cl := utiltesting.NewClientBuilder().Build()
	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl, schdcache.WithAdmissionFairSharing(afsConfig))
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock),
		qcache.WithAdmissionFairSharing(afsConfig),
		qcache.WithPreemptionExpectations(preemptexpectations.New()))
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder,
		WithAdmissionFairSharing(afsConfig),
		WithPreemptionExpectations(preemptexpectations.New()))
	reconciler.clock = fakeClock

	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Active(metav1.ConditionTrue).
		Obj()
	setupClusterQueue(ctx, t, cl, qManager, cqCache, cq, false)
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	setupLocalQueue(ctx, t, cl, qManager, lq, false)
	if err := cqCache.AddLocalQueue(lq); err != nil {
		t.Fatalf("couldn't add the local queue to the scheduler cache: %v", err)
	}

	seeded := afs.CalculateEntryPenalty(workload.NewInfo(log, admitted).SumTotalRequests(), afsConfig)
	if len(seeded) == 0 {
		t.Fatal("the seeded penalty is empty, so the settlement would fold nothing and the test would pass")
	}
	wlRef := queueafs.WorkloadReference(workload.Key(admitted))
	qManager.AfsUsageLedger.PushPenalty(lqKey, wlRef, seeded, now)

	reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: pending.DeepCopy(),
		ObjectNew: admitted.DeepCopy(),
	})

	entry, found := qManager.AfsUsageLedger.Get(lqKey)
	if !found {
		t.Fatal("expected an AfsUsageLedger entry after the first admission")
	}
	firstCPU := entry.Usage.AsResourceList()[corev1.ResourceCPU]
	if firstCPU.IsZero() {
		t.Fatal("first admission did not fold the entry penalty into consumed usage")
	}
	if !entry.HasSettledPenalty(wlRef) {
		t.Fatal("expected the Workload identity to be retained after the first settlement")
	}

	reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: admitted.DeepCopy(),
		ObjectNew: pending.DeepCopy(),
	})

	entry, _ = qManager.AfsUsageLedger.Get(lqKey)
	if !entry.HasSettledPenalty(wlRef) {
		t.Fatal("eviction dropped the settled identity; re-admission would double-charge")
	}
	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("eviction re-created a pending penalty: %v", qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}

	// Re-assume after eviction: the scheduler would PushPenalty again because
	// the Workload no longer holds a reservation.
	qManager.AfsUsageLedger.PushPenalty(lqKey, wlRef, seeded, now)
	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("re-push after settlement inflated pending usage: %v", qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}

	reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: pending.DeepCopy(),
		ObjectNew: admitted.DeepCopy(),
	})

	entry, found = qManager.AfsUsageLedger.Get(lqKey)
	if !found {
		t.Fatal("expected an AfsUsageLedger entry after re-admission")
	}
	if got := entry.Usage.AsResourceList()[corev1.ResourceCPU]; !got.Equal(firstCPU) {
		t.Errorf("consumed CPU after admit → evict → re-admit = %s, want %s (folded once)", got.String(), firstCPU.String())
	}
	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("penalty still pending after re-admission: %v", qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}
}

func TestReconcileScaleDown(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
	now := time.Now()
	fakeClock := testingclock.NewFakeClock(now)

	makeWl := func(admitCount, target int32) *kueue.Workload {
		wl := utiltestingapi.MakeWorkload("wl", "ns").
			Annotation(constants.PartialPreemptionAnnotation, "true").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(admitCount).Obj()).Obj(), now).
			AdmittedAt(true, now).
			Obj()
		tgt := target
		wl.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{RetainedCount: &tgt}
		workload.SetPartiallyPreemptedCondition(wl, now, true, kueue.InClusterQueueReason, "scale-down")
		return wl
	}

	cases := map[string]struct {
		admitCount    int32
		target        int32
		wantChanged   bool
		wantCompleted bool
	}{
		"admitted count reached target marks preemption complete": {admitCount: 2, target: 2, wantChanged: true, wantCompleted: true},
		"admitted count still above target keeps it in progress":  {admitCount: 4, target: 2, wantChanged: false, wantCompleted: false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			wl := makeWl(tc.admitCount, tc.target)
			kClient := utiltesting.NewClientBuilder().WithStatusSubresource(wl).WithObjects(wl).Build()
			r := &WorkloadReconciler{client: kClient, clock: fakeClock}

			done, err := r.reconcileScaleDown(ctx, wl)
			if err != nil {
				t.Fatalf("reconcileScaleDown: %v", err)
			}
			if done != tc.wantChanged {
				t.Errorf("done = %v, want %v", done, tc.wantChanged)
			}

			var got kueue.Workload
			if err := kClient.Get(ctx, client.ObjectKeyFromObject(wl), &got); err != nil {
				t.Fatalf("get workload: %v", err)
			}
			// retainedCount is always left in place; completion is signalled by the condition.
			if got.Status.Admission.PodSetAssignments[0].PartialPreemption == nil {
				t.Error("PartialPreemption status should not be cleared")
			}
			cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadPartiallyPreempted)
			if tc.wantCompleted {
				if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != kueue.WorkloadPartiallyPreemptedReasonQuotaReleased {
					t.Errorf("PartiallyPreempted condition = %v, want False/QuotaReleased", cond)
				}
			} else {
				if cond == nil || cond.Status != metav1.ConditionTrue {
					t.Errorf("PartiallyPreempted condition = %v, want True/in-progress", cond)
				}
			}
		})
	}
}

// A SharedInformer can report delete+create of the same namespaced name as
// Update(oldUID, newUID). The replacement must not inherit the previous
// object's settled marker, or its first admission would skip the entry penalty.
func TestDifferentUIDUpdateDoesNotInheritSettledAfsEntryPenalty(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lqKey := utilqueue.NewLocalQueueReference("ns", "lq")

	makeWl := func(uid types.UID) *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload("wl", "ns").
			UID(uid).
			Queue("lq").
			Active(true).
			Request(corev1.ResourceCPU, "4")
	}
	makeAdmission := func() *kueue.Admission {
		return utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "rf", "4").Obj()).
			Obj()
	}
	pendingA := makeWl("uid-a").Obj()
	admittedA := makeWl("uid-a").
		ReserveQuotaAt(makeAdmission(), now).
		AdmittedAt(true, now).
		Obj()
	pendingB := makeWl("uid-b").Obj()
	admittedB := makeWl("uid-b").
		ReserveQuotaAt(makeAdmission(), now).
		AdmittedAt(true, now).
		Obj()

	afsConfig := &configapi.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: time.Second},
	}
	fakeClock := testingclock.NewFakeClock(now)
	cl := utiltesting.NewClientBuilder().Build()
	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl, schdcache.WithAdmissionFairSharing(afsConfig))
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock),
		qcache.WithAdmissionFairSharing(afsConfig),
		qcache.WithPreemptionExpectations(preemptexpectations.New()))
	reconciler := NewWorkloadReconciler(cl, qManager, cqCache, recorder,
		WithAdmissionFairSharing(afsConfig),
		WithPreemptionExpectations(preemptexpectations.New()))
	reconciler.clock = fakeClock

	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Active(metav1.ConditionTrue).
		Obj()
	setupClusterQueue(ctx, t, cl, qManager, cqCache, cq, false)
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	setupLocalQueue(ctx, t, cl, qManager, lq, false)
	if err := cqCache.AddLocalQueue(lq); err != nil {
		t.Fatalf("couldn't add the local queue to the scheduler cache: %v", err)
	}

	seeded := afs.CalculateEntryPenalty(workload.NewInfo(log, admittedA).SumTotalRequests(), afsConfig)
	if len(seeded) == 0 {
		t.Fatal("the seeded penalty is empty, so the settlement would fold nothing and the test would pass")
	}
	wlRef := queueafs.WorkloadReference(workload.Key(admittedA))
	qManager.AfsUsageLedger.PushPenalty(lqKey, wlRef, seeded, now)

	reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: pendingA.DeepCopy(),
		ObjectNew: admittedA.DeepCopy(),
	})

	entry, found := qManager.AfsUsageLedger.Get(lqKey)
	if !found {
		t.Fatal("expected an AfsUsageLedger entry after the first admission")
	}
	firstCPU := entry.Usage.AsResourceList()[corev1.ResourceCPU]
	if firstCPU.IsZero() {
		t.Fatal("first admission did not fold the entry penalty into consumed usage")
	}
	if !entry.HasSettledPenalty(wlRef) {
		t.Fatal("expected UID A's settled identity after the first settlement")
	}

	reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: admittedA.DeepCopy(),
		ObjectNew: pendingB.DeepCopy(),
	})

	entry, _ = qManager.AfsUsageLedger.Get(lqKey)
	if entry.HasSettledPenalty(wlRef) {
		t.Fatal("Update from UID A to UID B retained A's settled marker")
	}
	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("UID replacement left a pending penalty: %v", qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}

	qManager.AfsUsageLedger.PushPenalty(lqKey, wlRef, seeded, now)
	if !qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Fatal("PushPenalty for UID B was suppressed by A's settled marker")
	}

	reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
		ObjectOld: pendingB.DeepCopy(),
		ObjectNew: admittedB.DeepCopy(),
	})

	entry, found = qManager.AfsUsageLedger.Get(lqKey)
	if !found {
		t.Fatal("expected an AfsUsageLedger entry after UID B's admission")
	}
	wantCPU := firstCPU.DeepCopy()
	wantCPU.Add(firstCPU)
	if got := entry.Usage.AsResourceList()[corev1.ResourceCPU]; !got.Equal(wantCPU) {
		t.Errorf("consumed CPU after UID replacement = %s, want %s (both first-entry penalties)", got.String(), wantCPU.String())
	}
	if !entry.HasSettledPenalty(wlRef) {
		t.Error("expected UID B's settled identity after its first admission")
	}
}
