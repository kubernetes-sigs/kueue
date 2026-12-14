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

package features

import (
	"maps"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
)

func TestFeatureGate(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, PartialAdmission, false)

	if utilfeature.DefaultFeatureGate.Enabled(PartialAdmission) {
		t.Error("feature gate should be disabled")
	}
}

type gateState struct {
	enabled       bool
	explicitlySet bool
}

func snapshotFeatureGates() map[featuregate.Feature]gateState {
	state := make(map[featuregate.Feature]gateState)
	for fg := range utilfeature.DefaultMutableFeatureGate.GetAll() {
		state[fg] = gateState{
			enabled:       Enabled(fg),
			explicitlySet: utilfeature.DefaultMutableFeatureGate.ExplicitlySet(fg),
		}
	}
	return state
}

func TestSetFeatureGatesDuringTest(t *testing.T) {
	cases := map[string]struct {
		initial         map[featuregate.Feature]bool
		directInitial   map[string]bool
		input           map[featuregate.Feature]bool
		wantState       map[featuregate.Feature]bool
		nestedInput     map[featuregate.Feature]bool
		wantNestedState map[featuregate.Feature]bool
	}{
		"nil overrides preserve registry state": {},
		"empty overrides preserve registry state": {
			input: map[featuregate.Feature]bool{},
		},
		"aggregate overrides restore registry state": {
			input: map[featuregate.Feature]bool{
				"AllAlpha":              true,
				"AllBeta":               true,
				DisableWaitForPodsReady: false,
			},
			wantState: map[featuregate.Feature]bool{ConfigurablePreemptionLimits: true},
		},
		"aggregate overrides preserve explicit choices": {
			initial: map[featuregate.Feature]bool{PartialAdmission: false},
			input: map[featuregate.Feature]bool{
				"AllAlpha":              true,
				"AllBeta":               true,
				DisableWaitForPodsReady: false,
			},
			wantState: map[featuregate.Feature]bool{PartialAdmission: false},
		},
		"nil overrides preserve inherited aggregate values": {
			directInitial: map[string]bool{
				"AllAlpha":                      true,
				"AllBeta":                       true,
				string(DisableWaitForPodsReady): false,
			},
		},
		"scoped overrides restore inherited aggregate values": {
			directInitial: map[string]bool{
				"AllAlpha":                      true,
				"AllBeta":                       true,
				string(DisableWaitForPodsReady): false,
			},
			input:     map[featuregate.Feature]bool{ConfigurablePreemptionLimits: false},
			wantState: map[featuregate.Feature]bool{ConfigurablePreemptionLimits: false},
		},
		"restore an explicitly overridden value": {
			initial:   map[featuregate.Feature]bool{PartialAdmission: false},
			input:     map[featuregate.Feature]bool{PartialAdmission: true},
			wantState: map[featuregate.Feature]bool{PartialAdmission: true},
		},
		"nested overrides restore dependency state": {
			input: map[featuregate.Feature]bool{TASFailedNodeReplacementFailFast: true},
			wantState: map[featuregate.Feature]bool{
				TopologyAwareScheduling:          true,
				TASFailedNodeReplacement:         true,
				TASFailedNodeReplacementFailFast: true,
			},
			nestedInput: map[featuregate.Feature]bool{TopologyAwareScheduling: false},
			wantNestedState: map[featuregate.Feature]bool{
				TopologyAwareScheduling:          false,
				TASFailedNodeReplacement:         false,
				TASFailedNodeReplacementFailFast: false,
			},
		},
		"enable child sets parent": {
			input: map[featuregate.Feature]bool{
				TASFailedNodeReplacementFailFast: true,
			},
			wantState: map[featuregate.Feature]bool{
				TASFailedNodeReplacementFailFast: true,
				TopologyAwareScheduling:          true,
				TASFailedNodeReplacement:         true,
			},
		},
		"enable residual accounting sets TAS": {
			input:     map[featuregate.Feature]bool{TASResidualPodAccounting: true},
			wantState: map[featuregate.Feature]bool{TASResidualPodAccounting: true, TopologyAwareScheduling: true},
		},
		"enable multiple node replacement sets parents": {
			input: map[featuregate.Feature]bool{
				TASReplaceMultipleFailedNodes: true,
			},
			wantState: map[featuregate.Feature]bool{
				TASReplaceMultipleFailedNodes: true,
				TopologyAwareScheduling:       true,
				TASFailedNodeReplacement:      true,
			},
		},
		"enable TAS replacement deferral sets TAS parents": {
			input: map[featuregate.Feature]bool{
				TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions: true,
			},
			wantState: map[featuregate.Feature]bool{
				TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions: true,
				TASFailedNodeReplacement:                                   true,
				TopologyAwareScheduling:                                    true,
			},
		},
		"disable parent disables child": {
			input: map[featuregate.Feature]bool{
				TopologyAwareScheduling: false,
			},
			wantState: map[featuregate.Feature]bool{
				TopologyAwareScheduling:          false,
				TASFailedNodeReplacementFailFast: false,
				TASResidualPodAccounting:         false,
			},
		},
		"explicit map values take precedence over implicit dependency resolution": {
			input: map[featuregate.Feature]bool{
				TopologyAwareScheduling:          true,
				TASFailedNodeReplacementFailFast: false,
			},
			wantState: map[featuregate.Feature]bool{
				TopologyAwareScheduling:          true,
				TASFailedNodeReplacementFailFast: false,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.directInitial != nil {
				RestoreFeatureGatesAfterTest(t)
				if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(tc.directInitial); err != nil {
					t.Fatalf("failed to initialize inherited feature values: %v", err)
				}
			}
			if len(tc.initial) > 0 {
				featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, tc.initial)
			}
			before := snapshotFeatureGates()
			t.Run("override", func(t *testing.T) {
				SetFeatureGatesDuringTest(t, tc.input)
				for fg, want := range tc.wantState {
					if got := Enabled(fg); got != want {
						t.Errorf("unexpected state for feature gate %s: got %v, want %v", fg, got, want)
					}
				}
				if tc.nestedInput != nil {
					beforeNested := snapshotFeatureGates()
					t.Run("nested", func(t *testing.T) {
						SetFeatureGatesDuringTest(t, tc.nestedInput)
						for fg, want := range tc.wantNestedState {
							if got := Enabled(fg); got != want {
								t.Errorf("unexpected nested state for feature gate %s: got %v, want %v", fg, got, want)
							}
						}
					})
					if diff := cmp.Diff(beforeNested, snapshotFeatureGates(), cmp.AllowUnexported(gateState{})); diff != "" {
						t.Errorf("nested overrides leaked feature gate state (-before,+after):\n%s", diff)
					}
				}
			})
			if diff := cmp.Diff(before, snapshotFeatureGates(), cmp.AllowUnexported(gateState{})); diff != "" {
				t.Errorf("overrides leaked feature gate state (-before,+after):\n%s", diff)
			}
		})
	}
}

func TestRestoreFeatureGatesAfterTest(t *testing.T) {
	before := snapshotFeatureGates()
	t.Run("direct change", func(t *testing.T) {
		RestoreFeatureGatesAfterTest(t)
		if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{string(PartialAdmission): false}); err != nil {
			t.Fatalf("failed to change feature gates directly: %v", err)
		}
		if Enabled(PartialAdmission) {
			t.Errorf("unexpected state for feature gate %s: got true, want false", PartialAdmission)
		}
	})
	if diff := cmp.Diff(before, snapshotFeatureGates(), cmp.AllowUnexported(gateState{})); diff != "" {
		t.Errorf("direct registry changes leaked feature gate state (-before,+after):\n%s", diff)
	}
}

func TestLoadAndValidateFeatureGatesDuringTest(t *testing.T) {
	for name, tc := range map[string]struct {
		cli     string
		wantErr bool
	}{
		"aggregate gates": {cli: "AllAlpha=true,AllBeta=true,DisableWaitForPodsReady=false"},
		"invalid dependencies": {
			cli:     "MultiKueue=true,ElasticJobsViaWorkloadSlices=true,MultiKueueRayInTreeAutoscaling=true,SkipChildJobSuspension=false",
			wantErr: true,
		},
	} {
		before := snapshotFeatureGates()
		t.Run(name, func(t *testing.T) {
			errs := LoadAndValidateFeatureGatesDuringTest(t, tc.cli, nil)
			if (len(errs) > 0) != tc.wantErr {
				t.Errorf("got errors %v, want errors: %t", errs, tc.wantErr)
			}
		})
		if diff := cmp.Diff(before, snapshotFeatureGates(), cmp.AllowUnexported(gateState{})); diff != "" {
			t.Errorf("load leaked feature gate state (-before,+after):\n%s", diff)
		}
	}
}

func TestSetFeatureGatesDuringTestEmptyOverrides(t *testing.T) {
	for name, overrides := range map[string]map[featuregate.Feature]bool{
		"nil":   nil,
		"empty": {},
	} {
		t.Run(name, func(t *testing.T) {
			RestoreFeatureGatesAfterTest(t)
			want := !Enabled(PartialAdmission)
			t.Run("empty overrides", func(t *testing.T) {
				SetFeatureGatesDuringTest(t, overrides)
				if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{string(PartialAdmission): want}); err != nil {
					t.Fatal(err)
				}
			})
			if got := Enabled(PartialAdmission); got != want {
				t.Errorf("empty overrides restored a direct change: got %v, want %v", got, want)
			}
		})
	}
}

func TestSetFeatureGateDuringTest(t *testing.T) {
	cases := map[string]struct {
		feature   featuregate.Feature
		value     bool
		wantState map[featuregate.Feature]bool
	}{
		"enable child": {
			feature: TASFailedNodeReplacementFailFast,
			value:   true,
			wantState: map[featuregate.Feature]bool{
				TASFailedNodeReplacementFailFast: true,
				TopologyAwareScheduling:          true,
			},
		},
		"enable child SchedulerLibraryIntegration sets TopologyAwareScheduling": {
			feature: SchedulerLibraryIntegration,
			value:   true,
			wantState: map[featuregate.Feature]bool{
				SchedulerLibraryIntegration: true,
				TopologyAwareScheduling:     true,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			SetFeatureGateDuringTest(t, tc.feature, tc.value)

			for fg, want := range tc.wantState {
				if got := utilfeature.DefaultFeatureGate.Enabled(fg); got != want {
					t.Errorf("unexpected state for feature gate %s: got %v, want %v", fg, got, want)
				}
			}
		})
	}
}

func TestFeatureGateDependencies(t *testing.T) {
	testCases := map[string]struct {
		feature     featuregate.Feature
		set         map[string]bool
		wantEnabled map[featuregate.Feature]bool
		wantErr     error
	}{
		// AdmissionFairSharingAnchorAtQuotaReservation only does anything while AdmissionFairSharing
		// is enabled, so the registry has to reject the combination rather than silently
		// ignoring the anchor. Now that the anchor defaults to enabled, the dependency
		// also rejects a configuration that names only the parent, so disabling
		// AdmissionFairSharing means disabling both.
		"AdmissionFairSharingAnchorAtQuotaReservation: enabled by default": {
			feature: AdmissionFairSharingAnchorAtQuotaReservation,
			wantEnabled: map[featuregate.Feature]bool{
				AdmissionFairSharingAnchorAtQuotaReservation: true,
			},
		},
		"AdmissionFairSharingAnchorAtQuotaReservation: anchor enabled while AdmissionFairSharing is disabled": {
			feature: AdmissionFairSharingAnchorAtQuotaReservation,
			set: map[string]bool{
				string(AdmissionFairSharing):                         false,
				string(AdmissionFairSharingAnchorAtQuotaReservation): true,
			},
			wantErr: cmpopts.AnyError,
		},
		"AdmissionFairSharingAnchorAtQuotaReservation: AdmissionFairSharing disabled on its own": {
			feature: AdmissionFairSharingAnchorAtQuotaReservation,
			set: map[string]bool{
				string(AdmissionFairSharing): false,
			},
			wantErr: cmpopts.AnyError,
		},
		"AdmissionFairSharingAnchorAtQuotaReservation: both disabled together": {
			feature: AdmissionFairSharingAnchorAtQuotaReservation,
			set: map[string]bool{
				string(AdmissionFairSharing):                         false,
				string(AdmissionFairSharingAnchorAtQuotaReservation): false,
			},
			wantEnabled: map[featuregate.Feature]bool{
				AdmissionFairSharing:                         false,
				AdmissionFairSharingAnchorAtQuotaReservation: false,
			},
		},

		"TASReplaceMultipleFailedNodes: disabled by default": {
			feature: TASReplaceMultipleFailedNodes,
			wantEnabled: map[featuregate.Feature]bool{
				TASReplaceMultipleFailedNodes: false,
			},
		},
		"TASReplaceMultipleFailedNodes: enabled with its dependencies": {
			feature: TASReplaceMultipleFailedNodes,
			set: map[string]bool{
				string(TASReplaceMultipleFailedNodes): true,
			},
			wantEnabled: map[featuregate.Feature]bool{
				TASReplaceMultipleFailedNodes: true,
			},
		},
		"TASReplaceMultipleFailedNodes: does not require fail-fast eviction": {
			feature: TASReplaceMultipleFailedNodes,
			set: map[string]bool{
				string(TASReplaceMultipleFailedNodes):    true,
				string(TASFailedNodeReplacementFailFast): false,
			},
			wantEnabled: map[featuregate.Feature]bool{
				TASReplaceMultipleFailedNodes: true,
			},
		},
		"TASReplaceMultipleFailedNodes: requires topology aware scheduling": {
			feature: TASReplaceMultipleFailedNodes,
			set: map[string]bool{
				string(TASReplaceMultipleFailedNodes): true,
				string(TopologyAwareScheduling):       false,
			},
			wantErr: cmpopts.AnyError,
		},
		"TASReplaceMultipleFailedNodes: requires failed node replacement": {
			feature: TASReplaceMultipleFailedNodes,
			set: map[string]bool{
				string(TASReplaceMultipleFailedNodes): true,
				string(TASFailedNodeReplacement):      false,
			},
			wantErr: cmpopts.AnyError,
		},

		"SchedulerLibraryDeepIntegration: disabled by default": {
			feature: SchedulerLibraryDeepIntegration,
			wantEnabled: map[featuregate.Feature]bool{
				SchedulerLibraryDeepIntegration: false,
			},
		},
		"SchedulerLibraryDeepIntegration: enabled with its dependencies": {
			feature: SchedulerLibraryDeepIntegration,
			set: map[string]bool{
				string(SchedulerLibraryDeepIntegration): true,
				string(SchedulerLibraryIntegration):     true,
			},
			wantEnabled: map[featuregate.Feature]bool{
				SchedulerLibraryDeepIntegration: true,
			},
		},
		"SchedulerLibraryDeepIntegration: requires SchedulerLibraryIntegration": {
			feature: SchedulerLibraryDeepIntegration,
			set: map[string]bool{
				string(SchedulerLibraryDeepIntegration): true,
				string(SchedulerLibraryIntegration):     false,
			},
			wantErr: cmpopts.AnyError,
		},

		"DQOMultiKueueCapacityProvider: disabled by default": {
			feature: DQOMultiKueueCapacityProvider,
			wantEnabled: map[featuregate.Feature]bool{
				DQOMultiKueueCapacityProvider: false,
			},
		},
		"DQOMultiKueueCapacityProvider: enabled with its dependencies": {
			feature: DQOMultiKueueCapacityProvider,
			set: map[string]bool{
				string(DQOMultiKueueCapacityProvider): true,
				string(DynamicQuotaOrchestration):     true,
				string(MultiKueue):                    true,
			},
			wantEnabled: map[featuregate.Feature]bool{
				DQOMultiKueueCapacityProvider: true,
			},
		},
		"DQOMultiKueueCapacityProvider: requires DynamicQuotaOrchestration": {
			feature: DQOMultiKueueCapacityProvider,
			set: map[string]bool{
				string(DQOMultiKueueCapacityProvider): true,
				string(DynamicQuotaOrchestration):     false,
				string(MultiKueue):                    true,
			},
			wantErr: cmpopts.AnyError,
		},
		"DQOMultiKueueCapacityProvider: requires MultiKueue": {
			feature: DQOMultiKueueCapacityProvider,
			set: map[string]bool{
				string(DQOMultiKueueCapacityProvider): true,
				string(DynamicQuotaOrchestration):     true,
				string(MultiKueue):                    false,
			},
			wantErr: cmpopts.AnyError,
		},

		"ConfigurablePreemptionLimits: disabled by default": {
			feature: ConfigurablePreemptionLimits,
			wantEnabled: map[featuregate.Feature]bool{
				ConfigurablePreemptionLimits: false,
			},
		},
		"ConfigurablePreemptionLimits: enabled with its dependencies": {
			feature: ConfigurablePreemptionLimits,
			set: map[string]bool{
				string(ConfigurablePreemptionLimits): true,
				string(ConfigurablePreemptions):      true,
			},
			wantEnabled: map[featuregate.Feature]bool{
				ConfigurablePreemptionLimits: true,
			},
		},
		"ConfigurablePreemptionLimits: requires ConfigurablePreemptions": {
			feature: ConfigurablePreemptionLimits,
			set: map[string]bool{
				string(ConfigurablePreemptionLimits): true,
				string(ConfigurablePreemptions):      false,
			},
			wantErr: cmpopts.AnyError,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			// DeepCopyAndReset drops all registered dependencies so unrelated default-on
			// gates cannot mask a missing dependency on tc.feature.
			gate := utilfeature.DefaultMutableFeatureGate.DeepCopyAndReset()
			deps, ok := utilfeature.DefaultMutableFeatureGate.Dependencies()[tc.feature]
			if !ok {
				t.Fatalf("no dependencies registered for %q", tc.feature)
			}
			if err := gate.AddDependencies(map[featuregate.Feature][]featuregate.Feature{
				tc.feature: deps,
			}); err != nil {
				t.Errorf("failed to add dependencies for %s: %v", tc.feature, err)
			}
			err := gate.SetFromMap(tc.set)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want,+got):\n%s", diff)
			}
			for feature, want := range tc.wantEnabled {
				if got := gate.Enabled(feature); got != want {
					t.Errorf("unexpected feature gate state for %s: got %v, want %v", feature, got, want)
				}
			}
		})
	}
}

func TestKueueFeatureGates(t *testing.T) {
	gates := KueueFeatureGates()

	// The registry is process-wide and holds gates Kueue does not own: the meta gates
	// featuregate itself registers, plus every gate the apiserver libraries linked in
	// by the visibility server register. Reporting exactly the declared set - no more,
	// no less - is the contract callers rely on.
	wantNames := slices.Sorted(maps.Keys(defaultVersionedFeatureGates))
	gotNames := slices.Sorted(maps.Keys(gates))
	if diff := cmp.Diff(wantNames, gotNames); diff != "" {
		t.Errorf("Unexpected feature gates (-want,+got):\n%s", diff)
	}

	// The spec is the one resolved for the running version, not the first one declared:
	// PartialAdmission was introduced as Alpha and graduated to Beta.
	if got := gates[PartialAdmission].PreRelease; got != featuregate.Beta {
		t.Errorf("PreRelease of %q: got %q, want %q", PartialAdmission, got, featuregate.Beta)
	}
}

func TestLoadAndValidateFeatureGates(t *testing.T) {
	cases := map[string]struct {
		featureGatesCLI string
		featureGateMap  map[string]bool
		ignoreDetail    bool
		wantErr         field.ErrorList
	}{
		"CLI rejects MultiKueue Ray autoscaling when child suspension bypass is disabled": {
			featureGatesCLI: "MultiKueue=true,ElasticJobsViaWorkloadSlices=true,MultiKueueRayInTreeAutoscaling=true,SkipChildJobSuspension=false",
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "MultiKueueRayInTreeAutoscaling is enabled, but depends on features that are disabled: [SkipChildJobSuspension]",
				},
			},
		},
		"CLI accepts MultiKueue Ray autoscaling when child suspension bypass is enabled": {
			featureGatesCLI: "MultiKueue=true,ElasticJobsViaWorkloadSlices=true,MultiKueueRayInTreeAutoscaling=true,SkipChildJobSuspension=true",
		},
		"configuration rejects MultiKueue Ray autoscaling when child suspension bypass is unset": {
			featureGateMap: map[string]bool{
				string(MultiKueue):                     true,
				string(ElasticJobsViaWorkloadSlices):   true,
				string(MultiKueueRayInTreeAutoscaling): true,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "MultiKueueRayInTreeAutoscaling is enabled, but depends on features that are disabled: [SkipChildJobSuspension]",
				},
			},
		},
		"configuration rejects MultiKueue Ray autoscaling when child suspension bypass is disabled": {
			featureGateMap: map[string]bool{
				string(MultiKueue):                     true,
				string(ElasticJobsViaWorkloadSlices):   true,
				string(MultiKueueRayInTreeAutoscaling): true,
				string(SkipChildJobSuspension):         false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "MultiKueueRayInTreeAutoscaling is enabled, but depends on features that are disabled: [SkipChildJobSuspension]",
				},
			},
		},
		"configuration accepts MultiKueue Ray autoscaling when child suspension bypass is enabled": {
			featureGateMap: map[string]bool{
				string(MultiKueue):                     true,
				string(ElasticJobsViaWorkloadSlices):   true,
				string(MultiKueueRayInTreeAutoscaling): true,
				string(SkipChildJobSuspension):         true,
			},
		},
		"child suspension bypass is not required when MultiKueue Ray autoscaling is disabled": {
			featureGateMap: map[string]bool{
				string(MultiKueue):                     true,
				string(ElasticJobsViaWorkloadSlices):   true,
				string(MultiKueueRayInTreeAutoscaling): false,
				string(SkipChildJobSuspension):         false,
			},
		},
		"no feature gates is null": {
			featureGatesCLI: "",
		},
		"feature gate cli": {
			featureGatesCLI: string(
				KueueDRAIntegration,
			) + "=false," + string(
				KueueDRAIntegrationExtendedResource,
			) + "=false," + string(
				KueueDRAIntegrationPartitionableDevices,
			) + "=false," + string(
				KueueDRAIntegrationConsumableCapacity,
			) + "=false," + string(
				KueueDRAIntegrationPrioritizedList,
			) + "=false",
		},
		"cannot specify both feature gates": {
			featureGatesCLI: string(KueueDRAIntegration) + "=false",
			featureGateMap: map[string]bool{
				string(KueueDRAIntegration):                     false,
				string(KueueDRAIntegrationExtendedResource):     false,
				string(KueueDRAIntegrationPartitionableDevices): false,
			},

			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "feature gates for CLI and configuration cannot both specified",
				},
			},
		},
		"TopologyAwareScheduling can be disabled while graduated TAS gates remain enabled": {
			featureGateMap: map[string]bool{
				string(TASProfileMixed):                             true,
				string(TASHandleOverlappingFlavors):                 true,
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
		},
		"TopologyAwareScheduling cannot be disabled when dependent TAS gates are enabled": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    true,
				string(TASRejectFalseUnconstrainedTopology):         true,
				string(TASNodeFeasibilityForAllLevels):              true,
				string(TASFailedNodeReplacement):                    true,
				string(TASFailedNodeReplacementFailFast):            true,
				string(TASReplaceNodeOnPodTermination):              true,
				string(TASReplaceNodeOnNodeTaints):                  true,
				string(TASMultiLayerTopology):                       true,
				string(TASRecomputeAssignmentWithinSchedulingCycle): true,
				string(TASGroupedPodSetSlicing):                     true,
				string(TASLeaderPodSetFeasibility):                  true,
				string(TASPartialSlices):                            true,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
		"ElasticJobsViaWorkloadSlicesWithTAS requires ElasticJobsViaWorkloadSlices": {
			featureGateMap: map[string]bool{
				string(ElasticJobsViaWorkloadSlicesWithTAS): true,
				string(TopologyAwareScheduling):             true,
				string(ElasticJobsViaWorkloadSlices):        false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "ElasticJobsViaWorkloadSlicesWithTAS is enabled, but depends on features that are disabled: [ElasticJobsViaWorkloadSlices]",
				},
			},
		},
		"ElasticJobsViaWorkloadSlicesWithTAS requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(ElasticJobsViaWorkloadSlicesWithTAS):         true,
				string(ElasticJobsViaWorkloadSlices):                true,
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "ElasticJobsViaWorkloadSlicesWithTAS is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"ElasticJobsViaWorkloadSlicesWithTAS valid when all dependencies enabled": {
			featureGateMap: map[string]bool{
				string(ElasticJobsViaWorkloadSlicesWithTAS): true,
				string(ElasticJobsViaWorkloadSlices):        true,
				string(TopologyAwareScheduling):             true,
			},
		},
		"multiple FG validation errors at once": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(ElasticJobsViaWorkloadSlicesWithTAS):         true,
				string(ElasticJobsViaWorkloadSlices):                false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       true,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
		// The check only runs when TAS builds a simulator snapshot and every leaf is a
		// node, so the gate is not useful without them.
		"KueueDRADeviceFeasibility requires the gates that make the per-node check run": {
			featureGateMap: map[string]bool{
				string(KueueDRADeviceFeasibility): true,
				string(KueueDRAIntegration):       false,
				// These ride on KueueDRAIntegration, so turning it off would make
				// them report their own unmet dependency and bury the one under test.
				string(KueueDRAIntegrationExtendedResource):         false,
				string(KueueDRAIntegrationPartitionableDevices):     false,
				string(KueueDRAIntegrationConsumableCapacity):       false,
				string(KueueDRAIntegrationPrioritizedList):          false,
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "KueueDRADeviceFeasibility is enabled, but depends on features that are disabled: [KueueDRAIntegration TASNodeFeasibilityForAllLevels TopologyAwareScheduling]",
				},
			},
		},
		"KueueDRAIntegrationDeviceTaints requires KueueDRADeviceFeasibility": {
			featureGateMap: map[string]bool{
				string(KueueDRAIntegrationDeviceTaints): true,
				string(KueueDRADeviceFeasibility):       false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "KueueDRAIntegrationDeviceTaints is enabled, but depends on features that are disabled: [KueueDRADeviceFeasibility]",
				},
			},
		},
		"TASNodeFeasibilityForAllLevels requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              true,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASNodeFeasibilityForAllLevels is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASRecomputeAssignmentWithinSchedulingCycle requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TASRecomputeAssignmentWithinSchedulingCycle): true,
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASRecomputeAssignmentWithinSchedulingCycle is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASFailedNodeReplacement requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    true,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASFailedNodeReplacement is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASLeaderPodSetFeasibility requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASBalancedPlacement):                        false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  true,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASLeaderPodSetFeasibility is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASResidualPodAccounting requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    true,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASBalancedPlacement):                        false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASResidualPodAccounting is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"default TASResidualPodAccounting requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASBalancedPlacement):                        false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASResidualPodAccounting is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASResidualPodAccounting and TopologyAwareScheduling can both be disabled": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASBalancedPlacement):                        false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
		},
		"TASResidualPodAccounting valid when TopologyAwareScheduling is enabled": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):  true,
				string(TASResidualPodAccounting): true,
			},
		},
		"TASBalancedPlacement requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASBalancedPlacement):                        true,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASBalancedPlacement is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASReplaceNodeOnNodeTaints requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  true,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASReplaceNodeOnNodeTaints is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASMultiLayerTopology requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       true,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASMultiLayerTopology is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASTopologySpreading requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
				string(TASTopologySpreading):                        true,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASTopologySpreading is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASRejectFalseUnconstrainedTopology requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         true,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASRejectFalseUnconstrainedTopology is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASRespectNodeAffinityPreferred requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASRespectNodeAffinityPreferred):             true,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASRespectNodeAffinityPreferred is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASGroupedPodSetSlicing requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TASGroupedPodSetSlicing):                     true,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASGroupedPodSetSlicing is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASPartialSlices requires TopologyAwareScheduling": {
			featureGateMap: map[string]bool{
				string(TASPartialSlices):                            true,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASPartialSlices is enabled, but depends on features that are disabled: [TopologyAwareScheduling]",
				},
			},
		},
		"TASFailedNodeReplacementFailFast requires TASFailedNodeReplacement": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):          true,
				string(TASFailedNodeReplacement):         false,
				string(TASFailedNodeReplacementFailFast): true,
				string(TASReplaceNodeOnPodTermination):   false,
				string(TASMultiLayerTopology):            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASFailedNodeReplacementFailFast is enabled, but depends on features that are disabled: [TASFailedNodeReplacement]",
				},
			},
		},
		"TASReplaceNodeOnPodTermination requires TASFailedNodeReplacement": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):          true,
				string(TASFailedNodeReplacement):         false,
				string(TASFailedNodeReplacementFailFast): false,
				string(TASReplaceNodeOnPodTermination):   true,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:   field.ErrorTypeInvalid,
					Field:  "featureGates",
					Detail: "TASReplaceNodeOnPodTermination is enabled, but depends on features that are disabled: [TASFailedNodeReplacement]",
				},
			},
		},
		"disabling TAS failed-node replacement does not require the deferral gate": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):          true,
				string(TASFailedNodeReplacement):         false,
				string(TASFailedNodeReplacementFailFast): false,
				string(TASReplaceNodeOnPodTermination):   false,
				string(TASMultiLayerTopology):            false,
			},
		},
		"TASFailedNodeReplacementFailFast requires both TopologyAwareScheduling and TASFailedNodeReplacement": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            true,
				string(TASReplaceNodeOnPodTermination):              false,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
		"TASReplaceNodeOnPodTermination requires both TopologyAwareScheduling and TASFailedNodeReplacement": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                     false,
				string(TASResidualPodAccounting):                    false,
				string(TASRejectFalseUnconstrainedTopology):         false,
				string(TASNodeFeasibilityForAllLevels):              false,
				string(TASFailedNodeReplacement):                    false,
				string(TASFailedNodeReplacementFailFast):            false,
				string(TASReplaceNodeOnPodTermination):              true,
				string(TASReplaceNodeOnNodeTaints):                  false,
				string(TASMultiLayerTopology):                       false,
				string(TASRecomputeAssignmentWithinSchedulingCycle): false,
				string(TASGroupedPodSetSlicing):                     false,
				string(TASLeaderPodSetFeasibility):                  false,
				string(TASPartialSlices):                            false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
		"all TAS sub-features valid when TopologyAwareScheduling and TASFailedNodeReplacement enabled": {
			featureGateMap: map[string]bool{
				string(TopologyAwareScheduling):                                    true,
				string(TASFailedNodeReplacement):                                   true,
				string(TASFailedNodeReplacementFailFast):                           true,
				string(TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions): true,
				string(TASReplaceNodeOnPodTermination):                             true,
				string(TASBalancedPlacement):                                       true,
				string(TASReplaceNodeOnNodeTaints):                                 true,
				string(TASMultiLayerTopology):                                      true,
				string(TASRespectNodeAffinityPreferred):                            true,
				string(TASGroupedPodSetSlicing):                                    true,
				string(TASPartialSlices):                                           true,
				string(TASLeaderPodSetFeasibility):                                 false,
			},
		},
		"KueueDRAIntegrationExtendedResource requires KueueDRAIntegration": {
			featureGateMap: map[string]bool{
				string(KueueDRAIntegrationExtendedResource): true,
				string(KueueDRAIntegration):                 false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
		"KueueDRAIntegrationPartitionableDevices requires KueueDRAIntegration": {
			featureGateMap: map[string]bool{
				string(KueueDRAIntegrationPartitionableDevices): true,
				string(KueueDRAIntegration):                     false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
		"KueueDRAIntegrationConsumableCapacity requires KueueDRAIntegration": {
			featureGateMap: map[string]bool{
				string(KueueDRAIntegrationConsumableCapacity): true,
				string(KueueDRAIntegration):                   false,
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "featureGates",
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := LoadAndValidateFeatureGatesDuringTest(t, tc.featureGatesCLI, tc.featureGateMap)
			// Ignore "Detail" field when multiple feature gate dependency errors occur (or when ignoreDetail is set/Detail is empty),
			// because k8s.io/component-base/featuregate iterates over internal Go maps,
			// making the aggregated error message order non-deterministic across different test runs.
			ignoreFields := []string{"BadValue"}
			if tc.ignoreDetail || (len(tc.wantErr) > 0 && tc.wantErr[0].Detail == "") {
				ignoreFields = append(ignoreFields, "Detail")
			}
			if diff := cmp.Diff(tc.wantErr, got, cmpopts.IgnoreFields(field.Error{}, ignoreFields...)); diff != "" {
				t.Errorf("Unexpected result from LoadAndValidateFeatureGates (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestAllAlphaFeatureGates(t *testing.T) {
	errs := LoadAndValidateFeatureGatesDuringTest(t, "AllAlpha=true,AllBeta=true,DisableWaitForPodsReady=false", nil)
	if len(errs) != 0 {
		t.Errorf("Expected success for AllAlpha=true,AllBeta=true,DisableWaitForPodsReady=false, got %v", errs)
	}
}
