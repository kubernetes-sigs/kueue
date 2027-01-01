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

package disaggregatedset

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
)

var (
	gvk = disaggregatedsetv1.GroupVersion.WithKind("DisaggregatedSet")
)

const (
	FrameworkName = "disaggregatedset.x-k8s.io/disaggregatedset"
)

var errFeatureGateDisabled = errors.New("feature gate disabled")

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:                    SetupIndexes,
		NewReconciler:                   NewReconciler,
		SetupWebhook:                    SetupWebhook,
		JobType:                         &disaggregatedsetv1.DisaggregatedSet{},
		AddToScheme:                     disaggregatedsetv1.AddToScheme,
		CanSupportIntegration:           CanSupportIntegration,
		ImplicitlyEnabledFrameworkNames: []string{"pod"},
		GVK:                             gvk,
		MultiKueueAdapter:               &multiKueueAdapter{},
	})
}

// SetupIndexes lets the MultiKueue controller find the Workloads of a
// DisaggregatedSet when it watches the local one.
func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return jobframework.SetupWorkloadOwnerIndex(ctx, indexer, gvk)
}

// isMultiKueueRemote reports whether the DisaggregatedSet is the copy that
// MultiKueue created on a worker cluster.
func isMultiKueueRemote(ds *disaggregatedsetv1.DisaggregatedSet) bool {
	_, found := ds.Labels[kueue.MultiKueueOriginLabel]
	return found
}

// ownerUID returns the UID that the names of the slice Workloads are built
// from. On a MultiKueue worker it is the UID of the DisaggregatedSet on the
// manager cluster, because MultiKueue copies the Workloads under their names.
func ownerUID(ds *disaggregatedsetv1.DisaggregatedSet) types.UID {
	if isMultiKueueRemote(ds) {
		if originUID, found := ds.Annotations[kueue.MultiKueueOriginUIDAnnotation]; found {
			return types.UID(originUID)
		}
	}
	return ds.UID
}

// sliceCount returns the number of slices that need a Workload.
func sliceCount(ds *disaggregatedsetv1.DisaggregatedSet) int32 {
	if allRolesScaledToZero(ds) {
		return 0
	}
	return ptr.Deref(ds.Spec.Slices, defaultSlices)
}

// GetWorkloadName returns the name of the Workload of one slice.
func GetWorkloadName(uid types.UID, name string, slice int32) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(fmt.Sprintf("%s-%d", name, slice), uid, gvk)
}

func CanSupportIntegration(...jobframework.Option) (bool, error) {
	if !features.Enabled(features.DisaggregatedSetIntegration) {
		return false, fmt.Errorf("%w: %s integration is alpha feature. please enable %s featuregate", errFeatureGateDisabled, FrameworkName, features.DisaggregatedSetIntegration)
	}
	return true, nil
}
