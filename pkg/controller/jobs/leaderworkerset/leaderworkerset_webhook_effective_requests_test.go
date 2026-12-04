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

package leaderworkerset

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingleaderworkerset "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
)

func TestValidateUpdateEffectiveRequests(t *testing.T) {
	workerTemplateForbidden := field.ErrorList{
		&field.Error{
			Type:  field.ErrorTypeForbidden,
			Field: workerTemplatePath.Child("spec").String(),
		},
	}.ToAggregate()
	leaderTemplateForbidden := field.ErrorList{
		&field.Error{
			Type:  field.ErrorTypeForbidden,
			Field: leaderTemplatePath.Child("spec").String(),
		},
	}.ToAggregate()
	workerRequestsImmutable := field.ErrorList{
		&field.Error{
			Type:  field.ErrorTypeInvalid,
			Field: workerTemplatePath.Child("spec", "containers").Index(0).Child("resources", "requests").String(),
		},
	}.ToAggregate()

	testCases := map[string]struct {
		objs   []runtime.Object
		oldObj *leaderworkersetv1.LeaderWorkerSet
		newObj *leaderworkersetv1.LeaderWorkerSet
		// wantErr is keyed by the ValidateEffectiveRequestsOnPodTemplateUpdate feature gate.
		wantErr map[bool]error
	}{
		"raise container request when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "2").
				Obj(),
			wantErr: map[bool]error{
				true:  workerRequestsImmutable,
				false: workerRequestsImmutable,
			},
		},
		"turn on the host network with a container port when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				WorkerTemplateSpecContainer(*utiltesting.MakeContainer().Name("proxy").Port(8080, 0, corev1.ProtocolTCP).Obj()).
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				WorkerTemplateSpecContainer(*utiltesting.MakeContainer().Name("proxy").Port(8080, 0, corev1.ProtocolTCP).Obj()).
				WorkerTemplateSpecHostNetwork().
				Obj(),
			wantErr: map[bool]error{
				true:  nil,
				false: nil,
			},
		},
		"change init container to a sidecar container when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "500m").Obj()).
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").AsSidecar().WithResourceReq(corev1.ResourceCPU, "500m").Obj()).
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"raise init container limit without request when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").WithResourceLimit(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").WithResourceLimit(corev1.ResourceCPU, "2").Obj()).
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"change init container limit without request below the container request when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "2").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").WithResourceLimit(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "2").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").WithResourceLimit(corev1.ResourceCPU, "1500m").Obj()).
				Obj(),
			wantErr: map[bool]error{
				true:  nil,
				false: nil,
			},
		},
		"add limit without request to container when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"remove limit without request from container when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"change limit of a requested resource in container when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceCPU, "2").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceCPU, "3").
				Obj(),
			wantErr: map[bool]error{
				true:  nil,
				false: nil,
			},
		},
		"add limit that equals the LimitRange default request to container when managed": {
			objs: []runtime.Object{
				utiltesting.MakeLimitRange("limits", "").WithValue("DefaultRequest", corev1.ResourceMemory, "1Gi").Obj(),
			},
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			wantErr: map[bool]error{
				true:  nil,
				false: nil,
			},
		},
		"add pod-level limit without request when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceMemory, "4Gi").
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"raise pod-level limit without request when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceMemory, "4Gi").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceMemory, "8Gi").
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"raise pod-level limit of a resource that the container requests when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "6").
				Obj(),
			wantErr: map[bool]error{
				true:  workerTemplateForbidden,
				false: nil,
			},
		},
		"change pod-level limit of a requested resource when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceCPU, "6").
				Obj(),
			wantErr: map[bool]error{
				true:  nil,
				false: nil,
			},
		},
		"add limit without request to the leader container when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				LeaderTemplate(corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{*utiltesting.MakeContainer().Name("leader").WithResourceReq(corev1.ResourceCPU, "1").Obj()}}}).
				Queue("test-queue").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				LeaderTemplate(corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{*utiltesting.MakeContainer().Name("leader").WithResourceReq(corev1.ResourceCPU, "1").WithResourceLimit(corev1.ResourceMemory, "1Gi").Obj()}}}).
				Queue("test-queue").
				Obj(),
			wantErr: map[bool]error{
				true:  leaderTemplateForbidden,
				false: nil,
			},
		},
		"add leader pod-level limit without request when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				LeaderTemplate(corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{*utiltesting.MakeContainer().Name("leader").WithResourceReq(corev1.ResourceCPU, "1").Obj()},
					Resources:  &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
				}}).
				Queue("test-queue").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				LeaderTemplate(corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{*utiltesting.MakeContainer().Name("leader").WithResourceReq(corev1.ResourceCPU, "1").Obj()},
					Resources: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
						Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
					},
				}}).
				Queue("test-queue").
				Obj(),
			wantErr: map[bool]error{
				true:  leaderTemplateForbidden,
				false: nil,
			},
		},
		"change init container to a sidecar container under a pod-level limit when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				WorkerTemplateSpecInitContainer(*utiltesting.MakeContainer().Name("init").AsSidecar().WithResourceReq(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			wantErr: map[bool]error{
				true:  nil,
				false: nil,
			},
		},
		"raise request of a resource under a higher pod-level limit when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "3").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			wantErr: map[bool]error{
				true:  workerRequestsImmutable,
				false: workerRequestsImmutable,
			},
		},
		"remove request and raise pod-level limit of the resource when managed": {
			oldObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "4").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "").
				Queue("test-queue").
				PodLevelLimit(corev1.ResourceCPU, "6").
				Obj(),
			wantErr: map[bool]error{
				true:  workerRequestsImmutable,
				false: workerRequestsImmutable,
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			for _, enabled := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s=%t", features.ValidateEffectiveRequestsOnPodTemplateUpdate, enabled), func(t *testing.T) {
					wantErr, found := tc.wantErr[enabled]
					if !found || len(tc.wantErr) != 2 {
						t.Fatalf("wantErr must list both states of the feature gate (use an explicit nil for \"no error\"), got %d", len(tc.wantErr))
					}

					features.SetFeatureGateDuringTest(t, features.ValidateEffectiveRequestsOnPodTemplateUpdate, enabled)
					client := utiltesting.NewClientBuilder(leaderworkersetv1.AddToScheme).
						WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
						WithRuntimeObjects(tc.objs...).
						Build()
					wh := &Webhook{integrationManager: newTestIntegrationManager(t), client: client}

					ctx, _ := utiltesting.ContextWithLog(t)
					warns, err := wh.ValidateUpdate(ctx, tc.oldObj, tc.newObj)
					if diff := cmp.Diff(wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
						t.Errorf("Unexpected error (-want,+got):\n%s", diff)
					}
					if len(warns) != 0 {
						t.Errorf("Unexpected warnings: %v", warns)
					}
				})
			}
		})
	}
}
