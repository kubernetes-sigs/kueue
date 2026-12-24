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

package testing

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	utilResource "sigs.k8s.io/kueue/pkg/util/resource"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
)

// PriorityClassWrapper wraps a PriorityClass.
type PriorityClassWrapper struct {
	schedulingv1.PriorityClass
}

// MakePriorityClass creates a wrapper for a PriorityClass.
func MakePriorityClass(name string) *PriorityClassWrapper {
	return &PriorityClassWrapper{schedulingv1.PriorityClass{
		Name: name},
	}
}

// PriorityValue update value of PriorityClass。
func (p *PriorityClassWrapper) PriorityValue(v int32) *PriorityClassWrapper {
	p.Value = v
	return p
}

// Obj returns the inner PriorityClass.
func (p *PriorityClassWrapper) Obj() *schedulingv1.PriorityClass {
	return &p.PriorityClass
}

// PodGroupWrapper wraps a PodGroup.
type PodGroupWrapper struct {
	schedulingv1beta1.PodGroup
}

// MakePodGroup creates a wrapper for a PodGroup.
func MakePodGroup(name, namespace string) *PodGroupWrapper {
	return &PodGroupWrapper{schedulingv1beta1.PodGroup{
		Name:      name,
		Namespace: namespace,
	}}
}

// GangMinCount sets a gang scheduling policy with the given minimum member count.
func (p *PodGroupWrapper) GangMinCount(count int32) *PodGroupWrapper {
	p.Spec.SchedulingPolicy.Gang = &schedulingv1beta1.GangSchedulingPolicy{MinCount: count}
	return p
}

// ParentCompositePodGroupName sets the parent CompositePodGroup.
func (p *PodGroupWrapper) ParentCompositePodGroupName(name string) *PodGroupWrapper {
	p.Spec.ParentCompositePodGroupName = &name
	return p
}

// Obj returns the inner PodGroup.
func (p *PodGroupWrapper) Obj() *schedulingv1beta1.PodGroup {
	return &p.PodGroup
}

// CompositePodGroupWrapper wraps a CompositePodGroup.
type CompositePodGroupWrapper struct {
	schedulingv1alpha3.CompositePodGroup
}

// MakeCompositePodGroup creates a wrapper for a CompositePodGroup.
func MakeCompositePodGroup(name, namespace string) *CompositePodGroupWrapper {
	return &CompositePodGroupWrapper{schedulingv1alpha3.CompositePodGroup{
		Name:      name,
		Namespace: namespace,
	}}
}

// GangMinGroupCount sets a gang scheduling policy with the given minimum child-group count.
func (c *CompositePodGroupWrapper) GangMinGroupCount(count int32) *CompositePodGroupWrapper {
	c.Spec.SchedulingPolicy.Gang = &schedulingv1alpha3.CompositeGangSchedulingPolicy{MinGroupCount: count}
	return c
}

// Obj returns the inner CompositePodGroup.
func (c *CompositePodGroupWrapper) Obj() *schedulingv1alpha3.CompositePodGroup {
	return &c.CompositePodGroup
}

// RuntimeClassWrapper wraps a RuntimeClass.
type RuntimeClassWrapper struct{ nodev1.RuntimeClass }

// MakeRuntimeClass creates a wrapper for a Runtime.
func MakeRuntimeClass(name, handler string) *RuntimeClassWrapper {
	return &RuntimeClassWrapper{nodev1.RuntimeClass{
		Name:    name,
		Handler: handler,
	}}
}

// PodOverhead adds an Overhead to the RuntimeClass.
func (rc *RuntimeClassWrapper) PodOverhead(resources corev1.ResourceList) *RuntimeClassWrapper {
	rc.Overhead = &nodev1.Overhead{
		PodFixed: resources,
	}
	return rc
}

// Scheduling adds the Scheduling constraints to the RuntimeClass.
func (rc *RuntimeClassWrapper) Scheduling(nodeSelector map[string]string, tolerations ...corev1.Toleration) *RuntimeClassWrapper {
	rc.RuntimeClass.Scheduling = &nodev1.Scheduling{
		NodeSelector: nodeSelector,
		Tolerations:  tolerations,
	}
	return rc
}

// Obj returns the inner flavor.
func (rc *RuntimeClassWrapper) Obj() *nodev1.RuntimeClass {
	return &rc.RuntimeClass
}

type LimitRangeWrapper struct{ corev1.LimitRange }

func MakeLimitRange(name, namespace string) *LimitRangeWrapper {
	return &LimitRangeWrapper{
		Name:      name,
		Namespace: namespace,
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type:                 corev1.LimitTypeContainer,
					Max:                  corev1.ResourceList{},
					Min:                  corev1.ResourceList{},
					Default:              corev1.ResourceList{},
					DefaultRequest:       corev1.ResourceList{},
					MaxLimitRequestRatio: corev1.ResourceList{},
				},
			},
		},
	}
}

func (lr *LimitRangeWrapper) WithType(t corev1.LimitType) *LimitRangeWrapper {
	lr.Spec.Limits[0].Type = t
	return lr
}

// LimitTypes replaces the LimitRange's items with one bare item per given type,
// or clears them when called with no arguments.
func (lr *LimitRangeWrapper) LimitTypes(types ...corev1.LimitType) *LimitRangeWrapper {
	items := make([]corev1.LimitRangeItem, len(types))
	for i, t := range types {
		items[i] = corev1.LimitRangeItem{Type: t}
	}
	lr.Spec.Limits = items
	return lr
}

func (lr *LimitRangeWrapper) WithValue(member string, t corev1.ResourceName, q string) *LimitRangeWrapper {
	target := lr.Spec.Limits[0].Max
	switch member {
	case "Min":
		target = lr.Spec.Limits[0].Min
	case "DefaultRequest":
		target = lr.Spec.Limits[0].DefaultRequest
	case "Default":
		target = lr.Spec.Limits[0].Default
	case "Max":
	case "MaxLimitRequestRatio":
		target = lr.Spec.Limits[0].MaxLimitRequestRatio
	// nothing
	default:
		panic("Unexpected member " + member)
	}
	target[t] = resource.MustParse(q)
	return lr
}

func (lr *LimitRangeWrapper) Obj() *corev1.LimitRange {
	return &lr.LimitRange
}

// ContainerWrapper wraps a corev1.Container.
type ContainerWrapper struct{ corev1.Container }

// MakeContainer wraps a ContainerWrapper with an empty ResourceList.
func MakeContainer() *ContainerWrapper {
	return &ContainerWrapper{
		corev1.Container{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{},
			},
		},
	}
}

// Obj returns the inner corev1.Container.
func (c *ContainerWrapper) Obj() *corev1.Container {
	return &c.Container
}

// Clone returns a deep copy of the ContainerWrapper.
func (c *ContainerWrapper) Clone() *ContainerWrapper {
	return &ContainerWrapper{Container: *c.DeepCopy()}
}

// Name sets the name of the container.
func (c *ContainerWrapper) Name(name string) *ContainerWrapper {
	c.Container.Name = name
	return c
}

// Image sets the image of the container.
func (c *ContainerWrapper) Image(image string) *ContainerWrapper {
	c.Container.Image = image
	return c
}

func (c *ContainerWrapper) ImagePullPolicy(policy corev1.PullPolicy) *ContainerWrapper {
	c.Container.ImagePullPolicy = policy
	return c
}

// WithResourceReq appends a resource request to the container.
func (c *ContainerWrapper) WithResourceReq(resourceName corev1.ResourceName, quantity string) *ContainerWrapper {
	requests := utilResource.MergeResourceListKeepFirst(c.Resources.Requests, corev1.ResourceList{
		resourceName: resource.MustParse(quantity),
	})
	c.Resources.Requests = requests

	return c
}

// WithResourceLimit appends a resource limit to the container.
func (c *ContainerWrapper) WithResourceLimit(resourceName corev1.ResourceName, quantity string) *ContainerWrapper {
	limits := utilResource.MergeResourceListKeepFirst(c.Resources.Limits, corev1.ResourceList{
		resourceName: resource.MustParse(quantity),
	})
	c.Resources.Limits = limits

	return c
}

// Port appends a container port, exposed on the host when host is non-zero.
func (c *ContainerWrapper) Port(container, host int32, protocol corev1.Protocol) *ContainerWrapper {
	c.Ports = append(c.Ports, corev1.ContainerPort{
		ContainerPort: container,
		HostPort:      host,
		Protocol:      protocol,
	})
	return c
}

// WithEnvVar appends a env variable to the container.
func (c *ContainerWrapper) WithEnvVar(envVar corev1.EnvVar) *ContainerWrapper {
	c.Env = append(c.Env, envVar)
	return c
}

// AsSidecar makes the container a sidecar when used as an Init Container.
func (c *ContainerWrapper) AsSidecar() *ContainerWrapper {
	c.RestartPolicy = new(corev1.ContainerRestartPolicyAlways)

	return c
}

func (c *ContainerWrapper) VolumeMount(name, mountPath string) *ContainerWrapper {
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
		Name:      name,
		MountPath: mountPath,
	})
	return c
}

func (c *ContainerWrapper) Command(cmd ...string) *ContainerWrapper {
	c.Container.Command = cmd
	return c
}

// Args sets the arguments of the container.
func (c *ContainerWrapper) Args(args ...string) *ContainerWrapper {
	c.Container.Args = args
	return c
}

type PodTemplateWrapper struct {
	corev1.PodTemplate
}

func MakePodTemplate(name, namespace string) *PodTemplateWrapper {
	return &PodTemplateWrapper{
		corev1.PodTemplate{
			Name:      name,
			Namespace: namespace,
		},
	}
}

func (p *PodTemplateWrapper) Obj() *corev1.PodTemplate {
	return &p.PodTemplate
}

func (p *PodTemplateWrapper) Clone() *PodTemplateWrapper {
	return &PodTemplateWrapper{PodTemplate: *p.DeepCopy()}
}

func (p *PodTemplateWrapper) Label(k, v string) *PodTemplateWrapper {
	if p.Labels == nil {
		p.Labels = make(map[string]string)
	}
	p.Labels[k] = v
	return p
}

func (p *PodTemplateWrapper) Containers(containers ...corev1.Container) *PodTemplateWrapper {
	p.Template.Spec.Containers = containers
	return p
}

func (p *PodTemplateWrapper) NodeSelector(k, v string) *PodTemplateWrapper {
	if p.Template.Spec.NodeSelector == nil {
		p.Template.Spec.NodeSelector = make(map[string]string)
	}
	p.Template.Spec.NodeSelector[k] = v
	return p
}

func (p *PodTemplateWrapper) Toleration(toleration corev1.Toleration) *PodTemplateWrapper {
	p.Template.Spec.Tolerations = append(p.Template.Spec.Tolerations, toleration)
	return p
}

func (p *PodTemplateWrapper) ResourceClaimTemplate(claimName, templateName string) *PodTemplateWrapper {
	p.Template.Spec.ResourceClaims = append(p.Template.Spec.ResourceClaims, corev1.PodResourceClaim{
		Name:                      claimName,
		ResourceClaimTemplateName: new(templateName),
	})
	if len(p.Template.Spec.Containers) > 0 {
		p.Template.Spec.Containers[0].Resources.Claims = append(
			p.Template.Spec.Containers[0].Resources.Claims,
			corev1.ResourceClaim{Name: claimName},
		)
	}
	return p
}

func (p *PodTemplateWrapper) PriorityClass(pc string) *PodTemplateWrapper {
	p.Template.Spec.PriorityClassName = pc
	return p
}

func (p *PodTemplateWrapper) RequiredDuringSchedulingIgnoredDuringExecution(nodeSelectorTerms []corev1.NodeSelectorTerm) *PodTemplateWrapper {
	if p.Template.Spec.Affinity == nil {
		p.Template.Spec.Affinity = &corev1.Affinity{}
	}
	if p.Template.Spec.Affinity.NodeAffinity == nil {
		p.Template.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	if p.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		p.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{}
	}
	p.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = append(
		p.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		nodeSelectorTerms...,
	)
	return p
}

func (p *PodTemplateWrapper) PreferredDuringSchedulingIgnoredDuringExecution(preferredSchedulingTerms []corev1.PreferredSchedulingTerm) *PodTemplateWrapper {
	if p.Template.Spec.Affinity == nil {
		p.Template.Spec.Affinity = &corev1.Affinity{}
	}
	if p.Template.Spec.Affinity.NodeAffinity == nil {
		p.Template.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	p.Template.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
		p.Template.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
		preferredSchedulingTerms...,
	)
	return p
}

func (p *PodTemplateWrapper) RequiredNodeSelectorRequirement(key string, op corev1.NodeSelectorOperator, values ...string) *PodTemplateWrapper {
	return p.RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
		{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{
					Key:      key,
					Operator: op,
					Values:   values,
				},
			},
		},
	})
}

func (p *PodTemplateWrapper) PreferredNodeSelectorRequirement(weight int32, key string, op corev1.NodeSelectorOperator, values ...string) *PodTemplateWrapper {
	return p.PreferredDuringSchedulingIgnoredDuringExecution([]corev1.PreferredSchedulingTerm{
		{
			Weight: weight,
			Preference: corev1.NodeSelectorTerm{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{
						Key:      key,
						Operator: op,
						Values:   values,
					},
				},
			},
		},
	})
}

func (p *PodTemplateWrapper) ControllerReference(gvk schema.GroupVersionKind, name, uid string) *PodTemplateWrapper {
	AppendOwnerReference(&p.PodTemplate, gvk, name, uid, new(true), new(true))
	return p
}

type NamespaceWrapper struct {
	corev1.Namespace
}

func MakeNamespaceWrapper(name string) *NamespaceWrapper {
	return &NamespaceWrapper{
		corev1.Namespace{
			Name: name,
		},
	}
}

func (w *NamespaceWrapper) Clone() *NamespaceWrapper {
	return &NamespaceWrapper{Namespace: *w.DeepCopy()}
}

func (w *NamespaceWrapper) Obj() *corev1.Namespace {
	return &w.Namespace
}

func (w *NamespaceWrapper) GenerateName(generateName string) *NamespaceWrapper {
	w.Namespace.GenerateName = generateName
	return w
}

func (w *NamespaceWrapper) Label(k, v string) *NamespaceWrapper {
	if w.Labels == nil {
		w.Labels = make(map[string]string)
	}
	w.Labels[k] = v
	return w
}

func AppendOwnerReference(obj client.Object, gvk schema.GroupVersionKind, name, uid string, controller, blockDeletion *bool) {
	obj.SetOwnerReferences(append(obj.GetOwnerReferences(), metav1.OwnerReference{
		APIVersion:         gvk.GroupVersion().String(),
		Kind:               gvk.Kind,
		Name:               name,
		UID:                types.UID(uid),
		Controller:         controller,
		BlockOwnerDeletion: blockDeletion,
	}))
}

type EventRecordWrapper struct {
	EventRecord
}

func MakeEventRecord(namespace, name, reason, eventType string) *EventRecordWrapper {
	return &EventRecordWrapper{
		Key:       types.NamespacedName{Namespace: namespace, Name: name},
		Reason:    reason,
		EventType: eventType,
	}
}

func (e *EventRecordWrapper) Message(message string) *EventRecordWrapper {
	e.EventRecord.Message = message
	return e
}

func (e *EventRecordWrapper) Obj() EventRecord {
	return e.EventRecord
}

// ResourceClaimSpecBuilder provides a common interface for building ResourceClaimSpec
type ResourceClaimSpecBuilder struct {
	spec resourcev1.ResourceClaimSpec
}

// NewResourceClaimSpecBuilder creates a new ResourceClaimSpecBuilder with default values
func NewResourceClaimSpecBuilder() *ResourceClaimSpecBuilder {
	return &ResourceClaimSpecBuilder{
		spec: resourcev1.ResourceClaimSpec{
			Devices: resourcev1.DeviceClaim{
				Requests: []resourcev1.DeviceRequest{},
			},
		},
	}
}

// DeviceRequest adds a basic device request with the specified name and device class
func (b *ResourceClaimSpecBuilder) DeviceRequest(requestName, deviceClassName string, count int64) *ResourceClaimSpecBuilder {
	b.spec.Devices.Requests = append(b.spec.Devices.Requests, testingdra.MakeDeviceRequest(requestName, deviceClassName, count).Obj())
	return b
}

// AllocationModeAll sets the AllocationMode to All for the last device request
func (b *ResourceClaimSpecBuilder) AllocationModeAll() *ResourceClaimSpecBuilder {
	if len(b.spec.Devices.Requests) > 0 {
		lastIdx := len(b.spec.Devices.Requests) - 1
		if b.spec.Devices.Requests[lastIdx].Exactly != nil {
			b.spec.Devices.Requests[lastIdx].Exactly.AllocationMode = resourcev1.DeviceAllocationModeAll
			b.spec.Devices.Requests[lastIdx].Exactly.Count = 0
		}
	}
	return b
}

// WithCELSelectors adds CEL selectors to the last device request
func (b *ResourceClaimSpecBuilder) WithCELSelectors(expression string) *ResourceClaimSpecBuilder {
	if len(b.spec.Devices.Requests) > 0 {
		lastIdx := len(b.spec.Devices.Requests) - 1
		if b.spec.Devices.Requests[lastIdx].Exactly != nil {
			b.spec.Devices.Requests[lastIdx].Exactly.Selectors = []resourcev1.DeviceSelector{{
				CEL: &resourcev1.CELDeviceSelector{
					Expression: expression,
				},
			}}
		}
	}
	return b
}

// WithToleration adds a toleration to the last device request
func (b *ResourceClaimSpecBuilder) WithToleration(key string, effect resourcev1.DeviceTaintEffect) *ResourceClaimSpecBuilder {
	if len(b.spec.Devices.Requests) > 0 {
		lastIdx := len(b.spec.Devices.Requests) - 1
		wrapper := &testingdra.DeviceRequestWrapper{DeviceRequest: b.spec.Devices.Requests[lastIdx]}
		b.spec.Devices.Requests[lastIdx] = wrapper.Toleration(key, effect).Obj()
	}
	return b
}

// WithAdminAccess sets AdminAccess on the last device request
func (b *ResourceClaimSpecBuilder) WithAdminAccess(enabled bool) *ResourceClaimSpecBuilder {
	if len(b.spec.Devices.Requests) > 0 {
		lastIdx := len(b.spec.Devices.Requests) - 1
		if b.spec.Devices.Requests[lastIdx].Exactly != nil {
			b.spec.Devices.Requests[lastIdx].Exactly.AdminAccess = new(enabled)
		}
	}
	return b
}

func (b *ResourceClaimSpecBuilder) WithCapacityRequests(requests map[string]string) *ResourceClaimSpecBuilder {
	if len(b.spec.Devices.Requests) > 0 {
		lastIdx := len(b.spec.Devices.Requests) - 1
		if b.spec.Devices.Requests[lastIdx].Exactly != nil {
			reqs := make(map[resourcev1.QualifiedName]resource.Quantity, len(requests))
			for k, v := range requests {
				reqs[resourcev1.QualifiedName(k)] = resource.MustParse(v)
			}
			b.spec.Devices.Requests[lastIdx].Exactly.Capacity = &resourcev1.CapacityRequirements{
				Requests: reqs,
			}
		}
	}
	return b
}

// WithDeviceConstraints adds device constraints to the spec
func (b *ResourceClaimSpecBuilder) WithDeviceConstraints(requestNames []string, matchAttribute string) *ResourceClaimSpecBuilder {
	constraint := resourcev1.DeviceConstraint{
		Requests:       requestNames,
		MatchAttribute: new(resourcev1.FullyQualifiedName(matchAttribute)),
	}
	b.spec.Devices.Constraints = append(b.spec.Devices.Constraints, constraint)
	return b
}

// WithDeviceConfig adds device configuration to the spec
func (b *ResourceClaimSpecBuilder) WithDeviceConfig(requestName, driver string, parameters []byte) *ResourceClaimSpecBuilder {
	config := resourcev1.DeviceClaimConfiguration{
		Requests: []string{requestName},
		Opaque: &resourcev1.OpaqueDeviceConfiguration{
			Driver:     driver,
			Parameters: runtime.RawExtension{Raw: parameters},
		},
	}
	b.spec.Devices.Config = append(b.spec.Devices.Config, config)
	return b
}

// FirstAvailableRequest adds a FirstAvailable device request
func (b *ResourceClaimSpecBuilder) FirstAvailableRequest(requestName, deviceClassName string) *ResourceClaimSpecBuilder {
	req := testingdra.MakeDeviceRequest(requestName, deviceClassName, 1).
		FirstAvailableRequest(resourcev1.DeviceSubRequest{
			Name:            "sub1",
			DeviceClassName: deviceClassName,
		}).
		Obj()
	b.spec.Devices.Requests = append(b.spec.Devices.Requests, req)
	return b
}

// DeviceRequests appends requests built elsewhere, such as with the DRA test wrappers.
func (b *ResourceClaimSpecBuilder) DeviceRequests(requests ...resourcev1.DeviceRequest) *ResourceClaimSpecBuilder {
	b.spec.Devices.Requests = append(b.spec.Devices.Requests, requests...)
	return b
}

// Build returns the built ResourceClaimSpec
func (b *ResourceClaimSpecBuilder) Build() resourcev1.ResourceClaimSpec {
	return b.spec
}

// ResourceClaimTemplateWrapper wraps a resourcev1.ResourceClaimTemplate
type ResourceClaimTemplateWrapper struct {
	resourcev1.ResourceClaimTemplate
}

// MakeResourceClaimTemplate creates a ResourceClaimTemplateWrapper with basic metadata
func MakeResourceClaimTemplate(name, namespace string) *ResourceClaimTemplateWrapper {
	return &ResourceClaimTemplateWrapper{
		resourcev1.ResourceClaimTemplate{
			Name:      name,
			Namespace: namespace,
			Spec: resourcev1.ResourceClaimTemplateSpec{
				Spec: NewResourceClaimSpecBuilder().Build(),
			},
		},
	}
}

// UID sets the UID of the ResourceClaimTemplate.
func (r *ResourceClaimTemplateWrapper) UID(uid types.UID) *ResourceClaimTemplateWrapper {
	r.ObjectMeta.UID = uid
	return r
}

// DeviceRequest adds a basic device request with the specified name and device class
func (r *ResourceClaimTemplateWrapper) DeviceRequest(requestName, deviceClassName string, count int64) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.DeviceRequest(requestName, deviceClassName, count)
	r.Spec.Spec = builder.Build()
	return r
}

// AllocationModeAll sets the AllocationMode to All for the last device request
func (r *ResourceClaimTemplateWrapper) AllocationModeAll() *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.AllocationModeAll()
	r.Spec.Spec = builder.Build()
	return r
}

// WithCELSelectors adds CEL selectors to the last device request
func (r *ResourceClaimTemplateWrapper) WithCELSelectors(expression string) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.WithCELSelectors(expression)
	r.Spec.Spec = builder.Build()
	return r
}

// WithToleration adds a toleration to the last device request
func (r *ResourceClaimTemplateWrapper) WithToleration(key string, effect resourcev1.DeviceTaintEffect) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.WithToleration(key, effect)
	r.Spec.Spec = builder.Build()
	return r
}

// WithAdminAccess sets AdminAccess on the last device request
func (r *ResourceClaimTemplateWrapper) WithAdminAccess(enabled bool) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.WithAdminAccess(enabled)
	r.Spec.Spec = builder.Build()
	return r
}

func (r *ResourceClaimTemplateWrapper) WithCapacityRequests(requests map[string]string) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.WithCapacityRequests(requests)
	r.Spec.Spec = builder.Build()
	return r
}

// WithDeviceConstraints adds device constraints to the template
func (r *ResourceClaimTemplateWrapper) WithDeviceConstraints(requestNames []string, matchAttribute string) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.WithDeviceConstraints(requestNames, matchAttribute)
	r.Spec.Spec = builder.Build()
	return r
}

// WithDeviceConfig adds device configuration to the template
func (r *ResourceClaimTemplateWrapper) WithDeviceConfig(requestName, driver string, parameters []byte) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.WithDeviceConfig(requestName, driver, parameters)
	r.Spec.Spec = builder.Build()
	return r
}

// FirstAvailableRequest adds a FirstAvailable device request
func (r *ResourceClaimTemplateWrapper) FirstAvailableRequest(requestName, deviceClassName string) *ResourceClaimTemplateWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec.Spec
	builder.FirstAvailableRequest(requestName, deviceClassName)
	r.Spec.Spec = builder.Build()
	return r
}

// DeviceRequests appends requests built elsewhere, such as with the DRA test wrappers.
func (r *ResourceClaimTemplateWrapper) DeviceRequests(requests ...resourcev1.DeviceRequest) *ResourceClaimTemplateWrapper {
	r.Spec.Spec.Devices.Requests = append(r.Spec.Spec.Devices.Requests, requests...)
	return r
}

// Obj returns the underlying ResourceClaimTemplate
func (r *ResourceClaimTemplateWrapper) Obj() *resourcev1.ResourceClaimTemplate {
	return &r.ResourceClaimTemplate
}

// ResourceClaimWrapper wraps a resourcev1.ResourceClaim
type ResourceClaimWrapper struct{ resourcev1.ResourceClaim }

// MakeResourceClaim creates a ResourceClaimWrapper with basic metadata
func MakeResourceClaim(name, namespace string) *ResourceClaimWrapper {
	return &ResourceClaimWrapper{
		resourcev1.ResourceClaim{
			Name:      name,
			Namespace: namespace,
			Spec:      NewResourceClaimSpecBuilder().Build(),
		},
	}
}

// DeviceRequest adds a basic device request with the specified name and device class
func (r *ResourceClaimWrapper) DeviceRequest(requestName, deviceClassName string, count int64) *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.DeviceRequest(requestName, deviceClassName, count)
	r.Spec = builder.Build()
	return r
}

// AllocationModeAll sets the AllocationMode to All for the last device request
func (r *ResourceClaimWrapper) AllocationModeAll() *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.AllocationModeAll()
	r.Spec = builder.Build()
	return r
}

// WithCELSelectors adds CEL selectors to the last device request
func (r *ResourceClaimWrapper) WithCELSelectors(expression string) *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.WithCELSelectors(expression)
	r.Spec = builder.Build()
	return r
}

// WithAdminAccess sets AdminAccess on the last device request
func (r *ResourceClaimWrapper) WithAdminAccess(enabled bool) *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.WithAdminAccess(enabled)
	r.Spec = builder.Build()
	return r
}

// WithDeviceConstraints adds device constraints to the claim
func (r *ResourceClaimWrapper) WithDeviceConstraints(requestNames []string, matchAttribute string) *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.WithDeviceConstraints(requestNames, matchAttribute)
	r.Spec = builder.Build()
	return r
}

// WithDeviceConfig adds device configuration to the claim
func (r *ResourceClaimWrapper) WithDeviceConfig(requestName, driver string, parameters []byte) *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.WithDeviceConfig(requestName, driver, parameters)
	r.Spec = builder.Build()
	return r
}

// FirstAvailableRequest adds a FirstAvailable device request
func (r *ResourceClaimWrapper) FirstAvailableRequest(requestName, deviceClassName string) *ResourceClaimWrapper {
	builder := NewResourceClaimSpecBuilder()
	builder.spec = r.Spec
	builder.FirstAvailableRequest(requestName, deviceClassName)
	r.Spec = builder.Build()
	return r
}

// Allocated allocates the given devices of one pool to the named request
func (r *ResourceClaimWrapper) Allocated(requestName, driver, pool string, devices ...string) *ResourceClaimWrapper {
	r.Status.Allocation = &resourcev1.AllocationResult{}
	for _, device := range devices {
		r.Status.Allocation.Devices.Results = append(r.Status.Allocation.Devices.Results, resourcev1.DeviceRequestAllocationResult{
			Request: requestName,
			Driver:  driver,
			Pool:    pool,
			Device:  device,
		})
	}
	return r
}

// AllocatedOnNode restricts the allocation to the node, as the allocator does for devices
// local to one node. Call it after Allocated.
func (r *ResourceClaimWrapper) AllocatedOnNode(nodeName string) *ResourceClaimWrapper {
	r.Status.Allocation.NodeSelector = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchFields: []corev1.NodeSelectorRequirement{{Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName}}},
	}}}
	return r
}

// ReservedFor reserves the claim for the named Pod. The UID equals the Pod name.
func (r *ResourceClaimWrapper) ReservedFor(podName string) *ResourceClaimWrapper {
	r.Status.ReservedFor = append(r.Status.ReservedFor, resourcev1.ResourceClaimConsumerReference{
		Resource: "pods",
		Name:     podName,
		UID:      types.UID(podName),
	})
	return r
}

// ReservedForConsumer reserves the claim for the named object of a resource other
// than Pods. The UID equals the name.
func (r *ResourceClaimWrapper) ReservedForConsumer(apiGroup, resource, name string) *ResourceClaimWrapper {
	r.Status.ReservedFor = append(r.Status.ReservedFor, resourcev1.ResourceClaimConsumerReference{
		APIGroup: apiGroup,
		Resource: resource,
		Name:     name,
		UID:      types.UID(name),
	})
	return r
}

// DeletionTimestamp sets a deletion timestamp for the ResourceClaim.
func (r *ResourceClaimWrapper) DeletionTimestamp(t time.Time) *ResourceClaimWrapper {
	r.ResourceClaim.DeletionTimestamp = &metav1.Time{Time: t}
	return r
}

// Finalizers sets the finalizers on the ResourceClaim.
func (r *ResourceClaimWrapper) Finalizers(fin ...string) *ResourceClaimWrapper {
	r.ObjectMeta.Finalizers = fin
	return r
}

// Obj returns the underlying ResourceClaim
func (r *ResourceClaimWrapper) Obj() *resourcev1.ResourceClaim {
	return &r.ResourceClaim
}

type SecretWrapper struct{ corev1.Secret }

func MakeSecret(name, ns string) *SecretWrapper {
	return &SecretWrapper{
		corev1.Secret{
			Name:      name,
			Namespace: ns,
		}}
}

func (s *SecretWrapper) Obj() *corev1.Secret {
	return &s.Secret
}

func (s *SecretWrapper) Data(key string, value []byte) *SecretWrapper {
	if s.Secret.Data == nil {
		s.Secret.Data = make(map[string][]byte)
	}
	s.Secret.Data[key] = value
	return s
}

type ServiceAccountWrapper struct{ corev1.ServiceAccount }

func MakeServiceAccount(name, ns string) *ServiceAccountWrapper {
	return &ServiceAccountWrapper{
		corev1.ServiceAccount{
			Name:      name,
			Namespace: ns,
		},
	}
}

func (sa *ServiceAccountWrapper) Obj() *corev1.ServiceAccount {
	return &sa.ServiceAccount
}

type RoleWrapper struct{ rbacv1.Role }

func MakeRole(name, ns string) *RoleWrapper {
	return &RoleWrapper{
		rbacv1.Role{
			Name:      name,
			Namespace: ns,
		},
	}
}

func (r *RoleWrapper) Obj() *rbacv1.Role {
	return &r.Role
}

func (r *RoleWrapper) Rule(apiGroups, resources, verbs []string) *RoleWrapper {
	r.Rules = append(r.Rules, rbacv1.PolicyRule{
		APIGroups: apiGroups,
		Resources: resources,
		Verbs:     verbs,
	})
	return r
}

type RoleBindingWrapper struct{ rbacv1.RoleBinding }

func MakeRoleBinding(name, ns string) *RoleBindingWrapper {
	return &RoleBindingWrapper{
		rbacv1.RoleBinding{
			Name:      name,
			Namespace: ns,
		},
	}
}

func (rb *RoleBindingWrapper) Obj() *rbacv1.RoleBinding {
	return &rb.RoleBinding
}

func (rb *RoleBindingWrapper) RoleRef(apiGroup, kind, name string) *RoleBindingWrapper {
	rb.RoleBinding.RoleRef = rbacv1.RoleRef{
		APIGroup: apiGroup,
		Kind:     kind,
		Name:     name,
	}
	return rb
}

func (rb *RoleBindingWrapper) Subject(kind, name, namespace string) *RoleBindingWrapper {
	rb.Subjects = append(rb.Subjects, rbacv1.Subject{
		Kind:      kind,
		Name:      name,
		Namespace: namespace,
	})
	return rb
}

type ClusterRoleWrapper struct{ rbacv1.ClusterRole }

func MakeClusterRole(name string) *ClusterRoleWrapper {
	return &ClusterRoleWrapper{
		rbacv1.ClusterRole{
			Name: name,
		},
	}
}

func (cr *ClusterRoleWrapper) Obj() *rbacv1.ClusterRole {
	return &cr.ClusterRole
}

type ClusterRoleBindingWrapper struct{ rbacv1.ClusterRoleBinding }

func MakeClusterRoleBinding(name string) *ClusterRoleBindingWrapper {
	return &ClusterRoleBindingWrapper{
		Name: name,
	}
}

func (crb *ClusterRoleBindingWrapper) Obj() *rbacv1.ClusterRoleBinding {
	return &crb.ClusterRoleBinding
}

func (crb *ClusterRoleBindingWrapper) RoleRef(apiGroup, kind, name string) *ClusterRoleBindingWrapper {
	crb.ClusterRoleBinding.RoleRef = rbacv1.RoleRef{
		APIGroup: apiGroup,
		Kind:     kind,
		Name:     name,
	}
	return crb
}

func (crb *ClusterRoleBindingWrapper) Subject(kind, name, namespace string) *ClusterRoleBindingWrapper {
	crb.Subjects = append(crb.Subjects, rbacv1.Subject{
		Kind:      kind,
		Name:      name,
		Namespace: namespace,
	})
	return crb
}

// UserSubject adds a User subject. User subjects must carry the rbac.authorization.k8s.io API
// group; a subject without it matches nothing and the binding silently grants no access.
func (crb *ClusterRoleBindingWrapper) UserSubject(name string) *ClusterRoleBindingWrapper {
	crb.Subjects = append(crb.Subjects, rbacv1.Subject{
		Kind:     rbacv1.UserKind,
		APIGroup: rbacv1.GroupName,
		Name:     name,
	})
	return crb
}

type PreferredSchedulingTermsWrapper struct {
	terms []corev1.PreferredSchedulingTerm
}

func MakePreferredSchedulingTerms() *PreferredSchedulingTermsWrapper {
	return &PreferredSchedulingTermsWrapper{}
}

func (w *PreferredSchedulingTermsWrapper) Term(weight int32, key string, op corev1.NodeSelectorOperator, values ...string) *PreferredSchedulingTermsWrapper {
	w.terms = append(w.terms, corev1.PreferredSchedulingTerm{
		Weight: weight,
		Preference: corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{
					Key:      key,
					Operator: op,
					Values:   values,
				},
			},
		},
	})
	return w
}

func (w *PreferredSchedulingTermsWrapper) Obj() []corev1.PreferredSchedulingTerm {
	return w.terms
}

type NodeSelectorTermsWrapper struct {
	terms []corev1.NodeSelectorTerm
}

func MakeNodeSelectorTerms() *NodeSelectorTermsWrapper {
	return &NodeSelectorTermsWrapper{}
}

func (w *NodeSelectorTermsWrapper) Term(key string, op corev1.NodeSelectorOperator, values ...string) *NodeSelectorTermsWrapper {
	w.terms = append(w.terms, corev1.NodeSelectorTerm{
		MatchExpressions: []corev1.NodeSelectorRequirement{
			{
				Key:      key,
				Operator: op,
				Values:   values,
			},
		},
	})
	return w
}

func (w *NodeSelectorTermsWrapper) Obj() []corev1.NodeSelectorTerm {
	return w.terms
}

type DeviceTaintRuleWrapper struct{ resourcev1.DeviceTaintRule }

// MakeDeviceTaintRule creates a rule that taints every device in the cluster NoSchedule
// with the given key. Narrow it with Driver, Pool and Device.
func MakeDeviceTaintRule(name, key string) *DeviceTaintRuleWrapper {
	return &DeviceTaintRuleWrapper{
		resourcev1.DeviceTaintRule{
			Name: name,
			Spec: resourcev1.DeviceTaintRuleSpec{
				DeviceSelector: &resourcev1.DeviceTaintSelector{},
				Taint: resourcev1.DeviceTaint{
					Key:    key,
					Effect: resourcev1.DeviceTaintEffectNoSchedule,
				},
			},
		},
	}
}

func (w *DeviceTaintRuleWrapper) Driver(driver string) *DeviceTaintRuleWrapper {
	w.Spec.DeviceSelector.Driver = new(driver)
	return w
}

func (w *DeviceTaintRuleWrapper) Pool(pool string) *DeviceTaintRuleWrapper {
	w.Spec.DeviceSelector.Pool = new(pool)
	return w
}

func (w *DeviceTaintRuleWrapper) Device(device string) *DeviceTaintRuleWrapper {
	w.Spec.DeviceSelector.Device = new(device)
	return w
}

func (w *DeviceTaintRuleWrapper) Effect(effect resourcev1.DeviceTaintEffect) *DeviceTaintRuleWrapper {
	w.Spec.Taint.Effect = effect
	return w
}

// NoSelector drops the selector entirely, which the API describes as selecting no
// devices and resourceslice/tracker treats as selecting all of them.
func (w *DeviceTaintRuleWrapper) NoSelector() *DeviceTaintRuleWrapper {
	w.Spec.DeviceSelector = nil
	return w
}

func (w *DeviceTaintRuleWrapper) Obj() *resourcev1.DeviceTaintRule {
	return &w.DeviceTaintRule
}
