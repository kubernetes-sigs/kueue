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
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

type multiKueueAdapter struct{}

var _ jobframework.MultiKueueAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueWatcher = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueMultiWorkloadAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueLocalJobWatcher = (*multiKueueAdapter)(nil)

func (*multiKueueAdapter) SyncJob(ctx context.Context, localClient client.Client, remoteClient client.Client, key types.NamespacedName, _, origin string) (bool, error) {
	localDS := &disaggregatedsetv1.DisaggregatedSet{}
	if err := localClient.Get(ctx, key, localDS); err != nil {
		return false, err
	}

	remoteDS := &disaggregatedsetv1.DisaggregatedSet{}
	err := remoteClient.Get(ctx, key, remoteDS)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}

	// If the remote exists, skip the status sync. DisaggregatedSet doesn't
	// support managedBy, so the local DisaggregatedSet controller would
	// immediately overwrite any status synced from the worker cluster.
	if err == nil {
		return false, syncRemoteSpec(ctx, remoteClient, remoteDS, localDS)
	}

	remoteDS = &disaggregatedsetv1.DisaggregatedSet{
		ObjectMeta: api.CloneObjectMetaForCreation(&localDS.ObjectMeta),
		Spec:       *localDS.Spec.DeepCopy(),
	}
	// The manager DisaggregatedSet controller records its own state in these
	// annotations. LWS allows only the controller of the worker to write them.
	delete(remoteDS.Annotations, disaggregatedsetv1.RevisionHashVersionAnnotationKey)
	delete(remoteDS.Annotations, disaggregatedsetv1.MaxUnavailableAnnotationKey)
	if remoteDS.Labels == nil {
		remoteDS.Labels = make(map[string]string, 1)
	}
	if remoteDS.Annotations == nil {
		remoteDS.Annotations = make(map[string]string, 1)
	}
	remoteDS.Labels[kueue.MultiKueueOriginLabel] = origin
	remoteDS.Annotations[kueue.MultiKueueOriginUIDAnnotation] = string(localDS.UID)

	// The Workloads of several slices may try to create the shared
	// DisaggregatedSet concurrently.
	return false, client.IgnoreAlreadyExists(remoteClient.Create(ctx, remoteDS))
}

// syncRemoteSpec applies the changes that the webhook accepts on a running
// DisaggregatedSet to the remote one, which is kept while any slice runs on the
// worker. The slices are patched on their own first, so that a worker that
// rejects the rest of the spec still scales them.
func syncRemoteSpec(ctx context.Context, remoteClient client.Client, remoteDS, localDS *disaggregatedsetv1.DisaggregatedSet) error {
	localSlices := ptr.Deref(localDS.Spec.Slices, defaultSlices)
	if err := clientutil.Patch(ctx, remoteClient, remoteDS, func() (bool, error) {
		if ptr.Deref(remoteDS.Spec.Slices, defaultSlices) == localSlices {
			return false, nil
		}
		remoteDS.Spec.Slices = new(localSlices)
		return true, nil
	}); err != nil {
		return fmt.Errorf("syncing slices: %w", err)
	}

	if !features.Enabled(features.MultiKueueRemoteSpecSync) {
		return nil
	}
	err := clientutil.Patch(ctx, remoteClient, remoteDS, func() (bool, error) {
		return copySpec(remoteDS, localDS), nil
	})
	if apierrors.IsForbidden(err) {
		// A Forbidden error is permanent, for example when the worker runs
		// another Kueue version or denies the patch by RBAC. Returning it would
		// keep MultiKueue from finishing or evicting the Workload.
		ctrl.LoggerFrom(ctx).Error(err, "Worker rejected the spec change of the remote DisaggregatedSet", "disaggregatedSet", klog.KObj(remoteDS))
		return nil
	}
	if err != nil {
		return fmt.Errorf("syncing spec: %w", err)
	}
	return nil
}

// copySpec copies the local spec to the remote DisaggregatedSet, and reports
// whether it changed. The spec is copied as a whole, so that a new template never
// reaches the worker without the rollout strategy that limits its rollout. The
// role replicas are not copied: they change only through zero, which deletes the
// slice Workloads and with them the remote DisaggregatedSet.
func copySpec(remoteDS, localDS *disaggregatedsetv1.DisaggregatedSet) bool {
	if !slices.Equal(roleNames(remoteDS), roleNames(localDS)) {
		return false
	}
	spec := localDS.Spec.DeepCopy()
	for i := range spec.Roles {
		spec.Roles[i].Spec.Replicas = remoteDS.Spec.Roles[i].Spec.Replicas
	}
	if equality.Semantic.DeepEqual(remoteDS.Spec, *spec) {
		return false
	}
	remoteDS.Spec = *spec
	return true
}

func (*multiKueueAdapter) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	ds := &disaggregatedsetv1.DisaggregatedSet{}
	ds.SetName(key.Name)
	ds.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, ds))
}

func (*multiKueueAdapter) IsJobManagedByKueue(context.Context, client.Client, types.NamespacedName) (bool, string, error) {
	return true, "", nil
}

func (*multiKueueAdapter) GVK() schema.GroupVersionKind {
	return gvk
}

func (*multiKueueAdapter) GetEmptyList() client.ObjectList {
	return &disaggregatedsetv1.DisaggregatedSetList{}
}

// NewEmptyLocalJob lets the MultiKueue controller watch the manager
// DisaggregatedSet when the MultiKueueRemoteSpecSync feature gate is enabled.
// A changed template does not change the slice Workloads, which would otherwise
// trigger the sync.
func (*multiKueueAdapter) NewEmptyLocalJob() client.Object {
	return &disaggregatedsetv1.DisaggregatedSet{}
}

func (*multiKueueAdapter) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	ds, ok := o.(*disaggregatedsetv1.DisaggregatedSet)
	if !ok {
		return nil, errors.New("not a disaggregatedset")
	}
	originUID, found := ds.Annotations[kueue.MultiKueueOriginUIDAnnotation]
	if !found {
		return nil, fmt.Errorf("no origin UID annotation found for disaggregatedset: %s", klog.KObj(ds))
	}
	keys := make([]types.NamespacedName, 0, sliceCount(ds))
	for slice := range sliceCount(ds) {
		keys = append(keys, types.NamespacedName{
			Name:      GetWorkloadName(types.UID(originUID), ds.Name, slice),
			Namespace: ds.Namespace,
		})
	}
	return keys, nil
}

func (*multiKueueAdapter) GetExpectedWorkloadCount(ctx context.Context, c client.Client, key types.NamespacedName) (int, error) {
	ds := &disaggregatedsetv1.DisaggregatedSet{}
	if err := c.Get(ctx, key, ds); err != nil {
		return 0, err
	}
	return int(sliceCount(ds)), nil
}

func (*multiKueueAdapter) GetWorkloadIndex(wl *kueue.Workload) int {
	if wl == nil {
		return -1
	}
	index, err := strconv.Atoi(wl.Annotations[constants.ComponentWorkloadIndexAnnotation])
	if err != nil {
		return -1
	}
	return index
}
