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

package appwrapper

import (
	"context"
	"errors"
	"fmt"

	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

type multiKueueAdapter struct{}

var _ jobframework.MultiKueueAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueLocalStatusResetter = (*multiKueueAdapter)(nil)

func (b *multiKueueAdapter) SyncJob(ctx context.Context, localClient client.Client, remoteClient client.Client, key types.NamespacedName, workloadName, origin string) (bool, error) {
	localAppWrapper := awv1beta2.AppWrapper{}
	err := localClient.Get(ctx, key, &localAppWrapper)
	if err != nil {
		return false, err
	}

	remoteAppWrapper := awv1beta2.AppWrapper{}
	err = remoteClient.Get(ctx, key, &remoteAppWrapper)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}

	// if the remote exists, just copy the status
	if err == nil {
		return false, clientutil.PatchStatus(ctx, localClient, &localAppWrapper, func() (bool, error) {
			localAppWrapper.Status = remoteAppWrapper.Status
			return true, nil
		})
	}

	// Make a copy of the local AppWrapper
	remoteAppWrapper = awv1beta2.AppWrapper{
		ObjectMeta: api.CloneObjectMetaForCreation(&localAppWrapper.ObjectMeta),
		Spec:       *localAppWrapper.Spec.DeepCopy(),
	}

	// Add prebuilt workload name and multikueue origin
	jobframework.SetMultiKueueMeta(&remoteAppWrapper, workloadName, origin)

	// clear the managedBy to enable the remote AppWrapper controller to take over
	remoteAppWrapper.Spec.ManagedBy = nil

	return false, remoteClient.Create(ctx, &remoteAppWrapper)
}

func (b *multiKueueAdapter) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	aw := &awv1beta2.AppWrapper{}
	aw.SetName(key.Name)
	aw.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, aw))
}

func (b *multiKueueAdapter) GVK() schema.GroupVersionKind {
	return gvk
}

func (b *multiKueueAdapter) IsJobManagedByKueue(ctx context.Context, c client.Client, key types.NamespacedName) (bool, string, error) {
	aw := awv1beta2.AppWrapper{}
	err := c.Get(ctx, key, &aw)
	if err != nil {
		return false, "", err
	}
	awControllerName := ptr.Deref(aw.Spec.ManagedBy, "")
	if awControllerName != kueue.MultiKueueControllerName {
		return false, fmt.Sprintf("Expecting spec.managedBy to be %q not %q", kueue.MultiKueueControllerName, awControllerName), nil
	}
	return true, "", nil
}

var _ jobframework.MultiKueueWatcher = (*multiKueueAdapter)(nil)

func (*multiKueueAdapter) GetEmptyList() client.ObjectList {
	return &awv1beta2.AppWrapperList{}
}

func (*multiKueueAdapter) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	aw, ok := o.(*awv1beta2.AppWrapper)
	if !ok {
		return nil, errors.New("not an appwrapper")
	}

	prebuiltWorkload := jobframework.PrebuiltWorkloadNameFor(aw)
	if prebuiltWorkload == "" {
		return nil, fmt.Errorf("no prebuilt workload found for appwrapper: %s", klog.KObj(aw))
	}

	return []types.NamespacedName{{Name: prebuiltWorkload, Namespace: aw.Namespace}}, nil
}

// ResetLocalStatus clears the QuotaReserved condition copied from the remote
// AppWrapper so an evicted Workload whose remote AppWrapper was lost can
// finish eviction and release quota.
func (b *multiKueueAdapter) ResetLocalStatus(ctx context.Context, localClient client.Client, key types.NamespacedName, expectedUID types.UID) error {
	localAW := awv1beta2.AppWrapper{}
	if err := localClient.Get(ctx, key, &localAW); err != nil {
		return client.IgnoreNotFound(err)
	}
	if expectedUID != "" && localAW.UID != expectedUID {
		return nil
	}
	if ptr.Deref(localAW.Spec.ManagedBy, "") != kueue.MultiKueueControllerName || !localAW.DeletionTimestamp.IsZero() {
		return nil
	}
	aw := fromObject(&localAW)
	if _, _, finished := aw.Finished(ctx); finished || !aw.IsActive() {
		return nil
	}
	return clientutil.PatchStatus(ctx, localClient, &localAW, func() (bool, error) {
		return apimeta.RemoveStatusCondition(&localAW.Status.Conditions, string(awv1beta2.QuotaReserved)), nil
	})
}
