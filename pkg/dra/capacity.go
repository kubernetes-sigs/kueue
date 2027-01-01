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
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utilmath "sigs.k8s.io/kueue/pkg/util/math"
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

		claimPath := field.NewPath("spec", "podSets").Index(psIdx).Child("template", "spec", "resourceClaims").Index(j)
		for reqIdx, req := range spec.Devices.Requests {
			reqPath := claimPath.Child("devices", "requests").Index(reqIdx)
			var (
				charges corev1.ResourceList
				errs    field.ErrorList
			)
			switch {
			case req.FirstAvailable != nil:
				if !features.Enabled(features.KueueDRAIntegrationPrioritizedListCapacity) {
					continue
				}
				charges, errs = capacityChargeForFirstAvailable(ctx, cl, sliceCache, mapper, req.FirstAvailable, classCache, claimPath, reqIdx)
			case req.Exactly != nil && !isAdminAccessRequest(req.Exactly):
				capacityConfigs := mapper.getCapacityConfigs(corev1.ResourceName(req.Exactly.DeviceClassName))
				if len(capacityConfigs) == 0 {
					log.V(5).Info("No capacity configs for DeviceClass, skipping", "deviceClass", klog.KRef("", req.Exactly.DeviceClassName))
					continue
				}
				classSelectors, requestSelectors, prepErrs := prepareDeviceSelectors(ctx, cl, req.Exactly.DeviceClassName, req.Exactly.Selectors,
					classCache, claimPath, reqIdx, reqPath.Child("exactly", "selectors"))
				if len(prepErrs) > 0 {
					return nil, prepErrs
				}
				log.V(5).Info("Processing capacity charge", "podSet", ps.Name, "deviceClass", klog.KRef("", req.Exactly.DeviceClassName), "count", req.Exactly.Count)
				charges, errs = processCapacityCharge(ctx, sliceCache, capacityConfigs, req.Exactly.Count, req.Exactly.Capacity, classSelectors, requestSelectors, reqPath)
			default:
				continue
			}
			if len(errs) > 0 {
				return nil, errs
			}
			for resName, qty := range charges {
				existing := aggregated[resName]
				existing.Add(qty)
				aggregated[resName] = existing
			}
			log.V(5).Info("Capacity charge computed", "podSet", ps.Name, "request", req.Name, "charges", charges)
		}
	}

	return aggregated, nil
}

// capacityChargeForFirstAvailable returns the capacity charge of a firstAvailable
// request whose alternatives all have capacity-backed mappings. Alternatives that
// devices cannot serve are skipped; the rest must be charged the same capacity.
func capacityChargeForFirstAvailable(
	ctx context.Context,
	cl client.Client,
	sliceCache *ResourceSliceCache,
	mapper *ResourceMapper,
	alternatives []resourcev1.DeviceSubRequest,
	classCache map[string]*resourcev1.DeviceClass,
	claimPath *field.Path,
	reqIdx int,
) (corev1.ResourceList, field.ErrorList) {
	reqPath := claimPath.Child("devices", "requests").Index(reqIdx)
	var shared corev1.ResourceList
	sharedIdx := -1
	for k := range alternatives {
		sub := &alternatives[k]
		capacityConfigs := mapper.getCapacityConfigs(corev1.ResourceName(sub.DeviceClassName))
		if len(capacityConfigs) == 0 {
			return nil, nil
		}
		altPath := reqPath.Child("firstAvailable").Index(k)
		classSelectors, requestSelectors, errs := prepareDeviceSelectors(ctx, cl, sub.DeviceClassName, sub.Selectors, classCache, claimPath, reqIdx, altPath.Child("selectors"))
		if len(errs) > 0 {
			return nil, errs
		}
		charge, servable, errs := servableCapacityCharge(ctx, sliceCache, capacityConfigs, sub, classSelectors, requestSelectors, altPath)
		switch {
		case len(errs) > 0:
			return nil, errs
		case !servable:
			continue
		case sharedIdx < 0:
			shared, sharedIdx = charge, k
		case !equality.Semantic.DeepEqual(charge, shared):
			return nil, field.ErrorList{field.Invalid(altPath, nil,
				fmt.Sprintf("every alternative must be charged the same capacity as alternative %d", sharedIdx))}
		}
	}
	if sharedIdx < 0 {
		return nil, field.ErrorList{field.InternalError(reqPath.Child("firstAvailable"),
			errors.New("no alternative can be served by the devices in ResourceSlices"))}
	}
	return shared, nil
}

// servableCapacityCharge returns the capacity charge of one alternative, or false when
// no node can reach as many devices that serve it as its count. An alternative is refused
// when a device that serves it is not covered by a capacity source of its mapping.
func servableCapacityCharge(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	capacityConfigs []deviceClassCapacityConfig,
	sub *resourcev1.DeviceSubRequest,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	altPath *field.Path,
) (corev1.ResourceList, bool, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	allocatable, errs := allocatableDevices(ctx, sliceCache, sub.Capacity, classSelectors, requestSelectors, altPath)
	if len(errs) > 0 {
		return nil, false, errs
	}
	if onOneNode := maxDevicesOnOneNode(allocatable); onOneNode < sub.Count {
		log.V(5).Info("Alternative cannot be allocated, skipping", "alternative", sub.Name, "allocatableOnOneNode", onOneNode, "requested", sub.Count)
		return nil, false, nil
	}

	sourcedDrivers := sets.New[string]()
	for _, capCfg := range capacityConfigs {
		sourcedDrivers.Insert(capCfg.driver)
	}
	for _, d := range allocatable {
		if !sourcedDrivers.Has(d.driver) {
			return nil, false, field.ErrorList{field.Invalid(altPath, nil,
				fmt.Sprintf("device %q of driver %q can serve this alternative, but no capacity source of its mapping covers that driver", d.device.Name, d.driver))}
		}
	}

	result := corev1.ResourceList{}
	for _, capCfg := range capacityConfigs {
		sourceSelectors, errs := compileCELSelectors([]resourcev1.DeviceSelector{capCfg.deviceSelector}, altPath, "deviceSelector CEL compilation failed")
		if len(errs) > 0 {
			return nil, false, errs
		}
		var (
			devices, covered int64
			maxConsumed      resource.Quantity
		)
		for _, d := range allocatable {
			if d.driver != capCfg.driver {
				continue
			}
			devices++
			celDev := dracel.Device{Driver: d.driver, AllowMultipleAllocations: d.device.AllowMultipleAllocations, Attributes: d.device.Attributes, Capacity: d.device.Capacity}
			match, err := evaluateSelectorsOnDevice(ctx, sourceSelectors, celDev)
			if err != nil {
				return nil, false, field.ErrorList{field.InternalError(altPath, fmt.Errorf("CEL evaluation error in deviceSelector for device %s: %w", d.device.Name, err))}
			}
			consumed, ok := d.consumed[capCfg.resourceName]
			if !match || !ok {
				continue
			}
			if covered == 0 || consumed.Cmp(maxConsumed) > 0 {
				maxConsumed = consumed
			}
			covered++
		}
		if covered < devices || covered < sub.Count {
			return nil, false, field.ErrorList{field.Invalid(altPath, nil,
				fmt.Sprintf("the capacity source %q covers %d of the %d devices this alternative can be allocated, and it asks for %d", capCfg.resourceName, covered, devices, sub.Count))}
		}
		charge := resource.NewQuantity(safeChargeValue(log, maxConsumed, capCfg.driver, string(capCfg.resourceName), sub.Count), maxConsumed.Format)
		existing := result[capCfg.quotaResource]
		existing.Add(*charge)
		result[capCfg.quotaResource] = existing
	}
	return result, true, nil
}

// allocatableDevice is a device that can serve an alternative, with what the alternative
// consumes of each of its capacities.
type allocatableDevice struct {
	driver   string
	node     string
	device   *resourcev1.Device
	consumed map[resourcev1.QualifiedName]resource.Quantity
}

// allocatableDevices returns the devices of every driver that the alternative's selectors
// match and that can serve its capacity request.
func allocatableDevices(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	capacity *resourcev1.CapacityRequirements,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	altPath *field.Path,
) ([]allocatableDevice, field.ErrorList) {
	sliceList, err := sliceCache.ListAll(ctx)
	if err != nil {
		return nil, field.ErrorList{field.InternalError(altPath, fmt.Errorf("failed to list ResourceSlices: %w", err))}
	}
	var allocatable []allocatableDevice
	for _, slice := range eligibleSlices(ctx, sliceList) {
		matched, errs := matchDevicesWithSelectors(ctx, []*resourcev1.ResourceSlice{slice}, nil, classSelectors, requestSelectors, altPath)
		if len(errs) > 0 {
			return nil, errs
		}
		for i := range matched {
			dev := &matched[i]
			consumed, err := consumedIfFits(dev, capacity)
			if err != nil {
				return nil, field.ErrorList{field.Invalid(altPath, nil, err.Error())}
			}
			if consumed != nil {
				allocatable = append(allocatable, allocatableDevice{driver: slice.Spec.Driver, node: deviceNode(slice, dev), device: dev, consumed: consumed})
			}
		}
	}
	return allocatable, nil
}

// deviceNode returns the node a device is local to, or "" when it can be reached from
// more than one node.
func deviceNode(slice *resourcev1.ResourceSlice, dev *resourcev1.Device) string {
	if slice.Spec.NodeName != nil {
		return *slice.Spec.NodeName
	}
	if ptr.Deref(slice.Spec.PerDeviceNodeSelection, false) && dev.NodeName != nil {
		return *dev.NodeName
	}
	return ""
}

// maxDevicesOnOneNode returns the most devices one node can reach, counting a device that
// is not local to a node as reachable from every node.
func maxDevicesOnOneNode(devices []allocatableDevice) int64 {
	perNode := make(map[string]int64)
	var shared, local int64
	for _, d := range devices {
		if d.node == "" {
			shared++
			continue
		}
		perNode[d.node]++
		local = max(local, perNode[d.node])
	}
	return shared + local
}

// consumedIfFits returns what a capacity request consumes of each capacity of an
// unallocated device, or nil when the device cannot serve it, as the kube-scheduler
// allocator decides it. It returns an error when the allocator would abort on the request,
// or when the answer depends on the Kubernetes DRAFractionalCapacityRange feature gate.
func consumedIfFits(dev *resourcev1.Device, capacity *resourcev1.CapacityRequirements) (map[resourcev1.QualifiedName]resource.Quantity, error) {
	if capacity != nil {
		for name := range capacity.Requests {
			if _, ok := dev.Capacity[name]; !ok {
				return nil, nil
			}
		}
	}
	fractional, err := consumedInMode(dev, capacity, true)
	if err != nil {
		return nil, err
	}
	whole, err := consumedInMode(dev, capacity, false)
	if err != nil {
		return nil, err
	}
	if fractional == nil && whole == nil {
		return nil, nil
	}
	if fractional == nil || whole == nil || !equality.Semantic.DeepEqual(fractional, whole) {
		return nil, fmt.Errorf("the RequestPolicy of device %q rounds the request differently with and without the DRAFractionalCapacityRange feature gate", dev.Name)
	}
	return fractional, nil
}

// consumedInMode returns what a capacity request consumes of each capacity of a device
// with fractional ranges enabled or disabled, or nil when a RequestPolicy refuses it or
// it does not fit in the published value.
func consumedInMode(dev *resourcev1.Device, capacity *resourcev1.CapacityRequirements, fractional bool) (map[resourcev1.QualifiedName]resource.Quantity, error) {
	consumed := make(map[resourcev1.QualifiedName]resource.Quantity, len(dev.Capacity))
	for name, capDim := range dev.Capacity {
		q, err := consumedCapacity(capDim, explicitCapacityRequest(capacity, name), fractional)
		if err != nil {
			return nil, fmt.Errorf("capacity %q of device %q: %w", name, dev.Name, err)
		}
		consumed[name] = q
	}
	for name, capDim := range dev.Capacity {
		if q := consumed[name]; violatesPolicy(q, capDim.RequestPolicy, fractional) || q.Cmp(capDim.Value) > 0 {
			return nil, nil
		}
	}
	return consumed, nil
}

// consumedCapacity returns what a request consumes of a device capacity, rounded as the
// kube-scheduler allocator rounds it with fractional ranges enabled or disabled.
func consumedCapacity(capDim resourcev1.DeviceCapacity, request *resource.Quantity, fractional bool) (resource.Quantity, error) {
	policy := capDim.RequestPolicy
	switch {
	case request == nil && policy != nil && policy.Default != nil:
		return policy.Default.DeepCopy(), nil
	case request == nil:
		return capDim.Value.DeepCopy(), nil
	case policy == nil:
		return request.DeepCopy(), nil
	case policy.ValidRange != nil && policy.ValidRange.Min != nil:
		return roundUpRange(*request, policy.ValidRange, fractional)
	case len(policy.ValidValues) > 0:
		for _, v := range policy.ValidValues {
			if request.Cmp(v) <= 0 {
				return v.DeepCopy(), nil
			}
		}
	}
	return request.DeepCopy(), nil
}

var errCapacityRequestNotRepresentable = errors.New("the request rounded to the RequestPolicy cannot be represented")

// roundUpRange rounds a request up to Min + n*Step, in milli units when useMilliRange
// allows it and in whole units otherwise.
func roundUpRange(request resource.Quantity, vr *resourcev1.CapacityRequestPolicyRange, fractional bool) (resource.Quantity, error) {
	if request.Cmp(*vr.Min) < 0 {
		return vr.Min.DeepCopy(), nil
	}
	if vr.Step == nil {
		return request.DeepCopy(), nil
	}
	var req, step, minimum int64
	milli := useMilliRange(vr, fractional)
	if milli {
		var ok bool
		if req, ok = exactMilliValue(request); !ok {
			return resource.Quantity{}, errCapacityRequestNotRepresentable
		}
		step, minimum = vr.Step.MilliValue(), vr.Min.MilliValue()
	} else {
		if request.CmpInt64(math.MaxInt64) > 0 {
			return resource.Quantity{}, errCapacityRequestNotRepresentable
		}
		req, step, minimum = request.Value(), vr.Step.Value(), vr.Min.Value()
	}
	if step <= 0 {
		return resource.Quantity{}, errCapacityRequestNotRepresentable
	}
	n := (req - minimum) / step
	if (req-minimum)%step != 0 {
		n++
	}
	if minimum < 0 || n > (math.MaxInt64-minimum)/step {
		return resource.Quantity{}, errCapacityRequestNotRepresentable
	}
	val := minimum + step*n
	if milli && val%1000 != 0 {
		return *resource.NewMilliQuantity(val, vr.Step.Format), nil
	}
	if milli {
		val /= 1000
	}
	return *resource.NewQuantity(val, vr.Step.Format), nil
}

// violatesPolicy reports whether a consumed value is refused by the RequestPolicy.
func violatesPolicy(consumed resource.Quantity, policy *resourcev1.CapacityRequestPolicy, fractional bool) bool {
	switch {
	case policy == nil:
		return false
	case policy.Default != nil && consumed.Equal(*policy.Default):
		return false
	case policy.ValidRange != nil:
		vr := policy.ValidRange
		if vr.Max != nil && consumed.Cmp(*vr.Max) > 0 {
			return true
		}
		if vr.Step == nil || vr.Min == nil {
			return false
		}
		var val, step, minimum int64
		if useMilliRange(vr, fractional) {
			var ok bool
			if val, ok = exactMilliValue(consumed); !ok {
				return true
			}
			step, minimum = vr.Step.MilliValue(), vr.Min.MilliValue()
		} else {
			val, step, minimum = consumed.Value(), vr.Step.Value(), vr.Min.Value()
		}
		return step <= 0 || (val-minimum)%step != 0
	case len(policy.ValidValues) > 0:
		return !slices.ContainsFunc(policy.ValidValues, consumed.Equal)
	}
	return false
}

// useMilliRange reports whether the allocator rounds a range in milli units: fractional
// ranges are enabled, and Min, Max and Step are exact milli values with Step at least 1m.
func useMilliRange(vr *resourcev1.CapacityRequestPolicyRange, fractional bool) bool {
	if !fractional {
		return false
	}
	for _, q := range []*resource.Quantity{vr.Min, vr.Max, vr.Step} {
		if q == nil {
			continue
		}
		if _, ok := exactMilliValue(*q); !ok {
			return false
		}
	}
	return vr.Step == nil || vr.Step.MilliValue() >= 1
}

func exactMilliValue(q resource.Quantity) (int64, bool) {
	milli := q.MilliValue()
	return milli, q.Equal(*resource.NewMilliQuantity(milli, q.Format))
}

func explicitCapacityRequest(capacity *resourcev1.CapacityRequirements, dimension resourcev1.QualifiedName) *resource.Quantity {
	if capacity == nil {
		return nil
	}
	if reqVal, ok := capacity.Requests[dimension]; ok {
		return &reqVal
	}
	return nil
}

// processCapacityCharge iterates capacity configs, matches devices, and computes
// charges for a single device request.
func processCapacityCharge(
	ctx context.Context,
	sliceCache *ResourceSliceCache,
	capacityConfigs []deviceClassCapacityConfig,
	count int64,
	capacity *resourcev1.CapacityRequirements,
	classSelectors []dracel.CompilationResult,
	requestSelectors []dracel.CompilationResult,
	reqPath *field.Path,
) (corev1.ResourceList, field.ErrorList) {
	log := ctrl.LoggerFrom(ctx)
	result := corev1.ResourceList{}

	for _, capCfg := range capacityConfigs {
		matched, errs := matchDevicesForSource(ctx, sliceCache, DriverReference(capCfg.driver), capCfg.deviceSelector, classSelectors, requestSelectors, reqPath)
		if len(errs) > 0 {
			return nil, errs
		}
		log.V(5).Info("Matched devices for capacity charge", "matched", len(matched), "requested", count, "resource", capCfg.quotaResource, "dimension", capCfg.resourceName)

		if int64(len(matched)) < count {
			return nil, field.ErrorList{field.InternalError(
				reqPath,
				fmt.Errorf("insufficient matching devices for capacity driver: %d device(s) match but %d requested",
					len(matched), count),
			)}
		}

		explicitRequest := explicitCapacityRequest(capacity, capCfg.resourceName)
		charges, errs := computeCapacityCharge(log, &capCfg, matched, count, explicitRequest, reqPath)
		if len(errs) > 0 {
			return nil, errs
		}
		if charges != nil {
			existing := result[capCfg.quotaResource]
			existing.Add(*charges)
			result[capCfg.quotaResource] = existing
		}
	}

	return result, nil
}

// computeCapacityCharge computes the quota charge for a single capacity config.
// For each matched device with the capacity dimension, it determines the base
// charge (explicit request, device Default, or full capacity), rounds it against
// the device's own RequestPolicy, and takes the maximum across all devices.
func computeCapacityCharge(
	log logr.Logger,
	capCfg *deviceClassCapacityConfig,
	matched []resourcev1.Device,
	count int64,
	explicitRequest *resource.Quantity,
	reqPath *field.Path,
) (*resource.Quantity, field.ErrorList) {
	var maxRounded resource.Quantity
	hasDimension := false
	hasValidCharge := false

	for i := range matched {
		dev := &matched[i]
		capDim, ok := dev.Capacity[capCfg.resourceName]
		if !ok {
			log.V(5).Info("Device has no capacity dimension, skipping",
				"device", dev.Name, "dimension", capCfg.resourceName)
			continue
		}
		hasDimension = true

		rounded, err := chargeForDevice(capDim, explicitRequest)
		if err != nil {
			log.V(5).Info("Device policy cannot satisfy request, skipping",
				"device", dev.Name, "dimension", capCfg.resourceName, "error", err)
			continue
		}

		if !hasValidCharge || rounded.Cmp(maxRounded) > 0 {
			maxRounded = rounded
		}
		hasValidCharge = true
	}

	if !hasDimension {
		return nil, field.ErrorList{field.InternalError(
			reqPath,
			fmt.Errorf("matched devices have no capacity dimension %q", capCfg.resourceName),
		)}
	}
	if !hasValidCharge {
		return nil, field.ErrorList{field.Invalid(
			reqPath, nil,
			fmt.Sprintf("capacity request cannot be satisfied by any matched device's RequestPolicy for dimension %q", capCfg.resourceName),
		)}
	}

	chargeValue := safeChargeValue(log, maxRounded, capCfg.driver, string(capCfg.resourceName), count)
	result := resource.NewQuantity(chargeValue, maxRounded.Format)
	if explicitRequest != nil && !maxRounded.Equal(*explicitRequest) {
		if logV := log.V(4); logV.Enabled() {
			logV.Info("Capacity request rounded up to the device RequestPolicy",
				"resource", capCfg.quotaResource, "dimension", capCfg.resourceName,
				"requested", explicitRequest.String(), "chargedPerDevice", maxRounded.String())
		}
	}
	return result, nil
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
