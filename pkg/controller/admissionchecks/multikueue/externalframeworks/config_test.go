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

package externalframeworks

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/apimachinery/pkg/runtime/schema"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
)

func TestNewAdapters(t *testing.T) {
	tests := map[string]struct {
		configs []configapi.MultiKueueExternalFramework
		wantErr error
	}{
		"valid configurations": {
			configs: []configapi.MultiKueueExternalFramework{
				{Name: "PipelineRun.v1.tekton.dev"},
				{Name: "CustomJob.v1alpha1.custom.example.com"},
			},
			wantErr: nil,
		},
		"invalid GVK format": {
			configs: []configapi.MultiKueueExternalFramework{
				{Name: "invalid-format"},
			},
			wantErr: errInvalidGVKFormat,
		},
		"empty name": {
			configs: []configapi.MultiKueueExternalFramework{
				{Name: ""},
			},
			wantErr: errNameRequired,
		},
		"duplicate GVK": {
			configs: []configapi.MultiKueueExternalFramework{
				{Name: "PipelineRun.v1.tekton.dev"},
				{Name: "PipelineRun.v1.tekton.dev"},
			},
			wantErr: errDuplicateGVK,
		},
		"mixed valid and invalid": {
			configs: []configapi.MultiKueueExternalFramework{
				{Name: "PipelineRun.v1.tekton.dev"},
				{Name: "invalid-format"},
				{Name: "Workflow.v1alpha1.argoproj.io"},
			},
			wantErr: errInvalidGVKFormat,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := NewAdapters(tt.configs)
			if diff := cmp.Diff(tt.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("NewAdapters() unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNewAdaptersResult(t *testing.T) {
	// Load multiple valid configurations
	configs := []configapi.MultiKueueExternalFramework{
		{Name: "PipelineRun.v1.tekton.dev"},
		{Name: "Workflow.v1alpha1.argoproj.io"},
		{Name: "CustomJob.v1alpha1.custom.example.com"},
	}

	adapters, err := NewAdapters(configs)
	if err != nil {
		t.Fatalf("Failed to get adapters: %v", err)
	}

	if len(adapters) != 3 {
		t.Errorf("Expected 3 adapters, got %d", len(adapters))
	}

	// Verify all adapters have valid GVKs
	expectedGVKs := map[schema.GroupVersionKind]bool{
		{Group: "tekton.dev", Version: "v1", Kind: "PipelineRun"}:             true,
		{Group: "argoproj.io", Version: "v1alpha1", Kind: "Workflow"}:         true,
		{Group: "custom.example.com", Version: "v1alpha1", Kind: "CustomJob"}: true,
	}

	for _, adapter := range adapters {
		gvk := adapter.GVK()
		if !expectedGVKs[gvk] {
			t.Errorf("Unexpected GVK in adapter: %v", gvk)
		}
	}
}
