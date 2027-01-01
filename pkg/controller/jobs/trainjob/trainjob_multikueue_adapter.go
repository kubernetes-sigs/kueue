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

package trainjob

import (
	"context"
	"errors"
	"fmt"
	"slices"

	kftrainerapi "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/trainjob/runtimepatch"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

type multiKueueAdapter struct{}

var _ jobframework.MultiKueueAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueLocalStatusResetter = (*multiKueueAdapter)(nil)

func (b *multiKueueAdapter) SyncJob(ctx context.Context, localClient client.Client, remoteClient client.Client, key types.NamespacedName, workloadName, origin string) (bool, error) {
	localJob := kftrainerapi.TrainJob{}
	err := localClient.Get(ctx, key, &localJob)
	if err != nil {
		return false, err
	}

	remoteJob := kftrainerapi.TrainJob{}
	err = remoteClient.Get(ctx, key, &remoteJob)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}

	// if the remote exists, just copy the status
	if err == nil {
		return false, clientutil.PatchStatus(ctx, localClient, &localJob, func() (bool, error) {
			localJob.Status = remoteJob.Status
			return true, nil
		})
	}

	remoteJob = kftrainerapi.TrainJob{
		ObjectMeta: api.CloneObjectMetaForCreation(&localJob.ObjectMeta),
		Spec:       *localJob.Spec.DeepCopy(),
	}

	// Add prebuilt workload name and multikueue origin
	jobframework.SetMultiKueueMeta(&remoteJob, workloadName, origin)

	// clear the managedBy enables the TrainJob controller to take over
	remoteJob.Spec.ManagedBy = nil

	// Remove the Kueue runtime patch so the remote webhook can add its own.
	remoteJob.Spec.RuntimePatches = slices.DeleteFunc(remoteJob.Spec.RuntimePatches, func(p kftrainerapi.RuntimePatch) bool {
		return p.Manager == runtimepatch.KueueManagerName
	})

	return false, remoteClient.Create(ctx, &remoteJob)
}

func (b *multiKueueAdapter) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	job := kftrainerapi.TrainJob{}
	job.SetName(key.Name)
	job.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, &job))
}

func (b *multiKueueAdapter) IsJobManagedByKueue(ctx context.Context, c client.Client, key types.NamespacedName) (bool, string, error) {
	trainjob := kftrainerapi.TrainJob{}
	err := c.Get(ctx, key, &trainjob)
	if err != nil {
		return false, "", err
	}
	trainjobControllerName := ptr.Deref(trainjob.Spec.ManagedBy, "")
	if trainjobControllerName != kueue.MultiKueueControllerName {
		return false, fmt.Sprintf("Expecting spec.managedBy to be %q not %q", kueue.MultiKueueControllerName, trainjobControllerName), nil
	}
	return true, "", nil
}

func (b *multiKueueAdapter) GVK() schema.GroupVersionKind {
	return gvk
}

var _ jobframework.MultiKueueWatcher = (*multiKueueAdapter)(nil)

func (*multiKueueAdapter) GetEmptyList() client.ObjectList {
	return &kftrainerapi.TrainJobList{}
}

func (*multiKueueAdapter) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	trainJob, isTrainJob := o.(*kftrainerapi.TrainJob)
	if !isTrainJob {
		return nil, errors.New("not a trainjob")
	}

	prebuiltWorkload := jobframework.PrebuiltWorkloadNameFor(trainJob)
	if prebuiltWorkload == "" {
		return nil, fmt.Errorf("no prebuilt workload found for trainjob: %s", klog.KObj(trainJob))
	}

	return []types.NamespacedName{{Name: prebuiltWorkload, Namespace: trainJob.Namespace}}, nil
}

// ResetLocalStatus clears the active child Job counts copied from the remote
// TrainJob so an evicted Workload whose remote TrainJob was lost can finish
// eviction and release quota.
func (b *multiKueueAdapter) ResetLocalStatus(ctx context.Context, localClient client.Client, key types.NamespacedName, expectedUID types.UID) error {
	localJob := kftrainerapi.TrainJob{}
	if err := localClient.Get(ctx, key, &localJob); err != nil {
		return client.IgnoreNotFound(err)
	}
	if expectedUID != "" && localJob.UID != expectedUID {
		return nil
	}
	if ptr.Deref(localJob.Spec.ManagedBy, "") != kueue.MultiKueueControllerName || !localJob.DeletionTimestamp.IsZero() {
		return nil
	}
	tj := fromObject(&localJob)
	if _, _, finished := tj.Finished(ctx); finished || !tj.IsActive() {
		return nil
	}
	return clientutil.PatchStatus(ctx, localClient, &localJob, func() (bool, error) {
		for i := range localJob.Status.JobsStatus {
			if ptr.Deref(localJob.Status.JobsStatus[i].Active, 0) > 0 {
				localJob.Status.JobsStatus[i].Active = new(int32(0))
			}
		}
		return true, nil
	})
}
