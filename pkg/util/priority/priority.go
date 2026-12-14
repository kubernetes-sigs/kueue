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

package priority

import (
	"context"

	"github.com/go-logr/logr"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
)

// Priority returns priority of the given workload.
func Priority(w *kueue.Workload) int32 {
	// When the priority of a running workload is nil, it means it was created at a time
	// that there was no global default priority class and the priority class
	// name of the pod was empty. So, we resolve to the static default priority.
	return ptr.Deref(w.Spec.Priority, constants.DefaultPriority)
}

// PriorityBoost returns the priority boost of the given workload.
// An unset field is treated as 0. When the PriorityBoost feature gate is
// disabled, the field is ignored and 0 is returned.
func PriorityBoost(w *kueue.Workload) int32 {
	if !features.Enabled(features.PriorityBoost) {
		return 0
	}
	return ptr.Deref(w.Spec.PriorityBoost, 0)
}

// EffectivePriority returns priority adjusted by the priority boost.
func EffectivePriority(_ logr.Logger, w *kueue.Workload) int64 {
	return int64(Priority(w)) + int64(PriorityBoost(w))
}

// GetPriorityFromPriorityClass returns the priority populated from
// priority class. If not specified, the priority will be default or
// zero if there is no default.
func GetPriorityFromPriorityClass(ctx context.Context, client client.Client, priorityClass string) (*kueue.PriorityClassRef, int32, error) {
	pc, err := GetPodPriorityClass(ctx, client, priorityClass)
	if err != nil || pc == nil {
		return nil, constants.DefaultPriority, err
	}
	return kueue.NewPodPriorityClassRef(pc.Name), pc.Value, nil
}

// GetPodPriorityClass resolves the named class or the cluster-wide default.
// It returns nil if neither is specified.
func GetPodPriorityClass(ctx context.Context, cl client.Client, name string) (*schedulingv1.PriorityClass, error) {
	if name == "" {
		return getDefaultPriorityClass(ctx, cl)
	}
	pc := &schedulingv1.PriorityClass{}
	if err := cl.Get(ctx, types.NamespacedName{Name: name}, pc); err != nil {
		return nil, err
	}
	return pc, nil
}

// GetPriorityFromWorkloadPriorityClass returns the priority of the named
// WorkloadPriorityClass. It returns the error from getting the class, such as
// NotFound, without falling back to a default priority.
func GetPriorityFromWorkloadPriorityClass(ctx context.Context, client client.Client, workloadPriorityClass string) (*kueue.PriorityClassRef, int32, error) {
	wpc := &kueue.WorkloadPriorityClass{}
	if err := client.Get(ctx, types.NamespacedName{Name: workloadPriorityClass}, wpc); err != nil {
		return nil, 0, err
	}
	return kueue.NewWorkloadPriorityClassRef(wpc.Name), wpc.Value, nil
}

func getDefaultPriorityClass(ctx context.Context, client client.Client) (*schedulingv1.PriorityClass, error) {
	pcs := schedulingv1.PriorityClassList{}
	err := client.List(ctx, &pcs)
	if err != nil {
		return nil, err
	}

	// In case more than one global default priority class is added as a result of a race condition,
	// we pick the one with the lowest priority value.
	var defaultPC *schedulingv1.PriorityClass
	for _, item := range pcs.Items {
		if item.GlobalDefault {
			if defaultPC == nil || defaultPC.Value > item.Value {
				defaultPC = &item
			}
		}
	}

	return defaultPC, nil
}

// DefaultWorkloadPriorityClassExist returns true if a WorkloadPriorityClass
// named "default" exists in the cluster.
func DefaultWorkloadPriorityClassExist(ctx context.Context, c client.Client) (bool, error) {
	wpc := &kueue.WorkloadPriorityClass{}
	if err := c.Get(ctx, types.NamespacedName{Name: controllerconstants.DefaultWorkloadPriorityClassName}, wpc); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
