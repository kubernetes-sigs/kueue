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

package jobframework

import (
	"sigs.k8s.io/kueue/pkg/workload"
)

// JobReconciler event reason list
const (
	ReasonStarted               = "Started"
	ReasonSuspended             = "Suspended"
	ReasonStopped               = "Stopped"
	ReasonDeleted               = "Deleted"
	ReasonCreatedWorkload       = workload.ReasonCreatedWorkload
	ReasonDeletedWorkload       = "DeletedWorkload"
	ReasonFailedCreateWorkload  = workload.ReasonFailedCreateWorkload
	ReasonUpdatedWorkload       = "UpdatedWorkload"
	ReasonFinishedWorkload      = "FinishedWorkload"
	ReasonErrWorkloadCompose    = "ErrWorkloadCompose"
	ReasonUpdatedAdmissionCheck = "UpdatedAdmissionCheck"
	ReasonJobNestingTooDeep     = "JobNestingTooDeep"

	// ReasonWaitingForSliceEviction tells why a suspended job is not started on its admitted workload slice.
	// The slice took a deactivation, and the job waits until the workload controller evicts it.
	ReasonWaitingForSliceEviction = "WaitingForSliceEviction"

	ReasonPrebuiltWorkloadHasAnotherController = "PrebuiltWorkloadHasAnotherController"
	ReasonPrebuiltWorkloadFinished             = "PrebuiltWorkloadFinished"

	ReasonWorkloadPriorityClassNotFound = "WorkloadPriorityClassNotFound"
	ReasonPriorityClassNotFound         = "PriorityClassNotFound"

	// ReasonInvalidWaitForPodsReady is used when an object's WaitForPodsReady annotation is ignored
	// because it is invalid.
	ReasonInvalidWaitForPodsReady = "InvalidWaitForPodsReady"
)
