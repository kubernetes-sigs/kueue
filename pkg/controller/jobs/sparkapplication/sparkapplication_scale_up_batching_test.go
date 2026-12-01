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
	"testing"

	"github.com/google/go-cmp/cmp"
	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"

	"sigs.k8s.io/kueue/pkg/features"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestScaleUpBatchSize(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForSparkApplication, true)
	base := testingsparkapplication.MakeSparkApplication("spark", "ns").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true}).
		AppState(sparkv1beta2.ApplicationStateRunning).
		SubmissionID("submission")
	cases := map[string]struct {
		app            *sparkv1beta2.SparkApplication
		wantSize       int32
		wantConfigured bool
	}{
		"one pending pod still has a batch size of one": {
			app:            base.Clone().SparkConf(sparkMaxPendingPodsConfig, "1").Obj(),
			wantSize:       1,
			wantConfigured: true,
		},
		"absent limit disables batching": {
			app: base.Clone().Obj(),
		},
		"limit at the batching cap uses fifty percent": {
			app:            base.Clone().SparkConf(sparkMaxPendingPodsConfig, "1000").Obj(),
			wantSize:       500,
			wantConfigured: true,
		},
		"limit above the batching cap disables batching": {
			app: base.Clone().SparkConf(sparkMaxPendingPodsConfig, "1001").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			size, configured := (*SparkApplication)(tc.app).ScaleUpBatchSize()
			if diff := cmp.Diff(tc.wantSize, size); diff != "" {
				t.Errorf("batch size (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantConfigured, configured); diff != "" {
				t.Errorf("batching configured (-want,+got):\n%s", diff)
			}
		})
	}
}
