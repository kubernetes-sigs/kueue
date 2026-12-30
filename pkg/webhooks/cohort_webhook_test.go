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

package webhooks

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestValidateCohort(t *testing.T) {
	specPath := field.NewPath("spec")
	resourceGroupsPath := specPath.Child("resourceGroups")

	testCases := map[string]struct {
		cohort  *kueue.Cohort
		wantErr field.ErrorList
	}{
		"flavor quota with lendingLimit and empty parent": {
			cohort: utiltestingapi.MakeCohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "1", "", "1").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(resourceGroupsPath.Index(0).Child("flavors").Index(0).Child("resources").Index(0).Child("lendingLimit"), "1", "must be nil when parent is empty"),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotErr := validateCohort(tc.cohort)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue")); diff != "" {
				t.Errorf("ValidateResources() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRootCohortFairSharingValidation(t *testing.T) {
	modePath := field.NewPath("spec", "fairSharing", "mode")
	cases := map[string]struct {
		featureGate bool
		old         *kueue.Cohort
		cohort      *kueue.Cohort
		wantErr     field.ErrorList
	}{
		"root enables fair sharing": {
			featureGate: true,
			cohort:      utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
		},
		"root disables fair sharing": {
			featureGate: true,
			cohort:      utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
		},
		"unconfigured child inherits the root": {
			featureGate: true,
			cohort:      utiltestingapi.MakeCohort("child").Parent("root").Obj(),
		},
		"child cannot override the root": {
			featureGate: true,
			cohort:      utiltestingapi.MakeCohort("child").Parent("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			wantErr:     field.ErrorList{field.Forbidden(modePath, "may only be set on a root Cohort")},
		},
		"moving a configured root requires removing its override": {
			featureGate: true,
			old:         utiltestingapi.MakeCohort("child").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			cohort:      utiltestingapi.MakeCohort("child").Parent("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			wantErr:     field.ErrorList{field.Forbidden(modePath, "may only be set on a root Cohort")},
		},
		"root can move after removing its override": {
			featureGate: true,
			old:         utiltestingapi.MakeCohort("child").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			cohort:      utiltestingapi.MakeCohort("child").Parent("root").Obj(),
		},
		"unknown mode is rejected": {
			featureGate: true,
			cohort:      utiltestingapi.MakeCohort("root").FairSharingMode("Unknown").Obj(),
			wantErr: field.ErrorList{
				field.NotSupported(modePath, kueue.CohortFairSharingMode("Unknown"), []kueue.CohortFairSharingMode{kueue.CohortFairSharingEnabled, kueue.CohortFairSharingDisabled}),
			},
		},
		"gate off rejects a new override": {
			cohort:  utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			wantErr: field.ErrorList{field.Forbidden(modePath, "requires the RootCohortFairSharing feature gate")},
		},
		"gate off rejects adding an override on update": {
			old:     utiltestingapi.MakeCohort("root").Obj(),
			cohort:  utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			wantErr: field.ErrorList{field.Forbidden(modePath, "requires the RootCohortFairSharing feature gate")},
		},
		"gate off permits retaining an override": {
			old:    utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			cohort: utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
		},
		"gate off rejects changing an override": {
			old:     utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			cohort:  utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			wantErr: field.ErrorList{field.Forbidden(modePath, "requires the RootCohortFairSharing feature gate")},
		},
		"gate off permits removing an override": {
			old:    utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			cohort: utiltestingapi.MakeCohort("root").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RootCohortFairSharing, tc.featureGate)
			ctx, _ := utiltesting.ContextWithLog(t)
			wh := &CohortWebhook{}
			var gotErr error
			if tc.old == nil {
				_, gotErr = wh.ValidateCreate(ctx, tc.cohort)
			} else {
				_, gotErr = wh.ValidateUpdate(ctx, tc.old, tc.cohort)
			}
			var gotErrors field.ErrorList
			if gotErr != nil {
				var aggregate utilerrors.Aggregate
				if !errors.As(gotErr, &aggregate) {
					t.Fatalf("expected aggregate of field errors, got %T: %v", gotErr, gotErr)
				}
				for _, err := range aggregate.Errors() {
					var fieldError *field.Error
					if !errors.As(err, &fieldError) {
						t.Fatalf("expected field error, got %T: %v", err, err)
					}
					gotErrors = append(gotErrors, fieldError)
				}
			}
			if diff := cmp.Diff(tc.wantErr, gotErrors, cmpopts.IgnoreFields(field.Error{}, "Detail")); diff != "" {
				t.Errorf("validation errors (-want,+got):\n%s", diff)
			}
		})
	}
}
