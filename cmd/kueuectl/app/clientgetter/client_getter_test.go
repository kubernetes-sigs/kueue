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

package clientgetter

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/rest"
)

type stubRESTClientGetter struct {
	genericclioptions.RESTClientGetter
	cfg *rest.Config
	err error
}

func (s stubRESTClientGetter) ToRESTConfig() (*rest.Config, error) {
	return s.cfg, s.err
}

func TestClientGetter(t *testing.T) {
	t.Run("creates clients from valid REST config", func(t *testing.T) {
		restCfg := &rest.Config{Host: "https://localhost:6443"}
		cg := New(stubRESTClientGetter{
			RESTClientGetter: genericclioptions.NewTestConfigFlags(),
			cfg:              restCfg,
		})

		kueueClient, err := cg.KueueClientSet()
		if err != nil {
			t.Fatalf("KueueClientSet() returned unexpected error: %v", err)
		}
		if kueueClient == nil {
			t.Fatal("KueueClientSet() returned nil client")
		}

		k8sClient, err := cg.K8sClientSet()
		if err != nil {
			t.Fatalf("K8sClientSet() returned unexpected error: %v", err)
		}
		if k8sClient == nil {
			t.Fatal("K8sClientSet() returned nil client")
		}
		if restCfg.ContentType != runtime.ContentTypeProtobuf {
			t.Errorf("K8sClientSet() ContentType = %q, want %q", restCfg.ContentType, runtime.ContentTypeProtobuf)
		}

		dynClient, err := cg.DynamicClient()
		if err != nil {
			t.Fatalf("DynamicClient() returned unexpected error: %v", err)
		}
		if dynClient == nil {
			t.Fatal("DynamicClient() returned nil client")
		}

		if cg.NewResourceBuilder() == nil {
			t.Fatal("NewResourceBuilder() returned nil")
		}
	})

	t.Run("propagates ToRESTConfig error", func(t *testing.T) {
		wantErr := errors.New("rest config failure")
		cg := New(stubRESTClientGetter{
			RESTClientGetter: genericclioptions.NewTestConfigFlags(),
			err:              wantErr,
		})

		if _, err := cg.KueueClientSet(); !errors.Is(err, wantErr) {
			t.Errorf("KueueClientSet() error = %v, want %v", err, wantErr)
		}
		if _, err := cg.K8sClientSet(); !errors.Is(err, wantErr) {
			t.Errorf("K8sClientSet() error = %v, want %v", err, wantErr)
		}
		if _, err := cg.DynamicClient(); !errors.Is(err, wantErr) {
			t.Errorf("DynamicClient() error = %v, want %v", err, wantErr)
		}
	})
}
