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
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericiooptions"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/fake"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	cmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestCreateClusterQueue(t *testing.T) {
	testCases := map[string]struct {
		options  *ClusterQueueOptions
		expected *kueue.ClusterQueue
	}{
		"success_create": {
			options: &ClusterQueueOptions{
				Name:             "cq1",
				Cohort:           "cohort",
				QueueingStrategy: "StrictFIFO",
				NamespaceSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{"foo": "bar"},
				},
				ReclaimWithinCohort:          "Any",
				PreemptionWithinClusterQueue: "LowerPriority",
				ResourceGroups: []kueue.ResourceGroup{
					{
						CoveredResources: []corev1.ResourceName{},
						Flavors: []kueue.FlavorQuotas{
							*utiltestingapi.MakeFlavorQuotas("alpha").
								Resource("cpu", "0", "0", "0").
								Resource("memory", "0", "0", "0").
								Obj(),
						},
					},
				},
			},
			expected: &kueue.ClusterQueue{
				APIVersion: "kueue.x-k8s.io/v1beta2", Kind: "ClusterQueue",
				Name: "cq1",
				Spec: kueue.ClusterQueueSpec{
					CohortName:       "cohort",
					QueueingStrategy: kueue.StrictFIFO,
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"foo": "bar"},
					},
					Preemption: &kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					},
					ResourceGroups: []kueue.ResourceGroup{
						{
							CoveredResources: []corev1.ResourceName{},
							Flavors: []kueue.FlavorQuotas{
								*utiltestingapi.MakeFlavorQuotas("alpha").
									Resource("cpu", "0", "0", "0").
									Resource("memory", "0", "0", "0").
									Obj(),
							},
						},
					},
				},
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cq := tc.options.createClusterQueue()
			if diff := cmp.Diff(tc.expected, cq); diff != "" {
				t.Errorf("Unexpected result (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestParseResourceQuotas(t *testing.T) {
	longFlavorName := strings.Repeat("a", 254)
	longResourceName := "example.com/" + strings.Repeat("a", 64)
	// apimachinery does not export these messages, and "-" fails both rules.
	dns1123SubdomainMsg := content.IsDNS1123Subdomain("-")[0]
	labelKeyNamePartMsg := content.IsLabelKey("-")[0]
	testCases := map[string]struct {
		quotaArgs          []string
		borrowingArgs      []string
		lendingArgs        []string
		wantErr            string
		wantResourceGroups []kueue.ResourceGroup
	}{
		"should create one resource group with one flavor and nominalQuota set": {
			quotaArgs: []string{"alpha-2.0:cpu=1;memory=1;example-1.org/memory=5Gi"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory", "example-1.org/memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha-2.0").
							Resource("cpu", "1").
							Resource("memory", "1").
							Resource("example-1.org/memory", "5Gi").
							Obj(),
					},
				},
			},
		},
		"should create one resource group with hyphenated extended resource name": {
			quotaArgs: []string{"alpha:example.com/v100-gpu=1;intel.com/sriov-net=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"example.com/v100-gpu", "intel.com/sriov-net"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("example.com/v100-gpu", "1").
							Resource("intel.com/sriov-net", "2").
							Obj(),
					},
				},
			},
		},
		"should create one resource group with one flavor, zero nominalQuota and borrowingLimit set": {
			quotaArgs:     []string{"alpha:cpu=0;memory=0"},
			borrowingArgs: []string{"alpha:cpu=1;memory=1"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "0", "1").
							Resource("memory", "0", "1").
							Obj(),
					},
				},
			},
		},
		"should fail when a flavor is set in borrowingLimit without nominalQuota": {
			borrowingArgs: []string{"alpha:cpu=1;memory=1"},
			wantErr:       `misconfigured flavor "alpha": flavor is set in --borrowing-limit but has no matching --nominal-quota`,
		},
		"should fail when a flavor is set in lendingLimit without nominalQuota": {
			lendingArgs: []string{"alpha:cpu=1;memory=1"},
			wantErr:     `misconfigured flavor "alpha": flavor is set in --lending-limit but has no matching --nominal-quota`,
		},
		"should fail when a flavor is set in both borrowingLimit and lendingLimit without nominalQuota": {
			borrowingArgs: []string{"alpha:cpu=1"},
			lendingArgs:   []string{"alpha:cpu=1;memory=1"},
			wantErr:       `misconfigured flavor "alpha": flavor is set in --borrowing-limit but has no matching --nominal-quota`,
		},
		"should fail when a flavor in borrowingLimit does not match any flavor in nominalQuota": {
			quotaArgs:     []string{"alpha:cpu=1"},
			borrowingArgs: []string{"beta:cpu=1"},
			wantErr:       `misconfigured flavor "beta": flavor is set in --borrowing-limit but has no matching --nominal-quota`,
		},
		"should create one resource group with two flavors and nominalQuota set": {
			quotaArgs: []string{"alpha:example.com/gpu=1", "beta:example.com/gpu=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("example.com/gpu", "1").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("example.com/gpu", "2").
							Obj(),
					},
				},
			},
		},
		"should create one resource group when flavors list resources in different order": {
			quotaArgs: []string{"alpha:cpu=1;memory=1", "beta:memory=2;cpu=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1").
							Resource("memory", "1").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("cpu", "2").
							Resource("memory", "2").
							Obj(),
					},
				},
			},
		},
		"should keep borrowingLimit and lendingLimit on their resources when flavors list resources in different order": {
			quotaArgs:     []string{"alpha:cpu=1;memory=1", "beta:memory=2;cpu=2"},
			borrowingArgs: []string{"beta:cpu=1"},
			lendingArgs:   []string{"beta:memory=1"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1").
							Resource("memory", "1").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("cpu", "2", "1").
							Resource("memory", "2", "", "1").
							Obj(),
					},
				},
			},
		},
		"should create two resource groups with one flavor each and nominalQuota set": {
			quotaArgs: []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1").
							Resource("memory", "1").
							Obj(),
					},
				},
				{
					CoveredResources: []corev1.ResourceName{"example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("example.com/gpu", "2").
							Obj(),
					},
				},
			},
		},
		"should create two resource groups with multiple flavors and nominalQuota set": {
			quotaArgs: []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2", "gamma:cpu=2;memory=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1").
							Resource("memory", "1").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("gamma").
							Resource("cpu", "2").
							Resource("memory", "2").
							Obj(),
					},
				},
				{
					CoveredResources: []corev1.ResourceName{"example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("example.com/gpu", "2").
							Obj(),
					},
				},
			},
		},
		"should create one resource group with one flavor and all quotas set": {
			quotaArgs:     []string{"alpha:cpu=1;memory=2"},
			borrowingArgs: []string{"alpha:cpu=1;memory=2"},
			lendingArgs:   []string{"alpha:cpu=1;memory=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1", "1", "1").
							Resource("memory", "2", "2", "2").
							Obj(),
					},
				},
			},
		},
		"should create one resource group with two flavors and all quotas set": {
			quotaArgs:     []string{"alpha:example.com/gpu=1", "beta:example.com/gpu=2"},
			borrowingArgs: []string{"alpha:example.com/gpu=1", "beta:example.com/gpu=2"},
			lendingArgs:   []string{"alpha:example.com/gpu=1", "beta:example.com/gpu=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("example.com/gpu", "1", "1", "1").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("example.com/gpu", "2", "2", "2").
							Obj(),
					},
				},
			},
		},
		"should create two resource groups with one flavor each and all quotas set": {
			quotaArgs:     []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2"},
			borrowingArgs: []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2"},
			lendingArgs:   []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1", "1", "1").
							Resource("memory", "1", "1", "1").
							Obj(),
					},
				},
				{
					CoveredResources: []corev1.ResourceName{"example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("example.com/gpu", "2", "2", "2").
							Obj(),
					},
				},
			},
		},
		"should create two resource groups with multiple flavors and all quotas set": {
			quotaArgs:     []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2", "gamma:cpu=2;memory=2"},
			borrowingArgs: []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2", "gamma:cpu=2;memory=2"},
			lendingArgs:   []string{"alpha:cpu=1;memory=1", "beta:example.com/gpu=2", "gamma:cpu=2;memory=2"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1", "1", "1").
							Resource("memory", "1", "1", "1").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("gamma").
							Resource("cpu", "2", "2", "2").
							Resource("memory", "2", "2", "2").
							Obj(),
					},
				},
				{
					CoveredResources: []corev1.ResourceName{"example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("example.com/gpu", "2", "2", "2").
							Obj(),
					},
				},
			},
		},
		"should create one resource group when the resources spec has a trailing semicolon": {
			quotaArgs: []string{"alpha:cpu=1;memory=1;"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1").
							Resource("memory", "1").
							Obj(),
					},
				},
			},
		},
		"should create one resource group with resource names containing dashes and dots": {
			quotaArgs: []string{"alpha:nvidia.com/mig-1g.5gb=7;example.com/foo--bar=1;foo--bar.example.com/gpu=1"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"nvidia.com/mig-1g.5gb", "example.com/foo--bar", "foo--bar.example.com/gpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("nvidia.com/mig-1g.5gb", "7").
							Resource("example.com/foo--bar", "1").
							Resource("foo--bar.example.com/gpu", "1").
							Obj(),
					},
				},
			},
		},
		"should fail to create a resource group with an invalid flavor and one quota set": {
			quotaArgs: []string{"alpha:cpu=1;memory=1", "alpha:example.com/gpu=2"},
			wantErr:   `misconfigured flavor "alpha": flavor is specified more than once in --nominal-quota`,
		},
		"should fail to create when one resource is shared by multiple resource groups": {
			quotaArgs: []string{"alpha:cpu=1;memory=1", "beta:cpu=1"},
			wantErr:   `invalid resource group: flavor "beta" covers [cpu] but flavor "alpha" covers [cpu memory]; flavors that share a resource must cover the same resources`,
		},
		"should fail to create when a resource is shared by a later larger resource group": {
			quotaArgs: []string{"alpha:cpu=1", "beta:cpu=1;memory=1"},
			wantErr:   `invalid resource group: flavor "beta" covers [cpu memory] but flavor "alpha" covers [cpu]; flavors that share a resource must cover the same resources`,
		},
		"should fail to create when a resource group overlaps two merged resource groups": {
			quotaArgs: []string{"alpha:cpu=1", "beta:memory=1", "gamma:cpu=1;memory=1"},
			wantErr:   `invalid resource group: flavor "gamma" covers [cpu memory] but flavor "alpha" covers [cpu]; flavors that share a resource must cover the same resources`,
		},
		"should create separate resource groups for resource names with a common substring": {
			quotaArgs: []string{"alpha:cpu.example=1", "beta:cpu=1"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu.example"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu.example", "1").
							Obj(),
					},
				},
				{
					CoveredResources: []corev1.ResourceName{"cpu"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("cpu", "1").
							Obj(),
					},
				},
			},
		},
		"should create separate resource groups whose resource names produce the same dotted string": {
			quotaArgs: []string{"alpha:a.b=1;c=1", "beta:a=1;b.c=1"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"a.b", "c"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("a.b", "1").
							Resource("c", "1").
							Obj(),
					},
				},
				{
					CoveredResources: []corev1.ResourceName{"a", "b.c"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("beta").
							Resource("a", "1").
							Resource("b.c", "1").
							Obj(),
					},
				},
			},
		},
		"should fail to create a resource group with an invalid flavor and multiple quotas set": {
			quotaArgs:     []string{"alpha:cpu=1;memory=1"},
			borrowingArgs: []string{"alpha:example.com/gpu=2"},
			wantErr:       `misconfigured flavor "alpha": resource "example.com/gpu" is set in --borrowing-limit but has no matching --nominal-quota`,
		},
		"should create one resource group with decimal quantities": {
			quotaArgs:     []string{"alpha:cpu=1.5;memory=1.5Gi"},
			borrowingArgs: []string{"alpha:cpu=0.5;memory=2Gi"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1.5", "0.5").
							Resource("memory", "1.5Gi", "2Gi").
							Obj(),
					},
				},
			},
		},
		"should create one resource group with signed and exponent quantities": {
			quotaArgs: []string{"alpha:cpu=1e-3;memory=+1Gi"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1e-3").
							Resource("memory", "+1Gi").
							Obj(),
					},
				},
			},
		},
		"should keep borrowingLimit and lendingLimit optional per resource": {
			quotaArgs:     []string{"alpha:cpu=1;memory=1Gi"},
			borrowingArgs: []string{"alpha:cpu=2"},
			lendingArgs:   []string{"alpha:memory=512Mi"},
			wantResourceGroups: []kueue.ResourceGroup{
				{
					CoveredResources: []corev1.ResourceName{"cpu", "memory"},
					Flavors: []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas("alpha").
							Resource("cpu", "1", "2").
							Resource("memory", "1Gi", "", "512Mi").
							Obj(),
					},
				},
			},
		},
		"should fail when borrowingLimit is set for a resource without nominalQuota": {
			quotaArgs:     []string{"alpha:cpu=1"},
			borrowingArgs: []string{"alpha:cpu=2;memory=1Gi"},
			wantErr:       `misconfigured flavor "alpha": resource "memory" is set in --borrowing-limit but has no matching --nominal-quota`,
		},
		"should fail when lendingLimit is set for a resource without nominalQuota": {
			quotaArgs:   []string{"alpha:cpu=1"},
			lendingArgs: []string{"alpha:memory=1Gi"},
			wantErr:     `misconfigured flavor "alpha": resource "memory" is set in --lending-limit but has no matching --nominal-quota`,
		},
		"should fail when the same resource is repeated for a flavor within nominalQuota": {
			quotaArgs: []string{"alpha:cpu=1;memory=1", "alpha:cpu=2"},
			wantErr:   `misconfigured flavor "alpha": resource "cpu" is specified more than once in --nominal-quota`,
		},
		"should fail when the same resource is repeated for a flavor within nominalQuota with a zero value": {
			quotaArgs: []string{"alpha:cpu=0", "alpha:cpu=1"},
			wantErr:   `misconfigured flavor "alpha": resource "cpu" is specified more than once in --nominal-quota`,
		},
		"should fail when the same resource is repeated for a flavor within borrowingLimit": {
			quotaArgs:     []string{"alpha:cpu=1"},
			borrowingArgs: []string{"alpha:cpu=1", "alpha:cpu=2"},
			wantErr:       `misconfigured flavor "alpha": resource "cpu" is specified more than once in --borrowing-limit`,
		},
		"should fail when invalid resource quotas": {
			quotaArgs: []string{"alpha:cpu=;memory=1"},
			wantErr:   `invalid resources specification "alpha:cpu=;memory=1" in --nominal-quota, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]`,
		},
		"should fail when a resource name has an empty prefix": {
			quotaArgs: []string{"alpha:cpu=1;/gpu=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource name "/gpu" in --nominal-quota: prefix part must be non-empty`,
		},
		"should fail when a resource name prefix ends with a dash": {
			quotaArgs: []string{"alpha:example.com-/gpu=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource name "example.com-/gpu" in --nominal-quota: prefix part ` + dns1123SubdomainMsg,
		},
		"should fail when a resource name ends with a dash after the slash": {
			quotaArgs: []string{"alpha:example.com/gpu-=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource name "example.com/gpu-" in --nominal-quota: ` + labelKeyNamePartMsg,
		},
		"should fail when a resource name starts with an underscore after the slash": {
			quotaArgs: []string{"alpha:example.com/_gpu=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource name "example.com/_gpu" in --nominal-quota: ` + labelKeyNamePartMsg,
		},
		"should fail when a resource name has an invalid character": {
			quotaArgs: []string{"alpha:nvidia.com/gpu@x=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource name "nvidia.com/gpu@x" in --nominal-quota: ` + labelKeyNamePartMsg,
		},
		"should fail when a resource name part is longer than 63 bytes": {
			quotaArgs: []string{"alpha:" + longResourceName + "=1"},
			wantErr:   fmt.Sprintf(`misconfigured flavor "alpha": invalid resource name %q in --nominal-quota: name part %s`, longResourceName, content.MaxLenError(63)),
		},
		"should fail when borrowingLimit has an invalid resource name": {
			quotaArgs:     []string{"alpha:cpu=1"},
			borrowingArgs: []string{"alpha:/gpu=1"},
			wantErr:       `misconfigured flavor "alpha": invalid resource name "/gpu" in --borrowing-limit: prefix part must be non-empty`,
		},
		"should fail when lendingLimit has an invalid resource name": {
			quotaArgs:   []string{"alpha:cpu=1"},
			lendingArgs: []string{"alpha:/gpu=1"},
			wantErr:     `misconfigured flavor "alpha": invalid resource name "/gpu" in --lending-limit: prefix part must be non-empty`,
		},
		"should fail when invalid resources separator": {
			// pflag keeps it as one spec only when CSV-quoted, e.g. '"alpha:cpu=0,memory=1"'.
			quotaArgs: []string{"alpha:cpu=0,memory=1"},
			wantErr:   `invalid resources specification "alpha:cpu=0,memory=1" in --nominal-quota, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]`,
		},
		"should fail when a spec has no flavor": {
			// pflag splits "alpha:cpu=0,memory=1" into two specs.
			quotaArgs: []string{"alpha:cpu=0", "memory=1"},
			wantErr:   `invalid resources specification "memory=1" in --nominal-quota, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]`,
		},
		"should fail when a spec has a leading space": {
			quotaArgs: []string{"alpha:cpu=1", " beta:memory=2"},
			wantErr:   `invalid resources specification " beta:memory=2" in --nominal-quota, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]`,
		},
		"should fail when invalid param": {
			quotaArgs: []string{"alpha"},
			wantErr:   `invalid resources specification "alpha" in --nominal-quota, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]`,
		},
		"should fail when invalid flavor specification": {
			quotaArgs: []string{"alpha=cpu=0;memory=1"},
			wantErr:   `invalid resources specification "alpha=cpu=0;memory=1" in --nominal-quota, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]`,
		},
		"should fail when a flavor name ends with a dash": {
			quotaArgs: []string{"alpha-:cpu=1"},
			wantErr:   `invalid flavor name "alpha-" in --nominal-quota: ` + dns1123SubdomainMsg,
		},
		"should fail when a flavor name ends with a dot": {
			quotaArgs: []string{"alpha.:cpu=1"},
			wantErr:   `invalid flavor name "alpha." in --nominal-quota: ` + dns1123SubdomainMsg,
		},
		"should fail when a flavor name has uppercase letters": {
			quotaArgs: []string{"Alpha:cpu=1"},
			wantErr:   `invalid flavor name "Alpha" in --nominal-quota: ` + dns1123SubdomainMsg,
		},
		"should fail when a flavor name has a non-breaking space": {
			quotaArgs: []string{"alpha\u00a0:cpu=1"},
			wantErr:   `invalid flavor name "alpha\u00a0" in --nominal-quota: ` + dns1123SubdomainMsg,
		},
		"should fail when a flavor name in lendingLimit is longer than 253 bytes": {
			quotaArgs:   []string{"alpha:cpu=1"},
			lendingArgs: []string{longFlavorName + ":cpu=1"},
			wantErr:     fmt.Sprintf("invalid flavor name %q in --lending-limit: %s", longFlavorName, content.MaxLenError(253)),
		},
		"should fail when invalid quantity": {
			quotaArgs: []string{"alpha:cpu=a;memory=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource quota "a" for resource "cpu" in --nominal-quota: ` + resource.ErrFormatWrong.Error(),
		},
		"should fail when a quantity has a vertical tab": {
			quotaArgs: []string{"alpha:cpu=1\v"},
			wantErr:   `misconfigured flavor "alpha": invalid resource quota "1\v" for resource "cpu" in --nominal-quota: ` + resource.ErrFormatWrong.Error(),
		},
		"should fail when a lendingLimit quantity cannot be parsed": {
			quotaArgs:   []string{"alpha:cpu=1"},
			lendingArgs: []string{"alpha:cpu=a"},
			wantErr:     `misconfigured flavor "alpha": invalid resource quota "a" for resource "cpu" in --lending-limit: ` + resource.ErrFormatWrong.Error(),
		},
		"should fail when a quantity is negative": {
			quotaArgs: []string{"alpha:cpu=-1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource quota "-1" for resource "cpu" in --nominal-quota: ` + apimachineryvalidation.IsNegativeErrorMsg,
		},
		"should fail when a borrowingLimit quantity is negative": {
			quotaArgs:     []string{"alpha:cpu=1"},
			borrowingArgs: []string{"alpha:cpu=-1"},
			wantErr:       `misconfigured flavor "alpha": invalid resource quota "-1" for resource "cpu" in --borrowing-limit: ` + apimachineryvalidation.IsNegativeErrorMsg,
		},
		"should fail when a lendingLimit quantity is negative": {
			quotaArgs:   []string{"alpha:cpu=1"},
			lendingArgs: []string{"alpha:cpu=-1"},
			wantErr:     `misconfigured flavor "alpha": invalid resource quota "-1" for resource "cpu" in --lending-limit: ` + apimachineryvalidation.IsNegativeErrorMsg,
		},
		"should fail when invalid decimal quantity": {
			quotaArgs: []string{"alpha:cpu=1.5.5;memory=1"},
			wantErr:   `misconfigured flavor "alpha": invalid resource quota "1.5.5" for resource "cpu" in --nominal-quota: ` + resource.ErrFormatWrong.Error(),
		},
		"should fail when a resource is duplicated within a single nominalQuota spec": {
			quotaArgs: []string{"alpha:cpu=1;cpu=2;memory=1Gi"},
			wantErr:   `misconfigured flavor "alpha": resource "cpu" is specified more than once in --nominal-quota`,
		},
		"should fail when a resource is duplicated within a single borrowingLimit spec": {
			quotaArgs:     []string{"alpha:cpu=1;memory=1Gi"},
			borrowingArgs: []string{"alpha:cpu=1;cpu=2;memory=1Gi"},
			wantErr:       `misconfigured flavor "alpha": resource "cpu" is specified more than once in --borrowing-limit`,
		},
		"should fail when a resource is duplicated within a single lendingLimit spec": {
			quotaArgs:   []string{"alpha:cpu=1;memory=1Gi"},
			lendingArgs: []string{"alpha:cpu=1;memory=1Gi;memory=2Gi"},
			wantErr:     `misconfigured flavor "alpha": resource "memory" is specified more than once in --lending-limit`,
		},
		"should fail when a resource is duplicated within a single borrowingLimit spec without nominalQuota": {
			borrowingArgs: []string{"alpha:cpu=1;cpu=2;memory=1Gi"},
			wantErr:       `misconfigured flavor "alpha": resource "cpu" is specified more than once in --borrowing-limit`,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cqOptions := ClusterQueueOptions{
				UserSpecifiedNominalQuota:   tc.quotaArgs,
				UserSpecifiedBorrowingLimit: tc.borrowingArgs,
				UserSpecifiedLendingLimit:   tc.lendingArgs,
			}
			gotErr := cqOptions.parseResourceGroups()

			var gotErrMessage string
			if gotErr != nil {
				gotErrMessage = gotErr.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErrMessage); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantResourceGroups, cqOptions.ResourceGroups); diff != "" {
				t.Errorf("Unexpected ResourceGroups (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestCreateClusterQueueFlagCompletions(t *testing.T) {
	tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(fake.NewSimpleClientset(
		utiltestingapi.MakeCohort("cohort1").Obj(),
	))
	streams, _, _, _ := genericiooptions.NewTestIOStreams()
	cmd := NewClusterQueueCmd(tcg, streams)

	testCases := map[string]struct {
		flagName      string
		wantComps     []string
		wantDirective cobra.ShellCompDirective
	}{
		"cohort completion": {
			flagName:      "cohort",
			wantComps:     []string{"cohort1"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"queuing-strategy completion": {
			flagName:      "queuing-strategy",
			wantComps:     []string{"BestEffortFIFO", "StrictFIFO"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"reclaim-within-cohort completion": {
			flagName:      "reclaim-within-cohort",
			wantComps:     []string{"Never", "LowerPriority", "Any"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
		"preemption-within-cluster-queue completion": {
			flagName:      "preemption-within-cluster-queue",
			wantComps:     []string{"Never", "LowerPriority", "LowerOrNewerEqualPriority"},
			wantDirective: cobra.ShellCompDirectiveNoFileComp,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			fn, found := cmd.GetFlagCompletionFunc(tc.flagName)
			if !found || fn == nil {
				t.Fatalf("No completion function registered for flag %s", tc.flagName)
			}
			comps, directive := fn(cmd, nil, "")
			if diff := cmp.Diff(tc.wantComps, comps); diff != "" {
				t.Errorf("Unexpected completions for %s (-want/+got):\n%s", tc.flagName, diff)
			}
			if diff := cmp.Diff(tc.wantDirective, directive); diff != "" {
				t.Errorf("Unexpected directive for %s (-want/+got):\n%s", tc.flagName, diff)
			}
		})
	}
}

func TestValidateClusterQueue(t *testing.T) {
	testCases := map[string]struct {
		options *ClusterQueueOptions
		wantErr string
	}{
		"valid options with default values": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             kueue.BestEffortFIFO,
				ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyNever,
			},
		},
		"valid options with non-default values": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             kueue.StrictFIFO,
				ReclaimWithinCohort:          kueue.PreemptionPolicyAny,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyLowerOrNewerEqualPriority,
			},
		},
		"valid options with LowerPriority": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             kueue.BestEffortFIFO,
				ReclaimWithinCohort:          kueue.PreemptionPolicyLowerPriority,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			},
		},
		"missing name": {
			options: &ClusterQueueOptions{
				QueueingStrategy:             kueue.BestEffortFIFO,
				ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyNever,
			},
			wantErr: "name must be specified",
		},
		"invalid queuing-strategy": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             "invalid",
				ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyNever,
			},
			wantErr: `invalid queuing-strategy value (invalid). Must be "BestEffortFIFO" or "StrictFIFO"`,
		},
		"empty queuing-strategy": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             "",
				ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyNever,
			},
			wantErr: `invalid queuing-strategy value (). Must be "BestEffortFIFO" or "StrictFIFO"`,
		},
		"invalid reclaim-within-cohort": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             kueue.BestEffortFIFO,
				ReclaimWithinCohort:          "invalid",
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyNever,
			},
			wantErr: `invalid reclaim-within-cohort value (invalid). Must be "Never", "LowerPriority", or "Any"`,
		},
		"invalid preemption-within-cluster-queue": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             kueue.BestEffortFIFO,
				ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
				PreemptionWithinClusterQueue: "invalid",
			},
			wantErr: `invalid preemption-within-cluster-queue value (invalid). Must be "Never", "LowerPriority", or "LowerOrNewerEqualPriority"`,
		},
		"preemption-within-cluster-queue cannot be Any": {
			options: &ClusterQueueOptions{
				Name:                         "cq1",
				QueueingStrategy:             kueue.BestEffortFIFO,
				ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
				PreemptionWithinClusterQueue: kueue.PreemptionPolicyAny,
			},
			wantErr: `invalid preemption-within-cluster-queue value (Any). Must be "Never", "LowerPriority", or "LowerOrNewerEqualPriority"`,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotErr := tc.options.Validate()
			var gotErrMessage string
			if gotErr != nil {
				gotErrMessage = gotErr.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErrMessage); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestCreateClusterQueueCommand(t *testing.T) {
	testCases := map[string]struct {
		cqName     string
		args       []string
		wantOut    string
		wantOutErr string
		wantErr    string
	}{
		"should create clusterqueue with client dry-run": {
			cqName:  "cq1",
			args:    []string{"--dry-run=client", "--queuing-strategy=StrictFIFO", "--reclaim-within-cohort=Any", "--preemption-within-cluster-queue=LowerPriority"},
			wantOut: "clusterqueue.kueue.x-k8s.io/cq1 created (client dry run)\n",
		},
		"should fail with invalid queuing-strategy": {
			cqName:  "cq1",
			args:    []string{"--queuing-strategy=invalid"},
			wantErr: `invalid queuing-strategy value (invalid). Must be "BestEffortFIFO" or "StrictFIFO"`,
		},
		"should fail with invalid queuing-strategy and client dry-run": {
			cqName:  "cq1",
			args:    []string{"--dry-run=client", "--queuing-strategy=invalid"},
			wantErr: `invalid queuing-strategy value (invalid). Must be "BestEffortFIFO" or "StrictFIFO"`,
		},
		"should fail with empty queuing-strategy": {
			cqName:  "cq1",
			args:    []string{"--queuing-strategy="},
			wantErr: `invalid queuing-strategy value (). Must be "BestEffortFIFO" or "StrictFIFO"`,
		},
		"should fail with invalid reclaim-within-cohort": {
			cqName:  "cq1",
			args:    []string{"--reclaim-within-cohort=invalid"},
			wantErr: `invalid reclaim-within-cohort value (invalid). Must be "Never", "LowerPriority", or "Any"`,
		},
		"should fail with invalid preemption-within-cluster-queue": {
			cqName:  "cq1",
			args:    []string{"--preemption-within-cluster-queue=invalid"},
			wantErr: `invalid preemption-within-cluster-queue value (invalid). Must be "Never", "LowerPriority", or "LowerOrNewerEqualPriority"`,
		},
		"should fail with Any for preemption-within-cluster-queue": {
			cqName:  "cq1",
			args:    []string{"--preemption-within-cluster-queue=Any"},
			wantErr: `invalid preemption-within-cluster-queue value (Any). Must be "Never", "LowerPriority", or "LowerOrNewerEqualPriority"`,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()
			clientset := fake.NewSimpleClientset()
			tcg := cmdtesting.NewTestClientGetter().WithKueueClientset(clientset)

			cmd := NewClusterQueueCmd(tcg, streams)
			flags.AddDryRunFlag(cmd)
			cmd.SetOut(out)
			cmd.SetErr(outErr)
			cmd.SetArgs(append([]string{tc.cqName}, tc.args...))

			gotErr := cmd.Execute()
			var gotErrStr string
			if gotErr != nil {
				gotErrStr = gotErr.Error()
			}

			if diff := cmp.Diff(tc.wantErr, gotErrStr); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}
			if gotErr != nil {
				return
			}

			gotOut := out.String()
			if diff := cmp.Diff(tc.wantOut, gotOut); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}
			gotOutErr := outErr.String()
			if diff := cmp.Diff(tc.wantOutErr, gotOutErr); diff != "" {
				t.Errorf("Unexpected error output (-want/+got)\n%s", diff)
			}
		})
	}
}
