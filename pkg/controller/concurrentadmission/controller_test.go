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

package concurrentadmission

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

var (
	workloadCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(
			kueue.Workload{}, "TypeMeta", "ObjectMeta.ResourceVersion", "ObjectMeta.UID", "Status.AccumulatedPastExecutionTimeSeconds", "Status.SchedulingStats",
		),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.PreemptionGateState{}, "LastTransitionTime"),
		cmpopts.SortSlices(func(a, b kueue.Workload) bool { return a.Name < b.Name }),
		cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
	}
)

// blockedOnPreemptionCondition returns a WorkloadBlockedOnPreemptionGates=True
// condition with the given signal time. The scheduler stamps this condition when
// a Variant needs preemption but its gate is still closed.
func blockedOnPreemptionCondition(t time.Time) metav1.Condition {
	return metav1.Condition{
		Type:               kueue.WorkloadBlockedOnPreemptionGates,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.PreemptionGated,
		Message:            "Workload requires preemption, but it's gated",
		LastTransitionTime: metav1.NewTime(t),
	}
}

func evaluatedForAdmissionCondition(t time.Time) metav1.Condition {
	return metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadPending, //nolint:staticcheck // SA1019: legacy reason
		Message:            "Workload does not fit",
		LastTransitionTime: metav1.NewTime(t),
	}
}

// pendingEvaluationCondition returns a WorkloadQuotaReserved=False/PendingEvaluation
// condition with the given signal time. The Workload controller stamps it during a
// Variant's first reconciliation when UnadmittedWorkloadsExplicitStatus is enabled.
func pendingEvaluationCondition(t time.Time) metav1.Condition {
	return metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
		Message:            "Workload is pending evaluation in the scheduling queue",
		LastTransitionTime: metav1.NewTime(t),
	}
}

func caGate() kueue.PreemptionGate {
	return kueue.PreemptionGate{Name: constants.ConcurrentAdmissionPreemptionGate}
}

func caGateState(position kueue.PreemptionGatePosition, t time.Time) kueue.PreemptionGateState {
	return kueue.PreemptionGateState{
		Name:               constants.ConcurrentAdmissionPreemptionGate,
		Position:           position,
		LastTransitionTime: metav1.NewTime(t),
	}
}

func TestReconcile(t *testing.T) {
	// fakeNow seeds the reconciler's fake clock below. Gate timestamps that feed
	// the preemption-timeout computation are expressed relative to it so that
	// clock.Since(gateTime) is exact. It is truncated to whole seconds because
	// gate LastTransitionTimes are stored at second granularity (metav1.Time
	// round-trips through RFC3339), and the fake clock's now must match that to
	// avoid a sub-second remainder.
	fakeNow := metav1.Now().Rfc3339Copy().Time

	// otherGate is a non-ConcurrentAdmission preemption gate used to verify that
	// generated variants inherit the parent's gates alongside the CA gate.
	otherGate := kueue.PreemptionGate{Name: "other-gate"}

	defaultCQ := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
		Obj()
	defaultLQ := utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()

	migrationCQ := utiltestingapi.MakeClusterQueue("cq-migration").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("reservation").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		LastAcceptableFlavorName("reservation").
		Obj()
	migrationLQ := utiltestingapi.MakeLocalQueue("lq-migration", "default").ClusterQueue("cq-migration").Obj()

	migrationCQNoConstraint := utiltestingapi.MakeClusterQueue("cq-migration-no-constraint").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("reservation").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
		Obj()
	migrationLQNoConstraint := utiltestingapi.MakeLocalQueue("lq-migration-no-constraint", "default").ClusterQueue("cq-migration-no-constraint").Obj()

	retainFirstAdmissionCQ := utiltestingapi.MakeClusterQueue("cq-hold").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("reservation").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionRetainFirstAdmission).
		Obj()
	retainFirstAdmissionLQ := utiltestingapi.MakeLocalQueue("lq-hold", "default").ClusterQueue("cq-hold").Obj()

	spotOnlyCQ := utiltestingapi.MakeClusterQueue("cq-spot-only").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
		Obj()
	spotOnlyLQ := utiltestingapi.MakeLocalQueue("lq-spot-only", "default").ClusterQueue("cq-spot-only").Obj()

	noPolicyCQ := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
		).
		Obj()
	noPolicyLQ := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()

	nilModeCQ := utiltestingapi.MakeClusterQueue("cq-nil-mode").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("reservation").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		Obj()
	nilModeCQ.Spec.ConcurrentAdmissionPolicy = &kueue.ConcurrentAdmissionPolicy{
		Migration: kueue.ConcurrentAdmissionMigration{},
	}
	nilModeLQ := utiltestingapi.MakeLocalQueue("lq-nil-mode", "default").ClusterQueue("cq-nil-mode").Obj()

	emptyModeCQ := utiltestingapi.MakeClusterQueue("cq-empty-mode").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("reservation").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
		).
		Obj()
	emptyModeCQ.Spec.ConcurrentAdmissionPolicy = &kueue.ConcurrentAdmissionPolicy{
		Migration: kueue.ConcurrentAdmissionMigration{
			Mode: new(kueue.ConcurrentAdmissionMigrationMode("")),
		},
	}
	emptyModeLQ := utiltestingapi.MakeLocalQueue("lq-empty-mode", "default").ClusterQueue("cq-empty-mode").Obj()

	// readyCheck returns a Ready admission check state carrying pod set updates
	// which identify the flavor of the Variant it was set on.
	readyCheck := func(name kueue.AdmissionCheckReference, flavor string) kueue.AdmissionCheckState {
		return kueue.AdmissionCheckState{
			Name:               name,
			State:              kueue.CheckStateReady,
			LastTransitionTime: metav1.NewTime(fakeNow),
			Message:            "Ready on " + flavor,
			PodSetUpdates: []kueue.PodSetUpdate{{
				Name:         kueue.DefaultPodSetName,
				Labels:       map[string]string{"flavor-label": flavor},
				Annotations:  map[string]string{"flavor-annotation": flavor},
				NodeSelector: map[string]string{"flavor-selector": flavor},
				Tolerations: []corev1.Toleration{{
					Key:      "flavor-taint",
					Operator: corev1.TolerationOpEqual,
					Value:    flavor,
					Effect:   corev1.TaintEffectNoSchedule,
				}},
			}},
		}
	}

	queuedParent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-spot-only").Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 3).Request(corev1.ResourceCPU, "100m").Obj())
	reservedVariant := utiltestingapi.MakeWorkload("wl-variant-spot", "default").
		Queue("lq-spot-only").AllowedFlavors("spot").PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
		PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).
		SimpleReserveQuota("cq-spot-only", "spot", fakeNow)

	deleteConflict := apierrors.NewConflict(kueue.Resource("workloads"), "wl-variant-spot", errors.New("concurrent update"))
	testCases := map[string]struct {
		interceptors         interceptor.Funcs
		wantError            error
		parentWorkload       *kueue.Workload
		variantWorkloads     []kueue.Workload
		wantParentWorkload   *kueue.Workload
		wantVariantWorkloads []kueue.Workload
		wantEvents           []utiltesting.EventRecord
		wantResult           reconcile.Result
		req                  reconcile.Request
	}{
		"stale reserved variant is deleted instead of promoting its admission": {
			parentWorkload:     queuedParent.Clone().Obj(),
			variantWorkloads:   []kueue.Workload{*reservedVariant.Clone().AdmittedAt(true, fakeNow).Obj()},
			wantParentWorkload: queuedParent.Clone().Obj(),
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
				EventType: corev1.EventTypeNormal, Reason: ReasonDeletedVariant,
				Message: `Variant Workload "default/wl-variant-spot" deleted; reserved resource request no longer matches the parent`,
			}},
		},
		"stale reservation waiting on checks is deleted": {
			parentWorkload:     queuedParent.Clone().Obj(),
			variantWorkloads:   []kueue.Workload{*reservedVariant.Clone().Obj()},
			wantParentWorkload: queuedParent.Clone().Obj(),
			wantEvents: []utiltesting.EventRecord{{
				Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
				EventType: corev1.EventTypeNormal, Reason: ReasonDeletedVariant,
				Message: `Variant Workload "default/wl-variant-spot" deleted; reserved resource request no longer matches the parent`,
			}},
		},
		"matching reservation is retained": {
			parentWorkload:       queuedParent.Clone().PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).Obj(),
			variantWorkloads:     []kueue.Workload{*reservedVariant.Clone().Obj()},
			wantParentWorkload:   queuedParent.Clone().PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).Obj(),
			wantVariantWorkloads: []kueue.Workload{*reservedVariant.Clone().Obj()},
		},
		"equivalent CPU quantity representations keep a matching reservation": {
			parentWorkload:       queuedParent.Clone().PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).Obj(),
			variantWorkloads:     []kueue.Workload{*reservedVariant.Clone().PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "0.1").Obj()).Obj()},
			wantParentWorkload:   queuedParent.Clone().PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).Obj(),
			wantVariantWorkloads: []kueue.Workload{*reservedVariant.Clone().PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "0.1").Obj()).Obj()},
		},
		"deleting candidate is not promoted while an external finalizer remains": {
			parentWorkload: queuedParent.Clone().Obj(),
			variantWorkloads: []kueue.Workload{*reservedVariant.Clone().AdmittedAt(true, fakeNow).
				DeletionTimestamp(fakeNow).Finalizers("example.com/cleanup").Obj()},
			wantParentWorkload: queuedParent.Clone().Obj(),
			wantVariantWorkloads: []kueue.Workload{*reservedVariant.Clone().AdmittedAt(true, fakeNow).
				DeletionTimestamp(fakeNow).Finalizers("example.com/cleanup").Obj()},
		},
		"parent holding quota keeps its reserved variant despite a spec difference": {
			parentWorkload:       queuedParent.Clone().SimpleReserveQuota("cq-spot-only", "spot", fakeNow).AdmittedAt(true, fakeNow).Obj(),
			variantWorkloads:     []kueue.Workload{*reservedVariant.Clone().AdmittedAt(true, fakeNow).Obj()},
			wantParentWorkload:   queuedParent.Clone().SimpleReserveQuota("cq-spot-only", "spot", fakeNow).AdmittedAt(true, fakeNow).Obj(),
			wantVariantWorkloads: []kueue.Workload{*reservedVariant.Clone().AdmittedAt(true, fakeNow).Obj()},
		},
		"delete conflict leaves stale candidate unpromoted for the next reconcile": {
			parentWorkload:       queuedParent.Clone().Obj(),
			variantWorkloads:     []kueue.Workload{*reservedVariant.Clone().UID("old-variant").AdmittedAt(true, fakeNow).Obj()},
			wantParentWorkload:   queuedParent.Clone().Obj(),
			wantVariantWorkloads: []kueue.Workload{*reservedVariant.Clone().UID("old-variant").AdmittedAt(true, fakeNow).Obj()},
			interceptors: interceptor.Funcs{Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				options := &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(options)
				}
				if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != obj.GetUID() ||
					options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != obj.GetResourceVersion() {
					return errors.New("missing UID or resourceVersion delete precondition")
				}
				return deleteConflict
			}},
			wantError: deleteConflict,
		},
		"workload not found": {
			req: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: "default",
					Name:      "non-existing",
				},
			},
		},
		"workload is not parent or variant": {
			parentWorkload:     utiltestingapi.MakeWorkload("wl", "default").Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl", "default").Obj(),
		},
		"parent workload without variants creates them": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot-a2342", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", ""). // UID is ignored in cmp
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand-480a3", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-spot-a2342" created`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand-480a3" created`,
				},
			},
		},
		"deleting parent workload without variants; does not create them": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Finalizers(kueue.ResourceInUseFinalizerName).
				DeletionTimestamp(fakeNow).
				Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Finalizers(kueue.ResourceInUseFinalizerName).
				DeletionTimestamp(fakeNow).
				Obj(),
		},
		"finished parent workload without variants; does not create them": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
		},
		"finished and deleting parent workload; finishes its variants": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Finalizers(kueue.ResourceInUseFinalizerName).
				DeletionTimestamp(fakeNow).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Finalizers(kueue.ResourceInUseFinalizerName).
				DeletionTimestamp(fakeNow).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  "Succeeded",
						Message: "Job finished successfully",
					}).
					Obj(),
			},
		},
		"finished parent workload with an evicted variant; finishes the variant without evicting the parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
				AdmittedAt(true, fakeNow).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Preempted",
					}).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
				AdmittedAt(true, fakeNow).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Preempted",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  "Succeeded",
						Message: "Job finished successfully",
					}).
					Obj(),
			},
		},
		"parent workload whose name has no separator creates variants": {
			parentWorkload: utiltestingapi.MakeWorkload("wl", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot-c405a", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand-cba55", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-spot-c405a" created`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand-cba55" created`,
				},
			},
		},
		"parent workload with missing variants; creates missing": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", ""). // UID is ignored in cmp
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", ""). // UID is ignored in cmp
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand-480a3", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand-480a3" created`,
				},
			},
		},
		"flavor removed from ClusterQueue; variant is deleted": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				// "stale" is not part of the "cq" ClusterQueue's resource group anymore.
				*utiltestingapi.MakeWorkload("wl-variant-stale", "default").
					Queue("lq").
					AllowedFlavors("stale").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-stale" deleted; flavor "stale" no longer in ClusterQueue`,
				},
			},
		},
		"admitted variant's flavor removed; variant deleted and parent evicted": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			variantWorkloads: []kueue.Workload{
				// The admitted variant runs on "on-demand", which cq-spot-only no longer offers.
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-spot-only").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "ConcurrentAdmission",
					Message: "No variant is running",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand" deleted; flavor "on-demand" no longer in ClusterQueue`,
				},
			},
		},
		"admitted flavor removed with surviving variant already admitted": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			variantWorkloads: []kueue.Workload{
				// The admitted variant runs on "on-demand", which cq-spot-only no longer offers.
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-spot-only").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "ConcurrentAdmission",
					Message: "The admitted flavor is no longer in the ClusterQueue",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand" deleted; flavor "on-demand" no longer in ClusterQueue`,
				},
			},
		},
		"admitted flavor removed with stale variant already deleted": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "ConcurrentAdmission",
					Message: "The admitted flavor is no longer in the ClusterQueue",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Obj(),
			},
		},
		"admitted flavor removed preserves existing parent eviction": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", fakeNow).
				AdmittedAt(true, fakeNow).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(fakeNow),
					Reason:             "VariantEvicted",
					Message:            "Admitted variant was evicted",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-spot-only", "on-demand", fakeNow).
				AdmittedAt(true, fakeNow).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(fakeNow),
					Reason:             "VariantEvicted",
					Message:            "Admitted variant was evicted",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-spot-only", "spot", fakeNow).
					AdmittedAt(true, fakeNow).
					Obj(),
			},
		},
		"deleting the variant holding the open preemption gate opens the next one's gate": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				// on-demand holds an open gate whose preemption timeout has NOT elapsed
				// (opened at fakeNow), so the spot gate would normally stay closed.
				// cq-spot-only no longer offers on-demand, so this variant is deleted.
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-spot-only").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow)).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-spot-only").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				// on-demand deleted; spot's gate is opened even though on-demand's gate
				// had not yet timed out, because the gate holder is gone.
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-spot-only").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow)).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand" deleted; flavor "on-demand" no longer in ClusterQueue`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonPreemptionUngatedVariant,
					Message:   `Opened preemption gate for variant workload "default/wl-variant-spot"`,
				},
			},
			wantResult: reconcile.Result{RequeueAfter: preemptionTimeout},
		},
		"ungates the next-preferred variant once the open gate's preemption timeout elapses": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				// on-demand is the most-preferred flavor and already holds an open
				// gate, but its preemption timeout has elapsed (opened > preemptionTimeout ago).
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-preemptionTimeout))).
					Condition(blockedOnPreemptionCondition(metav1.Now().Time)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(metav1.Now().Time)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-preemptionTimeout))).
					Condition(blockedOnPreemptionCondition(metav1.Now().Time)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, metav1.Now().Time)).
					Condition(blockedOnPreemptionCondition(metav1.Now().Time)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonPreemptionUngatedVariant,
					Message:   `Opened preemption gate for variant workload "default/wl-variant-spot"`,
				},
			},
			wantResult: reconcile.Result{RequeueAfter: preemptionTimeout},
		},
		"blocked variant has its preemption gate opened; non-blocked variant stays closed": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionClosed, fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow)).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionClosed, fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonPreemptionUngatedVariant,
					Message:   `Opened preemption gate for variant workload "default/wl-variant-on-demand"`,
				},
			},
			wantResult: reconcile.Result{RequeueAfter: preemptionTimeout},
		},
		"no variant requires preemption; no gate is opened": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionClosed, fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionClosed, fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionClosed, fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionClosed, fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
		},
		"waits for a more-preferred variant to be evaluated before ungating a lower-preference variant": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
		},
		"waits for a more-preferred variant that is still pending evaluation": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(pendingEvaluationCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(pendingEvaluationCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
		},
		"the most-preferred blocked variant is selected for ungating": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow)).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonPreemptionUngatedVariant,
					Message:   `Opened preemption gate for variant workload "default/wl-variant-on-demand"`,
				},
			},
			wantResult: reconcile.Result{RequeueAfter: preemptionTimeout},
		},
		"a recently opened gate defers ungating the next variant until the timeout": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-time.Minute))).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-time.Minute))).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantResult: reconcile.Result{RequeueAfter: preemptionTimeout - time.Minute},
		},
		"the latest open-gate time among variants determines the wait": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-4*time.Minute))).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-time.Minute))).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-4*time.Minute))).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					PreemptionGateStates(caGateState(kueue.PreemptionGatePositionOpen, fakeNow.Add(-time.Minute))).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					Condition(blockedOnPreemptionCondition(fakeNow)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantResult: reconcile.Result{RequeueAfter: preemptionTimeout - time.Minute},
		},
		"parent with a pre-existing preemption gate; created variants inherit it plus the ConcurrentAdmission gate": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				PreemptionGates(otherGate).
				Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				PreemptionGates(otherGate).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot-a2342", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(otherGate, caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand-480a3", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(otherGate, caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-spot-a2342" created`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonCreatedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand-480a3" created`,
				},
			},
		},
		"admitted variant syncs admission to parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
		},
		"admitted variant replaces the leftover Ready admission checks of parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Request(corev1.ResourceCPU, "1").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				AdmissionCheck(readyCheck("ac", "on-demand")).
				AdmissionCheck(readyCheck("ac-on-demand", "on-demand")).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					AdmissionCheck(readyCheck("ac", "spot")).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Request(corev1.ResourceCPU, "1").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq",
				}).
				AdmissionCheck(readyCheck("ac", "spot")).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					AdmissionCheck(readyCheck("ac", "spot")).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
		},
		"no variant admitted; parent without quota reservation; reset leftover Ready admission checks of parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				AdmissionCheck(readyCheck("ac", "spot")).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:               "ac",
					State:              kueue.CheckStatePending,
					LastTransitionTime: metav1.NewTime(fakeNow),
					Message:            "Reset to Pending after eviction. Previously: Ready",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
		},
		"no variant admitted; parent admitted; evict parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "ConcurrentAdmission",
					Message: "No variant is running",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
		},
		"admitted variant evicted; parent has quota; evict parent and wait": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Evicted by preemption",
					}).
					Active(true).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "VariantEvicted",
					Message: "Admitted variant was evicted",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Evicted by preemption",
					}).
					Active(true).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
		},
		"admitted variant evicted; parent has no quota reservation; clear variant reservation": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Evicted by preemption",
					}).
					Active(true).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  "Pending",
						Message: "Evicted by preemption",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionFalse,
						Reason:  "NoReservation",
						Message: "The workload has no reservation",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPreemption,
						Message: "Evicted by preemption",
					}).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadRequeued,
						Status:  metav1.ConditionTrue,
						Reason:  "Preempted",
						Message: "Evicted by preemption",
					}).
					Active(true).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(true).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonActivatedVariant,
					Message:   "Variant Workload activated due to no other Variant being admitted",
				},
			},
		},
		"with minTargetFlavor=reservation, variant admitted on spot, deactivate on-demand": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-migration", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-migration",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being below lastAcceptableFlavor: "reservation" and another Variant admitted "default/wl-variant-spot"`,
				},
			},
		},
		"with minTargetFlavor=reservation, variant admitted on on-demand, deactivate spot": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-migration", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "on-demand",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-on-demand is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-migration",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being below lastAcceptableFlavor: "reservation" and another Variant admitted "default/wl-variant-on-demand"`,
				},
			},
		},
		"with minTargetFlavor=reservation, variant admitted on reservation, deactivate spot and on-demand": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration", "reservation", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-migration", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "reservation",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-reservation is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-migration",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration", "reservation", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being below lastAcceptableFlavor: "reservation" and another Variant admitted "default/wl-variant-reservation"`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being below lastAcceptableFlavor: "reservation" and another Variant admitted "default/wl-variant-reservation"`,
				},
			},
		},
		"without minTargetFlavor, variant admitted on spot, nothing deactivated": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration-no-constraint", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-migration-no-constraint", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-migration-no-constraint",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration-no-constraint", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
		},
		"nil migration mode defaults to TryPreferredFlavors, variant admitted on spot, nothing deactivated": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-nil-mode").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-nil-mode").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-nil-mode").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-nil-mode").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-nil-mode", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-nil-mode").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-nil-mode", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-nil-mode",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-nil-mode").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-nil-mode").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-nil-mode").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-nil-mode", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
		},
		"empty migration mode defaults to TryPreferredFlavors, variant admitted on spot, nothing deactivated": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-empty-mode").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-empty-mode").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-empty-mode").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-empty-mode").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-empty-mode", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-empty-mode").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-empty-mode", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-empty-mode",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-empty-mode").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-empty-mode").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-empty-mode").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-empty-mode", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
		},
		"without minTargetFlavor, variant admitted on on-demand, deactivate spot": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration-no-constraint", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-migration-no-constraint", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "on-demand",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-on-demand is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-migration-no-constraint",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration-no-constraint", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being lower priority than admitted Variant "default/wl-variant-on-demand"`,
				},
			},
		},
		"without minTargetFlavor, variant admitted on reservation, deactivate spot and on-demand": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration-no-constraint", "reservation", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-migration-no-constraint").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-migration-no-constraint", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "reservation",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-reservation is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-migration-no-constraint",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-migration-no-constraint", "reservation", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-migration-no-constraint").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being lower priority than admitted Variant "default/wl-variant-reservation"`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to being lower priority than admitted Variant "default/wl-variant-reservation"`,
				},
			},
		},
		"RetainFirstAdmission, variant admitted on spot, deactivate reservation and on-demand": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-hold").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-hold").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-hold").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-hold").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-hold", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-hold").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Admission(utiltestingapi.MakeAdmission("cq-hold", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-hold",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-reservation", "default").
					Queue("lq-hold").
					AllowedFlavors("reservation").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-hold").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq-hold").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-hold", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-reservation"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to RetainFirstAdmission: another Variant "default/wl-variant-spot" is admitted`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to RetainFirstAdmission: another Variant "default/wl-variant-spot" is admitted`,
				},
			},
		},
		"parent marked finished, mark all variants finished": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Request(corev1.ResourceCPU, "1").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  "Succeeded",
						Message: "Job finished successfully",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:    kueue.WorkloadFinished,
						Status:  metav1.ConditionTrue,
						Reason:  "Succeeded",
						Message: "Job finished successfully",
					}).
					Obj(),
			},
		},
		"parent is not active, propagating deactivation to all variants": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Active(false).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Active(false).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Active(false).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-spot"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to Parent Workload "default/wl-12345" not active`,
				},
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-variant-on-demand"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeactivatedVariant,
					Message:   `Variant Workload deactivated due to Parent Workload "default/wl-12345" not active`,
				},
			},
		},
		"parent changes WaitForPodsReady from False to True, syncs to admitted variant": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionTrue,
					Reason:  "PodsReady",
					Message: "Pods are ready",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  "PodsNotReady",
						Message: "Pods are not ready",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionTrue,
					Reason:  "PodsReady",
					Message: "Pods are ready",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  "PodsReady",
						Message: "Pods are ready",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
		},
		"parent changes WaitForPodsReady from True to False, syncs to admitted variant": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  "PodsNotReady",
					Message: "Pods are not ready",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  "PodsReady",
						Message: "Pods are ready",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "spot", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  "PodsNotReady",
					Message: "Pods are not ready",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  "PodsNotReady",
						Message: "Pods are not ready",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
		},
		"parent not admitted, variant admitted, parent changes WaitForPodsReady from True to False, syncs to variant and admits parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  "PodsNotReady",
					Message: "Pods are not ready",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  "PodsReady",
						Message: "Pods are ready",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(kueue.PodSetAssignment{
						Name: "main",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "spot",
						},
						Count:         new(int32(1)),
						ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).Obj()).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-spot is admitted",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  "PodsNotReady",
					Message: "Pods are not ready",
				}).
				Obj(),
			wantVariantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-spot", "default").
					Queue("lq").
					AllowedFlavors("spot").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq", "spot", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  "PodsNotReady",
						Message: "Pods are not ready",
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq").
					AllowedFlavors("on-demand").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
		},
		"ConcurrentAdmissionPolicy removed; parent and variant both admitted, parent left alone, variant deleted, parent label removed": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-no-policy").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			wantVariantWorkloads: nil,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand" deleted; ConcurrentAdmission is no longer enabled for this ClusterQueue`,
				},
			},
		},
		"ConcurrentAdmissionPolicy removed; admitted variant promoted onto not-yet-admitted parent": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-no-policy").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
					AdmittedAt(true, metav1.Now().Time).
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "Quota reserved in ClusterQueue cq-no-policy",
				}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionTrue,
					Reason:  "Admitted",
					Message: "The variant wl-variant-on-demand is admitted",
				}).
				Obj(),
			wantVariantWorkloads: nil,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand" deleted; ConcurrentAdmission is no longer enabled for this ClusterQueue`,
				},
			},
		},
		"ConcurrentAdmissionPolicy removed; finished parent, variant deleted, parent label removed": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			variantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
					Queue("lq-no-policy").
					AllowedFlavors("on-demand").
					Request(corev1.ResourceCPU, "1").
					PreemptionGates(caGate()).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").
					Obj(),
			},
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Request(corev1.ResourceCPU, "1").
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			wantVariantWorkloads: nil,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: "default", Name: "wl-12345"},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonDeletedVariant,
					Message:   `Variant Workload "default/wl-variant-on-demand" deleted; ConcurrentAdmission is no longer enabled for this ClusterQueue`,
				},
			},
		},
		"ConcurrentAdmissionPolicy removed; admitted parent with externally emptied variants is evicted and parent label removed": {
			parentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				UID("wl-12345-uid").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Obj(),
			wantParentWorkload: utiltestingapi.MakeWorkload("wl-12345", "default").
				Queue("lq-no-policy").
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq-no-policy", "on-demand", metav1.Now().Time).
				AdmittedAt(true, metav1.Now().Time).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "ConcurrentAdmissionDisabled",
					Message: "ConcurrentAdmission is no longer enabled for this ClusterQueue",
				}).
				Obj(),
		},
	}

	deletingRemoved := testCases["flavor removed from ClusterQueue; variant is deleted"]
	deletingRemoved.variantWorkloads = append([]kueue.Workload(nil), deletingRemoved.variantWorkloads...)
	for i := range deletingRemoved.variantWorkloads {
		v := deletingRemoved.variantWorkloads[i].DeepCopy()
		if concurrentadmission.GetVariantFlavor(v) == "stale" {
			v.DeletionTimestamp = new(metav1.NewTime(fakeNow))
			v.Finalizers = []string{kueue.ResourceInUseFinalizerName}
		}
		deletingRemoved.variantWorkloads[i] = *v
	}
	testCases["removed flavor still finalizes a deleting variant"] = deletingRemoved

	for _, state := range []string{"missing", "deleting", "evaluated"} {
		tc := testCases["waits for a more-preferred variant that is still pending evaluation"]
		preferred := tc.variantWorkloads[0].DeepCopy()
		preferred.Status.Conditions = []metav1.Condition{evaluatedForAdmissionCondition(fakeNow)}
		preferred.Status.Conditions[0].Reason = kueue.WorkloadQuotaReservedReasonWaitingForQuota
		candidate := tc.variantWorkloads[1].DeepCopy()
		tc.variantWorkloads = []kueue.Workload{*preferred, *candidate}
		tc.wantVariantWorkloads = []kueue.Workload{*preferred.DeepCopy(), *candidate.DeepCopy()}

		switch state {
		case "missing":
			tc.variantWorkloads = []kueue.Workload{*candidate}
			tc.wantVariantWorkloads[0] = *utiltestingapi.MakeWorkload("wl-variant-on-demand-480a3", "default").
				Queue("lq").AllowedFlavors("on-demand").PreemptionGates(caGate()).
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "").Obj()
			tc.wantEvents = []utiltesting.EventRecord{{
				Key:       client.ObjectKeyFromObject(tc.parentWorkload),
				EventType: corev1.EventTypeNormal,
				Reason:    ReasonCreatedVariant,
				Message:   `Variant Workload "default/wl-variant-on-demand-480a3" created`,
			}}
		case "deleting":
			preferred.DeletionTimestamp = new(metav1.NewTime(fakeNow))
			preferred.Finalizers = []string{"example.com/retain"}
			tc.variantWorkloads[0] = *preferred
			tc.wantVariantWorkloads[0] = *preferred.DeepCopy()
		case "evaluated":
			tc.wantVariantWorkloads[1].Status.PreemptionGates = []kueue.PreemptionGateState{
				caGateState(kueue.PreemptionGatePositionOpen, fakeNow),
			}
			tc.wantEvents = []utiltesting.EventRecord{{
				Key:       client.ObjectKeyFromObject(candidate),
				EventType: corev1.EventTypeNormal,
				Reason:    ReasonPreemptionUngatedVariant,
				Message:   `Opened preemption gate for variant workload "default/wl-variant-spot"`,
			}}
			tc.wantResult = reconcile.Result{RequeueAfter: preemptionTimeout}
		}
		testCases["preemption gate selection with a "+state+" preferred variant"] = tc
	}

	scenarios := []map[featuregate.Feature]bool{
		{
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for name, tc := range testCases {
		for _, scenario := range scenarios {
			t.Run(fmt.Sprintf("%s UnadmittedWorkloadsObservability enabled: %t", name, scenario[features.UnadmittedWorkloadsObservability]), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
				features.SetFeatureGatesDuringTest(t, scenario)
				var objects []client.Object
				if tc.parentWorkload != nil {
					objects = append(objects, tc.parentWorkload)
				}
				for i := range tc.variantWorkloads {
					objects = append(objects, &tc.variantWorkloads[i])
				}
				cl := utiltesting.NewClientBuilder().
					WithObjects(objects...).
					WithStatusSubresource(objects...).
					WithInterceptorFuncs(tc.interceptors).
					Build()
				preemptionExpectations := preemptexpectations.New()
				qManager := qcache.NewManagerForUnitTests(cl, nil, qcache.WithPreemptionExpectations(preemptionExpectations))
				roleTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

				cqs := []*kueue.ClusterQueue{
					defaultCQ.DeepCopy(),
					migrationCQ.DeepCopy(),
					migrationCQNoConstraint.DeepCopy(),
					retainFirstAdmissionCQ.DeepCopy(),
					spotOnlyCQ.DeepCopy(),
					noPolicyCQ.DeepCopy(),
					nilModeCQ.DeepCopy(),
					emptyModeCQ.DeepCopy(),
				}
				lqs := []*kueue.LocalQueue{
					defaultLQ.DeepCopy(),
					migrationLQ.DeepCopy(),
					migrationLQNoConstraint.DeepCopy(),
					retainFirstAdmissionLQ.DeepCopy(),
					spotOnlyLQ.DeepCopy(),
					noPolicyLQ.DeepCopy(),
					nilModeLQ.DeepCopy(),
					emptyModeLQ.DeepCopy(),
				}

				for _, cq := range cqs {
					if err := cl.Create(t.Context(), cq); err != nil {
						t.Fatal(err)
					}
					if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
						t.Fatal(err)
					}
				}

				for _, lq := range lqs {
					if err := cl.Create(t.Context(), lq); err != nil {
						t.Fatal(err)
					}
					if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
						t.Fatal(err)
					}
				}

				for i := range tc.variantWorkloads {
					if workload.IsAdmissible(&tc.variantWorkloads[i]) {
						if err := qManager.AddOrUpdateWorkload(t.Context(), ctrl.Log, tc.variantWorkloads[i].DeepCopy()); err != nil {
							t.Fatalf("Failed to add workload to qManager: %v", err)
						}
					}
				}

				r := &variantReconciler{
					logName:     ConcurrentAdmissionController,
					client:      cl,
					queues:      qManager,
					roleTracker: roleTracker,
					clock:       testingclock.NewFakeClock(fakeNow),
					recorder:    &utiltesting.EventRecorder{},
				}

				req := tc.req
				if req.Name == "" && tc.parentWorkload != nil {
					req = reconcile.Request{
						Namespace: tc.parentWorkload.Namespace,
						Name:      tc.parentWorkload.Name,
					}
				}

				got, err := r.Reconcile(t.Context(), req)
				if diff := cmp.Diff(tc.wantError, err, cmpopts.EquateErrors()); diff != "" {
					t.Fatalf("Reconcile() unexpected error (-want +got): %s", diff)
				}
				if diff := cmp.Diff(tc.wantResult, got); diff != "" {
					t.Errorf("Reconcile() unexpected result (-want +got):\n%s", diff)
				}

				if tc.wantParentWorkload != nil {
					var gotParent kueue.Workload
					err := cl.Get(t.Context(), types.NamespacedName{Namespace: tc.wantParentWorkload.Namespace, Name: tc.wantParentWorkload.Name}, &gotParent)
					if err != nil {
						t.Fatal(err)
					}
					if diff := cmp.Diff(tc.wantParentWorkload, &gotParent, workloadCmpOpts); diff != "" {
						t.Errorf("Unexpected parent workload (-want +got):\n%s", diff)
					}
				}

				var allWorkloads kueue.WorkloadList
				if err := cl.List(t.Context(), &allWorkloads, client.InNamespace(tc.req.Namespace)); err != nil {
					t.Fatal(err)
				}

				var gotVariants []kueue.Workload
				for _, wl := range allWorkloads.Items {
					if concurrentadmission.IsVariant(&wl) {
						gotVariants = append(gotVariants, wl)
					}
				}

				wantVariantWorkloads := make([]kueue.Workload, len(tc.wantVariantWorkloads))
				for i := range tc.wantVariantWorkloads {
					wantVariantWorkloads[i] = *tc.wantVariantWorkloads[i].DeepCopy()
					if scenario[features.UnadmittedWorkloadsObservability] {
						cond := apimeta.FindStatusCondition(wantVariantWorkloads[i].Status.Conditions, kueue.WorkloadQuotaReserved)
						if cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == kueue.WorkloadPending { //nolint:staticcheck // SA1019: fallback
							cond.Reason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
						}
					}
				}

				if diff := cmp.Diff(wantVariantWorkloads, gotVariants, workloadCmpOpts); diff != "" {
					t.Errorf("Unexpected variant workloads (-want +got):\n%s", diff)
				}

				gotEvents := r.recorder.(*utiltesting.EventRecorder).RecordedEvents
				if diff := cmp.Diff(tc.wantEvents, gotEvents, cmpopts.SortSlices(utiltesting.SortEvents)); diff != "" {
					t.Errorf("Unexpected events (-want +got):\n%s", diff)
				}
			})
		}
	}
}

func TestFirstCandidateVariant(t *testing.T) {
	now := time.Now()
	blocked := utiltestingapi.MakeWorkload("blocked", "default").
		AllowedFlavors("spot").
		PreemptionGates(caGate()).
		Condition(blockedOnPreemptionCondition(now)).
		Obj()

	testCases := map[string]struct {
		first *kueue.Workload
		want  *kueue.Workload
	}{
		"waits when the preferred variant has no evaluation condition": {
			first: utiltestingapi.MakeWorkload("preferred", "default").
				AllowedFlavors("on-demand").
				PreemptionGates(caGate()).
				Obj(),
		},
		"waits when the preferred variant is only marked pending evaluation": {
			first: utiltestingapi.MakeWorkload("preferred", "default").
				AllowedFlavors("on-demand").
				PreemptionGates(caGate()).
				Condition(pendingEvaluationCondition(now)).
				Obj(),
		},
		"skips a preferred variant with an existing quota reservation condition": {
			first: utiltestingapi.MakeWorkload("preferred", "default").
				AllowedFlavors("on-demand").
				PreemptionGates(caGate()).
				Condition(evaluatedForAdmissionCondition(now)).
				Obj(),
			want: blocked,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got := firstCandidateVariant(ctrl.Log, []*kueue.Workload{tc.first, blocked})
			if got != tc.want {
				t.Errorf("firstCandidateVariant() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClusterQueueFlavorsChanged(t *testing.T) {
	base := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "5").Obj(),
		).Obj()

	flavorAdded := base.DeepCopy()
	flavorAdded.Spec.ResourceGroups[0].Flavors = append(flavorAdded.Spec.ResourceGroups[0].Flavors,
		*utiltestingapi.MakeFlavorQuotas("reservation").Obj())

	flavorRemoved := base.DeepCopy()
	flavorRemoved.Spec.ResourceGroups[0].Flavors = flavorRemoved.Spec.ResourceGroups[0].Flavors[:1]

	flavorsReordered := base.DeepCopy()
	rg := &flavorsReordered.Spec.ResourceGroups[0]
	rg.Flavors[0], rg.Flavors[1] = rg.Flavors[1], rg.Flavors[0]

	quotaOnly := base.DeepCopy()
	quotaOnly.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("99")

	statusOnly := base.DeepCopy()
	statusOnly.Status.PendingWorkloads = 5

	pred := clusterQueueFlavorsChanged()

	updateCases := map[string]struct {
		old  *kueue.ClusterQueue
		new  *kueue.ClusterQueue
		want bool
	}{
		"flavor added":        {old: base, new: flavorAdded, want: true},
		"flavor removed":      {old: base, new: flavorRemoved, want: true},
		"flavors reordered":   {old: base, new: flavorsReordered, want: true},
		"flavors unchanged":   {old: base, new: base.DeepCopy(), want: false},
		"only quota changed":  {old: base, new: quotaOnly, want: false},
		"only status changed": {old: base, new: statusOnly, want: false},
	}
	for name, tc := range updateCases {
		t.Run(name, func(t *testing.T) {
			got := pred.Update(event.TypedUpdateEvent[*kueue.ClusterQueue]{ObjectOld: tc.old, ObjectNew: tc.new})
			if got != tc.want {
				t.Errorf("Update() = %v, want %v", got, tc.want)
			}
		})
	}

	ignoredEventCases := map[string]bool{
		"Create":  pred.Create(event.TypedCreateEvent[*kueue.ClusterQueue]{Object: base}),
		"Delete":  pred.Delete(event.TypedDeleteEvent[*kueue.ClusterQueue]{Object: base}),
		"Generic": pred.Generic(event.TypedGenericEvent[*kueue.ClusterQueue]{Object: base}),
	}
	for name, got := range ignoredEventCases {
		t.Run(name, func(t *testing.T) {
			if got {
				t.Errorf("%s() = true, want false", name)
			}
		})
	}
}

func TestParentsForClusterQueue(t *testing.T) {
	parentWl := func(name, ns, lq string) *kueue.Workload {
		return utiltestingapi.MakeWorkload(name, ns).
			Queue(kueue.LocalQueueName(lq)).
			Label(constants.ConcurrentAdmissionParentLabelKey, "true").
			Obj()
	}
	variantWl := func(name, ns, lq, flavor string) *kueue.Workload {
		return utiltestingapi.MakeWorkload(name, ns).
			Queue(kueue.LocalQueueName(lq)).
			AllowedFlavors(kueue.ResourceFlavorReference(flavor)).
			ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "").
			Obj()
	}
	req := func(name, ns string) reconcile.Request {
		return reconcile.Request{Namespace: ns, Name: name}
	}

	testCases := map[string]struct {
		clusterQueue string
		localQueues  []*kueue.LocalQueue
		workloads    []*kueue.Workload
		want         []reconcile.Request
	}{
		"multiple parents under one ClusterQueue": {
			clusterQueue: "cq",
			localQueues:  []*kueue.LocalQueue{utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()},
			workloads: []*kueue.Workload{
				parentWl("parent-a", "default", "lq"),
				parentWl("parent-b", "default", "lq"),
			},
			want: []reconcile.Request{req("parent-a", "default"), req("parent-b", "default")},
		},
		"parents across namespaces feeding the same ClusterQueue": {
			clusterQueue: "cq",
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("lq", "ns-a").ClusterQueue("cq").Obj(),
				utiltestingapi.MakeLocalQueue("lq", "ns-b").ClusterQueue("cq").Obj(),
			},
			workloads: []*kueue.Workload{
				parentWl("parent-a", "ns-a", "lq"),
				parentWl("parent-b", "ns-b", "lq"),
			},
			want: []reconcile.Request{req("parent-a", "ns-a"), req("parent-b", "ns-b")},
		},
		"non-parent workloads are excluded": {
			clusterQueue: "cq",
			localQueues:  []*kueue.LocalQueue{utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()},
			workloads: []*kueue.Workload{
				parentWl("parent", "default", "lq"),
				variantWl("variant", "default", "lq", "spot"),
				utiltestingapi.MakeWorkload("plain", "default").Queue("lq").Obj(),
			},
			want: []reconcile.Request{req("parent", "default")},
		},
		"workloads of other ClusterQueues are excluded": {
			clusterQueue: "cq",
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj(),
				utiltestingapi.MakeLocalQueue("lq-other", "default").ClusterQueue("cq-other").Obj(),
			},
			workloads: []*kueue.Workload{
				parentWl("parent", "default", "lq"),
				parentWl("parent-other", "default", "lq-other"),
			},
			want: []reconcile.Request{req("parent", "default")},
		},
		"no parents returns nothing": {
			clusterQueue: "cq",
			localQueues:  []*kueue.LocalQueue{utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()},
			workloads:    []*kueue.Workload{utiltestingapi.MakeWorkload("plain", "default").Queue("lq").Obj()},
			want:         nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			var objects []client.Object
			for _, lq := range tc.localQueues {
				objects = append(objects, lq)
			}
			for _, wl := range tc.workloads {
				objects = append(objects, wl)
			}
			cl := utiltesting.NewClientBuilder().WithObjects(objects...).Build()
			r := &variantReconciler{client: cl}

			got := r.parentsForClusterQueue(t.Context(), utiltestingapi.MakeClusterQueue(tc.clusterQueue).Obj())
			if diff := cmp.Diff(tc.want, got, cmpopts.SortSlices(func(a, b reconcile.Request) bool {
				return a.String() < b.String()
			})); diff != "" {
				t.Errorf("parentsForClusterQueue() unexpected requests (-want +got):\n%s", diff)
			}
		})
	}
}

// TestCreateVariantsAlreadyExists checks that createVariants treats an
// already-existing Variant as a no-op instead of a reconcile error.
func TestCreateVariantsAlreadyExists(t *testing.T) {
	parent := utiltestingapi.MakeWorkload("parent-wl", "default").
		Queue("lq").
		Request(corev1.ResourceCPU, "1").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Obj()
	existing := generateVariant(parent, "spot")
	cl := utiltesting.NewClientBuilder().WithObjects(parent, existing).Build()
	r := &variantReconciler{client: cl, recorder: &utiltesting.EventRecorder{}}

	// Empty variants slice so hasVariantWithFlavor is false and Create is attempted.
	err := r.createVariants(t.Context(), parent, nil, []kueue.FlavorQuotas{*utiltestingapi.MakeFlavorQuotas("spot").Obj()})
	if err != nil {
		t.Fatalf("createVariants() with a pre-existing variant should be a no-op, got error: %v", err)
	}

	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(existing), &kueue.Workload{}); err != nil {
		t.Fatalf("pre-existing variant should still exist: %v", err)
	}
}

func TestGenerateVariantDoesNotShareMetadata(t *testing.T) {
	parent := utiltestingapi.MakeWorkload("parent-wl", "default").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Annotation("example.com/key", "value").
		Obj()
	original := parent.DeepCopy()

	spot := generateVariant(parent, "spot")
	onDemand := generateVariant(parent, "on-demand")

	if diff := cmp.Diff(original.ObjectMeta, parent.ObjectMeta); diff != "" {
		t.Errorf("generateVariant() modified the parent metadata (-want,+got):\n%s", diff)
	}
	if got := concurrentadmission.GetVariantFlavor(spot); got != "spot" {
		t.Errorf("spot variant flavor = %q, want %q", got, "spot")
	}
	if got := concurrentadmission.GetVariantFlavor(onDemand); got != "on-demand" {
		t.Errorf("on-demand variant flavor = %q, want %q", got, "on-demand")
	}
	if _, found := spot.Labels[constants.ConcurrentAdmissionParentLabelKey]; found {
		t.Errorf("spot variant has the %q label", constants.ConcurrentAdmissionParentLabelKey)
	}
}

func TestVariantCleanupRetryAfterFailedDelete(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	fakeNow := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()
	parent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		UID("wl-12345-uid").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		Obj()
	variant := utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
		Queue("lq-no-policy").
		UID("wl-variant-uid").
		AllowedFlavors("on-demand").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		AdmittedAt(true, fakeNow).
		Obj()

	deleteAttempts := 0
	deleteErr := apierrors.NewConflict(kueue.Resource("workloads"), variant.Name, errors.New("transient delete conflict"))
	cl := utiltesting.NewClientBuilder().
		WithObjects(cq, lq, parent, variant).
		WithStatusSubresource(cq, lq, parent, variant).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteAttempts++
				if deleteAttempts == 1 {
					return deleteErr
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	qManager := qcache.NewManagerForUnitTests(cl, nil)
	if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := &variantReconciler{
		logName:     ConcurrentAdmissionController,
		client:      cl,
		queues:      qManager,
		roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
		clock:       testingclock.NewFakeClock(fakeNow),
		recorder:    &utiltesting.EventRecorder{},
	}

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, deleteErr) {
		t.Fatalf("first Reconcile() error = %v, want %v", err, deleteErr)
	}

	wantParentAfterFailure := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Annotation(cleanupAdmissionPreservedAnnotation, "true").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadQuotaReserved,
			Status:  metav1.ConditionTrue,
			Reason:  "QuotaReserved",
			Message: "Quota reserved in ClusterQueue cq-no-policy",
		}).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadAdmitted,
			Status:  metav1.ConditionTrue,
			Reason:  "Admitted",
			Message: "The variant wl-variant-on-demand is admitted",
		}).
		Obj()

	gotParent := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParentAfterFailure, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after failed variant delete (-want,+got):\n%s", diff)
	}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second Reconcile() error = %v, want nil", err)
	}

	wantParentAfterRetry := wantParentAfterFailure.DeepCopy()
	delete(wantParentAfterRetry.Labels, constants.ConcurrentAdmissionParentLabelKey)
	delete(wantParentAfterRetry.Annotations, cleanupAdmissionPreservedAnnotation)
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParentAfterRetry, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after retry (-want,+got):\n%s", diff)
	}
	err := cl.Get(t.Context(), client.ObjectKeyFromObject(variant), &kueue.Workload{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("variant workload should have been deleted on retry, got Get error: %v", err)
	}
}

func TestVariantCleanupRetryAfterFailedNonAdmittedVariantDelete(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	fakeNow := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
		).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()
	parent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		UID("wl-12345-uid").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		Obj()
	// Place the admitted variant on the higher-priority flavor so it sorts first.
	admittedVariant := utiltestingapi.MakeWorkload("wl-variant-spot", "default").
		Queue("lq-no-policy").
		UID("wl-variant-spot-uid").
		AllowedFlavors("spot").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		SimpleReserveQuota("cq-no-policy", "spot", fakeNow).
		AdmittedAt(true, fakeNow).
		Obj()
	nonAdmittedVariant := utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
		Queue("lq-no-policy").
		UID("wl-variant-on-demand-uid").
		AllowedFlavors("on-demand").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		Obj()

	deleteErr := apierrors.NewConflict(kueue.Resource("workloads"), nonAdmittedVariant.Name, errors.New("transient delete conflict"))
	failedOnce := false
	var deleteOrder []string
	cl := utiltesting.NewClientBuilder().
		WithObjects(cq, lq, parent, admittedVariant, nonAdmittedVariant).
		WithStatusSubresource(cq, lq, parent, admittedVariant, nonAdmittedVariant).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteOrder = append(deleteOrder, obj.GetName())
				if obj.GetName() == nonAdmittedVariant.Name && !failedOnce {
					failedOnce = true
					return deleteErr
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	qManager := qcache.NewManagerForUnitTests(cl, nil)
	if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := &variantReconciler{
		logName:     ConcurrentAdmissionController,
		client:      cl,
		queues:      qManager,
		roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
		clock:       testingclock.NewFakeClock(fakeNow),
		recorder:    &utiltesting.EventRecorder{},
	}

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, deleteErr) {
		t.Fatalf("first Reconcile() error = %v, want %v", err, deleteErr)
	}

	wantFirstDeleteOrder := []string{nonAdmittedVariant.Name}
	if diff := cmp.Diff(wantFirstDeleteOrder, deleteOrder); diff != "" {
		t.Fatalf("unexpected delete order on first Reconcile (-want,+got):\n%s", diff)
	}

	wantParentAfterFailure := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-no-policy", "spot", fakeNow).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadQuotaReserved,
			Status:  metav1.ConditionTrue,
			Reason:  "QuotaReserved",
			Message: "Quota reserved in ClusterQueue cq-no-policy",
		}).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadAdmitted,
			Status:  metav1.ConditionTrue,
			Reason:  "Admitted",
			Message: "The variant wl-variant-spot is admitted",
		}).
		Obj()

	gotParent := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParentAfterFailure, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after failed non-admitted variant delete (-want,+got):\n%s", diff)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(admittedVariant), &kueue.Workload{}); err != nil {
		t.Fatalf("admitted variant should still exist after failed delete of non-admitted variant, got error: %v", err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(nonAdmittedVariant), &kueue.Workload{}); err != nil {
		t.Fatalf("non-admitted variant should still exist after failed delete, got error: %v", err)
	}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second Reconcile() error = %v, want nil", err)
	}

	wantParentAfterRetry := wantParentAfterFailure.DeepCopy()
	delete(wantParentAfterRetry.Labels, constants.ConcurrentAdmissionParentLabelKey)
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParentAfterRetry, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after retry (-want,+got):\n%s", diff)
	}
	if workload.IsEvicted(gotParent) {
		t.Fatalf("parent should not be evicted after retry")
	}
	for _, v := range []*kueue.Workload{nonAdmittedVariant, admittedVariant} {
		if err := cl.Get(t.Context(), client.ObjectKeyFromObject(v), &kueue.Workload{}); !apierrors.IsNotFound(err) {
			t.Fatalf("variant %s should have been deleted on retry, got error: %v", v.Name, err)
		}
	}
}

func TestVariantCleanupRetryAfterFailedParentLabelUpdate(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	fakeNow := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()
	parent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		UID("wl-12345-uid").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		Obj()
	variant := utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
		Queue("lq-no-policy").
		UID("wl-variant-uid").
		AllowedFlavors("on-demand").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		AdmittedAt(true, fakeNow).
		Obj()

	updateErr := apierrors.NewConflict(kueue.Resource("workloads"), parent.Name, errors.New("transient parent update conflict"))
	failedOnce := false
	cl := utiltesting.NewClientBuilder().
		WithObjects(cq, lq, parent, variant).
		WithStatusSubresource(cq, lq, parent, variant).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if obj.GetName() == parent.Name && !failedOnce {
					failedOnce = true
					return updateErr
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	qManager := qcache.NewManagerForUnitTests(cl, nil)
	if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := &variantReconciler{
		logName:     ConcurrentAdmissionController,
		client:      cl,
		queues:      qManager,
		roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
		clock:       testingclock.NewFakeClock(fakeNow),
		recorder:    &utiltesting.EventRecorder{},
	}

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, updateErr) {
		t.Fatalf("first Reconcile() error = %v, want %v", err, updateErr)
	}

	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(variant), &kueue.Workload{}); !apierrors.IsNotFound(err) {
		t.Fatalf("variant workload should have been deleted before parent label update, got error: %v", err)
	}

	wantParentAfterFailure := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Annotation(cleanupAdmissionPreservedAnnotation, "true").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadQuotaReserved,
			Status:  metav1.ConditionTrue,
			Reason:  "QuotaReserved",
			Message: "Quota reserved in ClusterQueue cq-no-policy",
		}).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadAdmitted,
			Status:  metav1.ConditionTrue,
			Reason:  "Admitted",
			Message: "The variant wl-variant-on-demand is admitted",
		}).
		Obj()

	gotParent := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParentAfterFailure, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after failed label update (-want,+got):\n%s", diff)
	}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second Reconcile() error = %v, want nil", err)
	}

	wantParentAfterRetry := wantParentAfterFailure.DeepCopy()
	delete(wantParentAfterRetry.Labels, constants.ConcurrentAdmissionParentLabelKey)
	delete(wantParentAfterRetry.Annotations, cleanupAdmissionPreservedAnnotation)
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParentAfterRetry, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after retry (-want,+got):\n%s", diff)
	}
	if !workload.IsAdmitted(gotParent) {
		t.Fatalf("parent should retain admission after retrying label removal")
	}
	if workload.IsEvicted(gotParent) {
		t.Fatalf("parent should not be evicted after retrying label removal")
	}
}

func TestVariantCleanupWaitsForAdmittedVariantFinalizer(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	fakeNow := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Obj()).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()
	parent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").UID("wl-12345-uid").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").Obj()
	variant := utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
		Queue("lq-no-policy").UID("wl-variant-uid").
		AllowedFlavors("on-demand").Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parent.Name, string(parent.UID)).
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		AdmittedAt(true, fakeNow).
		Finalizers("example.com/cleanup").Obj()

	cl := utiltesting.NewClientBuilder().
		WithObjects(cq, lq, parent, variant).
		WithStatusSubresource(cq, lq, parent, variant).Build()
	qManager := qcache.NewManagerForUnitTests(cl, nil)
	if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := &variantReconciler{
		logName:     ConcurrentAdmissionController,
		client:      cl,
		queues:      qManager,
		roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
		clock:       testingclock.NewFakeClock(fakeNow),
		recorder:    &utiltesting.EventRecorder{},
	}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}

	gotVariant := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(variant), gotVariant); err != nil {
		t.Fatalf("finalizer-held admitted variant should remain: %v", err)
	}
	if gotVariant.DeletionTimestamp.IsZero() || !workload.HasActiveQuotaReservation(gotVariant) {
		t.Fatalf("variant should be terminating with a quota reservation: %+v", gotVariant)
	}
	gotParent := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if !workload.IsAdmitted(gotParent) || gotParent.Labels[constants.ConcurrentAdmissionParentLabelKey] != "true" {
		t.Fatalf("parent must remain tracked while admitted variant holds quota: %+v", gotParent)
	}

	gotVariant.Finalizers = nil
	if err := cl.Update(t.Context(), gotVariant); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if _, tracked := gotParent.Labels[constants.ConcurrentAdmissionParentLabelKey]; tracked {
		t.Fatal("parent should stop being tracked after admitted variant deletion completes")
	}
	if !workload.IsAdmitted(gotParent) || workload.IsEvicted(gotParent) {
		t.Fatal("parent should retain its promoted admission")
	}
}

func TestVariantCleanupRetryWithTerminatingVariant(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	fakeNow := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("spot").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Obj(),
		).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()
	parent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		UID("wl-12345-uid").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		Obj()
	admittedVariant := utiltestingapi.MakeWorkload("wl-variant-on-demand", "default").
		Queue("lq-no-policy").
		UID("wl-variant-od-uid").
		AllowedFlavors("on-demand").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		AdmittedAt(true, fakeNow).
		Obj()
	terminatingVariant := utiltestingapi.MakeWorkload("wl-variant-spot", "default").
		Queue("lq-no-policy").
		UID("wl-variant-spot-uid").
		AllowedFlavors("spot").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		Finalizers("example.com/cleanup").
		Obj()

	updateErr := apierrors.NewConflict(kueue.Resource("workloads"), parent.Name, errors.New("transient parent update conflict"))
	failedOnce := false
	cl := utiltesting.NewClientBuilder().
		WithObjects(cq, lq, parent, admittedVariant, terminatingVariant).
		WithStatusSubresource(cq, lq, parent, admittedVariant, terminatingVariant).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if obj.GetName() == parent.Name && !failedOnce {
					failedOnce = true
					return updateErr
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	qManager := qcache.NewManagerForUnitTests(cl, nil)
	if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := &variantReconciler{
		logName:     ConcurrentAdmissionController,
		client:      cl,
		queues:      qManager,
		roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
		clock:       testingclock.NewFakeClock(fakeNow),
		recorder:    &utiltesting.EventRecorder{},
	}

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, updateErr) {
		t.Fatalf("first Reconcile() error = %v, want %v", err, updateErr)
	}

	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(admittedVariant), &kueue.Workload{}); !apierrors.IsNotFound(err) {
		t.Fatalf("admitted variant should have been deleted before parent label update, got error: %v", err)
	}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second Reconcile() error = %v, want nil", err)
	}

	wantParent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-no-policy", "on-demand", fakeNow).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadQuotaReserved,
			Status:  metav1.ConditionTrue,
			Reason:  "QuotaReserved",
			Message: "Quota reserved in ClusterQueue cq-no-policy",
		}).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadAdmitted,
			Status:  metav1.ConditionTrue,
			Reason:  "Admitted",
			Message: "The variant wl-variant-on-demand is admitted",
		}).
		Obj()

	gotParent := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParent, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after retry with terminating variant (-want,+got):\n%s", diff)
	}
}

func TestVariantCleanupRetryPreservesExistingEvictionReason(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	fakeNow := time.Now().Truncate(time.Second)

	cq := utiltestingapi.MakeClusterQueue("cq-no-policy").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-no-policy", "default").ClusterQueue("cq-no-policy").Obj()
	parent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		UID("wl-12345-uid").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-no-policy", "spot", fakeNow).
		AdmittedAt(true, fakeNow).
		Obj()
	variant := utiltestingapi.MakeWorkload("wl-variant-spot", "default").
		Queue("lq-no-policy").
		UID("wl-variant-spot-uid").
		AllowedFlavors("spot").
		Request(corev1.ResourceCPU, "1").
		PreemptionGates(caGate()).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl-12345", "wl-12345-uid").
		SimpleReserveQuota("cq-no-policy", "spot", fakeNow).
		AdmittedAt(true, fakeNow).
		Obj()

	updateErr := apierrors.NewConflict(kueue.Resource("workloads"), parent.Name, errors.New("transient parent update conflict"))
	failedOnce := false
	cl := utiltesting.NewClientBuilder().
		WithObjects(cq, lq, parent, variant).
		WithStatusSubresource(cq, lq, parent, variant).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if obj.GetName() == parent.Name && !failedOnce {
					failedOnce = true
					return updateErr
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	qManager := qcache.NewManagerForUnitTests(cl, nil)
	if err := qManager.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qManager.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := &variantReconciler{
		logName:     ConcurrentAdmissionController,
		client:      cl,
		queues:      qManager,
		roleTracker: roletracker.NewFakeRoleTracker(roletracker.RoleLeader),
		clock:       testingclock.NewFakeClock(fakeNow),
		recorder:    &utiltesting.EventRecorder{},
	}

	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, updateErr) {
		t.Fatalf("first Reconcile() error = %v, want %v", err, updateErr)
	}

	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(variant), &kueue.Workload{}); !apierrors.IsNotFound(err) {
		t.Fatalf("variant workload should have been deleted before parent label update, got error: %v", err)
	}

	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("second Reconcile() error = %v, want nil", err)
	}

	wantParent := utiltestingapi.MakeWorkload("wl-12345", "default").
		Queue("lq-no-policy").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-no-policy", "spot", fakeNow).
		AdmittedAt(true, fakeNow).
		Condition(metav1.Condition{
			Type:    kueue.WorkloadEvicted,
			Status:  metav1.ConditionTrue,
			Reason:  "ConcurrentAdmission",
			Message: "The admitted flavor is no longer in the ClusterQueue",
		}).
		Obj()

	gotParent := &kueue.Workload{}
	if err := cl.Get(t.Context(), client.ObjectKeyFromObject(parent), gotParent); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(wantParent, gotParent, workloadCmpOpts); diff != "" {
		t.Fatalf("unexpected parent after retry (-want,+got):\n%s", diff)
	}
}
