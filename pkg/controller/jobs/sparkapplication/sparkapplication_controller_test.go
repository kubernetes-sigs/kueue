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
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	sparkappv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	sparkapplicationtesting "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
)

var (
	sparkAppCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
	}
	workloadCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
		cmpopts.IgnoreFields(kueue.Workload{}, "TypeMeta"),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Name", "Labels", "ResourceVersion", "OwnerReferences", "Finalizers"),
		cmpopts.IgnoreFields(kueue.WorkloadSpec{}, "Priority"),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.PodSet{}, "Template"),
	}
)

func TestPodSets(t *testing.T) {
	toleration := corev1.Toleration{
		Key:      "t1k",
		Operator: corev1.TolerationOpEqual,
		Value:    "t1v",
		Effect:   corev1.TaintEffectNoExecute,
	}
	nodeSelector := map[string]string{"test": "test"}
	testSparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapp", "ns")

	driverInit := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "3").Obj()
	executorInit := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "2").Obj()
	roleInit := utiltesting.MakeContainer().Name("prepare").Image("init").Obj()
	configure := utiltesting.MakeContainer().Name("configure").Image("init").Obj()
	driverTemplate := &utiltestingapi.MakePodSet(driverPodSetName, 1).InitContainers(*driverInit).Obj().Template
	executorTemplate := &utiltestingapi.MakePodSet(executorPodSetName, 1).InitContainers(*executorInit).Obj().Template
	wantPodSet := func(name kueue.PodSetReference, containerName string, withTemplate bool, initContainers ...corev1.Container) kueue.PodSet {
		ps := utiltestingapi.MakePodSet(name, 1).PodSpec(corev1.PodSpec{
			NodeSelector:   map[string]string{},
			Tolerations:    []corev1.Toleration{},
			InitContainers: initContainers,
			Containers: []corev1.Container{{
				Name: containerName,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("896Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("896Mi"),
					},
				},
			}},
		})
		if withTemplate {
			ps.Template.Labels = map[string]string{}
			ps.Template.Annotations = map[string]string{}
		}
		return *ps.Obj()
	}

	testCases := map[string]struct {
		sparkApp     *sparkappv1beta2.SparkApplication
		featureGates map[featuregate.Feature]bool
		want         []kueue.PodSet
	}{
		"template wins over duplicate and precedes distinct role container": {
			sparkApp: testSparkApp.Clone().SparkVersion("3.0.0").
				DriverTemplate(driverTemplate.DeepCopy()).ExecutorTemplate(executorTemplate.DeepCopy()).
				DriverInitContainers(*roleInit).ExecutorInitContainers(*configure).Obj(),
			want: []kueue.PodSet{
				wantPodSet(driverPodSetName, sparkcommon.SparkDriverContainerName, true, *driverInit),
				wantPodSet(executorPodSetName, sparkcommon.Spark3DefaultExecutorContainerName, true, *executorInit, *configure),
			},
		},
		"Spark 2 ignores inline templates": {
			sparkApp: testSparkApp.Clone().SparkVersion("2.4.8").
				DriverTemplate(driverTemplate.DeepCopy()).ExecutorTemplate(executorTemplate.DeepCopy()).
				DriverInitContainers(*roleInit).ExecutorInitContainers(*configure).Obj(),
			want: []kueue.PodSet{
				wantPodSet(driverPodSetName, sparkcommon.SparkDriverContainerName, true, *roleInit),
				wantPodSet(executorPodSetName, sparkcommon.Spark3DefaultExecutorContainerName, true, *configure),
			},
		},
		"role init containers without templates": {
			sparkApp: testSparkApp.Clone().SparkVersion("3.5.0").
				DriverInitContainers(*roleInit).ExecutorInitContainers(*configure).Obj(),
			want: []kueue.PodSet{
				wantPodSet(driverPodSetName, sparkcommon.SparkDriverContainerName, false, *roleInit),
				wantPodSet(executorPodSetName, sparkcommon.Spark3DefaultExecutorContainerName, false, *configure),
			},
		},
		"base": {
			sparkApp: testSparkApp.Clone().
				DriverNodeSelector(maps.Clone(nodeSelector)).
				DriverTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				ExecutorNodeSelector(maps.Clone(nodeSelector)).
				ExecutorTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				ExecutorInstances(3).Obj(),
			want: []kueue.PodSet{
				*utiltestingapi.MakePodSet("driver", 1).PodSpec(corev1.PodSpec{
					NodeSelector:   maps.Clone(nodeSelector),
					Tolerations:    []corev1.Toleration{*toleration.DeepCopy()},
					InitContainers: []corev1.Container{},
					Containers: []corev1.Container{
						{
							Name: sparkcommon.SparkDriverContainerName,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
							},
						},
					},
				}).Obj(),
				*utiltestingapi.MakePodSet("executor", 3).PodSpec(corev1.PodSpec{
					NodeSelector:   maps.Clone(nodeSelector),
					Tolerations:    []corev1.Toleration{*toleration.DeepCopy()},
					InitContainers: []corev1.Container{},
					Containers: []corev1.Container{
						{
							Name: sparkcommon.Spark3DefaultExecutorContainerName,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
							},
						},
					},
				}).Obj(),
			},
		},
		"with SparkApplication-level node selector": {
			sparkApp: testSparkApp.Clone().
				NodeSelector(maps.Clone(nodeSelector)).
				ExecutorInstances(3).Obj(),
			want: []kueue.PodSet{
				*utiltestingapi.MakePodSet("driver", 1).PodSpec(corev1.PodSpec{
					NodeSelector:   maps.Clone(nodeSelector),
					Tolerations:    []corev1.Toleration{},
					InitContainers: []corev1.Container{},
					Containers: []corev1.Container{
						{
							Name: sparkcommon.SparkDriverContainerName,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
							},
						},
					},
				}).Obj(),
				*utiltestingapi.MakePodSet("executor", 3).PodSpec(corev1.PodSpec{
					NodeSelector:   maps.Clone(nodeSelector),
					Tolerations:    []corev1.Toleration{},
					InitContainers: []corev1.Container{},
					Containers: []corev1.Container{
						{
							Name: sparkcommon.Spark3DefaultExecutorContainerName,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("896Mi"),
								},
							},
						},
					},
				}).Obj(),
			},
		},
		"with TopologyAwareScheduling": {
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				DriverAnnotation(
					kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block",
				).
				ExecutorAnnotation(
					kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block",
				).Obj(),
			want: []kueue.PodSet{
				*utiltestingapi.MakePodSet("driver", 1).
					RequiredTopologyRequest("cloud.com/block").
					Annotations(map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					}).
					PodSpec(corev1.PodSpec{
						NodeSelector:   map[string]string{},
						Tolerations:    []corev1.Toleration{},
						InitContainers: []corev1.Container{},
						Containers: []corev1.Container{
							{
								Name: sparkcommon.SparkDriverContainerName,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
								},
							},
						},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("executor", 1).
					RequiredTopologyRequest("cloud.com/block").
					Annotations(map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					}).
					PodSpec(corev1.PodSpec{
						NodeSelector:   map[string]string{},
						Tolerations:    []corev1.Toleration{},
						InitContainers: []corev1.Container{},
						Containers: []corev1.Container{
							{
								Name: sparkcommon.Spark3DefaultExecutorContainerName,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
								},
							},
						},
					}).Obj(),
			},
		},
		"with TopologyAwareScheduling annotation but TopologyAwareScheduling feature gate disabled": {
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
			sparkApp: testSparkApp.Clone().Queue("local-queue").
				DriverAnnotation(
					kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block",
				).
				ExecutorAnnotation(
					kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block",
				).Obj(),
			want: []kueue.PodSet{
				*utiltestingapi.MakePodSet("driver", 1).
					Annotations(map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					}).
					PodSpec(corev1.PodSpec{
						NodeSelector:   map[string]string{},
						Tolerations:    []corev1.Toleration{},
						InitContainers: []corev1.Container{},
						Containers: []corev1.Container{
							{
								Name: sparkcommon.SparkDriverContainerName,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
								},
							},
						},
					}).
					Obj(),
				*utiltestingapi.MakePodSet("executor", 1).
					Annotations(map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					}).
					PodSpec(corev1.PodSpec{
						NodeSelector:   map[string]string{},
						Tolerations:    []corev1.Toleration{},
						InitContainers: []corev1.Container{},
						Containers: []corev1.Container{
							{
								Name: sparkcommon.Spark3DefaultExecutorContainerName,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("100m"),
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceMemory: resource.MustParse("896Mi"),
									},
								},
							},
						},
					}).Obj(),
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, _ := utiltesting.ContextWithLog(t)

			kSparkApp := (*SparkApplication)(tc.sparkApp)
			got, err := kSparkApp.PodSets(ctx, nil)

			if err != nil {
				t.Fatalf("PodSets() returned error: %v", err)
			}

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("PodSets() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRunWithPodsetsInfo(t *testing.T) {
	toleration := corev1.Toleration{
		Key:      "t1k",
		Operator: corev1.TolerationOpEqual,
		Value:    "t1v",
		Effect:   corev1.TaintEffectNoExecute,
	}
	toleration2 := corev1.Toleration{
		Key:      "t2k",
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	}
	nodeSelector := map[string]string{"disktype": "ssd"}
	nodeSelector2 := map[string]string{"disktype": "hdd"}
	schedulingGate := corev1.PodSchedulingGate{Name: "test-scheduling-gate-1"}
	schedulingGate2 := corev1.PodSchedulingGate{Name: "test-scheduling-gate-2"}

	testSparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "ns")

	cases := map[string]struct {
		sparkApp     *sparkappv1beta2.SparkApplication
		podsetsInfo  []podset.PodSetInfo
		wantSparkApp *sparkappv1beta2.SparkApplication
		wantErr      bool
	}{
		"should add to the SparkApplication specified in the PodSet info": {
			sparkApp: testSparkApp.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "driver",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
				{
					Name:            "executor",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
			},
			wantSparkApp: testSparkApp.Clone().
				Suspend(false).
				DriverNodeSelector(maps.Clone(nodeSelector)).
				DriverTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorNodeSelector(maps.Clone(nodeSelector)).
				ExecutorTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				Obj(),
			wantErr: false,
		},
		"should raise error when PodSet info config conflicts to the SparkApplication": {
			sparkApp: testSparkApp.Clone().
				DriverNodeSelector(maps.Clone(nodeSelector2)).
				DriverTolerations([]corev1.Toleration{*toleration2.DeepCopy()}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate2.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorTolerations([]corev1.Toleration{*toleration2.DeepCopy()}).
				ExecutorNodeSelector(maps.Clone(nodeSelector2)).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate2.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "driver",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
				{
					Name:            "executor",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
			},
			wantErr: true,
		},
		"should apply different node selectors per role when global nodeSelector is set": {
			sparkApp: testSparkApp.Clone().
				NodeSelector(map[string]string{"zone": "us-east"}).
				Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:         "driver",
					NodeSelector: map[string]string{"zone": "us-east", "node-type": "cpu"},
				},
				{
					Name:         "executor",
					NodeSelector: map[string]string{"zone": "us-east", "node-type": "gpu"},
				},
			},
			wantSparkApp: testSparkApp.Clone().
				Suspend(false).
				DriverNodeSelector(map[string]string{"zone": "us-east", "node-type": "cpu"}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorNodeSelector(map[string]string{"zone": "us-east", "node-type": "gpu"}).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				Obj(),
			wantErr: false,
		},
		"should raise error if the wrong number of PodSet infos is provided": {
			sparkApp: testSparkApp.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "driver",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
			},
			wantErr: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			kSparkApp := (*SparkApplication)(tc.sparkApp)
			err := kSparkApp.RunWithPodSetsInfo(ctx, nil, tc.podsetsInfo)
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected RunWithPodSetsInfo() to fail")
					return
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected RunWithPodSetsInfo() error: %v", err)
				return
			}
			if diff := cmp.Diff(tc.wantSparkApp, tc.sparkApp, sparkAppCmpOpts); diff != "" {
				t.Errorf("RunWithPodSetsInfo() mismatch (-want,+got):\n%s", diff)
				return
			}
		})
	}
}

func TestRestorePodSetsInfo(t *testing.T) {
	toleration := corev1.Toleration{
		Key:      "t1k",
		Operator: corev1.TolerationOpEqual,
		Value:    "t1v",
		Effect:   corev1.TaintEffectNoExecute,
	}
	nodeSelector := map[string]string{"disktype": "ssd"}
	schedulingGate := corev1.PodSchedulingGate{Name: "test-scheduling-gate-1"}
	testSparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "ns")
	sparkAppWithoutExecutorInstances := testSparkApp.Clone().
		DriverTemplate(emptyDriverPodTemplateSpec.DeepCopy()).
		ExecutorTemplate(emptyExecutorPodTemplateSpec.DeepCopy()).
		Obj()
	sparkAppWithoutExecutorInstances.Spec.Executor.Instances = nil
	tolerationWithSeconds := corev1.Toleration{
		Key:               corev1.TaintNodeNotReady,
		Operator:          corev1.TolerationOpExists,
		Effect:            corev1.TaintEffectNoExecute,
		TolerationSeconds: new(int64(300)),
	}
	sparkAppWithTolerationSeconds := testSparkApp.Clone().
		DriverTolerations([]corev1.Toleration{*tolerationWithSeconds.DeepCopy()}).
		DriverTemplate(emptyDriverPodTemplateSpec.DeepCopy()).
		ExecutorTolerations([]corev1.Toleration{*tolerationWithSeconds.DeepCopy()}).
		ExecutorTemplate(emptyExecutorPodTemplateSpec.DeepCopy()).
		ExecutorInstances(3).
		Obj()

	cases := map[string]struct {
		sparkApp     *sparkappv1beta2.SparkApplication
		podsetsInfo  []podset.PodSetInfo
		wantSparkApp *sparkappv1beta2.SparkApplication
		wantChanged  bool
	}{
		"should not report a change for equal tolerations that set tolerationSeconds": {
			// The PodSet info holds its own copies of the tolerations, so their
			// tolerationSeconds pointers differ from the SparkApplication's while
			// the values are the same.
			sparkApp: sparkAppWithTolerationSeconds.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:        driverPodSetName,
					Tolerations: []corev1.Toleration{*tolerationWithSeconds.DeepCopy()},
				},
				{
					Name:        executorPodSetName,
					Tolerations: []corev1.Toleration{*tolerationWithSeconds.DeepCopy()},
					Count:       3,
				},
			},
			wantSparkApp: sparkAppWithTolerationSeconds.DeepCopy(),
			wantChanged:  false,
		},
		"should restore PodSet info to the SparkApplication": {
			sparkApp: testSparkApp.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "driver",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
				{
					Name:            "executor",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
					Count:           3,
				},
			},
			wantSparkApp: testSparkApp.Clone().
				DriverNodeSelector(maps.Clone(nodeSelector)).
				DriverTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorNodeSelector(maps.Clone(nodeSelector)).
				ExecutorTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				ExecutorInstances(3).
				Obj(),
			wantChanged: true,
		},
		"should not modify the SparkApplication when already restored": {
			sparkApp: testSparkApp.Clone().
				DriverNodeSelector(maps.Clone(nodeSelector)).
				DriverTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				ExecutorNodeSelector(maps.Clone(nodeSelector)).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				ExecutorInstances(3).
				Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "driver",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
				{
					Name:            "executor",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
					Count:           3,
				},
			},
			wantSparkApp: testSparkApp.Clone().
				DriverNodeSelector(maps.Clone(nodeSelector)).
				DriverTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorNodeSelector(maps.Clone(nodeSelector)).
				ExecutorTolerations([]corev1.Toleration{*toleration.DeepCopy()}).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				ExecutorInstances(3).
				Obj(),
			wantChanged: false,
		},
		"should restore per-role node selectors when global nodeSelector is set": {
			sparkApp: testSparkApp.Clone().
				NodeSelector(map[string]string{"zone": "us-east"}).
				Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:         "driver",
					NodeSelector: map[string]string{"zone": "us-east", "node-type": "cpu"},
				},
				{
					Name:         "executor",
					NodeSelector: map[string]string{"zone": "us-east", "node-type": "gpu"},
					Count:        3,
				},
			},
			wantSparkApp: testSparkApp.Clone().
				DriverNodeSelector(map[string]string{"zone": "us-east", "node-type": "cpu"}).
				DriverTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: sparkcommon.SparkDriverContainerName},
						},
					},
				}).
				ExecutorNodeSelector(map[string]string{"zone": "us-east", "node-type": "gpu"}).
				ExecutorTemplate(&corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: sparkcommon.Spark3DefaultExecutorContainerName},
						},
					},
				}).
				ExecutorInstances(3).
				Obj(),
			wantChanged: true,
		},
		"should keep executor instances unset when the executor PodSet count is 0": {
			sparkApp: sparkAppWithoutExecutorInstances.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{Name: "driver"},
				{Name: "executor", Count: 0},
			},
			wantSparkApp: sparkAppWithoutExecutorInstances.DeepCopy(),
			wantChanged:  false,
		},
		"should not modify the SparkApplication  if the wrong number of PodSet infos is provided": {
			sparkApp: testSparkApp.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "driver",
					NodeSelector:    maps.Clone(nodeSelector),
					Tolerations:     []corev1.Toleration{*toleration.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{*schedulingGate.DeepCopy()},
				},
			},
			wantSparkApp: testSparkApp.DeepCopy(),
			wantChanged:  false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			kSparkApp := (*SparkApplication)(tc.sparkApp)
			changed := kSparkApp.RestorePodSetsInfo(t.Context(), tc.podsetsInfo)
			if diff := cmp.Diff(tc.wantChanged, changed); diff != "" {
				t.Errorf("changed mismatch (-want,+got):\n%s", diff)
				return
			}
			if diff := cmp.Diff(tc.wantSparkApp, tc.sparkApp, sparkAppCmpOpts); diff != "" {
				t.Errorf("RunWithPodSetsInfo() mismatch (-want,+got):\n%s", diff)
				return
			}
		})
	}
}

func TestFinished(t *testing.T) {
	cases := map[string]struct {
		state        sparkappv1beta2.ApplicationStateType
		wantSuccess  bool
		wantFinished bool
	}{
		"running": {
			state: sparkappv1beta2.ApplicationStateRunning,
		},
		"submission failed, the operator may still resubmit": {
			state: sparkappv1beta2.ApplicationStateFailedSubmission,
		},
		"completed": {
			state:        sparkappv1beta2.ApplicationStateCompleted,
			wantSuccess:  true,
			wantFinished: true,
		},
		"failed": {
			state:        sparkappv1beta2.ApplicationStateFailed,
			wantFinished: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "ns").Obj()
			sparkApp.Status.AppState.State = tc.state

			_, gotSuccess, gotFinished := (*SparkApplication)(sparkApp).Finished(t.Context())
			if gotSuccess != tc.wantSuccess {
				t.Errorf("unexpected success: want %v, got %v", tc.wantSuccess, gotSuccess)
			}
			if gotFinished != tc.wantFinished {
				t.Errorf("unexpected finished: want %v, got %v", tc.wantFinished, gotFinished)
			}
		})
	}
}

func TestCustomEquivalenceOptions(t *testing.T) {
	init3 := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "3").Obj()
	init4 := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "4").Obj()
	renamed := utiltesting.MakeContainer().Name("prepare-v2").Image("init").WithResourceReq(corev1.ResourceCPU, "3").Obj()
	configure := utiltesting.MakeContainer().Name("configure").Image("init").Obj()
	changed := utiltesting.MakeContainer().Name("configure").Image("changed").Obj()
	template := func(c *corev1.Container) *corev1.PodTemplateSpec {
		return &utiltestingapi.MakePodSet(driverPodSetName, 1).InitContainers(*c).Obj().Template
	}
	app := func() *sparkapplicationtesting.SparkApplicationWrapper {
		return sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "ns").
			SparkVersion("3.5.0").Suspend(false).AppState(sparkappv1beta2.ApplicationStateRunning)
	}
	cases := map[string]struct {
		original *sparkappv1beta2.SparkApplication
		desired  *sparkappv1beta2.SparkApplication
		reserved bool
		want     bool
	}{
		"legacy running reservation": {
			original: app().ExecutorInitContainers(*configure).Obj(),
			desired:  app().DriverTemplate(template(init3)).ExecutorInitContainers(*configure).Obj(),
			reserved: true,
			want:     true,
		},
		"pending workload": {
			original: app().Obj(),
			desired:  app().DriverTemplate(template(init3)).Obj(),
		},
		"suspended app": {
			original: app().Obj(),
			desired:  app().DriverTemplate(template(init3)).Suspend(true).AppState(sparkappv1beta2.ApplicationStateSuspended).Obj(),
			reserved: true,
		},
		"role-level init container changed": {
			original: app().ExecutorInitContainers(*configure).Obj(),
			desired:  app().DriverTemplate(template(init3)).ExecutorInitContainers(*changed).Obj(),
			reserved: true,
		},
		"template init request changed on a current workload": {
			original: app().DriverTemplate(template(init3)).Obj(),
			desired:  app().DriverTemplate(template(init4)).Obj(),
			reserved: true,
		},
		"overlapping template init container renamed after admission": {
			original: app().DriverTemplate(template(init3)).DriverInitContainers(*init3).Obj(),
			desired:  app().DriverTemplate(template(renamed)).DriverInitContainers(*init3).Obj(),
			reserved: true,
			want:     true,
		},
		"overlapping template request changed on a current workload": {
			original: app().DriverTemplate(template(init3)).DriverInitContainers(*init3).Obj(),
			desired:  app().DriverTemplate(template(init4)).DriverInitContainers(*init3).Obj(),
			reserved: true,
			want:     true,
		},
		"driver and executor match different accounting modes": {
			original: app().DriverTemplate(template(init3)).Obj(),
			desired:  app().DriverTemplate(template(init3)).ExecutorTemplate(template(configure)).Obj(),
			reserved: true,
		},
		"overlapping template request changed on a legacy workload": {
			original: app().DriverInitContainers(*init3).Obj(),
			desired:  app().DriverTemplate(template(init4)).DriverInitContainers(*init3).Obj(),
			reserved: true,
			want:     true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			podSets, err := (*SparkApplication)(tc.original).PodSets(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			wl := utiltestingapi.MakeWorkload("wl", "ns").
				ControllerReference(gvk, tc.desired.Name, string(tc.desired.UID)).PodSets(podSets...)
			if tc.reserved {
				assignments := make([]kueue.PodSetAssignment, 0, len(podSets))
				for _, ps := range podSets {
					assignments = append(assignments, utiltestingapi.MakePodSetAssignment(ps.Name).Count(ps.Count).Obj())
				}
				wl.ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(assignments...).Obj(), time.Now()).AdmittedAt(true, time.Now())
			}

			match, err := jobframework.EquivalentToWorkload(t.Context(), utiltesting.NewFakeClient(), (*SparkApplication)(tc.desired), wl.Obj())
			if err != nil || match != tc.want {
				t.Fatalf("EquivalentToWorkload() = %v, %v; want %v, nil", match, err, tc.want)
			}
		})
	}
}

func TestReconciler(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	testNamespace := utiltesting.MakeNamespaceWrapper("ns").Label(corev1.LabelMetadataName, "ns").Obj()
	const testSparkAppUID types.UID = "test-sparkapp-uid"
	testSparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", testNamespace.Name)

	// Helpers for the PodsReady cases: build a SparkApplication whose status
	// simulates "driver Running and N executors in the given state". The
	// framework calls PodsReady() during Reconcile and we assert the resulting
	// Workload condition.
	withUID := func(s *sparkappv1beta2.SparkApplication) *sparkappv1beta2.SparkApplication {
		s.UID = testSparkAppUID
		return s
	}
	withExecutorsRunning := func(s *sparkappv1beta2.SparkApplication, n int32) *sparkappv1beta2.SparkApplication {
		s.Spec.Executor.Instances = new(n)
		s.Status.AppState.State = sparkappv1beta2.ApplicationStateRunning
		states := make(map[string]sparkappv1beta2.ExecutorState, n)
		for i := int32(1); i <= n; i++ {
			states[fmt.Sprintf("%s-exec-%d", s.Name, i)] = sparkappv1beta2.ExecutorStateRunning
		}
		s.Status.ExecutorState = states
		s.Status.SubmissionID = "sub-1"
		return s
	}
	// readyExecutorPods are the n executor pods of s, running and ready, from which
	// PodsReady counts the ready executors.
	readyExecutorPods := func(s *sparkappv1beta2.SparkApplication, n int32) []corev1.Pod {
		pods := make([]corev1.Pod, 0, n)
		for i := int32(1); i <= n; i++ {
			pods = append(pods, corev1.Pod{
				Name:      fmt.Sprintf("%s-exec-%d", s.Name, i),
				Namespace: s.Namespace,
				Labels: map[string]string{
					sparkcommon.LabelSparkAppName: s.Name,
					sparkcommon.LabelSparkRole:    sparkcommon.SparkRoleExecutor,
					sparkcommon.LabelSubmissionID: s.Status.SubmissionID,
				},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			})
		}
		return pods
	}
	withDriverRunningOnly := func(s *sparkappv1beta2.SparkApplication, expected int32) *sparkappv1beta2.SparkApplication {
		s.Spec.Executor.Instances = new(expected)
		s.Status.AppState.State = sparkappv1beta2.ApplicationStateRunning
		// No ExecutorState entries — simulates the Spark Operator state where
		// AppState flips to Running as soon as the driver starts even though
		// executors haven't reported ready yet (the bug this fix addresses).
		return s
	}

	// Build a workload whose PodSets are derived from the same SparkApplication
	// the framework will Reconcile, so EquivalentToWorkload returns true and
	// the workload is treated as "matching" rather than recreated.
	makeAdmittedWorkload := func(s *sparkappv1beta2.SparkApplication) *utiltestingapi.WorkloadWrapper {
		t.Helper()
		podSets, err := (*SparkApplication)(s).PodSets(t.Context(), nil)
		if err != nil {
			t.Fatalf("PodSets returned error during test setup: %v", err)
		}
		psas := make([]kueue.PodSetAssignment, 0, len(podSets))
		for i := range podSets {
			psas = append(psas, utiltestingapi.MakePodSetAssignment(podSets[i].Name).Count(podSets[i].Count).Obj())
		}
		return utiltestingapi.MakeWorkload("wl", testNamespace.Name).
			Queue(jobframework.QueueNameForObject(s)).
			Finalizers(kueue.ResourceInUseFinalizerName).
			ControllerReference(gvk, s.Name, string(s.UID)).
			PodSets(podSets...).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("cq").PodSets(psas...).Obj(),
				now,
			).
			AdmittedAt(true, now)
	}

	baseWaitForPodsReadyConf := &configapi.WaitForPodsReady{}

	// SparkApp variants used by the PodsReady cases.
	sparkAppDriverRunningOnly := withDriverRunningOnly(withUID(testSparkApp.DeepCopy()), 2)
	sparkAppAllExecutorsReady := withExecutorsRunning(withUID(testSparkApp.DeepCopy()), 2)
	// Dynamic allocation variant: Instances=10, MinExecutors=5, 5 executors Running.
	// PodsReady should use MinExecutors (5) as the expected count, not Instances (10).
	sparkAppDynamicAllocation := withExecutorsRunning(withUID(testSparkApp.DeepCopy()), 5)
	sparkAppDynamicAllocation.Spec.Executor.Instances = new(int32(10))
	sparkAppDynamicAllocation.Spec.DynamicAllocation = &sparkappv1beta2.DynamicAllocation{
		Enabled:      true,
		MinExecutors: new(int32(5)),
	}

	roleInit := utiltesting.MakeContainer().Name("configure").Image("init").Obj()
	init3 := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "3").Obj()
	init4 := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "4").Obj()
	template := func(name kueue.PodSetReference, c *corev1.Container) *corev1.PodTemplateSpec {
		return &utiltestingapi.MakePodSet(name, 1).InitContainers(*c).Obj().Template
	}
	runningApp := func() *sparkapplicationtesting.SparkApplicationWrapper {
		return testSparkApp.Clone().Queue("q").SparkVersion("3.5.0").
			Suspend(false).AppState(sparkappv1beta2.ApplicationStateRunning)
	}
	legacy := makeAdmittedWorkload(withUID(runningApp().ExecutorInitContainers(*roleInit).Obj())).Obj()
	legacyOverlap := makeAdmittedWorkload(withUID(runningApp().
		DriverInitContainers(*init3).ExecutorInitContainers(*roleInit).Obj())).Obj()
	pendingOverlap := makeAdmittedWorkload(withUID(runningApp().
		DriverInitContainers(*init3).ExecutorInitContainers(*roleInit).Obj())).Obj()
	pendingOverlap.Status = kueue.WorkloadStatus{}
	wantRebuilt := pendingOverlap.DeepCopy()
	wantRebuilt.Spec.PodSets[driverPodSetIndex].Template.Spec.InitContainers = []corev1.Container{*init4}
	wantRebuilt.Spec.PodSets[driverPodSetIndex].Template.Labels = map[string]string{}
	wantRebuilt.Spec.PodSets[driverPodSetIndex].Template.Annotations = map[string]string{}

	cases := map[string]struct {
		reconcilerOptions []jobframework.Option
		sparkApp          *sparkappv1beta2.SparkApplication
		pods              []corev1.Pod
		workloads         []kueue.Workload
		wantWorkloads     []kueue.Workload
		wantRunning       bool
		comparePodSets    bool
	}{
		"suspended app updates legacy workload": {
			sparkApp: withUID(runningApp().Suspend(true).AppState(sparkappv1beta2.ApplicationStateSuspended).
				DriverTemplate(template(driverPodSetName, init4)).DriverInitContainers(*init3).
				ExecutorInitContainers(*roleInit).Obj()),
			workloads:      []kueue.Workload{*pendingOverlap},
			wantWorkloads:  []kueue.Workload{*wantRebuilt},
			comparePodSets: true,
		},
		"running app retains legacy workload with overlapping template and role init containers": {
			sparkApp: withUID(runningApp().DriverTemplate(template(driverPodSetName, init4)).
				DriverInitContainers(*init3).ExecutorInitContainers(*roleInit).Obj()),
			workloads:     []kueue.Workload{*legacyOverlap.DeepCopy()},
			wantWorkloads: []kueue.Workload{*legacyOverlap.DeepCopy()},
			wantRunning:   true,
		},
		"running app retains workload admitted before template init containers were included": {
			sparkApp: withUID(runningApp().DriverTemplate(template(driverPodSetName, init3)).
				ExecutorTemplate(template(executorPodSetName, init3)).ExecutorInitContainers(*roleInit).Obj()),
			wantRunning:   true,
			workloads:     []kueue.Workload{*legacy.DeepCopy()},
			wantWorkloads: []kueue.Workload{*legacy.DeepCopy()},
		},
		"workload is created with the corresponding podsets": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			sparkApp: testSparkApp.DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(testSparkApp.Name, testSparkApp.Namespace).
					PodSets(
						*utiltestingapi.MakePodSet("driver", 1).Obj(),
						*utiltestingapi.MakePodSet("executor", 1).Obj(),
					).
					Obj(),
			},
		},
		"PodsReady stays False/WaitForStart while AppState=Running but no executors reported ready": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
				jobframework.WithWaitForPodsReady(baseWaitForPodsReadyConf),
			},
			sparkApp: sparkAppDriverRunningOnly,
			workloads: []kueue.Workload{
				*makeAdmittedWorkload(sparkAppDriverRunningOnly).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*makeAdmittedWorkload(sparkAppDriverRunningOnly).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}).
					Obj(),
			},
		},
		"PodsReady becomes True/Started after AppState=Running and all executors reach Running": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
				jobframework.WithWaitForPodsReady(baseWaitForPodsReadyConf),
			},
			sparkApp: sparkAppAllExecutorsReady,
			pods:     readyExecutorPods(sparkAppAllExecutorsReady, 2),
			workloads: []kueue.Workload{
				*makeAdmittedWorkload(sparkAppAllExecutorsReady).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*makeAdmittedWorkload(sparkAppAllExecutorsReady).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}).
					Obj(),
			},
		},
		"PodsReady becomes True/Started with dynamic allocation when MinExecutors executors are ready": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
				jobframework.WithWaitForPodsReady(baseWaitForPodsReadyConf),
			},
			sparkApp: sparkAppDynamicAllocation,
			pods:     readyExecutorPods(sparkAppDynamicAllocation, 5),
			workloads: []kueue.Workload{
				*makeAdmittedWorkload(sparkAppDynamicAllocation).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*makeAdmittedWorkload(sparkAppDynamicAllocation).
					Condition(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadStarted,
						Message: "All pods reached readiness and the workload is running",
					}).
					Obj(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			clientBuilder := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				})
			objs := []client.Object{tc.sparkApp, testNamespace}
			for i := range tc.pods {
				objs = append(objs, &tc.pods[i])
			}
			kClient := clientBuilder.
				WithObjects(objs...).
				WithStatusSubresource(&kueue.Workload{}).
				Build()
			// Pre-existing workloads must be created via the client (not WithObjects)
			// so that the status subresource is initialized correctly.
			for i := range tc.workloads {
				if err := kClient.Create(ctx, &tc.workloads[i]); err != nil {
					t.Fatalf("Could not create pre-existing workload: %v", err)
				}
			}
			indexer := utiltesting.AsIndexer(clientBuilder)
			if err := SetupIndexes(ctx, indexer); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}
			recorder := &utiltesting.EventRecorder{}
			reconciler, err := NewReconciler(ctx, kClient, indexer, recorder,
				append(tc.reconcilerOptions,
					jobframework.WithCache(schdcache.New(kClient)),
					jobframework.WithClock(testingclock.NewFakeClock(now)),
				)...)
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			sparkAppKey := client.ObjectKeyFromObject(tc.sparkApp)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: sparkAppKey,
			})
			if err != nil {
				t.Errorf("Reconcile returned error: %v", err)
			}

			if tc.wantRunning {
				var app sparkappv1beta2.SparkApplication
				if err := kClient.Get(ctx, sparkAppKey, &app); err != nil {
					t.Fatal(err)
				}
				if (*SparkApplication)(&app).IsSuspended() {
					t.Error("reconciliation suspended the running SparkApplication")
				}
			}
			var gotWorkloads kueue.WorkloadList
			if err := kClient.List(ctx, &gotWorkloads); err != nil {
				t.Fatalf("Could not get Workloads after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items, workloadCmpOpts...); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}
			if tc.comparePodSets && len(gotWorkloads.Items) == len(tc.wantWorkloads) {
				for i := range tc.wantWorkloads {
					if diff := cmp.Diff(tc.wantWorkloads[i].Spec.PodSets, gotWorkloads.Items[i].Spec.PodSets, cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("Workload PodSets after reconcile (-want,+got):\n%s", diff)
					}
				}
			}
		})
	}
}

// TestGlobalNodeSelectorSurvivesRunRestoreRoundTrip guards the full admit/evict cycle:
// RunWithPodSetsInfo flattens spec.nodeSelector into the per-role selectors and clears
// it, so the PodSet templates recorded in the Workload are the only place
// RestorePodSetsInfo can read the original selector back from.
func TestGlobalNodeSelectorSurvivesRunRestoreRoundTrip(t *testing.T) {
	globalNodeSelector := map[string]string{"zone": "us-east"}
	sparkApp := sparkapplicationtesting.MakeSparkApplication("test-sparkapp", "ns").
		NodeSelector(maps.Clone(globalNodeSelector)).
		ExecutorInstances(3).
		Obj()
	kSparkApp := (*SparkApplication)(sparkApp)

	podSets, err := kSparkApp.PodSets(t.Context(), nil)
	if err != nil {
		t.Fatalf("PodSets() returned error: %v", err)
	}

	// Mirrors how the reconciler derives the PodSetInfos it feeds back on eviction.
	podSetsInfo := make([]podset.PodSetInfo, 0, len(podSets))
	for i := range podSets {
		podSetsInfo = append(podSetsInfo, podset.FromPodSet(&podSets[i]))
	}

	if err := kSparkApp.RunWithPodSetsInfo(t.Context(), nil, podSetsInfo); err != nil {
		t.Fatalf("RunWithPodSetsInfo() returned error: %v", err)
	}
	kSparkApp.RestorePodSetsInfo(t.Context(), podSetsInfo)

	if diff := cmp.Diff(globalNodeSelector, sparkApp.Spec.Driver.NodeSelector); diff != "" {
		t.Errorf("driver node selector mismatch (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(globalNodeSelector, sparkApp.Spec.Executor.NodeSelector); diff != "" {
		t.Errorf("executor node selector mismatch (-want,+got):\n%s", diff)
	}
	if sparkApp.Spec.NodeSelector != nil {
		t.Errorf("spec.nodeSelector should stay cleared, got %v", sparkApp.Spec.NodeSelector)
	}
}

func TestPodsReadyCountsReadyExecutorPods(t *testing.T) {
	executorPod := func(name string, phase corev1.PodPhase, ready bool, submissionID string) *corev1.Pod {
		pod := testingpod.MakePod(name, "ns").
			Label(sparkcommon.LabelSparkAppName, "sparkapp").
			Label(sparkcommon.LabelSparkRole, sparkcommon.SparkRoleExecutor).
			Label(sparkcommon.LabelSubmissionID, submissionID).
			StatusPhase(phase).
			Obj()
		if ready {
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		return pod
	}
	testCases := map[string]struct {
		pods          []*corev1.Pod
		deleting      []*corev1.Pod
		executorState map[string]sparkappv1beta2.ExecutorState
		want          bool
	}{
		"ready executor pods reach the instances, though status.executorState lists none": {
			pods: []*corev1.Pod{executorPod("e6", corev1.PodRunning, true, "sub-1"), executorPod("e7", corev1.PodRunning, true, "sub-1")},
			want: true,
		},
		"completed entries of status.executorState don't count": {
			executorState: map[string]sparkappv1beta2.ExecutorState{
				"e1": sparkappv1beta2.ExecutorStateCompleted,
				"e2": sparkappv1beta2.ExecutorStateCompleted,
			},
			want: false,
		},
		"unready executors don't count": {
			pods: []*corev1.Pod{executorPod("e1", corev1.PodRunning, true, "sub-1"), executorPod("e2", corev1.PodRunning, false, "sub-1")},
			want: false,
		},
		"succeeded executors don't count": {
			pods: []*corev1.Pod{executorPod("e1", corev1.PodRunning, true, "sub-1"), executorPod("e2", corev1.PodSucceeded, true, "sub-1")},
			want: false,
		},
		"terminating executors don't count": {
			pods:     []*corev1.Pod{executorPod("e1", corev1.PodRunning, true, "sub-1")},
			deleting: []*corev1.Pod{executorPod("e2", corev1.PodRunning, true, "sub-1")},
			want:     false,
		},
		"other submissions' executors don't count": {
			pods: []*corev1.Pod{executorPod("e1", corev1.PodRunning, true, "sub-1"), executorPod("e2", corev1.PodRunning, true, "sub-0")},
			want: false,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			app := sparkapplicationtesting.MakeSparkApplication("sparkapp", "ns").
				ExecutorInstances(2).
				AppState(sparkappv1beta2.ApplicationStateRunning).
				Obj()
			app.Status.SubmissionID = "sub-1"
			app.Status.ExecutorState = tc.executorState
			builder := utiltesting.NewClientBuilder()
			for _, pod := range tc.pods {
				builder = builder.WithObjects(pod)
			}
			for _, pod := range tc.deleting {
				pod.Finalizers = []string{"test"} // the fake client keeps an object being deleted only with a finalizer
				builder = builder.WithObjects(pod)
			}
			c := builder.Build()
			for _, pod := range tc.deleting {
				if err := c.Delete(ctx, pod); err != nil {
					t.Fatal(err)
				}
			}
			if got := (*SparkApplication)(app).PodsReady(ctx, c); got != tc.want {
				t.Errorf("PodsReady() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExecutorPodChanged(t *testing.T) {
	base := testingpod.MakePod("e1", "ns").StatusPhase(corev1.PodRunning).Obj()
	ready := base.DeepCopy()
	ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	deleting := base.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{}
	succeeded := testingpod.MakePod("e1", "ns").StatusPhase(corev1.PodSucceeded).Obj()
	relabeled := base.DeepCopy()
	relabeled.Labels = map[string]string{"other": "x"}
	testCases := map[string]struct {
		old, updated *corev1.Pod
		want         bool
	}{
		"phase change":            {old: base, updated: succeeded, want: true},
		"becomes ready":           {old: base, updated: ready, want: true},
		"becomes unready":         {old: ready, updated: base, want: true},
		"starts being deleted":    {old: base, updated: deleting, want: true},
		"unrelated metadata only": {old: base, updated: relabeled, want: false},
		"no change":               {old: base, updated: base.DeepCopy(), want: false},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if got := executorPodChanged(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.updated}); got != tc.want {
				t.Errorf("executorPodChanged() = %v, want %v", got, tc.want)
			}
		})
	}
}
