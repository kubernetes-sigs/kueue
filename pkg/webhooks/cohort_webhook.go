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
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

type CohortWebhook struct{}

func setupWebhookForCohort(mgr ctrl.Manager, roleTracker *roletracker.RoleTracker) error {
	return ctrl.NewWebhookManagedBy(mgr, &kueue.Cohort{}).
		WithValidator(&CohortWebhook{}).
		WithLogConstructor(roletracker.WebhookLogConstructor(roleTracker)).
		Complete()
}

func (w *CohortWebhook) Default(context.Context, runtime.Object) error {
	return nil
}

//+kubebuilder:webhook:path=/validate-kueue-x-k8s-io-v1beta2-cohort,mutating=false,failurePolicy=fail,sideEffects=None,groups=kueue.x-k8s.io,resources=cohorts,verbs=create;update,versions=v1beta2,name=vcohort.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*kueue.Cohort] = &CohortWebhook{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *CohortWebhook) ValidateCreate(ctx context.Context, cohort *kueue.Cohort) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("cohort-webhook")
	log.V(5).Info("Validating Cohort create")
	return nil, append(validateCohort(cohort), validateCohortFairSharingGate(nil, cohort)...).ToAggregate()
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *CohortWebhook) ValidateUpdate(ctx context.Context, old, cohort *kueue.Cohort) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("cohort-webhook")
	log.V(5).Info("Validating Cohort update")
	return nil, append(validateCohort(cohort), validateCohortFairSharingGate(old, cohort)...).ToAggregate()
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (w *CohortWebhook) ValidateDelete(_ context.Context, _ *kueue.Cohort) (admission.Warnings, error) {
	return nil, nil
}

func validateCohort(cohort *kueue.Cohort) field.ErrorList {
	path := field.NewPath("spec")
	config := validationConfig{
		hasParent:                        cohort.Spec.ParentName != "",
		enforceNominalGreaterThanLending: false,
	}
	var allErrs field.ErrorList

	if fs := cohort.Spec.FairSharing; fs != nil {
		allErrs = append(allErrs, validateFairSharing(&fs.FairSharing, path.Child("fairSharing"))...)
		if fs.Mode != nil && *fs.Mode != kueue.CohortFairSharingEnabled && *fs.Mode != kueue.CohortFairSharingDisabled {
			allErrs = append(allErrs, field.NotSupported(path.Child("fairSharing", "mode"), *fs.Mode, []kueue.CohortFairSharingMode{kueue.CohortFairSharingEnabled, kueue.CohortFairSharingDisabled}))
		}
		if fs.Mode != nil && config.hasParent {
			allErrs = append(allErrs, field.Forbidden(path.Child("fairSharing", "mode"), "may only be set on a root Cohort"))
		}
	}
	allErrs = append(allErrs, validateResourceGroups(cohort.Spec.ResourceGroups, config, path.Child("resourceGroups"), true)...)
	return allErrs
}

func validateCohortFairSharingGate(old, cohort *kueue.Cohort) field.ErrorList {
	fs := cohort.Spec.FairSharing
	if features.Enabled(features.RootCohortFairSharing) || fs == nil || fs.Mode == nil {
		return nil
	}
	if old != nil && old.Spec.FairSharing != nil && old.Spec.FairSharing.Mode != nil && *old.Spec.FairSharing.Mode == *fs.Mode {
		return nil
	}
	return field.ErrorList{field.Forbidden(field.NewPath("spec", "fairSharing", "mode"), "requires the RootCohortFairSharing feature gate")}
}
