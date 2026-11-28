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

// Package provreq holds ProvisioningRequest helpers shared by the provisioning
// admission check controller and the controllers that act on requests it
// created, so the latter need not depend on the former.
package provreq

import (
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func IsProvisioned(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.Provisioned)
}

func IsAccepted(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.Accepted)
}

func IsFailed(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.Failed)
}

func IsBookingExpired(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.BookingExpired)
}

func IsCapacityRevoked(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.CapacityRevoked)
}

// IsTerminal reports whether the request can no longer deliver capacity: it is
// Failed, BookingExpired or CapacityRevoked. The autoscaler does not act on it
// again, nor on pods bound to it.
func IsTerminal(pr *autoscaling.ProvisioningRequest) bool {
	return IsFailed(pr) || IsBookingExpired(pr) || IsCapacityRevoked(pr)
}

// HandlesTerminalRequest reports whether the provisioning admission check
// controller acts on the terminal request pr of the live (active, unfinished)
// Workload wl, by retrying it or rejecting the check: Failed and
// CapacityRevoked always, BookingExpired only before admission. It mirrors the
// terminal-state switch in that controller's syncCheckStates.
func HandlesTerminalRequest(wl *kueue.Workload, pr *autoscaling.ProvisioningRequest) bool {
	switch {
	case IsFailed(pr), IsCapacityRevoked(pr):
		return true
	case IsBookingExpired(pr):
		return !workload.IsAdmitted(wl)
	}
	return false
}

// ServerSupportsProvisioningRequest reports, as a nil error, whether the API
// server serves the ProvisioningRequest API.
func ServerSupportsProvisioningRequest(mgr manager.Manager) error {
	gvk, err := apiutil.GVKForObject(&autoscaling.ProvisioningRequest{}, mgr.GetScheme())
	if err != nil {
		return err
	}
	if _, err = mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		return err
	}
	return nil
}
