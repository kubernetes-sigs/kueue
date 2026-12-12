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

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"

	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

// controllerSet is a set of controllers that SetupControllers starts.
type controllerSet int

const (
	// ungaterOnly starts only the Ungater.
	ungaterOnly controllerSet = iota
	// capacityBufferControllerOnly starts only the CapacityBuffer controller.
	capacityBufferControllerOnly
)

// controllersToStart returns the controllers to start for the CapacityBufferACC
// feature gate and the result of ServerSupportsCapacityBuffer. Only a no-match
// error means that the API is not served. Any other error, such as a failed API
// discovery, is returned: the Ungater would remove the scheduling gate from Pods
// whose CapacityBuffers the CapacityBuffer controller still handles.
func controllersToStart(gateEnabled bool, apiErr error) (controllerSet, error) {
	switch {
	case !gateEnabled || apimeta.IsNoMatchError(apiErr):
		return ungaterOnly, nil
	case apiErr != nil:
		return 0, fmt.Errorf("checking whether the CapacityBuffer API is served: %w", apiErr)
	default:
		return capacityBufferControllerOnly, nil
	}
}

// SetupControllers sets up the CapacityBuffer controller and its index when the
// CapacityBufferACC feature gate is enabled and the CapacityBuffer API is served.
// Otherwise, it sets up only the Ungater, so that Pods gated while the controller
// ran do not stay gated, including Pods created later from the Pod templates that
// Kueue gated. It returns an error when it cannot check whether the API is served.
//
// With the feature gate disabled, the Ungater still watches Pods. Kueue watches
// them anyway when the TopologyAwareScheduling or ElasticJobsViaWorkloadSlices
// feature gate is enabled, as by default. With both disabled, the Ungater can add
// a cluster-wide Pod informer.
func SetupControllers(ctx context.Context, mgr ctrl.Manager, roleTracker *roletracker.RoleTracker) error {
	gateEnabled := features.Enabled(features.CapacityBufferACC)
	var apiErr error
	// The API is checked only with the gate enabled.
	if gateEnabled {
		apiErr = ServerSupportsCapacityBuffer(mgr)
	}
	set, err := controllersToStart(gateEnabled, apiErr)
	if err != nil {
		return err
	}
	if set == ungaterOnly {
		if apiErr != nil {
			ctrl.LoggerFrom(ctx).Info("Skipping capacity buffer controller setup: CapacityBuffers not supported "+
				"(Possible cause: missing or unsupported autoscaler, or Kueue alpha APIs not installed)", "error", apiErr)
		}
		return setupUngater(mgr, roleTracker)
	}
	if err := SetupIndexer(ctx, mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("could not setup capacity buffer indexer: %w", err)
	}
	c, err := NewController(mgr.GetClient(), mgr.GetEventRecorder("kueue-capacity-buffer-controller"), roleTracker)
	if err != nil {
		return fmt.Errorf("could not create the capacity buffer controller: %w", err)
	}
	if err := c.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("could not setup capacity buffer controller: %w", err)
	}
	return nil
}

func setupUngater(mgr ctrl.Manager, roleTracker *roletracker.RoleTracker) error {
	if err := NewUngater(mgr.GetClient(), roleTracker).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("could not setup capacity buffer ungater: %w", err)
	}
	return nil
}
