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

package sparkapplication

import (
	"context"
	"errors"
	"fmt"

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/util/api"
)

type multiKueueAdapter struct{}

var _ jobframework.MultiKueueAdapter = (*multiKueueAdapter)(nil)
var _ jobframework.MultiKueueLocalStatusResetter = (*multiKueueAdapter)(nil)

func (b *multiKueueAdapter) SyncJob(ctx context.Context, localClient client.Client, remoteClient client.Client, key types.NamespacedName, workloadName, origin string) (bool, error) {
	localJob := sparkv1beta2.SparkApplication{}
	err := localClient.Get(ctx, key, &localJob)
	if err != nil {
		return false, err
	}

	remoteJob := sparkv1beta2.SparkApplication{}
	err = remoteClient.Get(ctx, key, &remoteJob)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}

	// if the remote exists, just copy the status
	if err == nil {
		if equality.Semantic.DeepEqual(localJob.Status, remoteJob.Status) {
			return false, nil
		}
		localJob.Status = remoteJob.Status
		// The CRD requires status.driverInfo, which is empty until the Spark Operator
		// submits the application. A patch would leave the empty field out and the
		// API server would reject the status, so send the whole status.
		return false, localClient.Status().Update(ctx, &localJob)
	}

	remoteJob = sparkv1beta2.SparkApplication{
		ObjectMeta: api.CloneObjectMetaForCreation(&localJob.ObjectMeta),
		Spec:       *localJob.Spec.DeepCopy(),
	}

	// Add prebuilt workload name and multikueue origin
	jobframework.SetMultiKueueMeta(&remoteJob, workloadName, origin)

	// clear the managedBy enables the Spark Operator to take over
	remoteJob.Spec.ManagedBy = nil

	return false, remoteClient.Create(ctx, &remoteJob)
}

func (b *multiKueueAdapter) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	job := sparkv1beta2.SparkApplication{}
	job.SetName(key.Name)
	job.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, &job))
}

func (b *multiKueueAdapter) IsJobManagedByKueue(ctx context.Context, c client.Client, key types.NamespacedName) (bool, string, error) {
	sparkApp := sparkv1beta2.SparkApplication{}
	err := c.Get(ctx, key, &sparkApp)
	if err != nil {
		return false, "", err
	}
	sparkAppControllerName := ptr.Deref(sparkApp.Spec.ManagedBy, "")
	if sparkAppControllerName != kueue.MultiKueueControllerName {
		return false, fmt.Sprintf("Expecting spec.managedBy to be %q not %q", kueue.MultiKueueControllerName, sparkAppControllerName), nil
	}
	return true, "", nil
}

func (b *multiKueueAdapter) GVK() schema.GroupVersionKind {
	return gvk
}

var _ jobframework.MultiKueueWatcher = (*multiKueueAdapter)(nil)

func (*multiKueueAdapter) GetEmptyList() client.ObjectList {
	return &sparkv1beta2.SparkApplicationList{}
}

func (*multiKueueAdapter) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	sparkApp, isSparkApp := o.(*sparkv1beta2.SparkApplication)
	if !isSparkApp {
		return nil, errors.New("not a sparkapplication")
	}

	prebuiltWorkload := jobframework.PrebuiltWorkloadNameFor(sparkApp)
	if prebuiltWorkload == "" {
		return nil, fmt.Errorf("no prebuilt workload found for sparkapplication: %s", klog.KObj(sparkApp))
	}

	return []types.NamespacedName{{Name: prebuiltWorkload, Namespace: sparkApp.Namespace}}, nil
}

// ResetLocalStatus clears the running application state copied from the remote
// SparkApplication so an evicted Workload whose remote SparkApplication was lost
// can finish eviction and release quota.
func (b *multiKueueAdapter) ResetLocalStatus(ctx context.Context, localClient client.Client, key types.NamespacedName, expectedUID types.UID) error {
	localJob := sparkv1beta2.SparkApplication{}
	if err := localClient.Get(ctx, key, &localJob); err != nil {
		return client.IgnoreNotFound(err)
	}
	if expectedUID != "" && localJob.UID != expectedUID {
		return nil
	}
	if ptr.Deref(localJob.Spec.ManagedBy, "") != kueue.MultiKueueControllerName || !localJob.DeletionTimestamp.IsZero() {
		return nil
	}
	sa := fromObject(&localJob)
	if _, _, finished := sa.Finished(ctx); finished || !sa.IsActive() {
		return nil
	}
	localJob.Status.AppState.State = sparkv1beta2.ApplicationStateNew
	// Send the full status for the same reason as SyncJob: driverInfo is required by the CRD.
	return localClient.Status().Update(ctx, &localJob)
}
