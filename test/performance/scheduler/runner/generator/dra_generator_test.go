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

package generator

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/test/performance/framework/controllers"
)

func TestLoadAndGenerateDRADevices(t *testing.T) {
	const configTemplate = `dra:
  devicesPerNode: 2
%scohorts:
- className: unused
  count: 0
`
	testCases := map[string]struct {
		draFields   string
		wantClasses []resourcev1.DeviceClass
		wantSlices  []resourcev1.ResourceSlice
	}{
		"devices without attributes and a DeviceClass that matches the driver by default": {
			wantClasses: []resourcev1.DeviceClass{
				*testingdra.MakeDeviceClass(controllers.DRADeviceClassName).
					CELSelector("device.driver == 'gpu.perf.example.com'").
					Obj(),
			},
			wantSlices: []resourcev1.ResourceSlice{
				*testingdra.MakeResourceSlice("node-0-gpus", controllers.DRADriverName).
					NodeName("node-0").
					Pool("node-0", 1, 1).
					Device("gpu-0").
					Device("gpu-1").
					Obj(),
			},
		},
		"devices with the configured attributes and a DeviceClass with the configured selector": {
			draFields: `  deviceAttributes:
    type: {string: gpu}
    driverVersion: {version: 1.0.0}
  deviceClassSelector: device.attributes['gpu.perf.example.com'].type == 'gpu'
`,
			wantClasses: []resourcev1.DeviceClass{
				*testingdra.MakeDeviceClass(controllers.DRADeviceClassName).
					CELSelector("device.attributes['gpu.perf.example.com'].type == 'gpu'").
					Obj(),
			},
			wantSlices: []resourcev1.ResourceSlice{
				*testingdra.MakeResourceSlice("node-0-gpus", controllers.DRADriverName).
					NodeName("node-0").
					Pool("node-0", 1, 1).
					Device("gpu-0").
					DeviceAttribute("type", resourcev1.DeviceAttribute{StringValue: new("gpu")}).
					DeviceAttribute("driverVersion", resourcev1.DeviceAttribute{VersionValue: new("1.0.0")}).
					Device("gpu-1").
					DeviceAttribute("type", resourcev1.DeviceAttribute{StringValue: new("gpu")}).
					DeviceAttribute("driverVersion", resourcev1.DeviceAttribute{VersionValue: new("1.0.0")}).
					Obj(),
			},
		},
	}
	// The cleanup labels are not what this test checks.
	cmpOpts := cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreTypes(metav1.TypeMeta{}),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion", "Labels"),
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(file, fmt.Appendf(nil, configTemplate, tc.draFields), 0600); err != nil {
				t.Fatal(err)
			}
			config, err := LoadConfig(file)
			if err != nil {
				t.Fatalf("LoadConfig() error = %v", err)
			}
			cl := utiltesting.NewClientBuilder().WithObjects(testingnode.MakeNode("node-0").Label(tasNodeGroupLabel, "tas").Obj()).Build()
			if err := Generate(t.Context(), cl, config); err != nil {
				t.Fatalf("Generate() error = %v", err)
			}

			var classes resourcev1.DeviceClassList
			if err := cl.List(t.Context(), &classes); err != nil {
				t.Fatalf("listing DeviceClasses: %v", err)
			}
			if diff := cmp.Diff(tc.wantClasses, classes.Items, cmpOpts); diff != "" {
				t.Errorf("Unexpected DeviceClasses (-want,+got):\n%s", diff)
			}
			var slices resourcev1.ResourceSliceList
			if err := cl.List(t.Context(), &slices); err != nil {
				t.Fatalf("listing ResourceSlices: %v", err)
			}
			if diff := cmp.Diff(tc.wantSlices, slices.Items, cmpOpts); diff != "" {
				t.Errorf("Unexpected ResourceSlices (-want,+got):\n%s", diff)
			}
		})
	}
}
