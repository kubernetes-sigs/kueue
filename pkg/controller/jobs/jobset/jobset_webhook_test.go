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

package jobset

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	jobset "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingutil "sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
)

var (
	metadataPath       = field.NewPath("metadata")
	labelsPath         = metadataPath.Child("labels")
	queueNameLabelPath = labelsPath.Key(constants.QueueLabel)
)

func TestValidateCreate(t *testing.T) {
	testCases := map[string]struct {
		job                          *jobset.JobSet
		wantErr                      error
		featureGates                 map[featuregate.Feature]bool
		manageJobsWithoutQueueName   bool
		managedJobsNamespaceSelector labels.Selector
		initObjects                  []client.Object
	}{
		"simple": {
			job:     testingutil.MakeJobSet("job", "default").Queue("queue").Obj(),
			wantErr: nil,
		},
		"invalid queue-name label": {
			job:     testingutil.MakeJobSet("job", "default").Queue("queue_name").Obj(),
			wantErr: field.ErrorList{field.Invalid(queueNameLabelPath, "queue_name", utiltesting.InvalidRFC1123Message)}.ToAggregate(),
		},
		"with prebuilt workload": {
			job:     testingutil.MakeJobSet("job", "default").Queue("queue").PrebuiltWorkloadLabel("prebuilt-workload").Obj(),
			wantErr: nil,
		},
		"valid prebuilt workload annotation, WorkloadIdentifierAnnotations enabled": {
			job:     testingutil.MakeJobSet("job", "default").Queue("queue").PrebuiltWorkloadAnnotation("prebuilt-workload").Obj(),
			wantErr: nil,
		},
		"different prebuilt workload label and annotation, label ignored, WorkloadIdentifierAnnotations enabled": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				PrebuiltWorkloadLabel("prebuilt-workload-label").
				PrebuiltWorkloadAnnotation("prebuilt-workload-annotation").Obj(),
		},
		"valid topology request": {
			job: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name: "launcher",
				PodAnnotations: map[string]string{
					kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
				},
			}, testingutil.ReplicatedJobRequirements{
				Name: "worker",
				PodAnnotations: map[string]string{
					kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
				},
			}).Obj(),
		},
		"invalid topology request": {
			job: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name: "launcher",
				PodAnnotations: map[string]string{
					kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
				},
			}, testingutil.ReplicatedJobRequirements{
				Name: "worker",
				PodAnnotations: map[string]string{
					kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
					kueue.PodSetRequiredTopologyAnnotation:  "cloud.com/block",
				},
			}).Obj(),
			wantErr: field.ErrorList{field.Invalid(field.NewPath("spec.replicatedJobs[1].template.spec.template.metadata.annotations"),
				field.OmitValueType{}, `must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
					`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`)}.ToAggregate(),
		},
		"invalid slice topology request - slice size larger than number of podsets": {
			job: testingutil.MakeJobSet("jobset", "default").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "job1", Replicas: 2, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation:      "cloud.com/block",
						kueue.PodSetSliceRequiredTopologyAnnotation: "cloud.com/block",
						kueue.PodSetSliceSizeAnnotation:             "20",
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-slice-size"), "20", "must not be greater than pod set count 2"),
			}.ToAggregate(),
		},
		"valid PodSet grouping request": {
			job: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name: "launcher", Replicas: 1, Parallelism: 1, Completions: 1,
				PodAnnotations: map[string]string{
					kueue.PodSetGroupName:                  "groupname",
					kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
				},
			}, testingutil.ReplicatedJobRequirements{
				Name: "worker", Replicas: 4, Parallelism: 1, Completions: 1,
				PodAnnotations: map[string]string{
					kueue.PodSetGroupName:                  "groupname",
					kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
				},
			}).Obj(),
		},
		"invalid PodSet grouping request - groups of size other than 2": {
			job: testingutil.MakeJobSet("jobset", "default").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "job1", Replicas: 1, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "1podset",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job2", Replicas: 1, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "3podsets",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job3", Replicas: 2, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "3podsets",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job4", Replicas: 2, Parallelism: 2, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "3podsets",
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "1podset", "can only define groups of exactly 2 pod sets, got: 1 pod set(s)"),
				field.Invalid(field.NewPath("spec.replicatedJobs[1].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
				field.Invalid(field.NewPath("spec.replicatedJobs[2].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
				field.Invalid(field.NewPath("spec.replicatedJobs[3].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "3podsets", "can only define groups of exactly 2 pod sets, got: 3 pod set(s)"),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - no leader in group": {
			job: testingutil.MakeJobSet("jobset", "default").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "job1", Replicas: 2, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "groupname",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job2", Replicas: 1, Parallelism: 3, Completions: 3, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "groupname",
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "groupname", "can only define groups where at least one pod set has only 1 replica, got: 2 replica(s) and 3 replica(s) in the group"),
				field.Invalid(field.NewPath("spec.replicatedJobs[1].template.spec.template.metadata.annotations").
					Key("kueue.x-k8s.io/podset-group-name"), "groupname", "can only define groups where at least one pod set has only 1 replica, got: 2 replica(s) and 3 replica(s) in the group"),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - required topology does not match": {
			job: testingutil.MakeJobSet("jobset", "default").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "job1", Replicas: 1, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/rack",
							kueue.PodSetGroupName:                  "groupname",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job2", Replicas: 2, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                  "groupname",
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.replicatedJobs[1].template.spec.template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.replicatedJobs[1].template.spec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.replicatedJobs[0].template.spec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - preferred topology does not match": {
			job: testingutil.MakeJobSet("jobset", "default").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "job1", Replicas: 1, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetPreferredTopologyAnnotation: "cloud.com/rack",
							kueue.PodSetGroupName:                   "groupname",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job2", Replicas: 2, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
							kueue.PodSetGroupName:                   "groupname",
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.replicatedJobs[1].template.spec.template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.replicatedJobs[1].template.spec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.replicatedJobs[0].template.spec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"invalid PodSet grouping request - different topology annotations within group": {
			job: testingutil.MakeJobSet("jobset", "default").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "job1", Replicas: 1, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/rack",
							kueue.PodSetGroupName:                  "groupname",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "job2", Replicas: 2, Parallelism: 1, Completions: 1, PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                   "groupname",
							kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
						},
					},
				).
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.replicatedJobs[1].template.spec.template.metadata.annotations' in group 'groupname'",
				),
				field.Invalid(
					field.NewPath("spec.replicatedJobs[1].template.spec.template.metadata.annotations"),
					field.OmitValueType{},
					"must specify 'kueue.x-k8s.io/podset-required-topology' or 'kueue.x-k8s.io/podset-preferred-topology' topology consistent with 'spec.replicatedJobs[0].template.spec.template.metadata.annotations' in group 'groupname'",
				),
			}.ToAggregate(),
		},
		"valid native top-level topology constraint on single replicatedJob": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"valid native top-level topology constraint with matching Kueue annotation": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
					},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"invalid native top-level topology constraint with conflicting Kueue annotation": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "kubernetes.io/hostname",
					},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "replicatedJobs").Index(0).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetRequiredTopologyAnnotation),
					"kubernetes.io/hostname",
					`conflicts with native topology constraint "topology.kubernetes.io/rack"`,
				),
			}.ToAggregate(),
		},
		"invalid native top-level topology constraint across multiple replicatedJobs": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack"},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack"},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "scheduling", "schedulingConstraints", "topology"),
					[]schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					"group-wide native topology constraints across multiple replicatedJobs are not supported with Topology Aware Scheduling",
				),
			}.ToAggregate(),
		},
		"unmanaged jobset allows native top-level topology constraint across multiple replicatedJobs": {
			job: testingutil.MakeJobSet("job", "default").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"invalid per-replicatedJob native topology constraint targeting multiple replicatedJobs": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"master", "worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "scheduling", "replicatedJobs").Index(0).Child("schedulingConstraints", "topology"),
					[]schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					"group-wide native topology constraints across multiple replicatedJobs are not supported with Topology Aware Scheduling",
				),
			}.ToAggregate(),
		},
		"valid 1+2 shared group with native top-level topology constraint": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 1, Completions: 1,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"supported 1+2 targeted group alongside unrelated replicatedJob": {
			job: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 1, Completions: 1,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 2, Parallelism: 1, Completions: 1,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "sidecar", Replicas: 1, Parallelism: 1, Completions: 1,
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"master", "worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}).Obj(),
		},
		"excluded namespace skips native topology validation when manageJobsWithoutQueueName is enabled": {
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"managed": "true"}),
			initObjects:                  []client.Object{utiltesting.MakeNamespace("excluded-ns")},
			job: testingutil.MakeJobSet("job", "excluded-ns").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"excluded namespace with explicit queue skips native topology validation": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"managed": "true"}),
			initObjects:                  []client.Object{utiltesting.MakeNamespace("excluded-ns")},
			job: testingutil.MakeJobSet("job", "excluded-ns").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			jsw := &JobSetWebhook{
				manageJobsWithoutQueueName:   tc.manageJobsWithoutQueueName,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
			}
			if len(tc.initObjects) > 0 {
				jsw.client = utiltesting.NewClientBuilder().WithObjects(tc.initObjects...).Build()
			}
			ctx, _ := utiltesting.ContextWithLog(t)
			warns, gotErr := jsw.ValidateCreate(ctx, tc.job)

			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("validateCreate() errors mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warns); diff != "" {
				t.Errorf("validateCreate() warnings mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	testCases := map[string]struct {
		oldJob               *jobset.JobSet
		newJob               *jobset.JobSet
		maxTimeoutOnWorkload *metav1.Duration
		wantValidationErrs   field.ErrorList
		wantErr              error
		featureGates         map[featuregate.Feature]bool
	}{
		"set valid topology request": {
			oldJob: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name:           "worker",
				PodAnnotations: map[string]string{},
			}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name: "worker",
				PodAnnotations: map[string]string{
					kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
				},
			}).Obj(),
		},
		"attempt to set invalid topology request": {
			oldJob: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name:           "worker",
				PodAnnotations: map[string]string{},
			}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").ReplicatedJobs(testingutil.ReplicatedJobRequirements{
				Name: "worker",
				PodAnnotations: map[string]string{
					kueue.PodSetPreferredTopologyAnnotation: "cloud.com/block",
					kueue.PodSetRequiredTopologyAnnotation:  "cloud.com/block",
				},
			}).Obj(),
			wantValidationErrs: field.ErrorList{field.Invalid(field.NewPath("spec.replicatedJobs[0].template.spec.template.metadata.annotations"),
				field.OmitValueType{}, `must not contain more than one topology annotation: ["kueue.x-k8s.io/podset-required-topology", `+
					`"kueue.x-k8s.io/podset-preferred-topology", "kueue.x-k8s.io/podset-unconstrained-topology"]`)},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated on update": {
			oldJob: testingutil.MakeJobSet("job", "default").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"changed wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is rejected on update": {
			oldJob: testingutil.MakeJobSet("job", "default").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).Obj(),
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					metadataPath.Child("annotations").Key(constants.WaitForPodsReadyAnnotation),
					`{"timeoutSeconds":3600}`,
					"timeoutSeconds must be less than or equal to 60 seconds",
				),
			},
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
		},
		"unchanged unsupported group-wide native topology constraint is allowed on update": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"changed unsupported group-wide native topology constraint is rejected on update": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "scheduling", "schedulingConstraints", "topology"),
					[]schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					unsupportedGroupNativeTopologyMsg,
				),
			},
		},
		"unmanaged suspended jobset becoming managed with unsupported group-wide native topology is rejected": {
			oldJob: testingutil.MakeJobSet("job", "default").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "scheduling", "schedulingConstraints", "topology"),
					[]schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					unsupportedGroupNativeTopologyMsg,
				),
			},
		},
		"unmanaged jobset remaining unmanaged with group-wide native topology is accepted": {
			oldJob: testingutil.MakeJobSet("job", "default").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Suspend(true).Label("foo", "bar").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"supported single-replicatedJob native topology becoming managed is accepted": {
			oldJob: testingutil.MakeJobSet("job", "default").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
		},
		"unchanged conflicting required topology annotation is allowed on metadata update": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").Label("foo", "bar").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
		},
		"unchanged conflicting preferred topology annotation is allowed on finalizer removal": {
			oldJob: func() *jobset.JobSet {
				js := testingutil.MakeJobSet("job", "default").Queue("queue").
					ReplicatedJobs(testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{kueue.PodSetPreferredTopologyAnnotation: "topology.example.com/rack"},
					}).Obj()
				js.Finalizers = []string{"kueue.x-k8s.io/finalizer"}
				js.Spec.Scheduling = &jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}
				return js
			}(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetPreferredTopologyAnnotation: "topology.example.com/rack"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
		},
		"unchanged conflicting unconstrained topology annotation is allowed on update": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 1, Completions: 1},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "true"},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
							},
						},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").Label("foo", "bar").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 1, Completions: 1},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{kueue.PodSetUnconstrainedTopologyAnnotation: "true"},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
							},
						},
					},
				}).Obj(),
		},
		"compatible annotation changed to conflicting annotation is rejected": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.example.com/rack"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "replicatedJobs").Index(0).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetRequiredTopologyAnnotation),
					"topology.kubernetes.io/zone",
					`conflicts with native topology constraint "topology.example.com/rack"`,
				),
			},
		},
		"existing conflicting annotation corrected to match native constraint is accepted": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.example.com/rack"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
		},
		"existing conflicting annotation changed to a different conflict is rejected": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/region"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "replicatedJobs").Index(0).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetRequiredTopologyAnnotation),
					"topology.kubernetes.io/region",
					`conflicts with native topology constraint "topology.example.com/rack"`,
				),
			},
		},
		"existing conflict on one replicatedJob does not allow new conflict on another": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 1, Completions: 1,
						PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
					},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"master"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
							},
						},
						{
							TargetReplicatedJobs: []string{"worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
							},
						},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 1, Completions: 1,
						PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{kueue.PodSetPreferredTopologyAnnotation: "topology.example.com/rack"},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"master"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
							},
						},
						{
							TargetReplicatedJobs: []string{"worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
							},
						},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "replicatedJobs").Index(1).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetPreferredTopologyAnnotation),
					"topology.example.com/rack",
					`conflicts with native topology constraint "topology.example.com/rack"`,
				),
			},
		},
		"existing unmanaged conflicting jobset entering management is rejected": {
			oldJob: testingutil.MakeJobSet("job", "default").Suspend(true).
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").Suspend(true).
				ReplicatedJobs(testingutil.ReplicatedJobRequirements{
					Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2,
					PodAnnotations: map[string]string{kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/zone"},
				}).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.example.com/rack"}},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "replicatedJobs").Index(0).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetRequiredTopologyAnnotation),
					"topology.kubernetes.io/zone",
					`conflicts with native topology constraint "topology.example.com/rack"`,
				),
			},
		},
		"unchanged grandfathered group-wide constraint with reordered targetReplicatedJobs is accepted": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"master", "worker"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{Name: "master", Replicas: 1, Parallelism: 2, Completions: 2},
					testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2},
				).
				Scheduling(&jobset.JobSetScheduling{
					ReplicatedJobs: []jobset.ReplicatedJobScheduling{
						{
							TargetReplicatedJobs: []string{"worker", "master"},
							SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
								Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
							},
						},
					},
				}).Obj(),
		},
		"valid 1+2 grouped native topology becoming 2+2 is rejected on update": {
			oldJob: testingutil.MakeJobSet("job", "default").Queue("queue").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 1, Completions: 1,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			newJob: testingutil.MakeJobSet("job", "default").Queue("queue").Suspend(true).
				ReplicatedJobs(
					testingutil.ReplicatedJobRequirements{
						Name: "master", Replicas: 1, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
					testingutil.ReplicatedJobRequirements{
						Name: "worker", Replicas: 1, Parallelism: 2, Completions: 2,
						PodAnnotations: map[string]string{
							kueue.PodSetGroupName:                  "same-rack",
							kueue.PodSetRequiredTopologyAnnotation: "topology.kubernetes.io/rack",
						},
					},
				).
				Scheduling(&jobset.JobSetScheduling{
					SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
						Topology: []schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					},
				}).Obj(),
			wantValidationErrs: field.ErrorList{
				field.Invalid(
					field.NewPath("spec", "scheduling", "schedulingConstraints", "topology"),
					[]schedulingv1alpha3.TopologyConstraint{{Key: "topology.kubernetes.io/rack"}},
					unsupportedGroupNativeTopologyMsg,
				),
				field.Invalid(
					replicatedJobsPath.Index(0).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetGroupName),
					"same-rack",
					"can only define groups where at least one pod set has only 1 replica, got: 2 replica(s) and 2 replica(s) in the group",
				),
				field.Invalid(
					replicatedJobsPath.Index(1).Child("template", "spec", "template", "metadata", "annotations").Key(kueue.PodSetGroupName),
					"same-rack",
					"can only define groups where at least one pod set has only 1 replica, got: 2 replica(s) and 2 replica(s) in the group",
				),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			gotValidationErrs, gotErr := (&JobSetWebhook{maxTimeoutOnWorkload: tc.maxTimeoutOnWorkload}).validateUpdate(ctx, (*JobSet)(tc.oldJob), (*JobSet)(tc.newJob))
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{})); diff != "" {
				t.Errorf("validateUpdate() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantValidationErrs, gotValidationErrs, cmpopts.IgnoreFields(field.Error{})); diff != "" {
				t.Errorf("validateUpdate() validation errors mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestDefault(t *testing.T) {
	testCases := map[string]struct {
		jobSet         *jobset.JobSet
		queues         []kueue.LocalQueue
		clusterQueues  []kueue.ClusterQueue
		admissionCheck *kueue.AdmissionCheck
		featureGates   map[featuregate.Feature]bool
		defaultLqExist bool
		want           *jobset.JobSet
		wantManagedBy  *string
		wantErr        error
	}{
		"TestDefault_JobSetManagedBy_jobsetapi.JobSetControllerName": {
			jobSet: &jobset.JobSet{
				Spec: jobset.JobSetSpec{
					ManagedBy: new(jobset.JobSetControllerName),
				},
				Labels: map[string]string{
					constants.QueueLabel: "local-queue",
				},
				Namespace: "default",
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			wantManagedBy: new(kueue.MultiKueueControllerName),
		},
		"TestDefault_WithQueueLabel": {
			jobSet: &jobset.JobSet{
				Labels: map[string]string{
					constants.QueueLabel: "local-queue",
				},
				Namespace: "default",
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			wantManagedBy: new(kueue.MultiKueueControllerName),
		},
		"TestDefault_WithoutQueueLabel": {
			jobSet: &jobset.JobSet{
				Namespace: "default",
			},
			wantManagedBy: nil,
		},
		"TestDefault_InvalidQueueName": {
			jobSet: &jobset.JobSet{
				Labels:    map[string]string{constants.QueueLabel: "invalid-queue"},
				Namespace: "default",
			},
		},
		"TestDefault_QueueNotFound": {
			jobSet: &jobset.JobSet{
				Labels: map[string]string{
					constants.QueueLabel: "non-existent-queue",
				},
				Namespace: "default",
			},
		},
		"TestDefault_AdmissionCheckNotFound": {
			jobSet: &jobset.JobSet{
				Labels: map[string]string{
					constants.QueueLabel: "local-queue",
				},
				Namespace: "default",
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("non-existent-admission-check").
					Obj(),
			},
			wantManagedBy: nil,
		},
		"TestDefault_MultiKueueFeatureDisabled": {
			jobSet: &jobset.JobSet{
				Labels: map[string]string{
					constants.QueueLabel: "local-queue",
				},
				Namespace: "default",
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			featureGates:  map[featuregate.Feature]bool{features.MultiKueue: false},
			wantManagedBy: nil,
		},
		"TestDefault_UserSpecifiedManagedBy": {
			jobSet: &jobset.JobSet{
				Spec: jobset.JobSetSpec{
					ManagedBy: new("example.com/foo"),
				},
				Labels: map[string]string{
					constants.QueueLabel: "local-queue",
				},
				Namespace: "default",
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					AdmissionChecks("admission-check").
					Obj(),
			},
			admissionCheck: utiltestingapi.MakeAdmissionCheck("admission-check").
				ControllerName(kueue.MultiKueueControllerName).
				Active(metav1.ConditionTrue).
				Obj(),
			wantManagedBy: new("example.com/foo"),
		},
		"TestDefault_ClusterQueueWithoutAdmissionCheck": {
			jobSet: &jobset.JobSet{
				Labels: map[string]string{
					constants.QueueLabel: "local-queue",
				},
				Namespace: "default",
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("local-queue", "default").
					ClusterQueue("cluster-queue").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cluster-queue").
					Obj(),
			},
			wantManagedBy: nil,
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			jobSet:         testingutil.MakeJobSet("test-js", "default").Obj(),
			want:           testingutil.MakeJobSet("test-js", "default").Queue("default").Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			jobSet:         testingutil.MakeJobSet("test-js", "default").Queue("queue").Obj(),
			want:           testingutil.MakeJobSet("test-js", "default").Queue("queue").Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			jobSet:         testingutil.MakeJobSet("test-js", "default").Obj(),
			want:           testingutil.MakeJobSet("test-js", "default").Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)

			clientBuilder := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("default"))
			cl := clientBuilder.Build()
			cqCache := schdcache.New(cl)
			queueManager := qcache.NewManagerForUnitTests(cl, cqCache)

			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}

			for _, q := range tc.queues {
				if err := queueManager.AddLocalQueue(ctx, &q); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", q.Namespace, q.Name, err)
				}
			}
			for _, cq := range tc.clusterQueues {
				if err := cqCache.AddClusterQueue(ctx, &cq); err != nil {
					t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
				}
				if tc.admissionCheck != nil {
					cqCache.AddOrUpdateAdmissionCheck(log, tc.admissionCheck)
					if err := queueManager.AddClusterQueue(ctx, &cq); err != nil {
						t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
					}
				}
			}
			for _, q := range tc.queues {
				if err := cqCache.AddLocalQueue(&q); err != nil {
					t.Fatalf("Inserting queue %s/%s in cache: %v", q.Namespace, q.Name, err)
				}
			}
			webhook := &JobSetWebhook{
				client:                     cl,
				manageJobsWithoutQueueName: false,
				queues:                     queueManager,
				cache:                      cqCache,
			}

			gotErr := webhook.Default(ctx, tc.jobSet)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Default() error mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantManagedBy, tc.jobSet.Spec.ManagedBy); diff != "" {
				t.Errorf("Default() jobSet.Spec.ManagedBy mismatch (-want +got):\n%s", diff)
			}
			if tc.want != nil {
				if diff := cmp.Diff(tc.want, tc.jobSet); diff != "" {
					t.Errorf("Default() mismatch (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

func TestNativeTopologyRepresentation(t *testing.T) {
	js := fromObject(testingutil.MakeJobSet("job", "ns").ReplicatedJobs(testingutil.ReplicatedJobRequirements{Name: "worker", Replicas: 2, Parallelism: 2, Completions: 2}).Obj())
	const rack = "example.com/rack"
	js.Spec.Scheduling = &jobset.JobSetScheduling{ReplicatedJobs: []jobset.ReplicatedJobScheduling{{
		TargetReplicatedJobs: []string{"worker"},
		Job:                  &jobset.JobScheduling{SchedulingConstraints: &schedulingv1alpha3.WorkloadPodGroupSchedulingConstraints{Topology: []schedulingv1alpha3.TopologyConstraint{{Key: rack}}}},
	}}}
	if errs := validateNativeSchedulingTopology(nil, js); len(errs) != 1 || errs[0].Type != field.ErrorTypeForbidden {
		t.Fatalf("expected unsupported per-job constraint, got %v", errs)
	}
	if errs := validateNativeSchedulingTopology(js, js); len(errs) != 0 {
		t.Fatalf("unchanged legacy constraint: %v", errs)
	}
	js.Spec.ReplicatedJobs[0].Template.Spec.Template.Annotations = map[string]string{kueue.PodSetRequiredTopologyAnnotation: rack}
	if errs := validateNativeSchedulingTopology(nil, js); len(errs) != 0 {
		t.Fatalf("matching annotation: %v", errs)
	}
	js.Spec.ReplicatedJobs[0].Template.Spec.Template.Annotations = nil
	const longKey = "topology.example.com/this-is-a-valid-label-key-but-too-long-for-the-workload"
	js.Spec.Scheduling = &jobset.JobSetScheduling{SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
		Topology: []schedulingv1alpha3.TopologyConstraint{{Key: longKey}},
	}}
	if errs := validateNativeSchedulingTopology(nil, js); len(errs) != 1 || errs[0].Type != field.ErrorTypeTooLong {
		t.Fatalf("expected oversized topology key, got %v", errs)
	}
	// Per-job constraints cannot bypass the 63-character key limit.
	js.Spec.ReplicatedJobs[0].Template.Spec.Template.Annotations = map[string]string{kueue.PodSetRequiredTopologyAnnotation: longKey}
	js.Spec.Scheduling = &jobset.JobSetScheduling{ReplicatedJobs: []jobset.ReplicatedJobScheduling{{
		TargetReplicatedJobs: []string{"worker"},
		Job: &jobset.JobScheduling{
			SchedulingConstraints: &schedulingv1alpha3.WorkloadPodGroupSchedulingConstraints{
				Topology: []schedulingv1alpha3.TopologyConstraint{{Key: longKey}},
			},
		},
	}}}
	if errs := validateNativeSchedulingTopology(nil, js); len(errs) != 1 || errs[0].Type != field.ErrorTypeTooLong {
		t.Fatalf("expected oversized per-job topology key, got %v", errs)
	}
	// Metadata-only updates for existing per-job constraints with >63 char keys are preserved.
	if errs := validateNativeSchedulingTopology(js, js); len(errs) != 0 {
		t.Fatalf("expected unchanged oversized per-job topology key to be allowed, got %v", errs)
	}
	// Grouped constraints (top-level and per-replicatedJob) cannot bypass the 63-character key limit.
	groupedJS := fromObject(testingutil.MakeJobSet("job", "ns").ReplicatedJobs(
		testingutil.ReplicatedJobRequirements{
			Name: "master", Replicas: 1, Parallelism: 1, Completions: 1,
			PodAnnotations: map[string]string{kueue.PodSetGroupName: "g", kueue.PodSetRequiredTopologyAnnotation: longKey},
		},
		testingutil.ReplicatedJobRequirements{
			Name: "worker", Replicas: 2, Parallelism: 1, Completions: 1,
			PodAnnotations: map[string]string{kueue.PodSetGroupName: "g", kueue.PodSetRequiredTopologyAnnotation: longKey},
		},
	).Scheduling(&jobset.JobSetScheduling{
		SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
			Topology: []schedulingv1alpha3.TopologyConstraint{{Key: longKey}},
		},
	}).Obj())
	if errs := validateNativeSchedulingTopology(nil, groupedJS); len(errs) != 1 || errs[0].Type != field.ErrorTypeTooLong {
		t.Fatalf("expected oversized top-level grouped topology key, got %v", errs)
	}
	if errs := validateNativeSchedulingTopology(groupedJS, groupedJS); len(errs) != 0 {
		t.Fatalf("expected unchanged oversized top-level grouped topology key to be allowed, got %v", errs)
	}
	groupedJS.Spec.Scheduling = &jobset.JobSetScheduling{ReplicatedJobs: []jobset.ReplicatedJobScheduling{{
		TargetReplicatedJobs: []string{"master", "worker"},
		SchedulingConstraints: &schedulingv1alpha3.WorkloadCompositePodGroupSchedulingConstraints{
			Topology: []schedulingv1alpha3.TopologyConstraint{{Key: longKey}},
		},
	}}}
	if errs := validateNativeSchedulingTopology(nil, groupedJS); len(errs) != 1 || errs[0].Type != field.ErrorTypeTooLong {
		t.Fatalf("expected oversized replicatedJobs grouped topology key, got %v", errs)
	}
	if errs := validateNativeSchedulingTopology(groupedJS, groupedJS); len(errs) != 0 {
		t.Fatalf("expected unchanged oversized replicatedJobs grouped topology key to be allowed, got %v", errs)
	}
}
