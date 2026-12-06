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

package capacitybuffer

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func TestSetupControllers(t *testing.T) {
	tests := map[string]struct {
		missingAPI        bool
		discoveryFailures int
		denyBufferReads   bool
		cacheSyncTimeout  time.Duration
		wantRequest       string
	}{
		"available API supports indexed cleanup": {
			wantRequest: "DELETE /apis/autoscaling.x-k8s.io/v1beta1/namespaces/test/capacitybuffers/buffer",
		},
		"discovery recovers before indexed cleanup": {
			discoveryFailures: 1,
			wantRequest:       "DELETE /apis/autoscaling.x-k8s.io/v1beta1/namespaces/test/capacitybuffers/buffer",
		},
		"persistent discovery failure lets the ungater run": {
			discoveryFailures: math.MaxInt,
			wantRequest:       "PATCH /api/v1/namespaces/test/pods/pod",
		},
		"missing API lets the ungater run": {
			missingAPI:  true,
			wantRequest: "PATCH /api/v1/namespaces/test/pods/pod",
		},
		"denied buffer reads time out after manager cache startup": {
			denyBufferReads:  true,
			cacheSyncTimeout: behavioral.ShortTimeout,
			wantRequest:      "GET /apis/autoscaling.x-k8s.io/v1beta1/capacitybuffers",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			bufferGV := autoscaling.SchemeGroupVersion
			mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion, kueue.SchemeGroupVersion, kueuealpha.SchemeGroupVersion, bufferGV})
			mapper.Add(corev1.SchemeGroupVersion.WithKind("Pod"), apimeta.RESTScopeNamespace)
			mapper.Add(corev1.SchemeGroupVersion.WithKind("PodTemplate"), apimeta.RESTScopeNamespace)
			mapper.Add(kueue.SchemeGroupVersion.WithKind("Workload"), apimeta.RESTScopeNamespace)
			mapper.Add(kueue.SchemeGroupVersion.WithKind("AdmissionCheck"), apimeta.RESTScopeRoot)
			mapper.Add(kueuealpha.SchemeGroupVersion.WithKind("CapacityBufferConfig"), apimeta.RESTScopeRoot)
			if !tc.missingAPI {
				mapper.Add(bufferGV.WithKind("CapacityBuffer"), apimeta.RESTScopeNamespace)
			}
			var startupMapper apimeta.RESTMapper = mapper
			if tc.discoveryFailures > 0 {
				startupMapper = &capacityBufferDiscoveryMapper{RESTMapper: mapper, failuresRemaining: tc.discoveryFailures}
			}

			wl := utiltestingapi.MakeWorkload("workload", "test").UID("workload-uid").Obj()
			pod := testingpod.MakePod("pod", "test").Gate(kueuealpha.CapacityBufferSchedulingGate, "example.com/other").Obj()
			pod.ResourceVersion = "1"
			buffer := autoscaling.CapacityBuffer{ObjectMeta: metav1.ObjectMeta{
				Name: "buffer", Namespace: wl.Namespace,
				Labels:          map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(wl, kueue.SchemeGroupVersion.WithKind("Workload"))},
			}}
			listMeta := metav1.ListMeta{ResourceVersion: "1"}
			lists := map[string]any{
				"/api/v1/pods": &corev1.PodList{
					TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: listMeta, Items: []corev1.Pod{*pod},
				},
				"/apis/kueue.x-k8s.io/v1beta2/workloads": &kueue.WorkloadList{
					TypeMeta: metav1.TypeMeta{APIVersion: kueue.SchemeGroupVersion.String(), Kind: "WorkloadList"}, ListMeta: listMeta, Items: []kueue.Workload{*wl},
				},
				"/apis/kueue.x-k8s.io/v1beta2/admissionchecks": &kueue.AdmissionCheckList{
					TypeMeta: metav1.TypeMeta{APIVersion: kueue.SchemeGroupVersion.String(), Kind: "AdmissionCheckList"}, ListMeta: listMeta, Items: []kueue.AdmissionCheck{},
				},
				"/apis/kueue.x-k8s.io/v1alpha1/capacitybufferconfigs": &kueuealpha.CapacityBufferConfigList{
					TypeMeta: metav1.TypeMeta{APIVersion: kueuealpha.SchemeGroupVersion.String(), Kind: "CapacityBufferConfigList"}, ListMeta: listMeta, Items: []kueuealpha.CapacityBufferConfig{},
				},
				"/apis/autoscaling.x-k8s.io/v1beta1/capacitybuffers": &autoscaling.CapacityBufferList{
					TypeMeta: metav1.TypeMeta{APIVersion: bufferGV.String(), Kind: "CapacityBufferList"}, ListMeta: listMeta, Items: []autoscaling.CapacityBuffer{buffer},
				},
			}
			requestSeen := make(chan struct{})
			var signal sync.Once
			ctx, cancel := context.WithTimeout(t.Context(), behavioral.Timeout)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method+" "+r.URL.Path == tc.wantRequest {
					signal.Do(func() { close(requestSeen) })
				}
				// Allow reads during cleanup even if manager startup is blocked on its cache.
				if tc.denyBufferReads && ctx.Err() == nil && r.URL.Path == "/apis/autoscaling.x-k8s.io/v1beta1/capacitybuffers" {
					http.Error(w, "CapacityBuffer reads forbidden", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodDelete:
					_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Success"}`))
				case http.MethodPatch:
					var patch corev1.Pod
					if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
						t.Errorf("decoding Pod patch: %v", err)
					} else if diff := cmp.Diff([]corev1.PodSchedulingGate{{Name: "example.com/other"}}, patch.Spec.SchedulingGates); diff != "" {
						t.Errorf("unexpected scheduling gates in Pod patch (-want/+got):\n%s", diff)
					}
					_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"test","name":"pod","resourceVersion":"2"}}`))
				case http.MethodGet:
					list, ok := lists[r.URL.Path]
					if !ok {
						t.Errorf("unexpected API request: %s", r.URL)
						http.NotFound(w, r)
						return
					}
					if r.URL.Query().Get("watch") == "true" {
						if r.URL.Query().Get("sendInitialEvents") == "true" {
							http.Error(w, "watch-list unsupported", http.StatusBadRequest)
							return
						}
						if err := http.NewResponseController(w).Flush(); err != nil {
							t.Errorf("flushing watch response: %v", err)
							return
						}
						select {
						case <-r.Context().Done():
						case <-ctx.Done():
						}
						return
					}
					if err := json.NewEncoder(w).Encode(list); err != nil {
						t.Errorf("writing list response: %v", err)
					}
				}
			}))
			t.Cleanup(server.Close)
			mgr, err := ctrl.NewManager(&rest.Config{Host: server.URL}, ctrl.Options{
				Scheme: newScheme(),
				MapperProvider: func(*rest.Config, *http.Client) (apimeta.RESTMapper, error) {
					return startupMapper, nil
				},
				Metrics: metricsserver.Options{BindAddress: "0"},
				Controller: crconfig.Controller{
					CacheSyncTimeout:   tc.cacheSyncTimeout,
					SkipNameValidation: new(true),
				},
			})
			if err != nil {
				t.Fatalf("creating manager: %v", err)
			}
			if err := SetupControllers(t.Context(), mgr, nil); err != nil {
				t.Fatalf("setting up CapacityBuffer controllers: %v", err)
			}
			stopped := make(chan struct{})
			var managerErr error
			go func() {
				defer close(stopped)
				managerErr = mgr.Start(ctx)
			}()
			t.Cleanup(func() {
				select {
				case <-stopped:
				case <-time.After(behavioral.Timeout):
					t.Error("manager did not stop during cleanup")
				}
			})
			select {
			case <-requestSeen:
			case <-stopped:
				t.Fatalf("manager stopped before %s: %v", tc.wantRequest, managerErr)
			case <-ctx.Done():
				t.Fatalf("waiting for %s: %v", tc.wantRequest, ctx.Err())
			}
			if tc.denyBufferReads {
				select {
				case <-stopped:
					if managerErr == nil {
						t.Fatal("manager returned without a cache sync error")
					}
				case <-ctx.Done():
					t.Fatal("manager did not return a cache sync error before the test deadline")
				}
				select {
				case <-mgr.Elected():
				default:
					t.Fatal("manager did not pass cache startup")
				}
			}
		})
	}
}

type capacityBufferDiscoveryMapper struct {
	apimeta.RESTMapper
	failuresRemaining int
}

func (m *capacityBufferDiscoveryMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*apimeta.RESTMapping, error) {
	if gk == autoscaling.SchemeGroupVersion.WithKind("CapacityBuffer").GroupKind() && m.failuresRemaining > 0 {
		m.failuresRemaining--
		return nil, apierrors.NewServiceUnavailable("CapacityBuffer discovery unavailable")
	}
	return m.RESTMapper.RESTMapping(gk, versions...)
}
