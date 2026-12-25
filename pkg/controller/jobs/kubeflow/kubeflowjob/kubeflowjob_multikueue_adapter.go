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

package kubeflowjob

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

type objAsPtr[T any] interface {
	metav1.Object
	client.Object
	*T
}

type adapter[PtrT objAsPtr[T], T any] struct {
	copySpec   func(dst, src PtrT)
	copyStatus func(dst, src PtrT)
	emptyList  func() client.ObjectList
	gvk        schema.GroupVersionKind
	fromObject func(runtime.Object) *KubeflowJob
}

type fullInterface interface {
	jobframework.MultiKueueAdapter
	jobframework.MultiKueueWatcher
	jobframework.MultiKueueLocalStatusResetter
}

func NewMKAdapter[PtrT objAsPtr[T], T any](
	copySpec func(dst, src PtrT),
	copyStatus func(dst, src PtrT),
	emptyList func() client.ObjectList,
	gvk schema.GroupVersionKind,
	fromObject func(runtime.Object) *KubeflowJob,
) fullInterface {
	return &adapter[PtrT, T]{
		copySpec:   copySpec,
		copyStatus: copyStatus,
		emptyList:  emptyList,
		gvk:        gvk,
		fromObject: fromObject,
	}
}

func (a adapter[PtrT, T]) GVK() schema.GroupVersionKind {
	return a.gvk
}

func (a adapter[PtrT, T]) IsJobManagedByKueue(ctx context.Context, c client.Client, key types.NamespacedName) (bool, string, error) {
	kJobObj := PtrT(new(T))
	err := c.Get(ctx, key, kJobObj)
	if err != nil {
		return false, "", err
	}

	kJob := a.fromObject(kJobObj)
	jobControllerName := ptr.Deref(kJob.KFJobControl.RunPolicy().ManagedBy, "")
	if jobControllerName != kueue.MultiKueueControllerName {
		return false, fmt.Sprintf("Expecting spec.managedBy to be %q not %q", kueue.MultiKueueControllerName, jobControllerName), nil
	}

	return true, "", nil
}

func (a adapter[PtrT, T]) SyncJob(
	ctx context.Context,
	localClient client.Client,
	remoteClient client.Client,
	key types.NamespacedName,
	workloadName, origin string) (bool, error) {
	localJob := PtrT(new(T))
	err := localClient.Get(ctx, key, localJob)
	if err != nil {
		return false, err
	}

	remoteJob := PtrT(new(T))
	err = remoteClient.Get(ctx, key, remoteJob)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}

	if err == nil {
		return false, clientutil.PatchStatus(ctx, localClient, localJob, func() (bool, error) {
			// if the remote exists, just copy the status
			a.copyStatus(localJob, remoteJob)
			return true, nil
		})
	}

	remoteJob = PtrT(new(T))
	a.copySpec(remoteJob, localJob)

	// Add prebuilt workload name and multikueue origin
	jobframework.SetMultiKueueMeta(remoteJob, workloadName, origin)

	// clearing the managedBy enables the controller to take over
	a.fromObject(remoteJob).SetManagedBy(nil)

	return false, remoteClient.Create(ctx, remoteJob)
}

func (a adapter[PtrT, T]) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	job := PtrT(new(T))
	job.SetName(key.Name)
	job.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, job))
}

func (a adapter[PtrT, T]) GetEmptyList() client.ObjectList {
	return a.emptyList()
}

func (a adapter[PtrT, T]) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	job, isTheJob := o.(PtrT)
	if !isTheJob {
		return nil, fmt.Errorf("not a %s", a.gvk.Kind)
	}

	prebuiltWorkload := jobframework.PrebuiltWorkloadNameFor(job)
	if prebuiltWorkload == "" {
		return nil, fmt.Errorf("no prebuilt workload found for %s: %s", a.gvk.Kind, klog.KObj(job))
	}

	return []types.NamespacedName{{Name: prebuiltWorkload, Namespace: job.GetNamespace()}}, nil
}

// ResetLocalStatus clears the active replica counts copied from the remote
// Kubeflow job so an evicted Workload whose remote job was lost can finish
// eviction and release quota.
func (a adapter[PtrT, T]) ResetLocalStatus(ctx context.Context, localClient client.Client, key types.NamespacedName, expectedUID types.UID) error {
	localJob := PtrT(new(T))
	if err := localClient.Get(ctx, key, localJob); err != nil {
		return client.IgnoreNotFound(err)
	}
	if expectedUID != "" && localJob.GetUID() != expectedUID {
		return nil
	}
	kJob := a.fromObject(localJob)
	if ptr.Deref(kJob.KFJobControl.RunPolicy().ManagedBy, "") != kueue.MultiKueueControllerName || !localJob.GetDeletionTimestamp().IsZero() {
		return nil
	}
	if _, _, finished := kJob.Finished(ctx); finished {
		return nil
	}
	jobStatus := kJob.KFJobControl.JobStatus()
	if jobStatus == nil {
		return nil
	}
	hasActive := false
	for _, rs := range jobStatus.ReplicaStatuses {
		if rs != nil && rs.Active != 0 {
			hasActive = true
			break
		}
	}
	if !hasActive {
		return nil
	}
	return clientutil.PatchStatus(ctx, localClient, localJob, func() (bool, error) {
		for _, rs := range a.fromObject(localJob).KFJobControl.JobStatus().ReplicaStatuses {
			if rs != nil && rs.Active != 0 {
				rs.Active = 0
			}
		}
		return true, nil
	})
}
