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

package queue

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func makeDRAVariantInfo(log logr.Logger, created time.Time, name, parent, deviceClass string, count int64) *workload.Info {
	wl := utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").Creation(created)
	if parent != "" {
		wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parent, "uid-"+parent)
	}
	return workload.NewInfo(log, wl.Obj(), workload.WithDRADeviceRequests([]workload.DRADeviceRequest{{PodSet: kueue.DefaultPodSetName, DeviceClass: deviceClass, CountPerPod: count}}))
}

func TestPendingDRADevicesCountEachParentOnce(t *testing.T) {
	now := time.Now()
	variant := func(log logr.Logger, i int, count int64) *workload.Info {
		return makeDRAVariantInfo(log, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "gpu", count)
	}
	// Each case starts with three Variants of one Parent requesting 1 device each
	// and one regular Workload requesting 2 devices, all pending.
	tests := map[string]struct {
		do func(logr.Logger, *ClusterQueue)
		// wantDevices and wantDevicesGateOff are the pending devices with the
		// ConcurrentAdmission gate enabled and disabled.
		wantDevices        int64
		wantDevicesGateOff int64
	}{
		"three Variants of one Parent and one regular Workload pending": {
			do:                 func(logr.Logger, *ClusterQueue) {},
			wantDevices:        3,
			wantDevicesGateOff: 5,
		},
		"one Variant checked out": {
			do: func(_ logr.Logger, cq *ClusterQueue) {
				cq.Pop()
			},
			wantDevices:        3,
			wantDevicesGateOff: 5,
		},
		"the checked-out Variant requeued as inadmissible": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			},
			wantDevices:        3,
			wantDevicesGateOff: 5,
		},
		// The Parent's requests are taken from the Variant updated last.
		"one Variant inadmissible and one Variant in the heap updated to request 2 devices": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
				cq.PushOrUpdate(variant(log, 2, 2))
			},
			wantDevices:        4,
			wantDevicesGateOff: 6,
		},
		// The inflight Variants are the only Variants of the Parent left, and
		// request different device counts.
		"only two checked-out Variants requesting different device counts left": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				popped := cq.Pop()
				cq.requeueIfNotPresent(log, popped, false, RequeueReasonGeneric, "")
				cq.PushOrUpdate(variant(log, 2, 2))
				cq.Delete(log, workload.Key(popped.Obj))
				cq.Pop()
				cq.Pop()
			},
			wantDevices:        4,
			wantDevicesGateOff: 5,
		},
		"all Variants deleted": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				popped := cq.Pop()
				cq.requeueIfNotPresent(log, popped, false, RequeueReasonGeneric, "")
				cq.PushOrUpdate(variant(log, 2, 2))
				cq.Delete(log, workload.Key(popped.Obj))
				cq.Pop()
				cq.Pop()
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-1"))
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-2"))
			},
			wantDevices:        2,
			wantDevicesGateOff: 2,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			for _, gateOn := range []bool{true, false} {
				t.Run(fmt.Sprintf("ConcurrentAdmission=%t", gateOn), func(t *testing.T) {
					features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, gateOn)
					features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
					ctx, log := utiltesting.ContextWithLog(t)
					cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
					for i := range 3 {
						cq.PushOrUpdate(variant(log, i, 1))
					}
					cq.PushOrUpdate(makeDRAVariantInfo(log, now.Add(3*time.Second), "regular", "", "gpu", 2))
					tc.do(log, cq)
					want := tc.wantDevices
					if !gateOn {
						want = tc.wantDevicesGateOff
					}
					if got := cq.pendingDRADevices()["gpu"]; !got.Equal(resources.NewAmount(want)) {
						t.Errorf("pending GPU devices = %s, want %d", got, want)
					}

				})
			}
		})
	}
}

func TestPendingDRADeviceAggregate(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
	old := makeDRAVariantInfo(log, now, "old", "parent", "old-class", 2)
	new := makeDRAVariantInfo(log, now.Add(time.Second), "new", "parent", "new-class", 5)
	check := func(wantOld, wantNew int64) {
		t.Helper()
		for class, want := range map[string]int64{"old-class": wantOld, "new-class": wantNew} {
			if got := cq.workloads.pendingDRADevicesTotal[class]; !got.Equal(resources.NewAmount(want)) {
				t.Errorf("incremental aggregate %s = %v, want %d", class, got, want)
			}
		}
	}
	cq.PushOrUpdate(old)
	check(2, 0)
	cq.PushOrUpdate(new)
	check(0, 5)
	cq.Pop()
	check(0, 5)
	cq.Pop()
	check(0, 0)
	if got := cq.pendingDRADevices()["new-class"]; !got.Equal(resources.NewAmount(5)) {
		t.Errorf("all-inflight parent pending devices = %v, want 5", got)
	}
	cq.Delete(log, workload.Key(old.Obj))
	cq.Delete(log, workload.Key(new.Obj))
	check(0, 0)
	for _, class := range []string{"old-class", "new-class"} {
		if got, exists := cq.pendingDRADevices()[class]; !exists || got.Sign() != 0 {
			t.Errorf("expected zero series for %s, got %v (exists %t)", class, got, exists)
		}
	}
}

func BenchmarkPendingDRADevicesManyParents(b *testing.B) {
	features.SetFeatureGateDuringTest(b, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(b, features.KueueDRAIntegration, true)
	ctx, log := utiltesting.ContextWithLog(b)
	now := time.Now()
	cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
	for i := range 10000 {
		wl := makeDRAVariantInfo(log, now, fmt.Sprintf("variant-%d", i), fmt.Sprintf("parent-%d", i), "gpu", 1)
		cq.PushOrUpdate(wl)
	}
	b.ResetTimer()
	for range b.N {
		if got := cq.pendingDRADevices()["gpu"]; !got.Equal(resources.NewAmount(10000)) {
			b.Fatalf("pending gpu = %v, want 10000", got)
		}
	}
}
