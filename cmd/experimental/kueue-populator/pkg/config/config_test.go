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

package config

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestConfigurationValidate(t *testing.T) {
	cases := map[string]struct {
		cfg     Configuration
		wantErr field.ErrorList
	}{
		"default config is valid": {
			cfg: Default(),
		},
		"static mode with localQueueName is valid": {
			cfg: Configuration{
				LocalQueueName:     "my-queue",
				LocalQueueNameMode: LocalQueueNameModeStatic,
			},
		},
		"empty mode with localQueueName is valid": {
			cfg: Configuration{
				LocalQueueName: "my-queue",
			},
		},
		"AsClusterQueue mode without localQueueName is valid": {
			cfg: Configuration{
				LocalQueueNameMode: LocalQueueNameModeAsClusterQueue,
			},
		},
		"AsClusterQueue mode with localQueueName is invalid": {
			cfg: Configuration{
				LocalQueueName:     "my-queue",
				LocalQueueNameMode: LocalQueueNameModeAsClusterQueue,
			},
			wantErr: field.ErrorList{field.Invalid(field.NewPath("localQueueName"), nil, "")},
		},
		"unsupported mode is invalid": {
			cfg: Configuration{
				LocalQueueNameMode: "SomethingElse",
			},
			wantErr: field.ErrorList{field.NotSupported(field.NewPath("localQueueNameMode"), "", []string(nil))},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			errs := tc.cfg.Validate()
			if diff := cmp.Diff(tc.wantErr, errs, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("unexpected validation errors (-want,+got):\n%s", diff)
			}
		})
	}
}
