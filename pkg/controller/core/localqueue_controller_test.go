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

package core

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

const (
	resourceGPU = corev1.ResourceName("GPU")
)

const pendingWlKey queueafs.WorkloadReference = "ns/pending-wl"

func TestLocalQueueReconcile(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	clock := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
	cases := map[string]struct {
		clusterQueue          *kueue.ClusterQueue
		clusterQueueNotCached bool
		deleteClusterQueue    bool
		localQueue            *kueue.LocalQueue
		wantLocalQueue        *kueue.LocalQueue
		wantError             error
		afsConfig             *config.AdmissionFairSharing
		runningWls            []kueue.Workload
		wantRequeueAfter      *time.Duration
		initialLedgerEntry    queueafs.UsageLedgerEntry
		pendingEntryPenalty   corev1.ResourceList
		wantLedgerEntry       *queueafs.UsageLedgerEntry
	}{
		"local queue with Hold StopPolicy": {
			clusterQueue: utiltestingapi.MakeClusterQueue("test-cluster-queue").
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				PendingWorkloads(1).
				StopPolicy(kueue.Hold).
				Generation(1).
				Obj(),
			wantLocalQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				PendingWorkloads(0).
				StopPolicy(kueue.Hold).
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					StoppedReason,
					localQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantError: nil,
		},
		"held local queue still updates AFS consumed usage": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-hold-afs").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-hold-afs", "default").
				ClusterQueue("cq-hold-afs").
				StopPolicy(kueue.Hold).
				Generation(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      now.Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-hold-afs", "default").
					Queue("lq-hold-afs").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq-hold-afs", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-hold-afs", "default").
				ClusterQueue("cq-hold-afs").
				StopPolicy(kueue.Hold).
				Generation(1).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					StoppedReason,
					localQueueIsInactiveMsg,
					1,
				).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("6"),
							},
						},
					}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("6"),
				}),
				LastUpdate:      clock.Now(),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"held local queue with a pending entry penalty waits for the sampling interval": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-hold-penalty").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-hold-penalty", "default").
				ClusterQueue("cq-hold-penalty").
				StopPolicy(kueue.Hold).
				Generation(1).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-1 * time.Minute),
				StatusAccounted: true,
			},
			pendingEntryPenalty: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-hold-penalty", "default").
				ClusterQueue("cq-hold-penalty").
				StopPolicy(kueue.Hold).
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					StoppedReason,
					localQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-1 * time.Minute),
				StatusAccounted: true,
			},
			wantRequeueAfter: new(4 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"held local queue skips the AFS sample while its ClusterQueue is missing": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-other").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-hold-missing-cq", "default").
				ClusterQueue("cq-missing").
				StopPolicy(kueue.Hold).
				Generation(1).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      now.Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-hold-missing-cq", "default").
				ClusterQueue("cq-missing").
				StopPolicy(kueue.Hold).
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					StoppedReason,
					localQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      now.Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
			wantRequeueAfter: new(5 * time.Minute),
		},
		"local queue with HoldAndDrain StopPolicy": {
			clusterQueue: utiltestingapi.MakeClusterQueue("test-cluster-queue").
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				PendingWorkloads(1).
				StopPolicy(kueue.HoldAndDrain).
				Generation(1).
				Obj(),
			wantLocalQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				PendingWorkloads(0).
				StopPolicy(kueue.HoldAndDrain).
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					StoppedReason,
					localQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantError: nil,
		},
		"cluster queue is inactive": {
			clusterQueue: utiltestingapi.MakeClusterQueue("test-cluster-queue").
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				PendingWorkloads(1).
				Generation(1).
				Obj(),
			wantLocalQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				PendingWorkloads(0).
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					clusterQueueIsInactiveReason,
					clusterQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantRequeueAfter: new(time.Duration(0)),
			wantError:        nil,
		},
		"local queue still updates AFS consumed usage while its cluster queue is held": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-hold-afs").
				StopPolicy(kueue.Hold).
				Active(metav1.ConditionFalse).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-cq-hold-afs", "default").
				ClusterQueue("cq-hold-afs").
				Generation(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-cq-hold-afs", "default").
					Queue("lq-cq-hold-afs").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq-hold-afs", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-cq-hold-afs", "default").
				ClusterQueue("cq-hold-afs").
				Generation(1).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					clusterQueueIsInactiveReason,
					clusterQueueIsInactiveMsg,
					1,
				).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("6"),
							},
						},
					}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("6"),
				}),
				LastUpdate:      clock.Now(),
				StatusAccounted: true,
			},
			wantRequeueAfter: new(5 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue retries the AFS sample while its new cluster queue isn't cached": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-not-cached").
				Obj(),
			clusterQueueNotCached: true,
			localQueue: utiltestingapi.MakeLocalQueue("lq-cq-not-cached", "default").
				ClusterQueue("cq-not-cached").
				Generation(1).
				Obj(),
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-cq-not-cached", "default").
				ClusterQueue("cq-not-cached").
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					clusterQueueIsInactiveReason,
					clusterQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantRequeueAfter: new(5 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue retries the AFS sample while its active cluster queue isn't cached yet": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-not-cached").
				Active(metav1.ConditionTrue).
				Obj(),
			clusterQueueNotCached: true,
			localQueue: utiltestingapi.MakeLocalQueue("lq-cq-not-cached", "default").
				ClusterQueue("cq-not-cached").
				Generation(1).
				Obj(),
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-cq-not-cached", "default").
				ClusterQueue("cq-not-cached").
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionTrue,
					"Ready",
					"Can submit new workloads to localQueue",
					1,
				).
				Obj(),
			wantRequeueAfter: new(5 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"cluster queue deleted while its scheduler cache entry is still present": {
			clusterQueue: utiltestingapi.MakeClusterQueue("test-cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("rf").Resource(corev1.ResourceCPU, "10").Obj()).
				Active(metav1.ConditionTrue).
				Obj(),
			deleteClusterQueue: true,
			localQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				Generation(1).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("test-queue").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("test-cluster-queue", "rf", now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("test-cluster-queue").
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					"ClusterQueueDoesNotExist",
					clusterQueueIsInactiveMsg,
					1,
				).
				Obj(),
			wantError: nil,
		},
		"local queue decaying usage decays if there is no running workloads": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      now.Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					}).
				Obj(),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue keeps the sampling interval for a pending penalty while its cluster queue is held": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-hold-penalty").
				StopPolicy(kueue.Hold).
				Active(metav1.ConditionFalse).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-hold-penalty", "default").
				ClusterQueue("cq-hold-penalty").
				Generation(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-time.Minute),
				StatusAccounted: true,
			},
			pendingEntryPenalty: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-hold-penalty", "default").
				ClusterQueue("cq-hold-penalty").
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					clusterQueueIsInactiveReason,
					clusterQueueIsInactiveMsg,
					1,
				).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			// No sample is taken, so the ledger entry stays as it was.
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-time.Minute),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
			// 5m interval - 1m elapsed = 4m remaining.
			wantRequeueAfter: new(4 * time.Minute),
		},
		// A ClusterQueue can be inactive without a StopPolicy, for example while
		// a ResourceFlavor is missing.
		"local queue keeps the sampling interval for a pending penalty while its cluster queue is inactive without a stop policy": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-inactive-penalty").
				Active(metav1.ConditionFalse).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-inactive-penalty", "default").
				ClusterQueue("cq-inactive-penalty").
				Generation(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-time.Minute),
				StatusAccounted: true,
			},
			pendingEntryPenalty: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-inactive-penalty", "default").
				ClusterQueue("cq-inactive-penalty").
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionFalse,
					clusterQueueIsInactiveReason,
					clusterQueueIsInactiveMsg,
					1,
				).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-time.Minute),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
			wantRequeueAfter: new(4 * time.Minute),
		},
		"local queue keeps the sampling interval for a pending penalty while its cluster queue is active": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-active-penalty").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-active-penalty", "default").
				ClusterQueue("cq-active-penalty").
				Generation(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-time.Minute),
				StatusAccounted: true,
			},
			pendingEntryPenalty: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-active-penalty", "default").
				ClusterQueue("cq-active-penalty").
				Generation(1).
				Condition(
					kueue.LocalQueueActive,
					metav1.ConditionTrue,
					"Ready",
					"Can submit new workloads to localQueue",
					1,
				).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-time.Minute),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
			wantRequeueAfter: new(4 * time.Minute),
		},
		"local queue decaying usage sums the previous state and running workloads": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("6"),
							},
						},
					}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue decaying usage sums the usage from different flavors and resources": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
					resourceGPU:        resource.MustParse("16"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				ReservingWorkloads(3).
				AdmittedWorkloads(3).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("6"),
								"GPU":              resource.MustParse("10"),
							},
						},
					}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-1", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "2").
					SimpleReserveQuota("cq", "rf-1", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-2", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "2").
					SimpleReserveQuota("cq", "rf-2", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-3", "default").
					Queue("lq").
					Request("GPU", "4").
					SimpleReserveQuota("cq", "rf-3", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue decaying usage sums the previous state and running workloads half time twice larger than sampling": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("6828427124n"),
							},
						},
					}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 10 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue decaying usage sums the previous state and running workloads with long half time": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("7980769063n"),
							},
						},
					}).
				Obj(),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 24 * time.Hour},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue decaying usage sums the previous state and running GPU workloads half time twice larger than sampling": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					resourceGPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								resourceGPU: resource.MustParse("6828427124n"),
							},
						},
					}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request("GPU", "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 10 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue decaying usage resets to 0 when half life is 0": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					resourceGPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{},
					}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request("GPU", "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 0 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue decaying usage is not reconciled if not enough time has passed": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now().Add(-4 * time.Minute)),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("8")},
						},
					}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-4 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("test-queue", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now().Add(-4 * time.Minute)),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("8")},
						},
					}).
				Obj(),
			wantRequeueAfter: new(time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue with uninitialized cache initializes status": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate:        metav1.NewTime(clock.Now()),
							ConsumedResources: corev1.ResourceList{},
						},
					}).
				Obj(),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue with uninitialized cache and no prior status seeds empty usage": {
			// The admitted workload must not be counted at full weight here:
			// its entry penalty is added by the workload reconciler, and a
			// full-usage seed would double-count the admission (#12783).
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now()),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("0"),
							},
						},
					}).
				Obj(),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue with uninitialized cache seeds from persisted status usage": {
			// Restart recovery: the persisted status EMA (8 CPU) is restored
			// verbatim; the first tick after seeding folds no live usage, so the
			// rebuilt entry stays 8 CPU and converges toward current usage (4 CPU) over ticks.
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now().Add(-5 * time.Minute)),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("8"),
							},
						},
					}).
				Obj(),
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now()),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("8"),
							},
						},
					}).
				Obj(),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue seed merges persisted status into a settlement-created entry": {
			// Restart recovery when settlement wins the race: the entry (2 CPU,
			// StatusAccounted=false) was created by workload settlement before the
			// LocalQueue's first reconcile; the seed merges the persisted history
			// (8 CPU) into it exactly once -> 10 CPU, and the tick then decays
			// toward live usage (4 CPU) over one half-life: 10*0.5 + 4*0.5 = 7.
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now().Add(-5 * time.Minute)),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("8"),
							},
						},
					}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: false,
			},
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now()),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("7"),
							},
						},
					}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("7"),
				}),
				LastUpdate:      clock.Now(),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"local queue seed does not re-merge persisted status into an accounted entry": {
			// Same shape as above but the entry is already StatusAccounted: the
			// persisted 8 CPU must not be added again; the tick decays the entry
			// (2 CPU) toward live usage (4 CPU): 2*0.5 + 4*0.5 = 3.
			clusterQueue: utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now().Add(-5 * time.Minute)),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("8"),
							},
						},
					}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			runningWls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", "default").
					Queue("lq").
					Request(corev1.ResourceCPU, "4").
					SimpleReserveQuota("cq", "rf", clock.Now()).
					AdmittedAt(true, now).
					Obj(),
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue("cq").
				Active(metav1.ConditionTrue).
				ReservingWorkloads(1).
				AdmittedWorkloads(1).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							LastUpdate: metav1.NewTime(clock.Now()),
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("3"),
							},
						},
					}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("3"),
				}),
				LastUpdate:      clock.Now(),
				StatusAccounted: true,
			},
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"AFS reconcile skips when cache is recent but status lacks AdmissionFairSharingStatus": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-afs-skip").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-afs-skip", "default").
				ClusterQueue("cq-afs-skip").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("500m"),
				}),
				// 1s ago: within the 5s sampling interval, so reconcile should skip.
				LastUpdate:      clock.Now().Add(-1 * time.Second),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-afs-skip", "default").
				ClusterQueue("cq-afs-skip").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			// 5s interval - 1s elapsed = 4s remaining
			wantRequeueAfter: new(4 * time.Second),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 60 * time.Second},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Second},
			},
		},
		"penalty settlement LastUpdate does not postpone sampling when LastSample is stale": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-settlement-stale-sample").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-settlement-stale-sample", "default").
				ClusterQueue("cq-settlement-stale-sample").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				// Penalty settlement updated LastUpdate 1s ago, while LastSample is 5m old.
				LastUpdate:      clock.Now().Add(-1 * time.Second),
				LastSample:      clock.Now().Add(-5 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-settlement-stale-sample", "default").
				ClusterQueue("cq-settlement-stale-sample").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				FairSharingStatus(
					&kueue.LocalQueueFairSharingStatus{
						AdmissionFairSharingStatus: &kueue.LocalQueueAdmissionFairSharingStatus{
							ConsumedResources: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
				}),
				LastUpdate:      clock.Now(),
				LastSample:      clock.Now(),
				StatusAccounted: true,
			},
			wantRequeueAfter: new(5 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 1 * time.Second},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"recent LastSample enforces sampling interval even when LastUpdate is older": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-recent-sample").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-recent-sample", "default").
				ClusterQueue("cq-recent-sample").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				LastSample:      clock.Now().Add(-1 * time.Minute),
				StatusAccounted: true,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-recent-sample", "default").
				ClusterQueue("cq-recent-sample").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("8"),
				}),
				LastUpdate:      clock.Now().Add(-5 * time.Minute),
				LastSample:      clock.Now().Add(-1 * time.Minute),
				StatusAccounted: true,
			},
			wantRequeueAfter: new(4 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"entry created with LastSample stamped preserves sampling interval when StatusAccounted is false": {
			clusterQueue: utiltestingapi.MakeClusterQueue("cq-unaccounted-recent-sample").
				Active(metav1.ConditionTrue).
				Obj(),
			localQueue: utiltestingapi.MakeLocalQueue("lq-unaccounted-recent-sample", "default").
				ClusterQueue("cq-unaccounted-recent-sample").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			initialLedgerEntry: queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
				}),
				LastUpdate:      clock.Now().Add(-1 * time.Minute),
				LastSample:      clock.Now().Add(-1 * time.Minute),
				StatusAccounted: false,
			},
			wantLocalQueue: utiltestingapi.MakeLocalQueue("lq-unaccounted-recent-sample", "default").
				ClusterQueue("cq-unaccounted-recent-sample").
				Active(metav1.ConditionTrue).
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("1")),
				}).
				Obj(),
			wantLedgerEntry: &queueafs.UsageLedgerEntry{
				Usage: queueafs.UsageFromResourceList(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4"),
				}),
				LastUpdate:      clock.Now().Add(-1 * time.Minute),
				LastSample:      clock.Now().Add(-1 * time.Minute),
				StatusAccounted: true,
			},
			wantRequeueAfter: new(4 * time.Minute),
			afsConfig: &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{
				tc.clusterQueue,
				tc.localQueue,
			}
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithStatusSubresource(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				Build()

			ctxWithLogger, log := utiltesting.ContextWithLog(t)
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			if !tc.clusterQueueNotCached {
				if err := cqCache.AddClusterQueue(ctxWithLogger, tc.clusterQueue); err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				if err := qManager.AddClusterQueue(ctxWithLogger, tc.clusterQueue); err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			}
			_ = cqCache.AddLocalQueue(tc.localQueue)
			for _, wl := range tc.runningWls {
				cqCache.AddOrUpdateWorkload(t.Context(), log, &wl)
			}
			_ = qManager.AddLocalQueue(ctxWithLogger, tc.localQueue)
			if tc.deleteClusterQueue {
				if err := cl.Delete(ctxWithLogger, tc.clusterQueue); err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			}
			if tc.initialLedgerEntry.Usage != nil {
				lqKey := utilqueue.Key(tc.localQueue)
				qManager.AfsUsageLedger.Update(lqKey, func(queueafs.UsageLedgerEntry, bool) queueafs.UsageLedgerEntry {
					return tc.initialLedgerEntry
				})
			}
			if tc.pendingEntryPenalty != nil {
				qManager.AfsUsageLedger.PushPenalty(utilqueue.Key(tc.localQueue), pendingWlKey, queueafs.UsageFromResourceList(tc.pendingEntryPenalty), clock.Now())
			}
			reconciler := NewLocalQueueReconciler(cl, qManager, cqCache,
				WithClock(clock),
				WithAdmissionFairSharingConfig(tc.afsConfig))

			ctx, ctxCancel := context.WithCancel(ctxWithLogger)
			defer ctxCancel()

			result, gotError := reconciler.Reconcile(
				ctx,
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(tc.localQueue)},
			)
			if tc.wantRequeueAfter != nil {
				if diff := cmp.Diff(*tc.wantRequeueAfter, result.RequeueAfter); diff != "" {
					t.Errorf("unexpected reconcile requeue after (-want/+got):\n%s", diff)
				}
			}

			if diff := cmp.Diff(tc.wantError, gotError); diff != "" {
				t.Errorf("unexpected reconcile error (-want/+got):\n%s", diff)
			}

			gotLocalQueue := &kueue.LocalQueue{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.localQueue), gotLocalQueue); err != nil {
				if tc.wantLocalQueue != nil && !apierrors.IsNotFound(err) {
					t.Fatalf("Could not get LocalQueue after reconcile: %v", err)
				}
				gotLocalQueue = nil
			}

			cmpOpts := cmp.Options{
				cmpopts.EquateEmpty(),
				behavioral.IgnoreConditionTimestamps,
				behavioral.IgnoreObjectMetaResourceVersion,
				cmpopts.IgnoreFields(kueue.LocalQueueAdmissionFairSharingStatus{}, "LastUpdate"),
			}
			if diff := cmp.Diff(tc.wantLocalQueue, gotLocalQueue, cmpOpts...); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}

			if tc.pendingEntryPenalty != nil {
				// The per-Workload record must survive the tick's entry rewrite,
				// or the later settlement finds nothing to fold.
				gotEntry, _ := qManager.AfsUsageLedger.Get(utilqueue.Key(tc.localQueue))
				if !gotEntry.HasPenaltyRecord(pendingWlKey) {
					t.Error("the reconcile tick dropped the pending per-Workload penalty record")
				}
			}

			if tc.wantLedgerEntry != nil {
				gotEntry, found := qManager.AfsUsageLedger.Get(utilqueue.Key(tc.localQueue))
				if !found {
					t.Fatal("expected an AfsUsageLedger entry after reconcile")
				}
				if diff := cmp.Diff(tc.wantLedgerEntry.Usage, gotEntry.Usage, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("unexpected ledger entry Usage (-want,+got):\n%s", diff)
				}
				if !gotEntry.LastUpdate.Equal(tc.wantLedgerEntry.LastUpdate) {
					t.Errorf("unexpected ledger entry LastUpdate: want %v, got %v", tc.wantLedgerEntry.LastUpdate, gotEntry.LastUpdate)
				}
				if !tc.wantLedgerEntry.LastSample.IsZero() && !gotEntry.LastSample.Equal(tc.wantLedgerEntry.LastSample) {
					t.Errorf("unexpected ledger entry LastSample: want %v, got %v", tc.wantLedgerEntry.LastSample, gotEntry.LastSample)
				}
				if gotEntry.StatusAccounted != tc.wantLedgerEntry.StatusAccounted {
					t.Errorf("unexpected ledger entry StatusAccounted: want %t, got %t", tc.wantLedgerEntry.StatusAccounted, gotEntry.StatusAccounted)
				}
			}
		})
	}
}

// TestLocalQueueReconcileAdmissionFairSharingUsageMetric checks the AFS usage
// series of an active LocalQueue, of a stopped LocalQueue, whose sample must not
// recreate the series that stopping it cleared, and of a LocalQueue that
// resumes after a sample taken while it was stopped.
func TestLocalQueueReconcileAdmissionFairSharingUsageMetric(t *testing.T) {
	cases := map[string]struct {
		localQueue *kueue.LocalQueue
		resume     bool
		// wantUsage is nil when no series is expected.
		wantUsage *float64
	}{
		"active LocalQueue": {
			localQueue: utiltestingapi.MakeLocalQueue("lq-afs-metric", "default").
				ClusterQueue("cq-afs-metric").
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("2")),
				}).
				Active(metav1.ConditionTrue).
				Obj(),
			// One half-life decays cached usage to CPU=4 and GPU=2.
			// Pending penalties add CPU=1 and GPU=1: ((4+1)*2 + (2+1)*10) / 2 = 20.
			wantUsage: new(float64(20)),
		},
		"stopped LocalQueue": {
			localQueue: utiltestingapi.MakeLocalQueue("lq-afs-metric", "default").
				ClusterQueue("cq-afs-metric").
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("2")),
				}).
				StopPolicy(kueue.Hold).
				Obj(),
		},
		"LocalQueue resumed after a sample while stopped": {
			localQueue: utiltestingapi.MakeLocalQueue("lq-afs-metric", "default").
				ClusterQueue("cq-afs-metric").
				FairSharing(&kueue.FairSharing{
					Weight: new(resource.MustParse("2")),
				}).
				StopPolicy(kueue.Hold).
				Obj(),
			resume:    true,
			wantUsage: new(float64(20)),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			clock := testingclock.NewFakeClock(now)
			afsConfig := &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
				ResourceWeights: map[corev1.ResourceName]float64{
					corev1.ResourceCPU: 2,
					resourceGPU:        10,
				},
			}
			clusterQueue := utiltestingapi.MakeClusterQueue("cq-afs-metric").
				Active(metav1.ConditionTrue).
				Obj()
			localQueue := tc.localQueue.DeepCopy()
			lqKey := utilqueue.Key(localQueue)
			defer kueuemetrics.ClearLocalQueueMetrics(kueuemetrics.LocalQueueReference{
				Name:      kueue.LocalQueueName(localQueue.Name),
				Namespace: localQueue.Namespace,
			})

			objs := []client.Object{clusterQueue, localQueue}
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithStatusSubresource(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				Build()

			ctx, _ := utiltesting.ContextWithLog(t)
			cqCache := schdcache.New(cl)
			if err := cqCache.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			_ = cqCache.AddLocalQueue(localQueue)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithAdmissionFairSharing(afsConfig))
			if err := qManager.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			// Like the Create handler, only a LocalQueue that isn't stopped joins the queue manager.
			if localQueue.Spec.StopPolicy == nil {
				if err := qManager.AddLocalQueue(ctx, localQueue); err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
			}
			qManager.AfsUsageLedger.SetForTest(lqKey, corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("8"),
				resourceGPU:        resource.MustParse("4"),
			}, now.Add(-5*time.Minute))
			qManager.AfsUsageLedger.PushPenalty(lqKey, pendingWlKey, queueafs.UsageFromResourceList(corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"),
				resourceGPU:        resource.MustParse("1"),
			}), now)

			reconciler := NewLocalQueueReconciler(cl, qManager, cqCache,
				WithClock(clock),
				WithAdmissionFairSharingConfig(afsConfig))

			if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(localQueue)}); err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}
			gotLq := &kueue.LocalQueue{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(localQueue), gotLq); err != nil {
				t.Fatalf("Getting the LocalQueue: %v", err)
			}
			if gotLq.Status.FairSharing == nil || gotLq.Status.FairSharing.AdmissionFairSharingStatus == nil {
				t.Fatal("Expected the LocalQueue to be sampled")
			}
			if tc.resume {
				resumed := gotLq.DeepCopy()
				resumed.Spec.StopPolicy = new(kueue.None)
				reconciler.Update(event.TypedUpdateEvent[*kueue.LocalQueue]{ObjectOld: gotLq, ObjectNew: resumed})
			}

			got := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueAdmissionFairSharingUsage, map[string]string{
				"name":          localQueue.Name,
				"namespace":     localQueue.Namespace,
				"cluster_queue": string(localQueue.Spec.ClusterQueue),
			})
			if tc.wantUsage == nil {
				if len(got) != 0 {
					t.Fatalf("Expected no LocalQueue AFS usage metric, got %d", len(got))
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("Expected one LocalQueue AFS usage metric, got %d", len(got))
			}
			if got[0].Value != *tc.wantUsage {
				t.Fatalf("Expected LocalQueue AFS usage metric value %v, got %v", *tc.wantUsage, got[0].Value)
			}
		})
	}
}

// TestLocalQueueUpdateStatusIfChanged verifies the recomputed LocalQueue status and that the status
// is written to the API server only when it changes.
func TestLocalQueueUpdateStatusIfChanged(t *testing.T) {
	const (
		cqName   = "test-cluster-queue"
		lqName   = "test-queue"
		readyMsg = "Can submit new workloads to localQueue"
	)
	cases := map[string]struct {
		localQueue        *kueue.LocalQueue
		conditionStatus   metav1.ConditionStatus
		reason            string
		message           string
		wantLocalQueue    *kueue.LocalQueue
		wantStatusUpdates int
	}{
		"status unchanged": {
			localQueue: utiltestingapi.MakeLocalQueue(lqName, "default").
				ClusterQueue(cqName).
				Generation(1).
				Condition(kueue.LocalQueueActive, metav1.ConditionTrue, "Ready", readyMsg, 1).
				Obj(),
			conditionStatus: metav1.ConditionTrue,
			reason:          "Ready",
			message:         readyMsg,
			wantLocalQueue: utiltestingapi.MakeLocalQueue(lqName, "default").
				ClusterQueue(cqName).
				Generation(1).
				Condition(kueue.LocalQueueActive, metav1.ConditionTrue, "Ready", readyMsg, 1).
				Obj(),
		},
		"condition changes": {
			localQueue: utiltestingapi.MakeLocalQueue(lqName, "default").
				ClusterQueue(cqName).
				Generation(1).
				Condition(kueue.LocalQueueActive, metav1.ConditionFalse, clusterQueueIsInactiveReason, clusterQueueIsInactiveMsg, 1).
				Obj(),
			conditionStatus: metav1.ConditionTrue,
			reason:          "Ready",
			message:         readyMsg,
			wantLocalQueue: utiltestingapi.MakeLocalQueue(lqName, "default").
				ClusterQueue(cqName).
				Generation(1).
				Condition(kueue.LocalQueueActive, metav1.ConditionTrue, "Ready", readyMsg, 1).
				Obj(),
			wantStatusUpdates: 1,
		},
		"stale pending workloads count": {
			localQueue: utiltestingapi.MakeLocalQueue(lqName, "default").
				ClusterQueue(cqName).
				Generation(1).
				PendingWorkloads(3).
				Condition(kueue.LocalQueueActive, metav1.ConditionTrue, "Ready", readyMsg, 1).
				Obj(),
			conditionStatus: metav1.ConditionTrue,
			reason:          "Ready",
			message:         readyMsg,
			wantLocalQueue: utiltestingapi.MakeLocalQueue(lqName, "default").
				ClusterQueue(cqName).
				Generation(1).
				Condition(kueue.LocalQueueActive, metav1.ConditionTrue, "Ready", readyMsg, 1).
				Obj(),
			wantStatusUpdates: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clusterQueue := utiltestingapi.MakeClusterQueue(cqName).Obj()
			var statusUpdates int
			cl := utiltesting.NewClientBuilder().
				WithObjects(clusterQueue, tc.localQueue).
				WithStatusSubresource(clusterQueue, tc.localQueue).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: utiltesting.CountSubResourceUpdates(&statusUpdates)}).
				Build()
			cqCache := schdcache.New(cl)
			// AddClusterQueue loads the LocalQueues pointing at the ClusterQueue from the client.
			if err := cqCache.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("Inserting clusterQueue in cache: %v", err)
			}
			qManager := qcache.NewManagerForUnitTests(cl, cqCache)
			if err := qManager.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("Inserting clusterQueue in manager: %v", err)
			}
			if err := qManager.AddLocalQueue(ctx, tc.localQueue); err != nil {
				t.Fatalf("Inserting localQueue in manager: %v", err)
			}
			reconciler := NewLocalQueueReconciler(cl, qManager, cqCache)

			if err := reconciler.UpdateStatusIfChanged(ctx, tc.localQueue, tc.conditionStatus, tc.reason, tc.message); err != nil {
				t.Fatalf("Updating localQueue status: %v", err)
			}
			statusCmpOpts := cmp.Options{
				behavioral.IgnoreConditionTimestamps,
				cmpopts.EquateEmpty(),
			}
			if diff := cmp.Diff(tc.wantLocalQueue.Status, tc.localQueue.Status, statusCmpOpts...); diff != "" {
				t.Errorf("unexpected LocalQueueStatus (-want,+got):\n%s", diff)
			}
			if statusUpdates != tc.wantStatusUpdates {
				t.Errorf("unexpected number of status updates: want %d, got %d", tc.wantStatusUpdates, statusUpdates)
			}
		})
	}
}

// A concurrent settlement can stamp a LastUpdate later than now between the
// sampling-interval guard and the sample, so the sample is called directly.
func TestLocalQueueReconcileConsumedUsageClampsFutureLastUpdate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	clock := testingclock.NewFakeClock(now)
	afsConfig := &config.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
	}
	clusterQueue := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj()
	localQueue := utiltestingapi.MakeLocalQueue("test-queue", "default").
		ClusterQueue("cq").
		Active(metav1.ConditionTrue).
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
		Obj()
	lqKey := utilqueue.Key(localQueue)

	objs := []client.Object{clusterQueue, localQueue}
	cl := utiltesting.NewClientBuilder().
		WithObjects(objs...).
		WithStatusSubresource(objs...).
		Build()
	ctx, _ := utiltesting.ContextWithLog(t)
	cqCache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache)
	if err := cqCache.AddClusterQueue(ctx, clusterQueue); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if err := qManager.AddClusterQueue(ctx, clusterQueue); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	// AddClusterQueue already cached the LocalQueue from the client.
	if err := qManager.AddLocalQueue(ctx, localQueue); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	futureLastUpdate := now.Add(5 * time.Minute)
	qManager.AfsUsageLedger.Update(lqKey, func(queueafs.UsageLedgerEntry, bool) queueafs.UsageLedgerEntry {
		return queueafs.UsageLedgerEntry{
			Usage:           queueafs.UsageFromResourceList(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}),
			LastUpdate:      futureLastUpdate,
			StatusAccounted: true,
		}
	})
	reconciler := NewLocalQueueReconciler(cl, qManager, cqCache,
		WithClock(clock),
		WithAdmissionFairSharingConfig(afsConfig))

	lq := localQueue.DeepCopy()
	reconciler.initializeAfsIfNeeded(lq)
	if err := reconciler.reconcileConsumedUsage(ctx, lq); err != nil {
		t.Fatalf("reconcileConsumedUsage() error: %v", err)
	}

	// elapsed clamps to 0, so the usage is kept verbatim instead of inflating
	// via the negative-elapsed path.
	wantResources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}
	gotLq := &kueue.LocalQueue{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(localQueue), gotLq); err != nil {
		t.Fatalf("Could not get LocalQueue: %v", err)
	}
	if diff := cmp.Diff(wantResources, gotLq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("unexpected consumed resources in status (-want,+got):\n%s", diff)
	}
	gotEntry, _ := qManager.AfsUsageLedger.Get(lqKey)
	if diff := cmp.Diff(queueafs.UsageFromResourceList(wantResources), gotEntry.Usage, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("unexpected consumed resources in cache entry (-want,+got):\n%s", diff)
	}
	// Monotonic: the stored timestamp keeps the later value.
	if !gotEntry.LastUpdate.Equal(futureLastUpdate) {
		t.Errorf("unexpected cache entry LastUpdate: want %v, got %v", futureLastUpdate, gotEntry.LastUpdate)
	}
}

// The usage the consumed history decays towards has to be read at the accounting
// anchor on the sampling path as well, not only where the entry penalty settles.
// Sampling admitted usage while settling at quota reservation would decay a
// check-gated Workload's cost away while it still holds quota.
func TestLocalQueueReconcileSamplesAnchoredUsage(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	cases := map[string]struct {
		atQuotaReservation bool
		// The anchor moves only for ClusterQueues that admit on usage, so a
		// LocalQueue under any other ClusterQueue keeps reporting admitted usage.
		admitsOnUsage bool
		wantCPUMilli  int64
	}{
		"the admitted anchor does not sample a Workload that only reserved quota": {
			admitsOnUsage: true,
			wantCPUMilli:  0,
		},
		"the quota-reservation anchor samples it": {
			atQuotaReservation: true,
			admitsOnUsage:      true,
			wantCPUMilli:       2_000,
		},
		"the quota-reservation anchor leaves a ClusterQueue that does not admit on usage alone": {
			atQuotaReservation: true,
			wantCPUMilli:       0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.AdmissionFairSharingAnchorAtQuotaReservation, tc.atQuotaReservation)
			clock := testingclock.NewFakeClock(now)
			afsConfig := &config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			}
			cqWrapper := utiltestingapi.MakeClusterQueue("cq-anchor").Active(metav1.ConditionTrue)
			if tc.admitsOnUsage {
				cqWrapper.AdmissionMode(kueue.UsageBasedAdmissionFairSharing)
			}
			clusterQueue := cqWrapper.Obj()
			localQueue := utiltestingapi.MakeLocalQueue("lq-anchor", "default").
				ClusterQueue("cq-anchor").
				Active(metav1.ConditionTrue).
				Obj()
			lqKey := utilqueue.Key(localQueue)

			objs := []client.Object{clusterQueue, localQueue}
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithStatusSubresource(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}).
				Build()

			ctx, log := utiltesting.ContextWithLog(t)
			cqCache := schdcache.New(cl)
			if err := cqCache.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("couldn't add the cluster queue to the scheduler cache: %v", err)
			}
			// AddClusterQueue already registered the LocalQueue from the client.
			if _, err := cqCache.GetCacheLocalQueue(localQueue.Spec.ClusterQueue, lqKey); err != nil {
				t.Fatalf("the local queue is not in the scheduler cache: %v", err)
			}
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithAdmissionFairSharing(afsConfig))
			if err := qManager.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("couldn't add the cluster queue to the queue manager: %v", err)
			}
			if err := qManager.AddLocalQueue(ctx, localQueue); err != nil {
				t.Fatalf("couldn't add the local queue to the queue manager: %v", err)
			}

			// A Workload holding quota while it waits for its AdmissionChecks:
			// counted by the quota-reservation anchor, invisible to the admitted one.
			reserved := utiltestingapi.MakeWorkload("wl", "default").
				Queue("lq-anchor").
				Request(corev1.ResourceCPU, "4").
				SimpleReserveQuota("cq-anchor", "rf", now).
				Obj()
			if !cqCache.AddOrUpdateWorkload(ctx, log, reserved) {
				t.Fatal("couldn't add the quota-reserving workload to the scheduler cache")
			}

			// One half-life of decay gives live usage weight 0.5. A fresh entry
			// weights it zero, which would make the two anchors indistinguishable.
			qManager.AfsUsageLedger.SetForTest(lqKey, corev1.ResourceList{}, now.Add(-5*time.Minute))

			reconciler := NewLocalQueueReconciler(cl, qManager, cqCache,
				WithClock(clock),
				WithAdmissionFairSharingConfig(afsConfig))
			if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(localQueue)}); err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}

			var got kueue.LocalQueue
			if err := cl.Get(ctx, client.ObjectKeyFromObject(localQueue), &got); err != nil {
				t.Fatalf("couldn't read the LocalQueue back: %v", err)
			}
			gotCPU := got.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
			if gotCPU.MilliValue() != tc.wantCPUMilli {
				t.Errorf("unexpected consumed CPU: want %dm, got %dm", tc.wantCPUMilli, gotCPU.MilliValue())
			}
		})
	}
}

func TestLocalQueueCustomLabelUpdateMetricRefresh(t *testing.T) {
	unbounded := []config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
	}
	bounded := []config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).TrackedValues("alpha", "beta").Obj(),
	}
	mixed := []config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).TrackedValues("alpha", "beta").Obj(),
		utiltestingapi.MakeCustomLabel("cost_lq").SourceLabelKey("cost").SourceKind(config.SourceKindLocalQueue).Obj(),
	}

	testCases := map[string]struct {
		clConfig              []config.ControllerMetricsCustomLabel
		reconcileBeforeUpdate bool
		stopPolicy            kueue.StopPolicy
		queueSelector         labels.Selector
		wantExposed           bool
		// A stopped queue no longer reports pending workloads, but it keeps
		// its admitted Workloads, so these gauges are expected separately.
		wantActiveWorkloadsExposed bool
		wantOldCountersKept        bool
	}{
		"unbounded labels, reconcile before update": {
			clConfig:                   unbounded,
			reconcileBeforeUpdate:      true,
			queueSelector:              labels.Everything(),
			wantExposed:                true,
			wantActiveWorkloadsExposed: true,
		},
		"unbounded labels, update before reconcile": {
			clConfig:                   unbounded,
			queueSelector:              labels.Everything(),
			wantExposed:                true,
			wantActiveWorkloadsExposed: true,
		},
		"bounded labels, reconcile before update": {
			clConfig:                   bounded,
			reconcileBeforeUpdate:      true,
			queueSelector:              labels.Everything(),
			wantExposed:                true,
			wantActiveWorkloadsExposed: true,
			wantOldCountersKept:        true,
		},
		"bounded labels, update before reconcile": {
			clConfig:                   bounded,
			queueSelector:              labels.Everything(),
			wantExposed:                true,
			wantActiveWorkloadsExposed: true,
			wantOldCountersKept:        true,
		},
		"mixed labels": {
			clConfig:                   mixed,
			queueSelector:              labels.Everything(),
			wantExposed:                true,
			wantActiveWorkloadsExposed: true,
		},
		"bounded labels, the same update stops the queue": {
			clConfig:                   bounded,
			stopPolicy:                 kueue.Hold,
			queueSelector:              labels.Everything(),
			wantActiveWorkloadsExposed: true,
			wantOldCountersKept:        true,
		},
		"unbounded labels, the same update stops the queue": {
			clConfig:                   unbounded,
			stopPolicy:                 kueue.Hold,
			queueSelector:              labels.Everything(),
			wantActiveWorkloadsExposed: true,
		},
		"bounded labels, label change makes the queue stop matching the metrics selector": {
			clConfig:      bounded,
			queueSelector: labels.SelectorFromSet(labels.Set{"team": "alpha"}),
		},
		"unbounded labels, label change makes the queue start matching the metrics selector, the same update stops the queue": {
			clConfig:                   unbounded,
			stopPolicy:                 kueue.Hold,
			queueSelector:              labels.SelectorFromSet(labels.Set{"team": "beta"}),
			wantActiveWorkloadsExposed: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cLabels := kueuemetrics.NewCustomLabels(tc.clConfig)
			t.Cleanup(func() {
				kueuemetrics.InitMetricVectors(nil)
			})

			cq := utiltestingapi.MakeClusterQueue("cq").
				Active(metav1.ConditionTrue).
				Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue(cq.Name).
				Label("team", "alpha").
				Obj()
			updatedLQ := lq.DeepCopy()
			updatedLQ.Labels["team"] = "beta"
			if tc.stopPolicy != "" {
				updatedLQ.Spec.StopPolicy = new(tc.stopPolicy)
			}

			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithObjects(cq, lq).WithStatusSubresource(cq, lq).Build()
			lqMetrics := &kueuemetrics.LocalQueueMetricsConfig{
				Enabled:       true,
				QueueSelector: tc.queueSelector,
			}
			cqCache := schdcache.New(cl,
				schdcache.WithCustomLabels(cLabels),
				schdcache.WithLocalQueueMetrics(lqMetrics),
			)
			if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Adding clusterQueue to cache: %v", err)
			}
			qManager := qcache.NewManagerForUnitTests(cl, cqCache,
				qcache.WithCustomLabels(cLabels),
				qcache.WithLocalQueueMetrics(lqMetrics),
				qcache.WithPreemptionExpectations(preemptexpectations.New()),
			)
			r := NewLocalQueueReconciler(cl, qManager, cqCache,
				WithCustomLabels(cLabels),
				WithLocalQueueMetrics(lqMetrics),
			)

			if err := qManager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Adding clusterQueue to manager: %v", err)
			}
			r.Create(event.TypedCreateEvent[*kueue.LocalQueue]{Object: lq})
			wl := utiltestingapi.MakeWorkload("wl", "default").Queue(kueue.LocalQueueName(lq.Name)).Obj()
			if err := qManager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Adding workload to manager: %v", err)
			}
			now := time.Now()
			admittedWl := utiltestingapi.MakeWorkload("admitted-wl", "default").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").
				SimpleReserveQuota("cq", "default", now).
				AdmittedAt(true, now).
				Obj()
			cqCache.AddOrUpdateWorkload(ctx, log, admittedWl)

			// Verify initial metric with custom_team_lq=alpha, which is
			// reported only while the queue matches the metrics selector
			initialAlpha := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueuePendingWorkloads, map[string]string{
				"name":           lq.Name,
				"namespace":      lq.Namespace,
				"custom_team_lq": "alpha",
			})
			if tc.queueSelector.Matches(labels.Set(lq.Labels)) && len(initialAlpha) == 0 {
				t.Fatal("Expected pending workload metric with custom_team_lq=alpha")
			}
			lqRef := kueuemetrics.LocalQueueReference{Name: kueue.LocalQueueName(lq.Name), Namespace: lq.Namespace}
			kueuemetrics.LocalQueueAdmittedWorkload(lqRef, "", time.Second, cLabels.LQGet(utilqueue.Key(lq)), nil)

			// The caches were built from the old LocalQueue, as they are when
			// the update event arrives
			if err := cl.Patch(ctx, updatedLQ, client.MergeFrom(lq)); err != nil {
				t.Fatalf("Updating localQueue: %v", err)
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(lq)}
			updateEvt := event.TypedUpdateEvent[*kueue.LocalQueue]{ObjectOld: lq, ObjectNew: updatedLQ}

			if tc.reconcileBeforeUpdate {
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("Reconcile error: %v", err)
				}
				if !r.Update(updateEvt) {
					t.Fatal("Update returned false")
				}
			} else {
				if !r.Update(updateEvt) {
					t.Fatal("Update returned false")
				}
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("Reconcile error: %v", err)
				}
			}

			// Stale alpha series must be cleaned up
			gotAlpha := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueuePendingWorkloads, map[string]string{
				"name":           lq.Name,
				"namespace":      lq.Namespace,
				"custom_team_lq": "alpha",
			})
			if len(gotAlpha) != 0 {
				t.Errorf("Expected stale custom_team_lq=alpha series to be cleaned up, got %v", gotAlpha)
			}

			// Beta series must be present only while the queue exposes metrics
			gotBeta := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueuePendingWorkloads, map[string]string{
				"name":           lq.Name,
				"namespace":      lq.Namespace,
				"custom_team_lq": "beta",
			})
			if gotExposed := len(gotBeta) != 0; gotExposed != tc.wantExposed {
				t.Errorf("Unexpected custom_team_lq=beta series: wantExposed=%v, got %v", tc.wantExposed, gotBeta)
			}

			betaLabels := map[string]string{"name": lq.Name, "namespace": lq.Namespace, "custom_team_lq": "beta"}
			gotActive := map[string][]utiltestingmetrics.MetricDataPoint{
				"admitted active workloads":  utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueAdmittedActiveWorkloads, betaLabels),
				"reserving active workloads": utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueReservingActiveWorkloads, betaLabels),
			}
			wantActive := 0
			if tc.wantActiveWorkloadsExposed {
				wantActive = 1
			}
			for gauge, got := range gotActive {
				if len(got) != wantActive {
					t.Errorf("Unexpected %s gauge with custom_team_lq=beta: want %d series, got %v", gauge, wantActive, got)
				} else if len(got) == 1 && got[0].Value != 1 {
					t.Errorf("Expected the %s gauge with custom_team_lq=beta to count the admitted workload, got %v", gauge, got)
				}
			}

			// Counters and histograms keep their old series only for bounded
			// labels on a queue that still exposes metrics
			alphaLabels := map[string]string{"name": lq.Name, "namespace": lq.Namespace, "custom_team_lq": "alpha"}
			wantKept := 0
			if tc.wantOldCountersKept {
				wantKept = 1
			}
			if got := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueAdmittedWorkloadsTotal, alphaLabels); len(got) != wantKept {
				t.Errorf("Unexpected admitted workloads counter with custom_team_lq=alpha: want %d series, got %v", wantKept, got)
			} else if len(got) == 1 && got[0].Value != 1 {
				t.Errorf("Expected the kept admitted workloads counter with custom_team_lq=alpha to keep value 1, got %v", got)
			}
			if got := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueAdmissionWaitTime, alphaLabels); len(got) != wantKept {
				t.Errorf("Unexpected admission wait time histogram with custom_team_lq=alpha: want %d series, got %v", wantKept, got)
			}
		})
	}
}

func TestLocalQueueDeleteWithConcurrentFinish(t *testing.T) {
	// Delete drops the custom label values before it takes the queue manager
	// lock, which gives the test a point to wait for.

	testCases := map[string]struct {
		stopPolicy kueue.StopPolicy
	}{
		"active LocalQueue": {
			stopPolicy: kueue.None,
		},
		"LocalQueue on Hold": {
			stopPolicy: kueue.Hold,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cLabels := kueuemetrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
			})
			t.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })

			cq := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "default").
				ClusterQueue(cq.Name).
				Label("team", "a").
				StopPolicy(tc.stopPolicy).
				Obj()
			wl := utiltestingapi.MakeWorkload("wl", "default").
				Queue(kueue.LocalQueueName(lq.Name)).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).Obj(), time.Now()).
				Obj()

			cl := utiltesting.NewClientBuilder().WithObjects(cq, lq).WithStatusSubresource(cq, lq).Build()
			lqMetrics := &kueuemetrics.LocalQueueMetricsConfig{
				Enabled:       true,
				QueueSelector: labels.Everything(),
			}
			cqCache := schdcache.New(cl, schdcache.WithCustomLabels(cLabels), schdcache.WithLocalQueueMetrics(lqMetrics))
			if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Adding clusterQueue to cache: %v", err)
			}
			qManager := qcache.NewManagerForUnitTests(cl, cqCache,
				qcache.WithCustomLabels(cLabels),
				qcache.WithLocalQueueMetrics(lqMetrics),
				qcache.WithPreemptionExpectations(preemptexpectations.New()),
			)
			if err := qManager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Adding clusterQueue to manager: %v", err)
			}

			r := NewLocalQueueReconciler(cl, qManager, cqCache,
				WithCustomLabels(cLabels),
				WithLocalQueueMetrics(lqMetrics),
			)
			wlReconciler := NewWorkloadReconciler(cl, qManager, cqCache, nil, WithWorkloadCustomLabels(cLabels))

			r.Create(event.TypedCreateEvent[*kueue.LocalQueue]{Object: lq})

			// Hold the queue manager lock so that Delete stops before
			// Manager.DeleteLocalQueue, while the LocalQueue is still in the cache.
			qManager.Lock()
			deleted := make(chan struct{})
			go func() {
				r.Delete(event.TypedDeleteEvent[*kueue.LocalQueue]{Object: lq})
				close(deleted)
			}()

			lqKey := string(utilqueue.Key(lq))
			err := wait.PollUntilContextTimeout(ctx, time.Millisecond, wait.ForeverTestTimeout, true, func(context.Context) (bool, error) {
				return !slices.Contains(cLabels.StoredRefsForTest(config.SourceKindLocalQueue), lqKey), nil
			})
			lbls := map[string]string{"name": lq.Name, "namespace": lq.Namespace}
			var recorded []utiltestingmetrics.MetricDataPoint
			if err == nil {
				wlReconciler.reportFinishedWorkload(log, wl)
				recorded = utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueFinishedWorkloadsTotal, lbls)
			}
			qManager.Unlock()
			<-deleted

			if err != nil {
				t.Fatalf("Waiting for Delete to drop the custom label values: %v", err)
			}
			if len(recorded) == 0 {
				t.Fatal("The finished workloads counter was not recorded during Delete")
			}
			if got := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.LocalQueueFinishedWorkloadsTotal, lbls); len(got) != 0 {
				t.Errorf("Unexpected finished workloads counter after Delete: %v", got)
			}
		})
	}
}
