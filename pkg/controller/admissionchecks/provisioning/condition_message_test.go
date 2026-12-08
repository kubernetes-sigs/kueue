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

package provisioning

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
)

func TestConditionMessage(t *testing.T) {
	cases := map[string]struct {
		conditions []metav1.Condition
		condType   string
		want       string
	}{
		"returns the condition message": {
			conditions: []metav1.Condition{{
				Type:    autoscaling.Failed,
				Status:  metav1.ConditionTrue,
				Message: "capacity unavailable",
			}},
			condType: autoscaling.Failed,
			want:     "capacity unavailable",
		},
		"returns an empty message when the condition is absent": {
			conditions: []metav1.Condition{{
				Type:    autoscaling.Provisioned,
				Status:  metav1.ConditionTrue,
				Message: "provisioned",
			}},
			condType: autoscaling.Failed,
			want:     "",
		},
		"returns an empty message when the request has no conditions": {
			condType: autoscaling.BookingExpired,
			want:     "",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pr := &autoscaling.ProvisioningRequest{
				Status: autoscaling.ProvisioningRequestStatus{Conditions: tc.conditions},
			}
			if diff := cmp.Diff(tc.want, conditionMessage(pr, tc.condType)); diff != "" {
				t.Errorf("unexpected condition message (-want/+got):\n%s", diff)
			}
		})
	}
}
