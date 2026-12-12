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

package podset

import (
	"maps"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestFromAssignment(t *testing.T) {
	toleration1 := corev1.Toleration{
		Key:      "t1k",
		Operator: corev1.TolerationOpEqual,
		Value:    "t1v",
		Effect:   corev1.TaintEffectNoExecute,
	}
	toleration2 := corev1.Toleration{
		Key:      "t2k",
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	}
	toleration3 := corev1.Toleration{
		Key:      "t3k",
		Operator: corev1.TolerationOpEqual,
		Value:    "t3v",
		Effect:   corev1.TaintEffectPreferNoSchedule,
	}

	flavor1 := utiltestingapi.MakeResourceFlavor("flavor1").
		NodeLabel("f1l1", "f1v1").
		NodeLabel("f1l2", "f1v2").
		Toleration(*toleration1.DeepCopy()).
		Toleration(*toleration2.DeepCopy()).
		Obj()

	flavor2 := utiltestingapi.MakeResourceFlavor("flavor2").
		NodeLabel("f2l1", "f2v1").
		NodeLabel("f2l2", "f2v2").
		Toleration(*toleration3.DeepCopy()).
		Obj()
	conflictFlavorA := utiltestingapi.MakeResourceFlavor("conflict-a").
		NodeLabel("topology.kubernetes.io/zone", "zone-a").
		Obj()
	conflictFlavorB := utiltestingapi.MakeResourceFlavor("conflict-b").
		NodeLabel("topology.kubernetes.io/zone", "zone-b").
		Obj()
	sharedFlavorA := utiltestingapi.MakeResourceFlavor("shared-a").
		NodeLabel("topology.kubernetes.io/zone", "zone-a").
		Obj()
	sharedFlavorB := utiltestingapi.MakeResourceFlavor("shared-b").
		NodeLabel("topology.kubernetes.io/zone", "zone-a").
		Obj()

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool

		assignment   *kueue.PodSetAssignment
		defaultCount int32
		flavors      []kueue.ResourceFlavor
		wantError    error
		wantInfo     PodSetInfo
	}{
		"single flavor": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: kueue.ResourceFlavorReference(flavor1.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*flavor1.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 2,
				NodeSelector: map[string]string{
					"f1l1": "f1v1",
					"f1l2": "f1v2",
				},
				Tolerations: []corev1.Toleration{*toleration1.DeepCopy(), *toleration2.DeepCopy()},
			},
		},
		"duplicate flavor": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU:    kueue.ResourceFlavorReference(flavor1.Name),
					corev1.ResourceMemory: kueue.ResourceFlavorReference(flavor1.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*flavor1.DeepCopy(), *flavor2.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 2,
				NodeSelector: map[string]string{
					"f1l1": "f1v1",
					"f1l2": "f1v2",
				},
				Tolerations: []corev1.Toleration{*toleration1.DeepCopy(), *toleration2.DeepCopy()},
			},
		},
		"conflicting node labels": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU:    kueue.ResourceFlavorReference(conflictFlavorA.Name),
					corev1.ResourceMemory: kueue.ResourceFlavorReference(conflictFlavorB.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*conflictFlavorA.DeepCopy(), *conflictFlavorB.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 2,
				NodeSelector: map[string]string{
					"topology.kubernetes.io/zone": "zone-a",
				},
			},
		},
		"conflicting node labels follow sorted resource order": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU:    kueue.ResourceFlavorReference(conflictFlavorB.Name),
					corev1.ResourceMemory: kueue.ResourceFlavorReference(conflictFlavorA.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*conflictFlavorA.DeepCopy(), *conflictFlavorB.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 2,
				NodeSelector: map[string]string{
					"topology.kubernetes.io/zone": "zone-b",
				},
			},
		},
		"stable flavor order": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU:    kueue.ResourceFlavorReference(flavor1.Name),
					corev1.ResourceMemory: kueue.ResourceFlavorReference(flavor2.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*flavor1.DeepCopy(), *flavor2.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 2,
				NodeSelector: map[string]string{
					"f1l1": "f1v1",
					"f1l2": "f1v2",
					"f2l1": "f2v1",
					"f2l2": "f2v2",
				},
				Tolerations: []corev1.Toleration{*toleration1.DeepCopy(), *toleration2.DeepCopy(), *toleration3.DeepCopy()},
			},
		},
		"shared node label value": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU:    kueue.ResourceFlavorReference(sharedFlavorA.Name),
					corev1.ResourceMemory: kueue.ResourceFlavorReference(sharedFlavorB.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*sharedFlavorA.DeepCopy(), *sharedFlavorB.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 2,
				NodeSelector: map[string]string{
					"topology.kubernetes.io/zone": "zone-a",
				},
			},
		},
		"flavor not found": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: kueue.ResourceFlavorReference(flavor1.Name),
				},
				Count: new(int32(2)),
			},
			defaultCount: 4,
			wantError:    apierrors.NewNotFound(schema.GroupResource{Group: kueue.SchemeGroupVersion.Group, Resource: "resourceflavors"}, "flavor1"),
		},
		"default count": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: kueue.ResourceFlavorReference(flavor1.Name),
				},
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*flavor1.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 4,
				NodeSelector: map[string]string{
					"f1l1": "f1v1",
					"f1l2": "f1v2",
				},
				Tolerations: []corev1.Toleration{*toleration1.DeepCopy(), *toleration2.DeepCopy()},
			},
		},
		"with topology assignment; TopologyAwareScheduling enabled - scheduling gate added": {
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: kueue.ResourceFlavorReference(flavor1.Name),
				},
				TopologyAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: []string{"cloud.com/rack"},
					Domains: []tas.TopologyDomainAssignment{
						{
							Values: []string{"rack1"},
							Count:  4,
						},
					},
				}),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*flavor1.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 4,
				Annotations: map[string]string{
					kueue.PodSetUnconstrainedTopologyAnnotation: "true",
				},
				NodeSelector: map[string]string{
					"f1l1": "f1v1",
					"f1l2": "f1v2",
				},
				Tolerations: []corev1.Toleration{*toleration1.DeepCopy(), *toleration2.DeepCopy()},
				SchedulingGates: []corev1.PodSchedulingGate{
					{
						Name: kueue.TopologySchedulingGate,
					},
				},
			},
		},
		"with topology assignment; TopologyAwareScheduling disabled - no scheduling gate added": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
			assignment: &kueue.PodSetAssignment{
				Name: "name",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: kueue.ResourceFlavorReference(flavor1.Name),
				},
				TopologyAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: []string{"cloud.com/rack"},
					Domains: []tas.TopologyDomainAssignment{
						{
							Values: []string{"rack1"},
							Count:  4,
						},
					},
				}),
			},
			defaultCount: 4,
			flavors:      []kueue.ResourceFlavor{*flavor1.DeepCopy()},
			wantInfo: PodSetInfo{
				Name:  "name",
				Count: 4,
				NodeSelector: map[string]string{
					"f1l1": "f1v1",
					"f1l2": "f1v2",
				},
				Tolerations: []corev1.Toleration{*toleration1.DeepCopy(), *toleration2.DeepCopy()},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			client := utiltesting.NewClientBuilder().WithLists(&kueue.ResourceFlavorList{Items: tc.flavors}).Build()

			podSet := kueue.PodSet{
				Count: tc.defaultCount,
			}
			gotInfo, gotError := FromAssignment(ctx, client, tc.assignment, &podSet)

			if diff := cmp.Diff(tc.wantError, gotError); diff != "" {
				t.Errorf("Unexpected error (-want/+got):\n%s", diff)
			}

			if tc.wantError == nil {
				if diff := cmp.Diff(tc.wantInfo, gotInfo, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected info (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestMergeRestore(t *testing.T) {
	basePodSet := utiltestingapi.MakePodSet("", 1).
		NodeSelector(map[string]string{"ns0": "ns0v"}).
		Labels(map[string]string{"l0": "l0v"}).
		Annotations(map[string]string{"a0": "a0v"}).
		Toleration(corev1.Toleration{
			Key:      "t0",
			Operator: corev1.TolerationOpEqual,
			Value:    "t0v",
			Effect:   corev1.TaintEffectNoSchedule,
		}).
		Obj()

	podSetWithoutOperator := utiltestingapi.MakePodSet("", 1).
		NodeSelector(map[string]string{"ns0": "ns0v"}).
		Labels(map[string]string{"l0": "l0v"}).
		Annotations(map[string]string{"a0": "a0v"}).
		Toleration(corev1.Toleration{
			Key:    "t0",
			Value:  "t0v",
			Effect: corev1.TaintEffectNoSchedule,
		}).
		Obj()

	noScheduleToleration := corev1.Toleration{
		Key:      "t0",
		Operator: corev1.TolerationOpEqual,
		Value:    "t0v",
		Effect:   corev1.TaintEffectNoSchedule,
	}
	notReadyToleration := corev1.Toleration{
		Key:               corev1.TaintNodeNotReady,
		Operator:          corev1.TolerationOpExists,
		Effect:            corev1.TaintEffectNoExecute,
		TolerationSeconds: new(int64(300)),
	}

	cases := map[string]struct {
		featureGates       map[featuregate.Feature]bool
		podSet             *kueue.PodSet
		info               PodSetInfo
		wantError          error
		wantPodSet         *kueue.PodSet
		restoreInfo        *PodSetInfo
		wantRestoredPodSet *kueue.PodSet
		wantRestoreChanges bool
	}{
		"empty info": {
			podSet:     basePodSet.DeepCopy(),
			wantPodSet: basePodSet.DeepCopy(),
		},
		"no conflicts": {
			podSet: basePodSet.DeepCopy(),
			info: PodSetInfo{
				Annotations: map[string]string{
					"a1": "a1v",
				},
				Labels: map[string]string{
					"l1": "l1v",
				},
				NodeSelector: map[string]string{
					"ns1": "ns1v",
				},
				Tolerations: []corev1.Toleration{
					{
						Key:      "t1",
						Operator: corev1.TolerationOpEqual,
						Value:    "t1v",
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				NodeSelector(map[string]string{"ns0": "ns0v", "ns1": "ns1v"}).
				Labels(map[string]string{"l0": "l0v", "l1": "l1v"}).
				Annotations(map[string]string{"a0": "a0v", "a1": "a1v"}).
				Toleration(corev1.Toleration{
					Key:      "t0",
					Operator: corev1.TolerationOpEqual,
					Value:    "t0v",
					Effect:   corev1.TaintEffectNoSchedule,
				}).
				Toleration(corev1.Toleration{
					Key:      "t1",
					Operator: corev1.TolerationOpEqual,
					Value:    "t1v",
					Effect:   corev1.TaintEffectNoSchedule,
				}).
				Obj(),
			wantRestoreChanges: true,
		},
		"don't duplicate tolerations": {
			podSet: basePodSet.DeepCopy(),
			info: PodSetInfo{
				Annotations: map[string]string{
					"a1": "a1v",
				},
				Labels: map[string]string{
					"l1": "l1v",
				},
				NodeSelector: map[string]string{
					"ns1": "ns1v",
				},
				Tolerations: []corev1.Toleration{
					{
						Key:      "t0",
						Operator: corev1.TolerationOpEqual,
						Value:    "t0v",
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				NodeSelector(map[string]string{"ns0": "ns0v", "ns1": "ns1v"}).
				Labels(map[string]string{"l0": "l0v", "l1": "l1v"}).
				Annotations(map[string]string{"a0": "a0v", "a1": "a1v"}).
				Toleration(corev1.Toleration{
					Key:      "t0",
					Operator: corev1.TolerationOpEqual,
					Value:    "t0v",
					Effect:   corev1.TaintEffectNoSchedule,
				}).
				Obj(),
			wantRestoreChanges: true,
		},
		"don't duplicate tolerations that differ only by empty vs Equal Operator": {
			podSet: basePodSet.DeepCopy(),
			info: PodSetInfo{
				Tolerations: []corev1.Toleration{{
					Key:    "t0",
					Value:  "t0v",
					Effect: corev1.TaintEffectNoSchedule,
				}},
			},
			wantPodSet: basePodSet.DeepCopy(),
		},
		"don't duplicate tolerations that differ only by Equal vs empty Operator": {
			podSet: podSetWithoutOperator.DeepCopy(),
			info: PodSetInfo{
				Tolerations: []corev1.Toleration{{
					Key:      "t0",
					Operator: corev1.TolerationOpEqual,
					Value:    "t0v",
					Effect:   corev1.TaintEffectNoSchedule,
				}},
			},
			wantPodSet: podSetWithoutOperator.DeepCopy(),
		},
		"conflicting label": {
			podSet: basePodSet.DeepCopy(),
			info: PodSetInfo{
				Labels: map[string]string{
					"l0": "l0v1",
				},
			},
			wantError:  ErrInvalidPodSetUpdate,
			wantPodSet: basePodSet.DeepCopy(),
		},
		"conflicting annotation": {
			podSet: basePodSet.DeepCopy(),
			info: PodSetInfo{
				Annotations: map[string]string{
					"a0": "a0v1",
				},
			},
			wantError:  ErrInvalidPodSetUpdate,
			wantPodSet: basePodSet.DeepCopy(),
		},
		"updated workload slice annotation": {
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation: "old-slice",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadSliceNameAnnotation: "new-slice",
				},
			},
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation: "new-slice",
				}).
				Obj(),
			wantRestoreChanges: true,
		},
		"updated workload slice annotation; feature disabled": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation: "old-slice",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadSliceNameAnnotation: "new-slice",
				},
			},
			wantError: ErrInvalidPodSetUpdate,
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation: "old-slice",
				}).
				Obj(),
		},
		"updated workload and workload slice annotations for an elastic admission": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadAnnotation:                        "old-slice",
					kueue.WorkloadSliceNameAnnotation:               "old-slice",
					autoscaling.ProvisioningRequestPodAnnotationKey: "old-request",
					autoscaling.ProvisioningClassPodAnnotationKey:   "class",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadAnnotation:                        "new-slice",
					kueue.WorkloadSliceNameAnnotation:               "new-slice",
					autoscaling.ProvisioningRequestPodAnnotationKey: "new-request",
					autoscaling.ProvisioningClassPodAnnotationKey:   "class",
				},
			},
			// consume is filtered out of elastic templates; the class annotation is
			// an ordinary (stable) annotation and is merged like any other.
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadAnnotation:                      "new-slice",
					kueue.WorkloadSliceNameAnnotation:             "new-slice",
					autoscaling.ProvisioningClassPodAnnotationKey: "class",
				}).
				Obj(),
			wantRestoreChanges: true,
		},
		"changed provisioning class on an elastic template is a conflict": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation:             "slice",
					autoscaling.ProvisioningClassPodAnnotationKey: "old-class",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadSliceNameAnnotation:             "slice",
					autoscaling.ProvisioningClassPodAnnotationKey: "new-class",
				},
			},
			wantError: ErrInvalidPodSetUpdate,
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation:             "slice",
					autoscaling.ProvisioningClassPodAnnotationKey: "old-class",
				}).
				Obj(),
		},
		"strips stale consume annotation from elastic template when absent in admission": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadAnnotation:                        "slice",
					kueue.WorkloadSliceNameAnnotation:               "slice",
					autoscaling.ProvisioningRequestPodAnnotationKey: "stale-request",
					autoscaling.ProvisioningClassPodAnnotationKey:   "class",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadAnnotation:                      "slice",
					kueue.WorkloadSliceNameAnnotation:             "slice",
					autoscaling.ProvisioningClassPodAnnotationKey: "class",
				},
			},
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadAnnotation:                      "slice",
					kueue.WorkloadSliceNameAnnotation:             "slice",
					autoscaling.ProvisioningClassPodAnnotationKey: "class",
				}).
				Obj(),
			wantRestoreChanges: true,
		},
		"elastic provisioning behavior disabled preserves legacy conflict": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: false,
			},
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation:               "slice",
					autoscaling.ProvisioningRequestPodAnnotationKey: "old-request",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadSliceNameAnnotation:               "slice",
					autoscaling.ProvisioningRequestPodAnnotationKey: "new-request",
				},
			},
			wantError: ErrInvalidPodSetUpdate,
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadSliceNameAnnotation:               "slice",
					autoscaling.ProvisioningRequestPodAnnotationKey: "old-request",
				}).
				Obj(),
		},
		"updated workload annotation for a non-elastic admission": {
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadAnnotation: "old-workload",
				}).
				Obj(),
			info: PodSetInfo{
				Annotations: map[string]string{
					kueue.WorkloadAnnotation: "new-workload",
				},
			},
			wantError: ErrInvalidPodSetUpdate,
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{
					kueue.WorkloadAnnotation: "old-workload",
				}).
				Obj(),
		},
		"conflicting node selector": {
			podSet: basePodSet.DeepCopy(),
			info: PodSetInfo{
				NodeSelector: map[string]string{
					"ns0": "ns0v1",
				},
			},
			wantError:  ErrInvalidPodSetUpdate,
			wantPodSet: basePodSet.DeepCopy(),
		},
		"podset with scheduling gate; empty info": {
			podSet: utiltestingapi.MakePodSet("", 1).
				SchedulingGates(corev1.PodSchedulingGate{
					Name: "example.com/gate",
				}).
				Obj(),
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				SchedulingGates(corev1.PodSchedulingGate{
					Name: "example.com/gate",
				}).
				Obj(),
		},
		"podset with scheduling gate; info re-adds the same": {
			podSet: utiltestingapi.MakePodSet("", 1).
				SchedulingGates(corev1.PodSchedulingGate{
					Name: "example.com/gate",
				}).
				Obj(),
			info: PodSetInfo{
				SchedulingGates: []corev1.PodSchedulingGate{
					{
						Name: "example.com/gate",
					},
				},
			},
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				SchedulingGates(corev1.PodSchedulingGate{
					Name: "example.com/gate",
				}).
				Obj(),
		},
		"podset with scheduling gate; info adds another": {
			podSet: utiltestingapi.MakePodSet("", 1).
				SchedulingGates(corev1.PodSchedulingGate{
					Name: "example.com/gate",
				}).
				Obj(),
			info: PodSetInfo{
				SchedulingGates: []corev1.PodSchedulingGate{
					{
						Name: "example.com/gate2",
					},
				},
			},
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				SchedulingGates(corev1.PodSchedulingGate{
					Name: "example.com/gate",
				}, corev1.PodSchedulingGate{
					Name: "example.com/gate2",
				}).
				Obj(),
			wantRestoreChanges: true,
		},
		"podset with tolerationSeconds; empty info": {
			// The restore info comes from a copy of the PodSet, so its
			// tolerationSeconds pointer differs from the template's while the
			// value is the same. Restoring must not report a change.
			podSet: utiltestingapi.MakePodSet("", 1).
				Toleration(corev1.Toleration{
					Key:               corev1.TaintNodeNotReady,
					Operator:          corev1.TolerationOpExists,
					Effect:            corev1.TaintEffectNoExecute,
					TolerationSeconds: new(int64(300)),
				}).
				Obj(),
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Toleration(corev1.Toleration{
					Key:               corev1.TaintNodeNotReady,
					Operator:          corev1.TolerationOpExists,
					Effect:            corev1.TaintEffectNoExecute,
					TolerationSeconds: new(int64(300)),
				}).
				Obj(),
		},
		"podset with tolerations; restore info has them in a different order": {
			// Merge only appends, so the reordered restore info is given
			// explicitly. Restoring must report a change and apply its order.
			podSet: utiltestingapi.MakePodSet("", 1).
				Toleration(noScheduleToleration).
				Toleration(notReadyToleration).
				Obj(),
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Toleration(noScheduleToleration).
				Toleration(notReadyToleration).
				Obj(),
			restoreInfo: &PodSetInfo{
				Tolerations: []corev1.Toleration{notReadyToleration, noScheduleToleration},
			},
			wantRestoredPodSet: utiltestingapi.MakePodSet("", 1).
				Toleration(notReadyToleration).
				Toleration(noScheduleToleration).
				Obj(),
			wantRestoreChanges: true,
		},
		"partial scale-up min start count edited on the template; restore keeps the edit": {
			podSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2"}).
				Obj(),
			wantPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2"}).
				Obj(),
			restoreInfo: &PodSetInfo{
				Annotations: map[string]string{"a1": "a1v", constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"},
			},
			wantRestoredPodSet: utiltestingapi.MakePodSet("", 1).
				Annotations(map[string]string{"a1": "a1v", constants.PodSetPartialScaleUpMinStartCountAnnotation: "2"}).
				Obj(),
			wantRestoreChanges: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			orig := tc.podSet.DeepCopy()

			gotError := Merge(utiltesting.NewLogger(t), &tc.podSet.Template.ObjectMeta, &tc.podSet.Template.Spec, tc.info)

			if diff := cmp.Diff(tc.wantError, gotError, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want/+got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantPodSet.Template, tc.podSet.Template); diff != "" {
				t.Errorf("Unexpected template (-want/+got):\n%s", diff)
			}

			if tc.wantError == nil {
				// By default, restore from the PodSet before Merge and expect it back.
				restoreInfo := FromPodSet(orig)
				if tc.restoreInfo != nil {
					restoreInfo = *tc.restoreInfo
				}
				wantRestored := orig
				if tc.wantRestoredPodSet != nil {
					wantRestored = tc.wantRestoredPodSet
				}
				gotRestoreChange := RestorePodSpec(&tc.podSet.Template.ObjectMeta, &tc.podSet.Template.Spec, restoreInfo)
				if gotRestoreChange != tc.wantRestoreChanges {
					t.Errorf("Unexpected restore change status want:%v", tc.wantRestoreChanges)
				}
				if diff := cmp.Diff(wantRestored.Template, tc.podSet.Template); diff != "" {
					t.Errorf("Unexpected template (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestRestoreAnnotations(t *testing.T) {
	const key = constants.PodSetPartialScaleUpMinStartCountAnnotation
	cases := map[string]struct {
		current     map[string]string
		target      map[string]string
		want        map[string]string
		wantChanged bool
	}{
		"no partial scale-up min start count; nil current and target": {},
		"no partial scale-up min start count; nil current and empty target": {
			target: map[string]string{},
		},
		"no partial scale-up min start count; target differs": {
			current:     map[string]string{"a": "1"},
			target:      map[string]string{"a": "2"},
			want:        map[string]string{"a": "2"},
			wantChanged: true,
		},
		"partial scale-up min start count absent in current; no other difference": {
			current: map[string]string{"a": "1"},
			target:  map[string]string{"a": "1", key: "1"},
			want:    map[string]string{"a": "1"},
		},
		"partial scale-up min start count absent in current; other annotation differs": {
			current:     map[string]string{"a": "1"},
			target:      map[string]string{"a": "2", key: "1"},
			want:        map[string]string{"a": "2"},
			wantChanged: true,
		},
		"partial scale-up min start count absent in nil current; target has only it": {
			target: map[string]string{key: "1"},
		},
		"partial scale-up min start count absent in empty current; target has only it": {
			current: map[string]string{},
			target:  map[string]string{key: "1"},
			want:    map[string]string{},
		},
		"partial scale-up min start count absent in current; target has only it": {
			current:     map[string]string{"a": "1"},
			target:      map[string]string{key: "1"},
			wantChanged: true,
		},
		"partial scale-up min start count present in current; nil target": {
			current: map[string]string{key: "1"},
			want:    map[string]string{key: "1"},
		},
		"partial scale-up min start count present in current; other annotation differs": {
			current:     map[string]string{"a": "1", key: "1"},
			target:      map[string]string{"a": "2"},
			want:        map[string]string{"a": "2", key: "1"},
			wantChanged: true,
		},
		"partial scale-up min start count edited in current": {
			current: map[string]string{key: "2"},
			target:  map[string]string{key: "1"},
			want:    map[string]string{key: "2"},
		},
		"partial scale-up min start count empty in current": {
			current: map[string]string{key: ""},
			target:  map[string]string{key: "1"},
			want:    map[string]string{key: ""},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			wantTarget := maps.Clone(tc.target)
			got := tc.current

			gotChanged := RestoreAnnotations(&got, tc.target)

			if gotChanged != tc.wantChanged {
				t.Errorf("RestoreAnnotations() = %v, want %v", gotChanged, tc.wantChanged)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected annotations (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(wantTarget, tc.target); diff != "" {
				t.Errorf("Target annotations modified (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestAddOrUpdateLabel(t *testing.T) {
	cases := map[string]struct {
		info     PodSetInfo
		k, v     string
		wantInfo PodSetInfo
	}{
		"add to nil labels": {
			info: PodSetInfo{},
			k:    "key",
			v:    "value",
			wantInfo: PodSetInfo{
				Labels: map[string]string{"key": "value"},
			},
		},
		"add": {
			info: PodSetInfo{
				Labels: map[string]string{"other-key": "other-value"},
			},
			k: "key",
			v: "value",
			wantInfo: PodSetInfo{
				Labels: map[string]string{"other-key": "other-value", "key": "value"},
			},
		},
		"update": {
			info: PodSetInfo{
				Labels: map[string]string{"key": "value"},
			},
			k: "key",
			v: "updated-value",
			wantInfo: PodSetInfo{
				Labels: map[string]string{"key": "updated-value"},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.info.AddOrUpdateLabel(tc.k, tc.v)
			if diff := cmp.Diff(tc.wantInfo, tc.info, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected info (-want/+got):\n%s", diff)
			}
		})
	}
}
