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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
)

func TestScaleValidateUpdate(t *testing.T) {
	stsWithTerminatingPods := testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(0).Obj()
	stsWithTerminatingPods.Status.Replicas = 1

	testCases := map[string]struct {
		sts         *appsv1.StatefulSet
		cachedSTS   *appsv1.StatefulSet
		oldReplicas int32
		newReplicas int32
		noop        bool
		wantErr     error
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
		"allow resizing an unmanaged StatefulSet": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Replicas(3).Obj(),
			oldReplicas: 3,
			newReplicas: 5,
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
		"use committed queue metadata when the cache is stale": {
			sts:         testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(3).Obj(),
			cachedSTS:   testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Replicas(3).Obj(),
			oldReplicas: 3,
			newReplicas: 5,
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},
		"use committed status when the cache is stale": {
			sts:         stsWithTerminatingPods,
			cachedSTS:   testingstatefulset.MakeStatefulSet("test-sts", "test-ns").Queue("test-queue").Replicas(0).Obj(),
			oldReplicas: 0,
			newReplicas: 3,
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, FrameworkName))
			cachedSTS := tc.cachedSTS
			if cachedSTS == nil {
				cachedSTS = tc.sts
			}
			k8sClient := utiltesting.NewClientBuilder().WithRuntimeObjects(cachedSTS).Build()
			apiReader := utiltesting.NewClientBuilder().WithRuntimeObjects(tc.sts).Build()
			wh := &scaleWebhook{
				webhook: &Webhook{integrationManager: integrationManager, client: k8sClient},
				reader:  apiReader,
				noop:    tc.noop,
			}
			objectMeta := metav1.ObjectMeta{Name: tc.sts.Name, Namespace: tc.sts.Namespace}
			oldScale := &autoscalingv1.Scale{
				ObjectMeta: objectMeta,
				Spec:       autoscalingv1.ScaleSpec{Replicas: tc.oldReplicas},
			}
			newScale := &autoscalingv1.Scale{
				ObjectMeta: objectMeta,
				Spec:       autoscalingv1.ScaleSpec{Replicas: tc.newReplicas},
			}

			ctx, _ := utiltesting.ContextWithLog(t)
			warnings, err := wh.ValidateUpdate(ctx, oldScale, newScale)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warnings); diff != "" {
				t.Errorf("Unexpected warnings (-want,+got):\n%s", diff)
			}
		})
	}
}
