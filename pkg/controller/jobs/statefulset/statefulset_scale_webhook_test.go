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

package statefulset

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
)

func TestScaleValidateUpdate(t *testing.T) {
	testCases := map[string]struct {
		sts                 *appsv1.StatefulSet
		oldReplicas         int32
		newReplicas         int32
		scaleStatusReplicas int32
		missingFromCache    bool
		noop                bool
		wantErr             error
		wantNotFound        bool
	}{
		"reject resizing a managed StatefulSet": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(3).Obj(),
			oldReplicas: 3,
			newReplicas: 5,
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},
		"allow scaling a managed StatefulSet to zero": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(3).Obj(),
			oldReplicas: 3,
			newReplicas: 0,
		},
		"allow scaling a managed StatefulSet from zero": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(0).Obj(),
			oldReplicas: 0,
			newReplicas: 3,
		},
		"reject scaling up while pods are still terminating": {
			sts:                 testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(0).Obj(),
			oldReplicas:         0,
			newReplicas:         3,
			scaleStatusReplicas: 1,
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},
		"allow resizing an unmanaged StatefulSet": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Replicas(3).Obj(),
			oldReplicas: 3,
			newReplicas: 5,
		},
		"allow resizing an unmanaged StatefulSet missing from the cache": {
			sts:              testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Replicas(3).Obj(),
			oldReplicas:      3,
			newReplicas:      5,
			missingFromCache: true,
		},
		"allow resizing a StatefulSet managed by another framework": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "leaderworkerset").
				Obj(),
			oldReplicas: 3,
			newReplicas: 5,
		},
		"allow resizing when the webhook is noop": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(3).Obj(),
			oldReplicas: 3,
			newReplicas: 5,
			noop:        true,
		},
		"return NotFound when the StatefulSet does not exist": {
			oldReplicas:  0,
			newReplicas:  3,
			wantNotFound: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, FrameworkName))
			clientBuilder := utiltesting.NewClientBuilder()
			apiReaderBuilder := utiltesting.NewClientBuilder()
			if tc.sts != nil {
				apiReaderBuilder.WithRuntimeObjects(tc.sts)
				if !tc.missingFromCache {
					clientBuilder.WithRuntimeObjects(tc.sts)
				}
			}
			k8sClient := clientBuilder.Build()
			wh := &scaleWebhook{
				webhook:   &Webhook{integrationManager: integrationManager, client: k8sClient},
				apiReader: apiReaderBuilder.Build(),
				noop:      tc.noop,
			}
			objectMeta := metav1.ObjectMeta{Name: "test-sts", Namespace: "test-ns"}
			oldScale := &autoscalingv1.Scale{
				ObjectMeta: objectMeta,
				Spec:       autoscalingv1.ScaleSpec{Replicas: tc.oldReplicas},
			}
			newScale := &autoscalingv1.Scale{
				ObjectMeta: objectMeta,
				Spec:       autoscalingv1.ScaleSpec{Replicas: tc.newReplicas},
				Status:     autoscalingv1.ScaleStatus{Replicas: tc.scaleStatusReplicas},
			}

			ctx, _ := utiltesting.ContextWithLog(t)
			warnings, err := wh.ValidateUpdate(ctx, oldScale, newScale)
			if tc.wantNotFound {
				if !apierrors.IsNotFound(err) {
					t.Errorf("Expected NotFound error, got %v", err)
				}
			} else if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warnings); diff != "" {
				t.Errorf("Unexpected warnings (-want,+got):\n%s", diff)
			}
		})
	}
}
