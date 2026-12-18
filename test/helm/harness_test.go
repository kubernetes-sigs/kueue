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

// Package helm tests how configuration values and image tags carry across Helm
// upgrades of charts/kueue, the experimental Kueue Priority Booster chart and
// a wrapper chart that depends on charts/kueue. It runs Helm's install and
// upgrade actions with in-memory release storage and a fake Kubernetes client,
// so no cluster is needed.
package helm

import (
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	release "helm.sh/helm/v4/pkg/release/v1"
	releaseutil "helm.sh/helm/v4/pkg/release/v1/util"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const (
	releaseName = "kueue"
	namespace   = "kueue-system"
	absent      = "<absent>"
	null        = "<nil>"

	kueueConfigMap = releaseName + "-manager-config"
)

// Staged copies of the charts, set by TestMain.
var kueueDir, priorityBoosterDir string

// TestMain copies the charts to a temporary directory before the tests run.
// `make verify` packages the charts in parallel, which rewrites their
// values.yaml files and rebuilds their charts directories in place.
func TestMain(m *testing.M) {
	os.Exit(runWithStagedCharts(m))
}

func runWithStagedCharts(m *testing.M) int {
	dir, err := os.MkdirTemp("", "kueue-helm-test-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Creating the chart staging directory: %v\n", err)
		return 1
	}
	defer os.RemoveAll(dir)
	kueueDir = filepath.Join(dir, "kueue")
	priorityBoosterDir = filepath.Join(dir, "kueue-priority-booster")
	for src, dst := range map[string]string{
		filepath.Join("..", "..", "charts", "kueue"): kueueDir,
		filepath.Join("..", "..", "cmd", "experimental", "kueue-priority-booster", "charts", "kueue-priority-booster"): priorityBoosterDir,
	} {
		if err := copyChart(src, dst); err != nil {
			fmt.Fprintf(os.Stderr, "Staging %s: %v\n", src, err)
			return 1
		}
	}
	return m.Run()
}

// copyChart copies a chart directory without its charts directory and
// Chart.lock. The tests attach dependencies themselves. It also skips the
// temporary files that packaging creates and removes while it runs: the
// `.yq-inplace-*` files that `yq -i` writes next to values.yaml, and the
// `tmpcharts-*` directories that `helm dependency build` writes in the chart.
func copyChart(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		switch {
		case d.IsDir() && (rel == "charts" || strings.HasPrefix(rel, "tmpcharts-")):
			return filepath.SkipDir
		case rel == "Chart.lock", strings.HasPrefix(d.Name(), ".yq-inplace-"):
			return nil
		case d.IsDir():
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
}

// A chartBuilder returns a fresh chart for each step, because upgrades with
// reuse flags replace a chart's values in place.
type chartBuilder func(t *testing.T) *chart.Chart

func kueueChart(t *testing.T) *chart.Chart {
	t.Helper()
	c, err := loader.Load(kueueDir)
	if err != nil {
		t.Fatalf("Loading the Kueue chart: %v", err)
	}
	return c
}

// legacyYAMLChart stands in for a chart release before structured overrides,
// whose values shipped the manager configuration as a YAML string.
func legacyYAMLChart(t *testing.T) *chart.Chart {
	c := kueueChart(t)
	c.Values["managerConfig"] = map[string]any{"controllerManagerConfigYaml": `apiVersion: config.kueue.x-k8s.io/v1beta2
kind: Configuration
clientConnection:
  qps: 50
  burst: 100
`}
	return c
}

// newDefaultChart is the Kueue chart with a changed default burst.
func newDefaultChart(t *testing.T) *chart.Chart {
	c := kueueChart(t)
	for _, f := range c.Templates {
		if f.Name == "templates/manager/_config.tpl" {
			f.Data = []byte(strings.Replace(string(f.Data), "burst: 500", "burst: 501", 1))
		}
	}
	return c
}

// priorityBoosterChart attaches the Kueue chart from this repository as the
// Priority Booster's dependency, so the test needs no `helm dependency build`.
func priorityBoosterChart(t *testing.T) *chart.Chart {
	t.Helper()
	c, err := loader.Load(priorityBoosterDir)
	if err != nil {
		t.Fatalf("Loading the Priority Booster chart: %v", err)
	}
	c.SetDependencies(kueueChart(t))
	return c
}

// noSchemaChart stands in for a chart release without values.schema.json,
// which saved manager inputs without validating them.
func noSchemaChart(t *testing.T) *chart.Chart {
	c := kueueChart(t)
	c.Schema = nil
	return c
}

// wrapperChart is a chart with the Kueue chart from this repository as an
// optional dependency, like the charts that install Kueue with their own
// components.
func wrapperChart(t *testing.T) *chart.Chart {
	return newWrapperChart(t, kueueChart(t))
}

// legacyWrapperChart is the wrapper chart with a Kueue dependency from before
// structured overrides.
func legacyWrapperChart(t *testing.T) *chart.Chart {
	return newWrapperChart(t, legacyYAMLChart(t))
}

// wrapperDefaultChart is the wrapper chart with a structured override in its
// own values, as a wrapper chart would ship.
func wrapperDefaultChart(t *testing.T) *chart.Chart {
	c := wrapperChart(t)
	c.Values["kueue"].(map[string]any)["managerConfig"] = map[string]any{
		"structuredOverrides": map[string]any{"clientConnection": map[string]any{"qps": 600}},
	}
	return c
}

func newWrapperChart(t *testing.T, kueue *chart.Chart) *chart.Chart {
	t.Helper()
	c := &chart.Chart{
		Metadata: &chart.Metadata{
			APIVersion: chart.APIVersionV2,
			Name:       "wrapper",
			Version:    "0.1.0",
			Type:       "application",
			Dependencies: []*chart.Dependency{{
				Name:      kueue.Metadata.Name,
				Version:   kueue.Metadata.Version,
				Condition: "kueue.enabled",
			}},
		},
		Values: map[string]any{"kueue": map[string]any{"enabled": false}},
	}
	c.SetDependencies(kueue)
	return c
}

type helmCommand int

const (
	installCommand helmCommand = iota
	upgradeCommand
	reuseValuesCommand
	resetValuesCommand
	resetThenReuseValuesCommand
)

func (c helmCommand) String() string {
	return [...]string{
		"install",
		"upgrade",
		"upgrade --reuse-values",
		"upgrade --reset-values",
		"upgrade --reset-then-reuse-values",
	}[c]
}

type step struct {
	command helmCommand
	chart   chartBuilder
	values  string
}

func install(c chartBuilder, values string) step { return step{installCommand, c, values} }

// upgrade runs an upgrade without reuse or reset flags.
func upgrade(c chartBuilder, values string) step { return step{upgradeCommand, c, values} }

func reuseValues(c chartBuilder, values string) step { return step{reuseValuesCommand, c, values} }

func resetValues(c chartBuilder, values string) step { return step{resetValuesCommand, c, values} }

func resetThenReuseValues(c chartBuilder, values string) step {
	return step{resetThenReuseValuesCommand, c, values}
}

// upgradeCase runs its steps against one release and checks dotted paths in
// the rendered manager configurations, container images and values Helm saved
// for the last release. With noKueueConfig, the Kueue manager ConfigMap must
// not be rendered. With wantErr, the last step must fail with an error
// containing it. With notes or unexpectedNotes, the release notes must or must
// not contain that text.
type upgradeCase struct {
	steps                  []step
	config, saved          map[string]string
	images                 map[string]string
	webhookMatchConditions map[string][]string
	noKueueConfig          bool
	wantErr                string
	notes                  string
	unexpectedNotes        string
}

func runCases(t *testing.T, cases map[string]upgradeCase) {
	t.Helper()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runCase(t, tc)
		})
	}
}

func runCase(t *testing.T, tc upgradeCase) {
	t.Helper()
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(slog.DiscardHandler))
	cfg.Releases = storage.Init(driver.NewMemory())
	cfg.KubeClient = &kubefake.FailingKubeClient{Out: io.Discard}
	cfg.Capabilities = common.DefaultCapabilities

	var rel *release.Release
	for i, s := range tc.steps {
		var err error
		rel, err = run(t, cfg, s)
		if i == len(tc.steps)-1 && tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Running %v: got error %v, want one containing %q", s.command, err, tc.wantErr)
			}
			return
		}
		if err != nil {
			t.Fatalf("Running %v with values %q: %v", s.command, s.values, err)
		}
	}
	configMaps := managerConfigs(t, rel.Manifest)
	if _, rendered := configMaps[kueueConfigMap]; tc.noKueueConfig && rendered {
		t.Errorf("Kueue manager ConfigMap %s rendered, want none", kueueConfigMap)
	}
	check(t, "Kueue manager configuration", tc.config, configMaps[kueueConfigMap])
	check(t, "container images", tc.images, containerImages(t, rel.Manifest))
	checkWebhookMatchConditions(t, tc.webhookMatchConditions, rel.Manifest)
	check(t, "saved values", tc.saved, rel.Config)
	if tc.notes != "" || tc.unexpectedNotes != "" {
		if rel.Info == nil {
			t.Fatal("Release has no notes information")
		}
		if tc.notes != "" && !strings.Contains(rel.Info.Notes, tc.notes) {
			t.Errorf("Release notes %q do not contain %q", rel.Info.Notes, tc.notes)
		}
		if tc.unexpectedNotes != "" && strings.Contains(rel.Info.Notes, tc.unexpectedNotes) {
			t.Errorf("Release notes %q contain unexpected %q", rel.Info.Notes, tc.unexpectedNotes)
		}
	}
}

func run(t *testing.T, cfg *action.Configuration, s step) (*release.Release, error) {
	t.Helper()
	values, err := common.ReadValues([]byte(s.values))
	if err != nil {
		t.Fatalf("Parsing values %q: %v", s.values, err)
	}
	var r any
	if s.command == installCommand {
		i := action.NewInstall(cfg)
		i.ReleaseName = releaseName
		i.Namespace = namespace
		r, err = i.Run(s.chart(t), values)
	} else {
		u := action.NewUpgrade(cfg)
		u.Namespace = namespace
		u.ReuseValues = s.command == reuseValuesCommand
		u.ResetValues = s.command == resetValuesCommand
		u.ResetThenReuseValues = s.command == resetThenReuseValuesCommand
		r, err = u.Run(releaseName, s.chart(t), values)
	}
	if err != nil {
		return nil, err
	}
	rel, ok := r.(*release.Release)
	if !ok {
		t.Fatalf("Running %v returned %T, want *release.Release", s.command, r)
	}
	return rel, nil
}

// managerConfigs returns the parsed controller_manager_config.yaml of each
// rendered ConfigMap, keyed by ConfigMap name.
func managerConfigs(t *testing.T, manifest string) map[string]map[string]any {
	t.Helper()
	configs := map[string]map[string]any{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var cm struct {
			Kind     string
			Metadata struct{ Name string }
			Data     map[string]string
		}
		if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
			t.Fatalf("Parsing a rendered manifest: %v", err)
		}
		data, ok := cm.Data["controller_manager_config.yaml"]
		if cm.Kind != "ConfigMap" || !ok {
			continue
		}
		config := map[string]any{}
		if err := yaml.Unmarshal([]byte(data), &config); err != nil {
			t.Fatalf("Parsing %s: %v", cm.Metadata.Name, err)
		}
		configs[cm.Metadata.Name] = config
	}
	return configs
}

// containerImages returns container images keyed by Deployment and container name.
func containerImages(t *testing.T, manifest string) map[string]any {
	t.Helper()
	images := map[string]any{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var deployment struct {
			Kind     string
			Metadata struct{ Name string }
			Spec     struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name  string
							Image string
						}
					}
				}
			}
		}
		if err := yaml.Unmarshal([]byte(doc), &deployment); err != nil {
			t.Fatalf("Parsing a rendered manifest: %v", err)
		}
		if deployment.Kind != "Deployment" {
			continue
		}
		containers := map[string]any{}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			containers[container.Name] = container.Image
		}
		images[deployment.Metadata.Name] = containers
	}
	return images
}

func checkWebhookMatchConditions(t *testing.T, want map[string][]string, manifest string) {
	t.Helper()
	if want == nil {
		return
	}
	all := map[string][]string{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var whCfg struct {
			Kind     string
			Webhooks []struct {
				Name            string
				MatchConditions []struct {
					Name string
				} `json:"matchConditions"`
			}
		}
		if err := yaml.Unmarshal([]byte(doc), &whCfg); err != nil {
			t.Fatalf("Parsing a rendered manifest: %v", err)
		}
		if whCfg.Kind != "MutatingWebhookConfiguration" && whCfg.Kind != "ValidatingWebhookConfiguration" {
			continue
		}
		for _, wh := range whCfg.Webhooks {
			var names []string
			for _, mc := range wh.MatchConditions {
				names = append(names, mc.Name)
			}
			all[wh.Name] = names
		}
	}
	got := map[string][]string{}
	for name := range want {
		names, ok := all[name]
		if !ok {
			t.Fatalf("Webhook %q not rendered", name)
		}
		got[name] = names
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Unexpected webhook matchConditions (-want,+got):\n%s", diff)
	}
}

func check(t *testing.T, what string, want map[string]string, got map[string]any) {
	t.Helper()
	if want == nil {
		return
	}
	if got == nil {
		t.Fatalf("No %s rendered", what)
	}
	gotPaths := map[string]string{}
	for path := range want {
		gotPaths[path] = lookup(t, got, path)
	}
	if diff := cmp.Diff(want, gotPaths); diff != "" {
		t.Errorf("Unexpected %s (-want,+got):\n%s", what, diff)
	}
}

func lookup(t *testing.T, m map[string]any, path string) string {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(m, strings.Split(path, ".")...)
	if err != nil {
		t.Fatalf("Looking up %q: %v", path, err)
	}
	if !found {
		return absent
	}
	return fmt.Sprint(v)
}
