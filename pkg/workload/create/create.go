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

package create

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/api"
)

const (
	ReasonCreatedWorkload      = "CreatedWorkload"
	ReasonFailedCreateWorkload = "FailedCreateWorkload"
)

// Create creates wl and records a Normal CreatedWorkload event on owner.
// If creation fails with AlreadyExists (for example, when the informer cache
// has not yet seen the Workload), it returns (false, nil) without recording
// an event. On any other error, it records a truncated Warning
// FailedCreateWorkload event on owner and returns (false, err).
func Create(
	ctx context.Context,
	c client.Client,
	recorder events.EventRecorder,
	owner client.Object,
	wl *kueue.Workload,
) (bool, error) {
	if err := c.Create(ctx, wl); err != nil {
		if apierrors.IsAlreadyExists(err) {
			ctrl.LoggerFrom(ctx).V(3).Info("Workload already exists but is not in the cache yet", "workload", klog.KObj(wl))
			return false, nil
		}
		message := api.TruncateEventMessage(fmt.Sprintf("Failed to create Workload: %v", err))
		recorder.Eventf(
			owner, nil, corev1.EventTypeWarning, ReasonFailedCreateWorkload,
			ReasonFailedCreateWorkload,
			"%s", message,
		)
		return false, err
	}
	recorder.Eventf(
		owner, nil, corev1.EventTypeNormal, ReasonCreatedWorkload,
		ReasonCreatedWorkload,
		"Created Workload: %v", client.ObjectKeyFromObject(wl),
	)
	return true, nil
}
