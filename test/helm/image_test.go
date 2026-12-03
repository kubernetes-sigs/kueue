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
	"testing"

	chart "helm.sh/helm/v4/pkg/chart/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func packagedKueueChart(appVersion, imageTag string) chartBuilder {
	return releaseChart(kueueChart, appVersion, imageTag,
		[]string{"controllerManager", "manager", "image", "tag"},
		[]string{"kueueViz", "backend", "image", "tag"},
		[]string{"kueueViz", "frontend", "image", "tag"},
	)
}

func packagedPopulatorChart(appVersion, imageTag string) chartBuilder {
	return releaseChart(populatorChart, appVersion, imageTag,
		[]string{"kueuePopulator", "image", "tag"},
	)
}

func packagedPriorityBoosterChart(appVersion, imageTag string) chartBuilder {
	return releaseChart(priorityBoosterChart, appVersion, imageTag,
		[]string{"kueuePriorityBooster", "image", "tag"},
	)
}

func releaseChart(base chartBuilder, appVersion, imageTag string, tagPaths ...[]string) chartBuilder {
	return func(t *testing.T) *chart.Chart {
		t.Helper()
		c := base(t)
		c.Metadata.AppVersion = appVersion
		for _, path := range tagPaths {
			if err := unstructured.SetNestedField(c.Values, imageTag, path...); err != nil {
				t.Fatalf("Setting image tag at %v: %v", path, err)
			}
		}
		return c
	}
}

func TestImageTagsAcrossUpgrades(t *testing.T) {
	cases := map[string]upgradeCase{
		"Kueue default tags follow the new appVersion with --reuse-values": {
			steps: []step{
				install(packagedKueueChart("v0.20.5", ""), `enableKueueViz: true`),
				reuseValues(packagedKueueChart("v0.20.6", ""), ""),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:v0.20.6",
				"kueue-kueueviz-backend.backend":   "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-backend:v0.20.6",
				"kueue-kueueviz-frontend.frontend": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-frontend:v0.20.6",
			},
		},
		"Populator default tag follows the new appVersion with --reuse-values": {
			steps: []step{
				install(packagedPopulatorChart("v0.20.5", ""), ""),
				reuseValues(packagedPopulatorChart("v0.20.6", ""), ""),
			},
			images: map[string]string{
				"kueue-kueue-populator.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue-populator:v0.20.6",
			},
		},
		"Priority Booster default tag follows the new appVersion with --reuse-values": {
			steps: []step{
				install(packagedPriorityBoosterChart("v0.20.5", ""), ""),
				reuseValues(packagedPriorityBoosterChart("v0.20.6", ""), ""),
			},
			images: map[string]string{
				"kueue-kueue-priority-booster.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue-priority-booster:v0.20.6",
			},
		},
		"Kueue preserves explicit image tags": {
			steps: []step{
				install(packagedKueueChart("v0.20.6", ""), `enableKueueViz: true
controllerManager: {manager: {image: {tag: custom-manager}}}
kueueViz:
  backend: {image: {tag: custom-backend}}
  frontend: {image: {tag: custom-frontend}}
`),
				reuseValues(packagedKueueChart("v0.20.7", ""), ""),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:custom-manager",
				"kueue-kueueviz-backend.backend":   "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-backend:custom-backend",
				"kueue-kueueviz-frontend.frontend": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-frontend:custom-frontend",
			},
		},
		"Priority Booster preserves an explicit image tag": {
			steps: []step{
				install(packagedPriorityBoosterChart("v0.20.6", ""), `kueuePriorityBooster: {image: {tag: custom}}`),
				reuseValues(packagedPriorityBoosterChart("v0.20.7", ""), ""),
			},
			images: map[string]string{
				"kueue-kueue-priority-booster.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue-priority-booster:custom",
			},
		},
		"Populator preserves a zero image tag": {
			steps: []step{
				install(packagedPopulatorChart("v0.20.6", ""), `kueuePopulator: {image: {tag: 0}}`),
			},
			images: map[string]string{
				"kueue-kueue-populator.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue-populator:0",
			},
		},
		"Priority Booster preserves a zero image tag": {
			steps: []step{
				install(packagedPriorityBoosterChart("v0.20.6", ""), `kueuePriorityBooster: {image: {tag: 0}}`),
			},
			images: map[string]string{
				"kueue-kueue-priority-booster.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue-priority-booster:0",
			},
		},
		"Kueue preserves zero image tags": {
			steps: []step{
				install(packagedKueueChart("v0.20.6", ""), `enableKueueViz: true
controllerManager: {manager: {image: {tag: 0}}}
kueueViz:
  backend: {image: {tag: 0}}
  frontend: {image: {tag: 0}}
`),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:0",
				"kueue-kueueviz-backend.backend":   "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-backend:0",
				"kueue-kueueviz-frontend.frontend": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-frontend:0",
			},
		},
		"An upgrade with the main image tag does not print a warning": {
			steps: []step{
				install(packagedKueueChart("v0.20.5", "main"), ""),
				reuseValues(packagedKueueChart("v0.20.6", ""), ""),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:main",
			},
			unexpectedNotes: "WARNING: The controller manager image tag",
		},
		"An upgrade with a tag matching the new appVersion does not print a warning": {
			steps: []step{
				install(packagedKueueChart("v0.20.5", "v0.20.5"), ""),
				reuseValues(packagedKueueChart("v0.20.6", ""), `controllerManager: {manager: {image: {tag: v0.20.6}}}`),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:v0.20.6",
			},
			unexpectedNotes: "WARNING: The controller manager image tag",
		},
		"A fresh install with a mismatched image tag does not print a warning": {
			steps: []step{
				install(packagedKueueChart("v0.20.6", "v0.20.5"), ""),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:v0.20.5",
			},
			unexpectedNotes: "WARNING: The controller manager image tag",
		},
		"An upgrade from a pre-fix release keeps the old tag and prints a warning": {
			steps: []step{
				install(packagedKueueChart("v0.20.5", "v0.20.5"), `enableKueueViz: true`),
				reuseValues(packagedKueueChart("v0.20.6", ""), ""),
			},
			images: map[string]string{
				"kueue-controller-manager.manager": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:v0.20.5",
				"kueue-kueueviz-backend.backend":   "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-backend:v0.20.5",
				"kueue-kueueviz-frontend.frontend": "us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueueviz-frontend:v0.20.5",
			},
			notes: "WARNING: The controller manager image tag v0.20.5 does not match this chart's version v0.20.6.",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runCase(t, tc)
		})
	}
}
