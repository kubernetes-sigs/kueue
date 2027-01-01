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

package debugger

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

type spySimulatorFactory struct {
	calls int
}

func (s *spySimulatorFactory) NewSimulator(_ context.Context, _ []*corev1.Node, _ *podtracker.Tracker, _ ...simulator.Option) (simulator.SchedulerSimulator, error) {
	s.calls++
	return nil, nil
}

func TestDumpAllDoesNotInvokeSchedulerSimulator(t *testing.T) {
	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		planner      kueue.AssignmentPlannerName
	}{
		"with SchedulerLibraryIntegration enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulerLibraryIntegration: true,
			},
			planner: kueue.KubeSchedulerShallowIntegration,
		},
		"with SchedulerLibraryDeepIntegration enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulerLibraryIntegration:     true,
				features.SchedulerLibraryDeepIntegration: true,
			},
			planner: kueue.KubeSchedulerDeepIntegration,
		},
		"with SchedulerLibraryIntegration disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.SchedulerLibraryIntegration: false,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			var loggedErrors []string
			logger := funcr.NewJSON(func(obj string) {
				if strings.Contains(obj, `"error"`) || strings.Contains(obj, "Failed to build snapshot") {
					loggedErrors = append(loggedErrors, obj)
				}
			}, funcr.Options{})
			ctx := ctrl.LoggerInto(t.Context(), logger)

			factory := &spySimulatorFactory{}
			cl := utiltesting.NewFakeClient()
			cache := schdcache.New(cl, schdcache.WithSimulatorFactory(factory))
			cache.AddOrUpdateResourceFlavor(logger, utiltestingapi.MakeResourceFlavor("tas").TopologyName("topology").Obj())
			cache.AddOrUpdateTopology(logger, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
			cqBuilder := utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas").Resource(corev1.ResourceCPU, "1").Obj())
			if tc.planner != "" {
				cqBuilder.Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(tc.planner))
			}
			if err := cache.AddClusterQueue(ctx, cqBuilder.Obj()); err != nil {
				t.Fatalf("AddClusterQueue() returned unexpected error: %v", err)
			}
			queues := qcache.NewManagerForUnitTests(cl, nil)

			dumper := NewDumper(cache, queues)
			dumper.DumpAll(ctx)

			if diff := cmp.Diff(0, factory.calls); diff != "" {
				t.Errorf("NewSimulator call count mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff([]string(nil), loggedErrors, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("unexpected error logs (-want,+got):\n%s", diff)
			}
		})
	}
}
