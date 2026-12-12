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

package capacitybuffer

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/source"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
)

const (
	admissionCheckUsingConfigKey = "spec.capacityBufferConfig"
	capacityBufferOwnerUIDKey    = "metadata.controllerOwnerUID"
)

var configGVK = kueuealpha.SchemeGroupVersion.WithKind("CapacityBufferConfig")

func SetupIndexer(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &kueue.AdmissionCheck{}, admissionCheckUsingConfigKey, admissioncheck.IndexerByConfigFunction(kueuealpha.CapacityBufferControllerName, configGVK)); err != nil {
		return fmt.Errorf("setting index on admission checks config: %w", err)
	}
	return nil
}

type indexedCapacityBufferSource struct {
	source.SyncingSource
	indexer client.FieldIndexer
}

func (s indexedCapacityBufferSource) WaitForSync(ctx context.Context) error {
	// Let the watch start the informer under the controller's cache sync timeout.
	// Registering the index during manager setup would make the manager wait for
	// this informer before leader election, without that timeout.
	if err := s.SyncingSource.WaitForSync(ctx); err != nil {
		return err
	}
	if ctx.Err() == context.Canceled {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Install the index before workers start. IndexField also indexes objects
	// already loaded by the watch's initial sync.
	if err := s.indexer.IndexField(ctx, &autoscaling.CapacityBuffer{}, capacityBufferOwnerUIDKey, indexCapacityBufferOwnerUID); err != nil {
		return fmt.Errorf("setting index on CapacityBuffer controller owner UID: %w", err)
	}
	return nil
}

func indexCapacityBufferOwnerUID(obj client.Object) []string {
	owner := metav1.GetControllerOfNoCopy(obj)
	if owner == nil {
		return nil
	}
	return []string{string(owner.UID)}
}

// ServerSupportsCapacityBuffer returns an error if the CapacityBuffer API, or
// the CapacityBufferConfig API, is not served. CapacityBufferConfig is an alpha
// API, so its CRD is only installed when the alpha APIs are enabled.
func ServerSupportsCapacityBuffer(mgr manager.Manager) error {
	for _, obj := range []client.Object{&autoscaling.CapacityBuffer{}, &kueuealpha.CapacityBufferConfig{}} {
		gvk, err := apiutil.GVKForObject(obj, mgr.GetScheme())
		if err != nil {
			return err
		}
		if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
			return err
		}
	}
	return nil
}

// admissionChecksUsingConfig returns the names of the CapacityBuffer
// AdmissionChecks whose parameters reference the given config.
func admissionChecksUsingConfig(ctx context.Context, c client.Client, config string) ([]string, error) {
	acs := &kueue.AdmissionCheckList{}
	if err := c.List(ctx, acs, client.MatchingFields{admissionCheckUsingConfigKey: config}); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(acs.Items))
	for i := range acs.Items {
		names = append(names, acs.Items[i].Name)
	}
	return names, nil
}
