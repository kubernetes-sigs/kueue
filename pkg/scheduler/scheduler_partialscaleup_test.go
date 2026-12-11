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

package scheduler

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestSchedulePartialScaleUp(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	ignoreEventMessageCmpOpts := cmp.Options{cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")}

	resourceFlavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
		utiltestingapi.MakeResourceFlavor("on-demand").Obj(),
		utiltestingapi.MakeResourceFlavor("spot").Obj(),
	}
	clusterQueues := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("sales").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"sales"},
				}},
			}).
			QueueingStrategy(kueue.StrictFIFO).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "50", "0").Obj()).
			Obj(),
	}
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("main", "sales").ClusterQueue("sales").Obj(),
	}

	cases := map[string]scheduleTestCase{
		"workload-slice with partial replica scale up partially fits in single clusterQueue": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj()).Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "30000m").
								Count(30).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up partially fits when a pod set shrinks below its live grant": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "7").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 4).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 6).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
					).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 4).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 6).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up uses the minimum start count for a PodSet the admitted predecessor has no grant for": {
			// workers-b is new in foo-2, so its floor is its minimum start count of 2, while workers-c
			// and workers-a keep their live grants of 1 and 4 as their floors. The reducer cuts from
			// the last PodSet, so any other floor for workers-b or workers-a changes the counts.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "9").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-c", 1).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-c").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-c", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 6).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 10).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-c").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-c").Assignment(corev1.ResourceCPU, "default", "3").Count(3).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-c", 1).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-c").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-c", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 6).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-a", 10).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-c").Assignment(corev1.ResourceCPU, "default", "3").Count(3).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up partially fits when partial preemption shrank the live grant": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				// Partial preemption shrank foo-1 from 5 Pods to 1.
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj()).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 5).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up does not partially scale up when feature is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "30000m").
								Count(30).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 10 more needed",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("60"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo-2"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up does not partially scale up when annotation is not present": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30000m").Count(30).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "30").Count(30).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 30).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "30000m").
								Count(30).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 10 more needed",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("60"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo-2"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up is not admitted when only the baseline fits": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50000m").Count(50).Obj()).Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				// The whole quota is already running, so the only counts that fit are the ones
				// foo-1 holds. Retiring foo-1 for a slice of the same size buys the job nothing.
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 10 more needed",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("60"),
							},
						},
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"sales": {"sales/foo-2"},
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload-slice with partial replica scale up admits the baseline when the predecessor is not admitted": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("sales").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "50000m").
							Count(50).
							Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("sales").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "50").
						Count(50).
						Obj()).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "50").
						Count(50).
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 50).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "AdmittedByTest",
						Message:            "Admitted by ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up keeps the live grant when the predecessor is a replacement that only holds quota": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
				"sales/foo-3": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-3", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-3", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up admits from the minimum start count when the predecessor is an initial slice that only holds quota": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "1"}).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-1", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up keeps a slice without the partial strategy pending while its predecessor is a replacement that only holds quota": {
			// Both replacements were created before Kueue copied the partial strategy to the Workload.
			// foo-1 may still run 6 Pods against the grant foo-2 holds, so reducing foo-3 to its stored
			// minimum count would admit fewer Pods than may already run.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 3).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 4).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj(),
						).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-3", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-2").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 5).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set workers-a: insufficient unused quota for cpu in flavor default, 3 more needed; couldn't assign flavors to pod set workers-b: insufficient unused quota for cpu in flavor default, 4 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name:      "workers-a",
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5")},
						},
						kueue.PodSetRequest{
							Name:      "workers-b",
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5")},
						},
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-3"},
			},
		},
		"workload-slice with partial replica scale up readmits the baseline once the replaced slice is gone": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			// foo-1 was evicted, so nothing is running to grow on top of and the floor is the
			// minimum start count. Readmitting at that count is not a scale-up, and must not be
			// held to a scale-up's progress requirement.
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "50"}).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Generation(1).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, "true").
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					ResourceVersion("2").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).
						Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "50"}).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Admission(
						utiltestingapi.MakeAdmission("sales").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "50000m").
								Count(50).
								Obj()).
							Obj(),
					).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						ObservedGeneration: 1,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
			eventCmpOpts: ignoreEventMessageCmpOpts,
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("sales", "foo-2", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("sales", "foo-2", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload-slice with partial replica scale up preempts for the partially admitted count": {
			// Preemption has to size the replacement at its partially admitted count:
			// all 11 Pods never fit in 7 CPUs, but 7 do once victim is gone.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "7").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("victim", "sales").
					Priority(-1).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "3").
							Count(3).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					UID("wl-foo-2").
					JobUID("job-foo").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 11).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "3").
							Count(3).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					UID("wl-foo-2").
					JobUID("job-foo").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 11).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 4 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name:      "one",
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("11")},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("victim", "sales").
					Priority(-1).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "default", "4").
							Count(4).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo-2, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /partial-cq; preemptee path: /partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo-2, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /partial-cq; preemptee path: /partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-2"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "3").
						Count(3).
						Obj()).
					Obj(),
				"sales/victim": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "4").
						Count(4).
						Obj()).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up admits the minimum start count on first start": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"}).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"}).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up uses the minimum start count instead of a stored minimum count": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).SetMinimumCount(7).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"}).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).SetMinimumCount(7).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"}).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up does not partially admit on first start without the minimum start count": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient quota for cpu in flavor default, previously considered podsets requests (0) + current podset request (8) > maximum capacity (5)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name:      "one",
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
						},
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-1"},
			},
		},
		"workload-slice with partial replica scale up ignores the minimum start count without the partial strategy": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"}).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 8).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"}).Request(corev1.ResourceCPU, "1").Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient quota for cpu in flavor default, previously considered podsets requests (0) + current podset request (8) > maximum capacity (5)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name:      "one",
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
						},
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-1"},
			},
		},
		"workload-slice with partial replica scale up admits zero Pods on first start with a minimum start count of zero": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other", "sales").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/other": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj()).
					Obj(),
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "0").Count(0).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "0").Count(0).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("other", "sales").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 2).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "2").Count(2).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up grows a zero-Pod slice on the same flavor": {
			// foo-1 started with zero Pods on on-demand.
			// Without ElasticJobsViaWorkloadSlicesFlavorChangeFromZero, foo-2 stays on on-demand even
			// though all 3 Pods would fit on spot.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "4").Obj(),
					).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "0").Count(0).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "0").Count(0).Obj()).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "2").Count(2).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "0").Count(0).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 3).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"}).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "on-demand", "2").Count(2).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up caps the minimum start count at the reserved grant when the predecessor is not admitted": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "9").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("other", "sales").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "6"}).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
						Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 10).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "6"}).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/other": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
					Obj(),
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
					Obj(),
				"sales/foo-2": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "6"}).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
						Obj(), now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadSliceReplaced,
						Message:            "Replaced to accommodate a workload (UID: , JobUID: ) due to workload slice aggregation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 10).Annotations(map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "6"}).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "5").Count(5).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue partial-cq",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("other", "sales").
					Queue("partial-lq").
					PodSets(*utiltestingapi.MakePodSet("one", 4).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "4").Count(4).Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up readmits a slice without the partial strategy at its stored minimum count": {
			// foo-2 was created before Kueue copied the partial strategy to the Workload, so it carries
			// the minimum count Kueue wrote then, and foo-1 is gone.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).SetMinimumCount(50).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-2": *utiltestingapi.MakeAdmission("sales").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("main").
					PodSets(*utiltestingapi.MakePodSet("one", 60).SetMinimumCount(50).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("sales").
						PodSets(utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "default", "50").Count(50).Obj()).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadQuotaReserved,
						Message:            "Quota reserved in ClusterQueue sales",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadAdmitted,
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj(),
			},
		},
		"workload-slice with partial replica scale up keeps a slice without the partial strategy pending while its predecessor is admitted": {
			// Both slices were created before Kueue copied the partial strategy to the Workload.
			// The stored minimum count of workers-b (5) is below the 7 Pods foo-1 runs, so reducing foo-2
			// to it, for example to (2, 6), would admit fewer Pods than are already running.
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:                                      false,
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("partial-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "8").Obj()).
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("partial-lq", "sales").ClusterQueue("partial-cq").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 1).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 7).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "7").Count(7).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 2).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 10).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"sales/foo-1": *utiltestingapi.MakeAdmission("partial-cq").
					PodSets(
						utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "7").Count(7).Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo-1", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 1).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 7).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("partial-cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("workers-a").Assignment(corev1.ResourceCPU, "default", "1").Count(1).Obj(),
							utiltestingapi.MakePodSetAssignment("workers-b").Assignment(corev1.ResourceCPU, "default", "7").Count(7).Obj(),
						).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo-2", "sales").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "sales/foo-1").
					Queue("partial-lq").
					PodSets(
						*utiltestingapi.MakePodSet("workers-a", 2).SetMinimumCount(1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("workers-b", 10).SetMinimumCount(5).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set workers-a: insufficient unused quota for cpu in flavor default, 1 more needed; couldn't assign flavors to pod set workers-b: insufficient unused quota for cpu in flavor default, 4 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name:      "workers-a",
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
						},
						kueue.PodSetRequest{
							Name:      "workers-b",
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10")},
						},
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"partial-cq": {"sales/foo-2"},
			},
		},
	}

	runScheduleTestCases(t, scheduleTestConfig{
		queues:          queues,
		clusterQueues:   clusterQueues,
		resourceFlavors: resourceFlavors,
		fakeClock:       fakeClock,
	}, cases)
}
