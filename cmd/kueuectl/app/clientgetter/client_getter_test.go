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

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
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
	restConfigErr := errors.New("rest config failure")

	testCases := map[string]struct {
		restConfigErr   error
		wantContentType string
		wantErr         error
	}{
		"valid REST config": {
			wantContentType: runtime.ContentTypeProtobuf,
		},
		"REST config error": {
			restConfigErr: restConfigErr,
			wantErr:       restConfigErr,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			restCfg := &rest.Config{Host: "https://localhost:6443"}
			cg := New(stubRESTClientGetter{
				RESTClientGetter: genericclioptions.NewTestConfigFlags(),
				cfg:              restCfg,
				err:              tc.restConfigErr,
			})

			kueueClient, err := cg.KueueClientSet()
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("KueueClientSet() unexpected error (-want/+got):\n%s", diff)
			}
			if tc.wantErr == nil && kueueClient == nil {
				t.Error("KueueClientSet() returned nil client")
			}

			k8sClient, err := cg.K8sClientSet()
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("K8sClientSet() unexpected error (-want/+got):\n%s", diff)
			}
			if tc.wantErr == nil {
				if k8sClient == nil {
					t.Error("K8sClientSet() returned nil client")
				}
				if restCfg.ContentType != tc.wantContentType {
					t.Errorf("K8sClientSet() ContentType = %q, want %q", restCfg.ContentType, tc.wantContentType)
				}
			}

			dynClient, err := cg.DynamicClient()
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("DynamicClient() unexpected error (-want/+got):\n%s", diff)
			}
			if tc.wantErr == nil && dynClient == nil {
				t.Error("DynamicClient() returned nil client")
			}

			if tc.wantErr == nil && cg.NewResourceBuilder() == nil {
				t.Error("NewResourceBuilder() returned nil")
			}
		})
	}
}
