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

package create

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestCreate(t *testing.T) {
	owner := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-owner",
			Namespace: metav1.NamespaceDefault,
		},
	}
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

			gotCreated, gotErr := Create(ctx, cl, recorder, owner, wl)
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
			if !tc.wantCreated && !apierrors.IsNotFound(getErr) {
				t.Errorf("Expected Workload not to be created, got error: %v", getErr)
			}
		})
	}
}
