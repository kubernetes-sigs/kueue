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
	utilresource "sigs.k8s.io/kueue/pkg/util/resource"
	"sigs.k8s.io/kueue/pkg/workload"
)

// DetermineCapacityResourcesForWorkload walks all ResourceClaimTemplates referenced
// by each PodSet, looks up capacity-based quota configs for each DeviceClass,
// and returns the aggregated capacity charges per PodSet.
func DetermineCapacityResourcesForWorkload(
	ctx context.Context,
	cl client.Client,
	sliceCache *ResourceSliceCache,
	mapper *ResourceMapper,
	wl *kueue.Workload,
) (map[kueue.PodSetReference]corev1.ResourceList, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	log.V(5).Info("Processing capacity resources for workload")

	perPodSet := make(map[kueue.PodSetReference]corev1.ResourceList)
	classCache := make(map[string]*resourcev1.DeviceClass)

	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		aggregated, errs := determineCapacityForPodSet(ctx, cl, sliceCache, mapper, ps, wl.Namespace, classCache, i)
		if len(errs) > 0 {
			return nil, errs
		}
		if len(aggregated) > 0 {
			perPodSet[ps.Name] = aggregated
			log.V(4).Info("Capacity resources aggregated for podSet", "podSet", ps.Name, "resources", aggregated)
		}
	}

	return perPodSet, nil
}

// determineCapacityForPodSet handles iterating ResourceClaims and Requests
// for one PodSet and returns the aggregated capacity charges.
func determineCapacityForPodSet(
	ctx context.Context,
	cl client.Client,
	sliceCache *ResourceSliceCache,
	mapper *ResourceMapper,
	ps *kueue.PodSet,
	wlNamespace string,
	classCache map[string]*resourcev1.DeviceClass,
	psIdx int,
) (corev1.ResourceList, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	aggregated := corev1.ResourceList{}

	for j, prc := range ps.Template.Spec.ResourceClaims {
		if prc.ResourceClaimTemplateName == nil {
			continue
		}
		spec, err := getClaimSpec(ctx, cl, wlNamespace, prc)
		if err != nil {
			return nil, field.ErrorList{field.InternalError(
				field.NewPath("spec", "podSets").Index(psIdx).Child("template", "spec", "resourceClaims").Index(j),
				fmt.Errorf("failed to get claim spec for ResourceClaimTemplate %s: %w", *prc.ResourceClaimTemplateName, err),
			)}
		}
		if spec == nil {
			log.V(1).Info("Unexpected nil spec after ResourceClaimTemplateName check", "claimIndex", j)
			continue
		}

		for reqIdx, req := range spec.Devices.Requests {
			if req.Exactly == nil || isAdminAccessRequest(req.Exactly) {
				continue
			}
			deviceClass := corev1.ResourceName(req.Exactly.DeviceClassName)
			deviceClassRef := klog.KRef("", req.Exactly.DeviceClassName)
			capacityConfigs := mapper.getCapacityConfigs(deviceClass)
			if len(capacityConfigs) == 0 {
				log.V(5).Info("No capacity configs for DeviceClass, skipping", "deviceClass", deviceClassRef)
				continue
			}

			claimPath := field.NewPath("spec", "podSets").Index(psIdx).Child("template", "spec", "resourceClaims").Index(j)
			reqPath := claimPath.Child("devices", "requests").Index(reqIdx)

			classSelectors, requestSelectors, errs := prepareDeviceSelectors(ctx, cl, req.Exactly.DeviceClassName, req.Exactly.Selectors, classCache, claimPath, reqIdx)
			if len(errs) > 0 {
				return nil, errs
			}

			log.V(5).Info("Processing capacity charge", "podSet", ps.Name, "deviceClass", deviceClassRef, "count", req.Exactly.Count)

			charges, errs := processCapacityCharge(ctx, sliceCache, capacityConfigs, req.Exactly, classSelectors, requestSelectors, reqPath)
			if len(errs) > 0 {
				return nil, errs
			}
			for resName, qty := range charges {
				existing := aggregated[resName]
				existing.Add(qty)
				aggregated[resName] = existing
			}
			log.V(5).Info("Capacity charge computed", "podSet", ps.Name, "deviceClass", deviceClassRef, "charges", charges)
		}
	}

	return aggregated, nil
}

// processCapacityCharge takes the largest charge for each quota resource across usable drivers.
func processCapacityCharge(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	capacityConfigs []deviceClassCapacityConfig,
	exactly *resourcev1.ExactDeviceRequest,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	reqPath *field.Path,
) (corev1.ResourceList, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	count := exactly.Count
	var matches []driverMatch
	var matched int64

	drivers, sourcesByDriver := capacitySourcesByDriver(capacityConfigs)
	for _, driver := range drivers {
		m, errs := matchDriverDevices(ctx, sliceCache, sourcesByDriver[driver], count, classSelectors, requestSelectors, reqPath)
		if len(errs) > 0 {
			return nil, errs
		}
		if len(m.candidates) > 0 {
			matches = append(matches, m)
			matched += int64(len(m.candidates))
		}
	}

	// Check the device count before any RequestPolicy, so that a shortage stays retryable.
	if matched == 0 || matched < count {
		return nil, field.ErrorList{field.InternalError(
			reqPath,
			fmt.Errorf("insufficient matching devices for capacity request: %d device(s) match but %d requested",
				matched, count),
		)}
	}

	result := corev1.ResourceList{}
	var usable int64
	var driverErrs field.ErrorList
	var refusedByAll sets.Set[resourcev1.QualifiedName]
	for i, m := range matches {
		charge := driverCapacityCharge(log, m, exactly, reqPath)
		if charge.accepted == 0 {
			driverErrs = append(driverErrs, charge.errs...)
			if i == 0 {
				refusedByAll = charge.refused
			} else {
				refusedByAll = refusedByAll.Intersection(charge.refused)
			}
			continue
		}
		if len(charge.errs) > 0 {
			return nil, charge.errs
		}
		usable += charge.accepted
		result = utilresource.MergeResourceListKeepMax(result, charge.resources)
	}
	if usable == 0 && (len(refusedByAll) > 0 || workload.HasInternalError(driverErrs)) {
		return nil, driverErrs
	}
	if usable < count {
		return nil, field.ErrorList{field.InternalError(
			reqPath,
			fmt.Errorf("insufficient matching devices for capacity request: %d device(s) accept the request but %d requested",
				usable, count),
		)}
	}
	return result, nil
}

func capacitySourcesByDriver(capacityConfigs []deviceClassCapacityConfig) ([]string, map[string][]deviceClassCapacityConfig) {
	var drivers []string
	sourcesByDriver := make(map[string][]deviceClassCapacityConfig)
	for _, capCfg := range capacityConfigs {
		if _, ok := sourcesByDriver[capCfg.driver]; !ok {
			drivers = append(drivers, capCfg.driver)
		}
		sourcesByDriver[capCfg.driver] = append(sourcesByDriver[capCfg.driver], capCfg)
	}
	return drivers, sourcesByDriver
}

type capacitySourceMatch struct {
	config  deviceClassCapacityConfig
	devices []matchedDevice
}

type driverMatch struct {
	sources    []capacitySourceMatch
	candidates sets.Set[deviceID]
}

func matchDriverDevices(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	sources []deviceClassCapacityConfig,
	count int64,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	reqPath *field.Path,
) (driverMatch, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	m := driverMatch{sources: make([]capacitySourceMatch, 0, len(sources)), candidates: sets.New[deviceID]()}
	for _, cfg := range sources {
		matched, errs := matchDevicesForSource(ctx, sliceCache, DriverReference(cfg.driver), cfg.deviceSelector, classSelectors, requestSelectors, reqPath)
		if len(errs) > 0 {
			return driverMatch{}, errs
		}
		log.V(5).Info("Matched devices for capacity charge", "driver", cfg.driver, "matched", len(matched), "requested", count, "resource", cfg.quotaResource, "dimension", cfg.resourceName)
		m.sources = append(m.sources, capacitySourceMatch{config: cfg, devices: matched})
		for _, dev := range matched {
			m.candidates.Insert(dev.id)
		}
	}
	return m, nil
}

type capacitySourceCharge struct {
	config          deviceClassCapacityConfig
	explicitRequest *resource.Quantity
	rounded         map[deviceID]resource.Quantity
}

type driverCharge struct {
	resources corev1.ResourceList
	accepted  int64
	refused   sets.Set[resourcev1.QualifiedName]
	errs      field.ErrorList
}

// servesCapacityRequests reports whether the device publishes every requested
// capacity and its RequestPolicy accepts the amount.
func servesCapacityRequests(dev *resourcev1.Device, exactly *resourcev1.ExactDeviceRequest) bool {
	if exactly.Capacity == nil {
		return true
	}
	for name, q := range exactly.Capacity.Requests {
		dim, ok := dev.Capacity[name]
		if !ok {
			return false
		}
		if _, err := chargeForDevice(dim, &q); err != nil {
			return false
		}
	}
	return true
}

func driverCapacityCharge(log logr.Logger, m driverMatch, exactly *resourcev1.ExactDeviceRequest, reqPath *field.Path) driverCharge {
	usable := sets.New[deviceID]()
	for _, source := range m.sources {
		for _, dev := range source.devices {
			if servesCapacityRequests(dev.Device, exactly) {
				usable.Insert(dev.id)
			}
		}
	}
	result := driverCharge{refused: sets.New[resourcev1.QualifiedName]()}
	charges := make([]capacitySourceCharge, 0, len(m.sources))
	var missing field.ErrorList
	for _, source := range m.sources {
		name := source.config.resourceName
		var explicit *resource.Quantity
		if exactly.Capacity != nil {
			if q, ok := exactly.Capacity.Requests[name]; ok {
				explicit = &q
			}
		}
		charge, err := computeCapacityCharge(log, source, explicit, reqPath)
		if err != nil {
			if explicit == nil {
				missing = append(missing, err)
			} else {
				result.errs = append(result.errs, err)
				if err.Type == field.ErrorTypeInvalid {
					result.refused.Insert(name)
				}
			}
			continue
		}
		charges = append(charges, charge)
	}
	if len(usable) == 0 {
		return result
	}
	// A requested source that failed selects none of the usable devices and charges nothing.
	result.accepted = int64(len(usable))
	result.errs = missing
	if len(missing) > 0 {
		return result
	}
	result.resources = corev1.ResourceList{}
	for _, charge := range charges {
		if q := charge.maxCharge(log, usable, exactly.Count); q != nil {
			name := charge.config.quotaResource
			total := result.resources[name]
			total.Add(*q)
			result.resources[name] = total
		}
	}
	return result
}

func computeCapacityCharge(log logr.Logger, source capacitySourceMatch, explicitRequest *resource.Quantity, reqPath *field.Path) (capacitySourceCharge, *field.Error) {
	cfg := source.config
	charge := capacitySourceCharge{
		config:          cfg,
		explicitRequest: explicitRequest,
		rounded:         make(map[deviceID]resource.Quantity, len(source.devices)),
	}
	if len(source.devices) == 0 {
		return charge, field.InternalError(reqPath, fmt.Errorf("insufficient matching devices for capacity source %q of driver %q: no devices match", cfg.resourceName, cfg.driver))
	}
	hasDimension := false
	for _, dev := range source.devices {
		dim, ok := dev.Capacity[cfg.resourceName]
		if !ok {
			log.V(5).Info("Device has no capacity dimension, skipping", "device", dev.Name, "dimension", cfg.resourceName)
			continue
		}
		hasDimension = true
		q, err := chargeForDevice(dim, explicitRequest)
		if err != nil {
			log.V(5).Info("Device policy cannot satisfy request, skipping", "device", dev.Name, "dimension", cfg.resourceName, "error", err)
			continue
		}
		charge.rounded[dev.id] = q
	}
	if !hasDimension {
		return charge, field.InternalError(reqPath, fmt.Errorf("matched devices have no capacity dimension %q for driver %q", cfg.resourceName, cfg.driver))
	}
	if len(charge.rounded) == 0 {
		return charge, field.Invalid(reqPath, nil, fmt.Sprintf("capacity request cannot be satisfied by any matched device's RequestPolicy for dimension %q", cfg.resourceName))
	}
	return charge, nil
}

func (c capacitySourceCharge) maxCharge(log logr.Logger, usable sets.Set[deviceID], count int64) *resource.Quantity {
	var maxRounded resource.Quantity
	found := false
	for id, q := range c.rounded {
		if usable.Has(id) && (!found || q.Cmp(maxRounded) > 0) {
			maxRounded = q
			found = true
		}
	}
	if !found {
		return nil
	}
	cfg := c.config
	if c.explicitRequest != nil && !maxRounded.Equal(*c.explicitRequest) {
		if logV := log.V(4); logV.Enabled() {
			logV.Info("Capacity request rounded up to the device RequestPolicy",
				"resource", cfg.quotaResource, "dimension", cfg.resourceName,
				"requested", c.explicitRequest.String(), "chargedPerDevice", maxRounded.String())
		}
	}
	return resource.NewQuantity(safeChargeValue(log, maxRounded, cfg.driver, string(cfg.resourceName), count), maxRounded.Format)
}

// chargeForDevice determines the base charge for a single device and rounds
// it against the device's own RequestPolicy.
func chargeForDevice(capDim resourcev1.DeviceCapacity, explicitRequest *resource.Quantity) (resource.Quantity, error) {
	var base resource.Quantity
	switch {
	case explicitRequest != nil:
		base = explicitRequest.DeepCopy()
	case capDim.RequestPolicy != nil && capDim.RequestPolicy.Default != nil:
		base = capDim.RequestPolicy.Default.DeepCopy()
	default:
		base = capDim.Value.DeepCopy()
	}
	return roundToPolicy(base, capDim.RequestPolicy)
}

// roundToPolicy rounds a base charge according to a CapacityRequestPolicy.
// If the policy is nil, the value is returned as-is.
// ValidValues is checked first; if not set, ValidRange is used.
func roundToPolicy(base resource.Quantity, policy *resourcev1.CapacityRequestPolicy) (resource.Quantity, error) {
	if policy == nil {
		return base, nil
	}
	if len(policy.ValidValues) > 0 {
		return roundToValidValues(base, policy.ValidValues)
	}
	if policy.ValidRange != nil {
		return roundToValidRange(base, policy.ValidRange)
	}
	return base, nil
}

// roundToValidValues rounds a base charge up to the smallest valid value
// that is >= the base. Returns an error if the base exceeds all valid values.
// ValidValues is assumed to be sorted in ascending order per the API spec.
func roundToValidValues(base resource.Quantity, validValues []resource.Quantity) (resource.Quantity, error) {
	for _, v := range validValues {
		if v.Cmp(base) >= 0 {
			return v.DeepCopy(), nil
		}
	}
	return resource.Quantity{}, fmt.Errorf("request %s exceeds all valid values", base.String())
}

// roundToValidRange clamps a base charge to the range [Min, Max] and aligns
// to Min + n*Step if Step is set. Returns an error if the (possibly rounded)
// value exceeds Max.
func roundToValidRange(base resource.Quantity, vr *resourcev1.CapacityRequestPolicyRange) (resource.Quantity, error) {
	val := utilmath.SafeValue(base)

	// Clamp to Min.
	if vr.Min != nil {
		val = max(val, utilmath.SafeValue(*vr.Min))
	}

	// Align to Min + n*Step. Skip alignment when Min is nil since the
	// formula Min + n*Step is undefined without a base.
	if vr.Step != nil && vr.Min != nil {
		stepVal := utilmath.SafeValue(*vr.Step)
		if stepVal > 0 {
			minVal := utilmath.SafeValue(*vr.Min)
			offset := utilmath.SaturatingSub(val, minVal)
			if offset%stepVal != 0 {
				val = utilmath.SaturatingAdd(minVal, utilmath.SaturatingMul(utilmath.SaturatingAdd(offset/stepVal, 1), stepVal))
			}
		}
	}

	// Check Max.
	if vr.Max != nil {
		maxVal := utilmath.SafeValue(*vr.Max)
		if val > maxVal {
			return resource.Quantity{}, fmt.Errorf("rounded value %d exceeds max %d", val, maxVal)
		}
	}

	return *resource.NewQuantity(val, base.Format), nil
}
