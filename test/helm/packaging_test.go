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

package helm

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestChartPackaging(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The packaging script requires Bash")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("Resolving the repository root: %v", err)
	}
	helmBinary := filepath.Join(root, "bin", "helm")
	yqBinary := filepath.Join(root, "bin", "yq")
	for _, binary := range []string{helmBinary, yqBinary} {
		if _, err := os.Stat(binary); err != nil {
			t.Fatalf("Packaging tool %s is unavailable; run make helm-unit-test to install it: %v", binary, err)
		}
	}

	sourceFiles := []string{
		"charts/kueue/values.yaml",
		"cmd/experimental/kueue-populator/charts/kueue-populator/values.yaml",
		"cmd/experimental/kueue-priority-booster/charts/kueue-priority-booster/values.yaml",
	}
	before := map[string][]byte{}
	for _, path := range sourceFiles {
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatalf("Reading %s before packaging: %v", path, err)
		}
		before[path] = data
	}

	workDir := t.TempDir()
	packageDir := filepath.Join(workDir, "packages")
	if err := os.Mkdir(packageDir, 0o755); err != nil {
		t.Fatalf("Creating the package directory: %v", err)
	}
	cmd := exec.Command("bash", "hack/helm-chart-package.sh")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GIT_TAG=v0.20.6",
		"DEST_CHART_DIR="+packageDir,
		"HELM="+helmBinary,
		"YQ="+yqBinary,
		"HELM_CHART_PUSH=false",
		"HELM_CONFIG_HOME="+filepath.Join(workDir, "helm-config"),
		"HELM_CACHE_HOME="+filepath.Join(workDir, "helm-cache"),
		"HELM_DATA_HOME="+filepath.Join(workDir, "helm-data"),
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Running the packaging script: %v\n%s", err, output)
	}

	for _, path := range sourceFiles {
		after, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Fatalf("Reading %s after packaging: %v", path, err)
		}
		if !bytes.Equal(before[path], after) {
			t.Errorf("Packaging modified source file %s", path)
		}
	}

	cases := map[string]struct {
		archive            string
		tagPaths           [][]string
		hasKueueDependency bool
	}{
		"Kueue": {
			archive: "kueue-0.20.6.tgz",
			tagPaths: [][]string{
				{"controllerManager", "manager", "image", "tag"},
				{"kueueViz", "backend", "image", "tag"},
				{"kueueViz", "frontend", "image", "tag"},
			},
		},
		"Populator": {
			archive:            "kueue-populator-0.20.6.tgz",
			tagPaths:           [][]string{{"kueuePopulator", "image", "tag"}},
			hasKueueDependency: true,
		},
		"Priority Booster": {
			archive:            "kueue-priority-booster-0.20.6.tgz",
			tagPaths:           [][]string{{"kueuePriorityBooster", "image", "tag"}},
			hasKueueDependency: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			chart, err := loader.Load(filepath.Join(packageDir, tc.archive))
			if err != nil {
				t.Fatalf("Loading the packaged chart: %v", err)
			}
			if chart.Metadata.AppVersion != "v0.20.6" {
				t.Errorf("Chart appVersion is %q, want v0.20.6", chart.Metadata.AppVersion)
			}
			for _, path := range tc.tagPaths {
				value, found, err := unstructured.NestedString(chart.Values, path...)
				if err != nil || !found || value != "" {
					t.Errorf("Image tag at %v is %q, found=%v, err=%v; want an empty value", path, value, found, err)
				}
			}
			if !tc.hasKueueDependency {
				return
			}
			for _, dependency := range chart.Dependencies() {
				if dependency.Name() == "kueue" && dependency.Metadata.AppVersion == "v0.20.6" {
					return
				}
			}
			t.Errorf("No embedded Kueue chart with appVersion v0.20.6 in %s", tc.archive)
		})
	}
}
