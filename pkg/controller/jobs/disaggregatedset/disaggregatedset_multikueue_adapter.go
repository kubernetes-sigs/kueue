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

// errStaleRemote reports that the remote DisaggregatedSet belonged to an earlier
// local DisaggregatedSet with the same name.
var errStaleRemote = errors.New("deleted the remote DisaggregatedSet of an earlier DisaggregatedSet with the same name")

// errSliceNotOnWorker reports that the worker rejected the number of slices, so that
// the remote DisaggregatedSet has no Pods for a Workload.
var errSliceNotOnWorker = errors.New("the remote DisaggregatedSet does not have the slice of the Workload")

var errNotDisaggregatedSet = errors.New("not a disaggregatedset")

var errMissingOriginUID = errors.New("no origin UID annotation found for disaggregatedset")

type multiKueueAdapter struct{}

var _ jobframework.MultiKueueAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueWatcher = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueMultiWorkloadAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueLocalJobWatcher = (*multiKueueAdapter)(nil)

func (*multiKueueAdapter) SyncJob(ctx context.Context, localClient client.Client, remoteClient client.Client, key types.NamespacedName, workloadName, origin string) (bool, error) {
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
		if remoteDS.Annotations[kueue.MultiKueueOriginUIDAnnotation] != string(localDS.UID) {
			return false, deleteStaleRemote(ctx, remoteClient, remoteDS)
		}
		return false, syncRemoteSpec(ctx, remoteClient, remoteDS, localDS, workloadName)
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

	createErr := remoteClient.Create(ctx, remoteDS)
	if !apierrors.IsAlreadyExists(createErr) {
		return false, createErr
	}
	// The Workloads of several slices may try to create the shared
	// DisaggregatedSet concurrently. Any other object is left to the retry, which
	// checks its owner first.
	existingDS := &disaggregatedsetv1.DisaggregatedSet{}
	if err := remoteClient.Get(ctx, key, existingDS); err != nil {
		return false, err
	}
	if existingDS.Annotations[kueue.MultiKueueOriginUIDAnnotation] != string(localDS.UID) {
		return false, createErr
	}
	return false, syncRemoteSpec(ctx, remoteClient, existingDS, localDS, workloadName)
}

// deleteStaleRemote deletes a remote DisaggregatedSet that was created for an
// earlier local DisaggregatedSet with the same name. Its Pods belong to the
// Workloads of the earlier one, so it cannot be reused. The returned error makes
// the caller retry, because the events of the stale object queue only the earlier
// Workloads.
func deleteStaleRemote(ctx context.Context, remoteClient client.Client, remoteDS *disaggregatedsetv1.DisaggregatedSet) error {
	if err := remoteClient.Delete(ctx, remoteDS, client.Preconditions{UID: &remoteDS.UID}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting stale remote DisaggregatedSet: %w", err)
	}
	return errStaleRemote
}

// syncRemoteSpec applies the changes that the webhook accepts on a running
// DisaggregatedSet to the remote one, which is kept while any slice runs on the
// worker. The whole spec is patched at once, because LWS can accept a change of
// the slices only together with the rollout strategy. When the worker rejects
// that patch, the slices are still scaled on their own. It returns an error when the
// remote DisaggregatedSet then lacks the slice of the given Workload.
func syncRemoteSpec(ctx context.Context, remoteClient client.Client, remoteDS, localDS *disaggregatedsetv1.DisaggregatedSet, workloadName string) error {
	if features.Enabled(features.MultiKueueRemoteSpecSync) {
		if err := patchRemoteSpec(ctx, remoteClient, remoteDS, "spec", func() bool {
			return copySpec(remoteDS, localDS)
		}); err != nil {
			return err
		}
	}
	if err := patchRemoteSpec(ctx, remoteClient, remoteDS, "slices", func() bool {
		return copySlices(remoteDS, localDS)
	}); err != nil {
		return err
	}
	return checkRemoteSlice(remoteDS, localDS, workloadName)
}

// checkRemoteSlice returns an error when the Workload belongs to a slice that the
// remote DisaggregatedSet lacks. Such a slice has no Pods, so its Workload must not be
// reported as running on the worker. The Workloads of the other slices are not affected.
func checkRemoteSlice(remoteDS, localDS *disaggregatedsetv1.DisaggregatedSet, workloadName string) error {
	for slice := ptr.Deref(remoteDS.Spec.Slices, defaultSlices); slice < sliceCount(localDS); slice++ {
		if GetWorkloadName(localDS.UID, localDS.Name, slice) == workloadName {
			return fmt.Errorf("%w: slice %d", errSliceNotOnWorker, slice)
		}
	}
	return nil
}

// patchRemoteSpec patches the remote DisaggregatedSet with the change that copyFn
// makes to its spec. A Forbidden error is only logged and leaves remoteDS
// unchanged. Webhooks and RBAC of the worker return it, for example when the
// worker runs another Kueue version, and returning it would keep MultiKueue from
// finishing or evicting the Workload.
func patchRemoteSpec(ctx context.Context, remoteClient client.Client, remoteDS *disaggregatedsetv1.DisaggregatedSet, field string, copyFn func() bool) error {
	beforePatch := remoteDS.DeepCopy()
	err := clientutil.Patch(ctx, remoteClient, remoteDS, func() (bool, error) {
		return copyFn(), nil
	})
	if apierrors.IsForbidden(err) {
		ctrl.LoggerFrom(ctx).Error(err, "Worker rejected the spec change of the remote DisaggregatedSet", "disaggregatedSet", klog.KObj(remoteDS), "field", field)
		*remoteDS = *beforePatch
		return nil
	}
	if err != nil {
		return fmt.Errorf("syncing %s: %w", field, err)
	}
	return nil
}

// copySlices copies the number of slices to the remote DisaggregatedSet, and
// reports whether it changed.
func copySlices(remoteDS, localDS *disaggregatedsetv1.DisaggregatedSet) bool {
	localSlices := ptr.Deref(localDS.Spec.Slices, defaultSlices)
	if ptr.Deref(remoteDS.Spec.Slices, defaultSlices) == localSlices {
		return false
	}
	remoteDS.Spec.Slices = new(localSlices)
	return true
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
		return nil, errNotDisaggregatedSet
	}
	originUID, found := ds.Annotations[kueue.MultiKueueOriginUIDAnnotation]
	if !found {
		return nil, fmt.Errorf("%w: %s", errMissingOriginUID, klog.KObj(ds))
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
