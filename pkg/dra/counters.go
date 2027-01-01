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
	"context"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utilmath "sigs.k8s.io/kueue/pkg/util/math"
)

func GetCounterResourcesForWorkload(
	ctx context.Context,
	cl client.Client,
	sliceCache *ResourceSliceCache,
	mapper *ResourceMapper,
	wl *kueue.Workload,
) (map[kueue.PodSetReference]corev1.ResourceList, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	log.V(5).Info("Processing counter resources for workload")

	perPodSet := make(map[kueue.PodSetReference]corev1.ResourceList)
	var allErrs field.ErrorList
	classCache := make(map[string]*resourcev1.DeviceClass)

	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		aggregated := corev1.ResourceList{}

		for j, prc := range ps.Template.Spec.ResourceClaims {
			if prc.ResourceClaimTemplateName == nil {
				continue
			}
			spec, err := getClaimSpec(ctx, cl, wl.Namespace, prc)
			if err != nil {
				allErrs = append(allErrs, field.InternalError(
					field.NewPath("spec", "podSets").Index(i).Child("template", "spec", "resourceClaims").Index(j),
					fmt.Errorf("failed to get claim spec for ResourceClaimTemplate %s: %w", *prc.ResourceClaimTemplateName, err),
				))
				return nil, allErrs
			}
			if spec == nil {
				continue
			}

			for reqIdx, req := range spec.Devices.Requests {
				if req.Exactly == nil || isAdminAccessRequest(req.Exactly) {
					continue
				}
				deviceClass := corev1.ResourceName(req.Exactly.DeviceClassName)
				counterConfigs := mapper.getCounterConfigs(deviceClass)
				if len(counterConfigs) == 0 {
					continue
				}

				claimPath := field.NewPath("spec", "podSets").Index(i).Child("template", "spec", "resourceClaims").Index(j)
				reqPath := claimPath.Child("devices", "requests").Index(reqIdx)

				classSelectors, requestSelectors, errs := prepareDeviceSelectors(ctx, cl, req.Exactly.DeviceClassName, req.Exactly.Selectors, classCache, claimPath, reqIdx)
				if len(errs) > 0 {
					allErrs = append(allErrs, errs...)
					return nil, allErrs
				}

				deviceClassRef := klog.KRef("", req.Exactly.DeviceClassName)
				for _, sources := range groupCounterSources(counterConfigs) {
					cc := sources[0]
					log.V(5).Info("Processing counter charge", "podSet", ps.Name, "deviceClass", deviceClassRef, "resource", cc.quotaResource, "count", req.Exactly.Count)

					charges, errs := processCounterCharge(ctx, sliceCache, sources, classSelectors, requestSelectors, req.Exactly.Count, reqPath)
					if len(errs) > 0 {
						allErrs = append(allErrs, errs...)
						return nil, allErrs
					}
					for resName, qty := range charges {
						existing := aggregated[resName]
						existing.Add(qty)
						aggregated[resName] = existing
					}
					log.V(5).Info("Counter charge computed", "podSet", ps.Name, "deviceClass", deviceClassRef, "charges", charges)
				}
			}
		}

		if len(aggregated) > 0 {
			perPodSet[ps.Name] = aggregated
			log.V(4).Info("Counter resources aggregated for podSet", "podSet", ps.Name, "resources", aggregated)
		}
	}

	return perPodSet, nil
}

func prepareDeviceSelectors(
	ctx context.Context,
	cl client.Client,
	deviceClassName string,
	selectors []resourcev1.DeviceSelector,
	classCache map[string]*resourcev1.DeviceClass,
	claimPath *field.Path,
	reqIdx int,
) ([]dracel.CompilationResult, []dracel.CompilationResult, field.ErrorList) {
	classSelectors, classErr := resolveAndCompileDeviceClass(ctx, cl, deviceClassName, classCache, claimPath, reqIdx)
	if classErr != nil {
		return nil, nil, field.ErrorList{classErr}
	}

	reqPath := claimPath.Child("devices", "requests").Index(reqIdx)
	requestSelectors, compErrs := compileCELSelectors(selectors, reqPath.Child("exactly", "selectors"), "CEL compilation failed")
	if len(compErrs) > 0 {
		return nil, nil, compErrs
	}

	return classSelectors, requestSelectors, nil
}

type counterDeviceID struct {
	driver DriverReference
	pool   string
	name   string
}

type matchedCounterDevice struct {
	pool   string
	device resourcev1.Device
}

// matchDevicesForSource compiles a source config's deviceSelector, lists
// ResourceSlices for its driver, and returns matching devices.
func matchDevicesForSource(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	driver DriverReference,
	deviceSelector resourcev1.DeviceSelector,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	reqPath *field.Path,
) ([]resourcev1.Device, field.ErrorList) {
	matched, errs := matchCounterDevicesForSource(ctx, sliceCache, driver, deviceSelector, classSelectors, requestSelectors, reqPath)
	if len(errs) > 0 {
		return nil, errs
	}
	devices := make([]resourcev1.Device, len(matched))
	for i := range matched {
		devices[i] = matched[i].device
	}
	return devices, nil
}

func matchCounterDevicesForSource(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	driver DriverReference,
	deviceSelector resourcev1.DeviceSelector,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	reqPath *field.Path,
) ([]matchedCounterDevice, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)

	selectorSelectors, compErrs := compileCELSelectors(
		[]resourcev1.DeviceSelector{deviceSelector},
		reqPath, "deviceSelector CEL compilation failed",
	)
	if len(compErrs) > 0 {
		return nil, compErrs
	}

	sliceList, err := sliceCache.ListByDriver(ctx, driver)
	if err != nil {
		return nil, field.ErrorList{field.InternalError(reqPath, fmt.Errorf("failed to list ResourceSlices: %w", err))}
	}
	slices := eligibleSlices(ctx, sliceList)
	log.V(5).Info("Listed ResourceSlices for device matching", "driver", driver, "slices", len(sliceList), "eligibleSlices", len(slices))

	return matchDevicesWithSelectors(ctx, slices, selectorSelectors, classSelectors, requestSelectors, reqPath)
}

// safeChargeValue converts a driver-published resource.Quantity to a safe int64
// charge value. Negative values are clamped to 0 with a log message. If count > 1
// the value is multiplied using saturating arithmetic.
func safeChargeValue(log logr.Logger, value resource.Quantity, driver, dimension string, count int64) int64 {
	intVal := utilmath.SafeValue(value)
	if value.Sign() < 0 {
		log.V(1).Info("Unexpected negative device value from driver, clamping to 0",
			"driver", driver, "dimension", dimension, "value", value.String())
		intVal = 0
	}
	if count > 1 {
		intVal = utilmath.SaturatingMul(intVal, count)
	}
	return intVal
}

// Sources for the same quota resource belong to one logical mapping. Within a
// mapping, sources for the same driver sum additively, while different drivers
// are alternatives and Kueue charges the highest per-driver total.
func groupCounterSources(configs []deviceClassCounterConfig) [][]deviceClassCounterConfig {
	var groups [][]deviceClassCounterConfig
	for _, cfg := range configs {
		i := slices.IndexFunc(groups, func(group []deviceClassCounterConfig) bool {
			return group[0].quotaResource == cfg.quotaResource
		})
		if i < 0 {
			groups = append(groups, []deviceClassCounterConfig{cfg})
		} else {
			groups[i] = append(groups[i], cfg)
		}
	}
	return groups
}

func processCounterCharge(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	sources []deviceClassCounterConfig,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	count int64,
	reqPath *field.Path,
) (corev1.ResourceList, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)

	seenDevices := sets.New[counterDeviceID]()
	driverTotals := make(map[DriverReference]int64)
	driverFormats := make(map[DriverReference]resource.Format)
	var missingCounterErr *field.Error

	for _, source := range sources {
		devices, errs := matchCounterDevicesForSource(ctx, sliceCache, source.driver, source.deviceSelector, classSelectors, requestSelectors, reqPath)
		if len(errs) > 0 {
			return nil, errs
		}
		if len(devices) == 0 {
			continue
		}
		var sourceMax resource.Quantity
		sourceHasValue := false
		for i := range devices {
			d := &devices[i]
			seenDevices.Insert(counterDeviceID{driver: source.driver, pool: d.pool, name: d.device.Name})
			val, ok := maxCounterValue(&d.device, source.counterName)
			if !ok {
				if missingCounterErr == nil {
					missingCounterErr = field.InternalError(
						reqPath,
						fmt.Errorf("matched devices have no consumesCounters entry for counter %q", source.counterName),
					)
				}
				continue
			}
			if !sourceHasValue || val.Cmp(sourceMax) > 0 {
				sourceMax = val
				sourceHasValue = true
			}
		}
		if sourceHasValue {
			sourceCharge := safeChargeValue(log, sourceMax, string(source.driver), source.counterName, count)
			driverTotals[source.driver] = utilmath.SaturatingAdd(driverTotals[source.driver], sourceCharge)
			if _, exists := driverFormats[source.driver]; !exists {
				driverFormats[source.driver] = sourceMax.Format
			}
		}
	}
	log.V(5).Info("Matched devices for counter charge", "matched", seenDevices.Len(), "requested", count)

	if int64(seenDevices.Len()) < count {
		// Cluster-state shortage: retryable until matching ResourceSlices appear.
		return nil, field.ErrorList{field.InternalError(
			reqPath,
			fmt.Errorf("insufficient matching devices for counter driver: %d device(s) match but %d requested",
				seenDevices.Len(), count),
		)}
	}

	// No consumesCounters yet on a matched device: retryable until ResourceSlices are updated.
	if missingCounterErr != nil {
		return nil, field.ErrorList{missingCounterErr}
	}

	if len(driverTotals) > 0 {
		var maxCharge int64
		var maxFormat resource.Format
		hasDriver := false
		for _, source := range sources {
			charge, ok := driverTotals[source.driver]
			if !ok {
				continue
			}
			if !hasDriver || charge > maxCharge {
				maxCharge = charge
				maxFormat = driverFormats[source.driver]
				hasDriver = true
			}
		}
		return corev1.ResourceList{
			sources[0].quotaResource: *resource.NewQuantity(maxCharge, maxFormat),
		}, nil
	}

	return nil, field.ErrorList{field.InternalError(
		reqPath,
		fmt.Errorf("matched devices have no consumesCounters entry for quota resource %q", sources[0].quotaResource),
	)}
}

func matchDevicesWithSelectors(
	ctx context.Context,
	slices []*resourcev1.ResourceSlice,
	selectorSelectors []dracel.CompilationResult,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	reqPath *field.Path,
) ([]matchedCounterDevice, field.ErrorList) {
	var allMatched []matchedCounterDevice
	for _, slice := range slices {
		for i := range slice.Spec.Devices {
			dev := &slice.Spec.Devices[i]
			celDev := dracel.Device{
				Driver:                   slice.Spec.Driver,
				AllowMultipleAllocations: dev.AllowMultipleAllocations,
				Attributes:               dev.Attributes,
				Capacity:                 dev.Capacity,
			}
			if selectorMatch, err := evaluateSelectorsOnDevice(ctx, selectorSelectors, celDev); !selectorMatch {
				if err != nil {
					return nil, field.ErrorList{field.InternalError(reqPath, fmt.Errorf("CEL evaluation error in deviceSelector for device %s: %w", dev.Name, err))}
				}
				continue
			}
			if classMatch, err := evaluateSelectorsOnDevice(ctx, classSelectors, celDev); !classMatch {
				if err != nil {
					return nil, field.ErrorList{field.InternalError(reqPath, fmt.Errorf("CEL evaluation error in DeviceClass selector for device %s: %w", dev.Name, err))}
				}
				continue
			}
			if requestMatch, err := evaluateSelectorsOnDevice(ctx, requestSelectors, celDev); requestMatch {
				allMatched = append(allMatched, matchedCounterDevice{pool: slice.Spec.Pool.Name, device: *dev})
			} else if err != nil {
				return nil, field.ErrorList{field.InternalError(reqPath, fmt.Errorf("CEL evaluation error in request selector for device %s: %w", dev.Name, err))}
			}
		}
	}

	return allMatched, nil
}

func maxCounterValue(dev *resourcev1.Device, counterName string) (resource.Quantity, bool) {
	var maxValue resource.Quantity
	found := false
	for _, consumption := range dev.ConsumesCounters {
		if v, ok := consumption.Counters[counterName]; ok {
			if !found || v.Value.Cmp(maxValue) > 0 {
				maxValue = v.Value.DeepCopy()
				found = true
			}
		}
	}
	return maxValue, found
}
