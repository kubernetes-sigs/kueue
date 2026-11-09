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

package dra

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
)

// deviceClassCounterConfig holds counter configuration for a specific DeviceClass.
type deviceClassCounterConfig struct {
	quotaResource  corev1.ResourceName
	driver         DriverReference
	counterName    string
	deviceSelector resourcev1.DeviceSelector
}

// deviceClassCapacityConfig holds capacity configuration for a specific DeviceClass.
type deviceClassCapacityConfig struct {
	quotaResource  corev1.ResourceName
	driver         string
	resourceName   resourcev1.QualifiedName
	deviceSelector resourcev1.DeviceSelector
}

// ResourceMapper provides device class to logical resource name mapping
// based on Configuration API DRA settings. Initialized once at startup, immutable during runtime.
type ResourceMapper struct {
	deviceClassToResource map[corev1.ResourceName]corev1.ResourceName
	deviceClassCounters   map[corev1.ResourceName][]deviceClassCounterConfig
	deviceClassCapacity   map[corev1.ResourceName][]deviceClassCapacityConfig
	excludedDeviceClasses sets.Set[corev1.ResourceName]
}

// NewResourceMapper creates a new empty ResourceMapper instance.
func NewResourceMapper() *ResourceMapper {
	return &ResourceMapper{
		deviceClassToResource: make(map[corev1.ResourceName]corev1.ResourceName),
		deviceClassCounters:   make(map[corev1.ResourceName][]deviceClassCounterConfig),
		deviceClassCapacity:   make(map[corev1.ResourceName][]deviceClassCapacityConfig),
	}
}

// Lookup returns the logical resource name for a device class.
// For DeviceClasses with counter or capacity sources, the quota resource name is
// on each source config instead.
func (m *ResourceMapper) Lookup(deviceClass corev1.ResourceName) (corev1.ResourceName, bool) {
	if m == nil {
		return "", false
	}
	logicalResource, found := m.deviceClassToResource[deviceClass]
	return logicalResource, found
}

// isExcluded reports whether a DeviceClass is in resources.excludeDeviceClassNames
// and the KueueDRAExcludeDeviceClasses gate is on, so Kueue does not charge
// requests for it or check them against ResourceSlices.
func (m *ResourceMapper) isExcluded(deviceClass corev1.ResourceName) bool {
	return m != nil && features.Enabled(features.KueueDRAExcludeDeviceClasses) && m.excludedDeviceClasses.Has(deviceClass)
}

// SetExcludedDeviceClasses records the DeviceClasses from resources.excludeDeviceClassNames.
func (m *ResourceMapper) SetExcludedDeviceClasses(deviceClasses []corev1.ResourceName) {
	m.excludedDeviceClasses = sets.New(deviceClasses...)
}

// LogicalResourceNames returns the quota resource names this mapper can produce,
// including counter-backed names that are stored on the counter config rather
// than in deviceClassToResource.
func (m *ResourceMapper) LogicalResourceNames() sets.Set[corev1.ResourceName] {
	names := sets.New[corev1.ResourceName]()
	if m == nil {
		return names
	}
	for _, logical := range m.deviceClassToResource {
		names.Insert(logical)
	}
	for _, configs := range m.deviceClassCounters {
		for _, config := range configs {
			names.Insert(config.quotaResource)
		}
	}
	return names
}

// getCounterConfigs returns the counter configurations for a DeviceClass, or nil if
// the DeviceClass does not use counter-based quota.
func (m *ResourceMapper) getCounterConfigs(deviceClass corev1.ResourceName) []deviceClassCounterConfig {
	return m.deviceClassCounters[deviceClass]
}

// CounterBasedResourceNames returns the quota resources configured with a
// counter source.
func (m *ResourceMapper) CounterBasedResourceNames() []corev1.ResourceName {
	if m == nil {
		return nil
	}
	resourceNames := sets.New[corev1.ResourceName]()
	for _, configs := range m.deviceClassCounters {
		for _, config := range configs {
			resourceNames.Insert(config.quotaResource)
		}
	}
	result := resourceNames.UnsortedList()
	slices.Sort(result)
	return result
}

// CapacityBasedResourceNames returns the quota resources configured with a
// capacity source.
func (m *ResourceMapper) CapacityBasedResourceNames() []corev1.ResourceName {
	if m == nil {
		return nil
	}
	resourceNames := sets.New[corev1.ResourceName]()
	for _, configs := range m.deviceClassCapacity {
		for _, config := range configs {
			resourceNames.Insert(config.quotaResource)
		}
	}
	result := resourceNames.UnsortedList()
	slices.Sort(result)
	return result
}

// getCapacityConfigs returns the capacity configurations for a DeviceClass, or nil if
// the DeviceClass does not use capacity-based quota.
func (m *ResourceMapper) getCapacityConfigs(deviceClass corev1.ResourceName) []deviceClassCapacityConfig {
	return m.deviceClassCapacity[deviceClass]
}

// PopulateFromConfiguration populates the mapper from Configuration API device class mappings.
func (m *ResourceMapper) PopulateFromConfiguration(mappings []configapi.DeviceClassMapping) error {
	if mappings == nil {
		return nil
	}
	dcToResource := make(map[corev1.ResourceName]corev1.ResourceName)
	dcCounters := make(map[corev1.ResourceName][]deviceClassCounterConfig)
	dcCapacity := make(map[corev1.ResourceName][]deviceClassCapacityConfig)
	for _, mapping := range mappings {
		for _, deviceClassName := range mapping.DeviceClassNames {
			if _, exists := dcToResource[deviceClassName]; !exists {
				dcToResource[deviceClassName] = mapping.Name
			}
			for _, source := range mapping.Sources {
				if source.Counter != nil {
					dcCounters[deviceClassName] = append(dcCounters[deviceClassName], deviceClassCounterConfig{
						quotaResource:  mapping.Name,
						driver:         DriverReference(source.Counter.Driver),
						counterName:    source.Counter.Name,
						deviceSelector: source.Counter.DeviceSelector,
					})
				}
				if source.Capacity != nil {
					dcCapacity[deviceClassName] = append(dcCapacity[deviceClassName], deviceClassCapacityConfig{
						quotaResource:  mapping.Name,
						driver:         source.Capacity.Driver,
						resourceName:   source.Capacity.Name,
						deviceSelector: source.Capacity.DeviceSelector,
					})
				}
			}
		}
	}
	m.deviceClassToResource = dcToResource
	m.deviceClassCounters = dcCounters
	m.deviceClassCapacity = dcCapacity
	return nil
}
