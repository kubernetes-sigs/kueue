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

package trainjob

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kftrainerapi "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/trainjob/runtimepatch"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjobset "sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
	testingtrainjob "sigs.k8s.io/kueue/pkg/util/testingjobs/trainjob"
)

var (
	tjobCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
	}
	workloadCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(kueue.Workload{}, "TypeMeta"),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Name", "Labels", "ResourceVersion", "OwnerReferences", "Finalizers"),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion", "OwnerReferences", "Finalizers"),
		cmpopts.IgnoreFields(kueue.WorkloadSpec{}, "Priority"),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	}
)

func TestRunWithPodsetsInfo(t *testing.T) {
	toleration1 := corev1.Toleration{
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

	// Create and refererence a fake ClusterTrainingRuntime
	testTrainJob := testingtrainjob.MakeTrainJob("trainjob", "ns").RuntimeRef(kftrainerapi.RuntimeRef{
		APIGroup: new(kftrainerapi.GroupVersion.Group),
		Name:     "test",
		Kind:     new(kftrainerapi.ClusterTrainingRuntimeKind),
	})
	testJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{
			Name: "node",
			Labels: map[string]string{
				"trainer.kubeflow.org/trainjob-ancestor-step": "trainer",
			},
		}).Obj()
	testCtr := testingtrainjob.MakeClusterTrainingRuntime("test", testJobset.Spec)

	// Build a two-replicated-job runtime to exercise name-based matching and
	// duplicate assignment validation.
	multiJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{Name: "chief"},
		testingjobset.ReplicatedJobRequirements{Name: "worker"},
	).Obj()
	multiJobset.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Tolerations = []corev1.Toleration{*toleration1.DeepCopy()}
	multiJobset.Spec.ReplicatedJobs[1].Template.Spec.Template.Spec.Tolerations = []corev1.Toleration{*toleration2.DeepCopy()}
	multiCtr := testingtrainjob.MakeClusterTrainingRuntime("test", multiJobset.Spec)
	chiefAdmissionToleration := corev1.Toleration{
		Key:      "admission.example.com/chief",
		Operator: corev1.TolerationOpEqual,
		Value:    "reserved",
		Effect:   corev1.TaintEffectNoSchedule,
	}
	workerAdmissionToleration := corev1.Toleration{
		Key:      "admission.example.com/worker",
		Operator: corev1.TolerationOpEqual,
		Value:    "spot",
		Effect:   corev1.TaintEffectNoExecute,
	}
	// withTolerations builds the complete replicated-job patch emitted by
	// RunWithPodSetsInfo when only tolerations are configured.
	withTolerations := func(name string, tolerations ...corev1.Toleration) kftrainerapi.ReplicatedJobPatch {
		return kftrainerapi.ReplicatedJobPatch{
			Name: name,
			Template: &kftrainerapi.JobTemplatePatch{
				Spec: &kftrainerapi.JobSpecPatch{
					Template: &kftrainerapi.PodTemplatePatch{
						Metadata: &metav1.ObjectMeta{Annotations: map[string]string{
							kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep,
						}},
						Spec: &kftrainerapi.PodSpecPatch{Tolerations: tolerations},
					},
				},
			},
		}
	}
	multiTrainJob := testTrainJob.Clone().RuntimePatches([]kftrainerapi.RuntimePatch{
		testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).EmptyMetadata().Obj(),
	}).Obj()
	multiWantTrainJob := testTrainJob.Clone().RuntimePatches([]kftrainerapi.RuntimePatch{
		testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
			EmptyMetadata().
			ReplicatedJobs(
				withTolerations("worker", *toleration2.DeepCopy(), workerAdmissionToleration),
				withTolerations("chief", *toleration1.DeepCopy(), chiefAdmissionToleration),
			).
			Obj(),
	}).Suspend(false).Obj()

	staleBaseToleration := corev1.Toleration{
		Key:      "user.example.com/dedicated",
		Operator: corev1.TolerationOpEqual,
		Value:    "training",
		Effect:   corev1.TaintEffectNoSchedule,
	}
	staleJobset := testJobset.DeepCopy()
	staleJobset.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Tolerations = []corev1.Toleration{staleBaseToleration}
	staleCtr := testingtrainjob.MakeClusterTrainingRuntime("test", staleJobset.Spec)
	staleKueueToleration := corev1.Toleration{
		Key:      "old.example.com/pool",
		Operator: corev1.TolerationOpEqual,
		Value:    "old",
		Effect:   corev1.TaintEffectNoSchedule,
	}
	staleTrainJob := testTrainJob.Clone().RuntimePatches([]kftrainerapi.RuntimePatch{
		testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
			EmptyMetadata().
			ReplicatedJobs(
				withTolerations("node", staleKueueToleration),
			).
			Obj(),
	}).Obj()
	staleWantTrainJob := testTrainJob.Clone().RuntimePatches([]kftrainerapi.RuntimePatch{
		testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
			EmptyMetadata().
			ReplicatedJobs(
				withTolerations("node", staleBaseToleration, *toleration2.DeepCopy()),
			).
			Obj(),
	}).Suspend(false).Obj()
	staleClearedWantTrainJob := testTrainJob.Clone().RuntimePatches([]kftrainerapi.RuntimePatch{
		testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
			EmptyMetadata().
			ReplicatedJobs(withTolerations("node")).
			Obj(),
	}).Suspend(false).Obj()

	groupJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{
			Name:           "launcher",
			PodAnnotations: map[string]string{kueue.PodSetGroupName: "group"},
		},
		testingjobset.ReplicatedJobRequirements{
			Name:           "node",
			PodAnnotations: map[string]string{kueue.PodSetGroupName: "group"},
		},
	).Obj()
	groupCtr := testingtrainjob.MakeClusterTrainingRuntime("test", groupJobset.Spec)
	groupWithOffsetJobset := groupJobset.DeepCopy()
	groupWithOffsetJobset.Spec.ReplicatedJobs[1].Template.Spec.Template.Annotations[kueue.PodIndexOffsetAnnotation] = "1"
	groupWithOffsetCtr := testingtrainjob.MakeClusterTrainingRuntime("test", groupWithOffsetJobset.Spec)
	keepJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{Name: "node"},
	).Obj()
	keepCtr := testingtrainjob.MakeClusterTrainingRuntime("test", keepJobset.Spec)
	restartingJobset := keepJobset.DeepCopy()
	restartingJobset.Spec.FailurePolicy = &jobsetapi.FailurePolicy{MaxRestarts: 1}
	restartingCtr := testingtrainjob.MakeClusterTrainingRuntime("test", restartingJobset.Spec)
	replaceJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{
			Name: "node",
			PodAnnotations: map[string]string{
				kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsReplace,
			},
		},
	).Obj()
	replaceCtr := testingtrainjob.MakeClusterTrainingRuntime("test", replaceJobset.Spec)
	errRuntimeLookup := apierrors.NewServiceUnavailable("apiserver unavailable")

	cases := map[string]struct {
		featureGates     map[featuregate.Feature]bool
		trainJob         *kftrainerapi.TrainJob
		runtime          *kftrainerapi.ClusterTrainingRuntime
		interceptorFuncs interceptor.Funcs
		podsetsInfo      []podset.PodSetInfo
		wantTrainJob     *kftrainerapi.TrainJob
		wantErr          error
	}{
		"should add to the TrainJob the config specified in the PodSet info": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name: "node",
					Annotations: map[string]string{
						"test-annotation": "test",
					},
					Labels: map[string]string{
						constants.PodSetLabel: "node",
						"test-label":          "label",
					},
					NodeSelector:    map[string]string{"disktype": "ssd"},
					Tolerations:     []corev1.Toleration{*toleration1.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: "test-scheduling-gate-1"}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation("test-annotation", "test").
								PodLabel(constants.PodSetLabel, "node").
								PodLabel("test-label", "label").
								NodeSelector("disktype", "ssd").
								Toleration(*toleration1.DeepCopy()).
								SchedulingGate("test-scheduling-gate-1").
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should respect user provided RuntimePatches when adding PodSet info config to the trainjob": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								NodeSelector("disktype", "sdd").
								Toleration(*toleration1.DeepCopy()).
								SchedulingGate("test-scheduling-gate-4").
								Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name: "node",
					Annotations: map[string]string{
						"test-annotation": "test",
					},
					Labels: map[string]string{
						constants.PodSetLabel: "node",
						"test-label":          "label",
					},
					NodeSelector:    map[string]string{"gpu": "nvidia"},
					Tolerations:     []corev1.Toleration{*toleration2.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: "test-scheduling-gate-2"}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								NodeSelector("disktype", "sdd").
								Toleration(*toleration1.DeepCopy()).
								SchedulingGate("test-scheduling-gate-4").
								Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation("test-annotation", "test").
								PodLabel(constants.PodSetLabel, "node").
								PodLabel("test-label", "label").
								NodeSelector("gpu", "nvidia").
								Toleration(*toleration1.DeepCopy()).
								Toleration(*toleration2.DeepCopy()).
								SchedulingGate("test-scheduling-gate-2").
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should match PodSet infos to replicated jobs by name": {
			trainJob: multiTrainJob.DeepCopy(),
			runtime:  multiCtr,
			podsetsInfo: []podset.PodSetInfo{
				{Name: "worker", Tolerations: []corev1.Toleration{workerAdmissionToleration}},
				{Name: "chief", Tolerations: []corev1.Toleration{chiefAdmissionToleration}},
			},
			wantTrainJob: multiWantTrainJob,
		},
		"should reject duplicate PodSet info names": {
			trainJob:     multiTrainJob.DeepCopy(),
			runtime:      multiCtr,
			podsetsInfo:  []podset.PodSetInfo{{Name: "chief"}, {Name: "chief"}},
			wantTrainJob: multiTrainJob.DeepCopy(),
			wantErr:      podset.ErrInvalidPodsetInfo,
		},
		"should preserve runtime tolerations and discard stale Kueue tolerations": {
			trainJob:     staleTrainJob.DeepCopy(),
			runtime:      staleCtr,
			podsetsInfo:  []podset.PodSetInfo{{Name: "node", Tolerations: []corev1.Toleration{*toleration2.DeepCopy()}}},
			wantTrainJob: staleWantTrainJob.DeepCopy(),
		},
		"should not duplicate runtime tolerations on repeated admission": {
			trainJob:     staleWantTrainJob.DeepCopy(),
			runtime:      staleCtr,
			podsetsInfo:  []podset.PodSetInfo{{Name: "node", Tolerations: []corev1.Toleration{*toleration2.DeepCopy()}}},
			wantTrainJob: staleWantTrainJob.DeepCopy(),
		},
		"should clear Kueue tolerations when admission has none": {
			trainJob:     staleWantTrainJob.DeepCopy(),
			runtime:      staleCtr,
			podsetsInfo:  []podset.PodSetInfo{{Name: "node"}},
			wantTrainJob: staleClearedWantTrainJob,
		},
		"should not modify the TrainJob if the wrong number of PodSet infos is provided": {
			trainJob: testTrainJob.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "node",
					NodeSelector:    map[string]string{"disktype": "ssd"},
					Tolerations:     []corev1.Toleration{*toleration1.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: "test-scheduling-gate-1"}},
				},
				{
					Name:            "non-existent-job",
					NodeSelector:    map[string]string{"gpu": "nvidia"},
					Tolerations:     []corev1.Toleration{*toleration2.DeepCopy()},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: "test-scheduling-gate-2"}},
				},
			},
			wantTrainJob: testTrainJob.DeepCopy(),
			wantErr:      podset.ErrInvalidPodsetInfo,
		},
		"should reject a PodSet info with an unknown name": {
			trainJob: testTrainJob.DeepCopy(),
			podsetsInfo: []podset.PodSetInfo{
				{Name: "non-existent-job"},
			},
			wantTrainJob: testTrainJob.DeepCopy(),
			wantErr:      podset.ErrInvalidPodsetInfo,
		},
		"should return an error if the trainjob references an unknown training runtime": {
			trainJob: testTrainJob.Clone().
				RuntimeRef(kftrainerapi.RuntimeRef{
					APIGroup: new(kftrainerapi.GroupVersion.Group),
					Name:     "missing",
					Kind:     new(kftrainerapi.ClusterTrainingRuntimeKind),
				}).
				Obj(),
			wantErr: errGetRuntime,
		},
		"should preserve the cause when the runtime lookup fails": {
			trainJob: testTrainJob.DeepCopy(),
			interceptorFuncs: interceptor.Funcs{
				Get: func(ctx context.Context, clnt client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kftrainerapi.ClusterTrainingRuntime); ok {
						return errRuntimeLookup
					}
					return clnt.Get(ctx, key, obj, opts...)
				},
			},
			wantErr: errRuntimeLookup,
		},
		"should replace existing Kueue overrides (idempotency)": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("user-provided").
								NodeSelector("disktype", "sdd").
								Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation("test-annotation", "old-value").
								PodLabel(constants.PodSetLabel, "node").
								NodeSelector("old-selector", "value").
								Obj(),
						).
						Obj(),
				}).
				Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name: "user-provided",
				},
				{
					Name: "node",
					Annotations: map[string]string{
						"test-annotation": "new-value",
					},
					Labels: map[string]string{
						constants.PodSetLabel: "node",
					},
					NodeSelector: map[string]string{"new-selector": "value"},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("user-provided").
								NodeSelector("disktype", "sdd").
								Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							kftrainerapi.ReplicatedJobPatch{
								Name: "user-provided",
								Template: &kftrainerapi.JobTemplatePatch{
									Spec: &kftrainerapi.JobSpecPatch{
										Template: &kftrainerapi.PodTemplatePatch{
											Metadata: &metav1.ObjectMeta{Annotations: map[string]string{
												kueue.PodSetFailedNodeWithSucceededPodsAnnotation: kueue.PodSetFailedNodeWithSucceededPodsKeep,
											}},
											Spec: &kftrainerapi.PodSpecPatch{},
										},
									},
								},
							},
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation("test-annotation", "new-value").
								PodLabel(constants.PodSetLabel, "node").
								NodeSelector("new-selector", "value").
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should set the Pod index offset to 0 on replicated jobs in a PodSet group": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			runtime: groupCtr,
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "launcher",
					Labels:          map[string]string{constants.PodSetLabel: "launcher"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
				{
					Name: "node",
					Annotations: map[string]string{
						"test-annotation": "test",
					},
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("launcher").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation(kueue.PodIndexOffsetAnnotation, "0").
								PodLabel(constants.PodSetLabel, "launcher").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation(kueue.PodIndexOffsetAnnotation, "0").
								PodAnnotation("test-annotation", "test").
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should set the Pod index offset to 0 when a user RuntimePatch sets the PodSet group": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetGroupName, "group").
								Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "node",
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetGroupName, "group").
								Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation(kueue.PodIndexOffsetAnnotation, "0").
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should keep the Pod index offset set on the runtime": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			runtime: groupWithOffsetCtr,
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "launcher",
					Labels:          map[string]string{constants.PodSetLabel: "launcher"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
				{
					Name:            "node",
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("launcher").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodAnnotation(kueue.PodIndexOffsetAnnotation, "0").
								PodLabel(constants.PodSetLabel, "launcher").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should set Keep for a failed node with succeeded Pods": {
			featureGates: map[featuregate.Feature]bool{features.TASKeepNodeWithSucceededPods: true},
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			runtime: keepCtr,
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "node",
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodAnnotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should not set Keep when the runtime can restart the JobSet": {
			featureGates: map[featuregate.Feature]bool{features.TASKeepNodeWithSucceededPods: true},
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			runtime: restartingCtr,
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "node",
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should keep the failed node value set on the runtime": {
			featureGates: map[featuregate.Feature]bool{features.TASKeepNodeWithSucceededPods: true},
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			runtime: replaceCtr,
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "node",
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
		"should not set Keep when TASKeepNodeWithSucceededPods is disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASKeepNodeWithSucceededPods: false},
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).Obj(),
			runtime: keepCtr,
			podsetsInfo: []podset.PodSetInfo{
				{
					Name:            "node",
					Labels:          map[string]string{constants.PodSetLabel: "node"},
					SchedulingGates: []corev1.PodSchedulingGate{{Name: kueue.TopologySchedulingGate}},
				},
			},
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("node").
								PodLabel(constants.PodSetLabel, "node").
								SchedulingGate(kueue.TopologySchedulingGate).
								Obj(),
						).
						Obj(),
				}).
				Suspend(false).
				Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme, jobsetapi.AddToScheme).WithObjects()
			indexer := utiltesting.AsIndexer(clientBuilder)
			runtime := tc.runtime
			if runtime == nil {
				runtime = testCtr
			}
			kClient := clientBuilder.WithObjects(tc.trainJob, runtime).WithInterceptorFuncs(tc.interceptorFuncs).Build()
			recorder := &utiltesting.EventRecorder{}
			_, err := NewReconciler(ctx, kClient, indexer, recorder, jobframework.WithManageJobsWithoutQueueName(true))
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			kTrainJob := (*TrainJob)(tc.trainJob)
			originalTrainJob := tc.trainJob.DeepCopy()
			err = kTrainJob.RunWithPodSetsInfo(ctx, kClient, tc.podsetsInfo)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("RunWithPodSetsInfo() unexpected error (-want,+got):\n%s", diff)
			}
			if err != nil {
				// Ensure that neither the podSpecOverrides nor the suspend fields were modified
				if diff := cmp.Diff(tc.trainJob, originalTrainJob, tjobCmpOpts); diff != "" {
					t.Errorf("the original trainJob was modified during a failed RunWithPodSetsInfo() (-want,+got):\n%s", diff)
				}
				return
			}
			if diff := cmp.Diff(tc.wantTrainJob, tc.trainJob, tjobCmpOpts); diff != "" {
				t.Errorf("RunWithPodSetsInfo() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRestorePodSetsInfo(t *testing.T) {
	testTrainJob := testingtrainjob.MakeTrainJob("trainjob", "ns")

	cases := map[string]struct {
		trainJob     *kftrainerapi.TrainJob
		wantTrainJob *kftrainerapi.TrainJob
		wantReturn   bool
	}{
		"should clear replicated job patches from the kueue RuntimePatch": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("user-provided-1").Obj(),
							testingtrainjob.MakeReplicatedJobPatch("user-provided-2").Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("kueue-provided-1").Obj(),
							testingtrainjob.MakeReplicatedJobPatch("kueue-provided-2").Obj(),
						).
						Obj(),
				}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("user-provided-1").Obj(),
							testingtrainjob.MakeReplicatedJobPatch("user-provided-2").Obj(),
						).
						Obj(),
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).
				Obj(),
			wantReturn: true,
		},
		"should report no change when the kueue RuntimePatch is already cleared": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
						EmptyMetadata().
						Obj(),
				}).
				Obj(),
			wantReturn: false,
		},
		"should report no change when there is no kueue RuntimePatch": {
			trainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("user-provided-1").Obj(),
						).
						Obj(),
				}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				RuntimePatches([]kftrainerapi.RuntimePatch{
					testingtrainjob.MakeRuntimePatch("example.com/user-manager").
						ReplicatedJobs(
							testingtrainjob.MakeReplicatedJobPatch("user-provided-1").Obj(),
						).
						Obj(),
				}).
				Obj(),
			wantReturn: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			kTrainJob := (*TrainJob)(tc.trainJob)
			ret := kTrainJob.RestorePodSetsInfo(t.Context(), []podset.PodSetInfo{})
			if ret != tc.wantReturn {
				t.Errorf("RestorePodSetsInfo() unexpected return value. got: %v. want :%v", ret, tc.wantReturn)
			}
			if diff := cmp.Diff(tc.wantTrainJob, tc.trainJob, tjobCmpOpts); diff != "" {
				t.Errorf("RestorePodSetsInfo() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestStop(t *testing.T) {
	testTrainJob := testingtrainjob.MakeTrainJob("trainjob", "ns")
	admittedKueuePatch := testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
		EmptyMetadata().
		ReplicatedJobs(testingtrainjob.MakeReplicatedJobPatch("node").NodeSelector("gpu", "a100").Obj())
	restoredKueuePatch := testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).
		EmptyMetadata()
	userPatch := testingtrainjob.MakeRuntimePatch("example.com/user-manager").
		ReplicatedJobs(testingtrainjob.MakeReplicatedJobPatch("node").Obj())

	cases := map[string]struct {
		trainJob *kftrainerapi.TrainJob
		// wantTrainJob is the expected in-memory TrainJob after Stop returns.
		wantTrainJob *kftrainerapi.TrainJob
		// wantStoppedNow is the value the job framework uses to decide whether to
		// emit a Stopped event, so it must be true only on the reconcile that
		// actually suspended the TrainJob.
		wantStoppedNow bool
		// wantPatches is the number of PATCH requests Stop is expected to issue.
		wantPatches int
		wantErr     error
	}{
		"should suspend a running trainjob and report it as stopped now": {
			trainJob: testTrainJob.Clone().
				Suspend(false).
				RuntimePatches([]kftrainerapi.RuntimePatch{admittedKueuePatch.Clone().Obj()}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{restoredKueuePatch.Clone().Obj()}).
				Obj(),
			wantStoppedNow: true,
			wantPatches:    2,
		},
		"should restore without reporting stopped now when the trainjob is already suspended": {
			trainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{admittedKueuePatch.Clone().Obj()}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{restoredKueuePatch.Clone().Obj()}).
				Obj(),
			wantStoppedNow: false,
			wantPatches:    1,
		},
		"should send no patch when the trainjob is already suspended and restored": {
			trainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{restoredKueuePatch.Clone().Obj()}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{restoredKueuePatch.Clone().Obj()}).
				Obj(),
			wantStoppedNow: false,
			wantPatches:    0,
		},
		"should report stopped now when the jobs are still active": {
			trainJob: testTrainJob.Clone().
				Suspend(false).
				JobsStatus(testingtrainjob.MakeJobStatus("node").Active(1).Obj()).
				RuntimePatches([]kftrainerapi.RuntimePatch{admittedKueuePatch.Clone().Obj()}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				Suspend(true).
				JobsStatus(testingtrainjob.MakeJobStatus("node").Active(1).Obj()).
				RuntimePatches([]kftrainerapi.RuntimePatch{admittedKueuePatch.Clone().Obj()}).
				Obj(),
			wantStoppedNow: true,
			wantPatches:    1,
			wantErr:        errJobsStillActive,
		},
		"should fail when the kueue runtime patch is missing": {
			trainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{userPatch.Clone().Obj()}).
				Obj(),
			wantTrainJob: testTrainJob.Clone().
				Suspend(true).
				RuntimePatches([]kftrainerapi.RuntimePatch{userPatch.Clone().Obj()}).
				Obj(),
			wantStoppedNow: false,
			wantPatches:    0,
			wantErr:        errKueueRuntimePatchNotFound,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			patches := 0
			kClient := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme, jobsetapi.AddToScheme).
				WithObjects(tc.trainJob).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, clnt client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						patches++
						return clnt.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			kTrainJob := (*TrainJob)(tc.trainJob)
			stoppedNow, err := kTrainJob.Stop(ctx, kClient, []podset.PodSetInfo{}, jobframework.StopReasonWorkloadEvicted, "by test")

			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Stop() unexpected error (-want,+got):\n%s", diff)
			}
			if stoppedNow != tc.wantStoppedNow {
				t.Errorf("Stop() unexpected stoppedNow. got: %v. want: %v", stoppedNow, tc.wantStoppedNow)
			}
			if patches != tc.wantPatches {
				t.Errorf("Stop() issued %d patch requests. want: %d", patches, tc.wantPatches)
			}
			if diff := cmp.Diff(tc.wantTrainJob, tc.trainJob, tjobCmpOpts); diff != "" {
				t.Errorf("Stop() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestReconciler(t *testing.T) {
	testNamespace := utiltesting.MakeNamespaceWrapper("ns").Label(corev1.LabelMetadataName, "ns").Obj()
	// Create and refererence a fake ClusterTrainingRuntime
	testTrainJob := testingtrainjob.MakeTrainJob("trainjob", "ns").RuntimeRef(kftrainerapi.RuntimeRef{
		APIGroup: new(kftrainerapi.GroupVersion.Group),
		Name:     "test",
		Kind:     new(kftrainerapi.ClusterTrainingRuntimeKind),
	})
	testJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{
			Name:        "node",
			Replicas:    1,
			Parallelism: 1,
			Completions: 1,
			Labels: map[string]string{
				"trainer.kubeflow.org/trainjob-ancestor-step": "trainer",
			},
		},
		testingjobset.ReplicatedJobRequirements{
			Name:        "foo",
			Replicas:    1,
			Parallelism: 1,
			Completions: 1,
		}).Obj()
	// Trainer applies the .spec.trainer overrides only to the container named "node".
	trainerContainer := *utiltesting.MakeContainer().Name("node").Image("runtime-image").Obj()
	testJobset.Spec.ReplicatedJobs[0].Template.Spec.Template.Spec.Containers = []corev1.Container{trainerContainer}
	testCtr := testingtrainjob.MakeClusterTrainingRuntime("test", testJobset.Spec)

	// In the MPI runtime, the trainer ancestor is the launcher, and the nodes run the same "node" container.
	mpiJobset := testingjobset.MakeJobSet("", "").ReplicatedJobs(
		testingjobset.ReplicatedJobRequirements{
			Name:        "launcher",
			Replicas:    1,
			Parallelism: 1,
			Completions: 1,
			Labels: map[string]string{
				"trainer.kubeflow.org/trainjob-ancestor-step": "trainer",
			},
		},
		testingjobset.ReplicatedJobRequirements{
			Name:        "node",
			Replicas:    1,
			Parallelism: 1,
			Completions: 1,
		}).Obj()
	for i := range mpiJobset.Spec.ReplicatedJobs {
		mpiJobset.Spec.ReplicatedJobs[i].Template.Spec.Template.Spec.Containers = []corev1.Container{trainerContainer}
	}
	mpiCtr := testingtrainjob.MakeClusterTrainingRuntime("mpi", mpiJobset.Spec)
	mpiCtr.Spec.MLPolicy = &kftrainerapi.MLPolicy{MPI: &kftrainerapi.MPIMLPolicySource{}}
	mpiTrainJob := testTrainJob.Clone().RuntimeRefName(mpiCtr.Name).TrainerImage("trainer-image", nil, nil)

	now := time.Now().Truncate(time.Second)
	// The Workload of an MPI TrainJob created by an earlier Kueue version. Trainer applied
	// .spec.trainer.image only to the launcher, and the nodes kept the runtime image.
	admittedMPIWorkloadWithRuntimeImageOnNodes := utiltestingapi.MakeWorkload(testTrainJob.Name, testTrainJob.Namespace).
		PodSets(
			*utiltestingapi.MakePodSet("launcher", 1).
				Containers(*utiltesting.MakeContainer().Name("node").Image("trainer-image").Obj()).
				PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
				SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
				SubGroupCount(new(int32(1))).
				Obj(),
			*utiltestingapi.MakePodSet("node", 1).
				Containers(trainerContainer).
				PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
				SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
				SubGroupCount(new(int32(1))).
				Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("launcher").Obj(),
			utiltestingapi.MakePodSetAssignment("node").Obj(),
		).Obj(), now).
		AdmittedAt(true, now)

	cases := map[string]struct {
		reconcilerOptions []jobframework.Option
		trainJob          *kftrainerapi.TrainJob
		childJobSet       *jobsetapi.JobSet
		workloads         []kueue.Workload
		wantTrainJob      *kftrainerapi.TrainJob
		wantWorkloads     []kueue.Workload
	}{
		"workload is created with the corresponding podsets": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			trainJob:     testTrainJob.DeepCopy(),
			wantTrainJob: testTrainJob.DeepCopy(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(testTrainJob.Name, testTrainJob.Namespace).
					PodSets(
						*utiltestingapi.MakePodSet("node", 1).
							Containers(trainerContainer).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
						*utiltestingapi.MakePodSet("foo", 1).
							Containers(testingjobset.TestPodSpec.Containers...).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
					).
					Obj(),
			},
		},
		"podset count for the trainer job is set to .Spec.Trainer.NumNodes": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			trainJob:     testTrainJob.Clone().TrainerNumNodes(2).Obj(),
			wantTrainJob: testTrainJob.Clone().TrainerNumNodes(2).Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(testTrainJob.Name, testTrainJob.Namespace).
					PodSets(
						*utiltestingapi.MakePodSet("node", 2).
							Containers(trainerContainer).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
						*utiltestingapi.MakePodSet("foo", 1).
							Containers(testingjobset.TestPodSpec.Containers...).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
					).
					Obj(),
			},
		},
		"trainer podset image is set to .Spec.Trainer.Image": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			trainJob:     testTrainJob.Clone().TrainerImage("trainer-image", nil, nil).Obj(),
			wantTrainJob: testTrainJob.Clone().TrainerImage("trainer-image", nil, nil).Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(testTrainJob.Name, testTrainJob.Namespace).
					PodSets(
						*utiltestingapi.MakePodSet("node", 1).
							Containers(*utiltesting.MakeContainer().Name("node").Image("trainer-image").Obj()).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
						*utiltestingapi.MakePodSet("foo", 1).
							Containers(testingjobset.TestPodSpec.Containers...).
							PodIndexLabel(new("batch.kubernetes.io/job-completion-index")).
							SubGroupIndexLabel(new(jobsetapi.JobIndexKey)).
							SubGroupCount(new(int32(1))).
							Obj(),
					).
					Obj(),
			},
		},
		"running MPI trainjob with a .Spec.Trainer.Image override is not suspended when its workload has the runtime image on the nodes": {
			reconcilerOptions: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.Everything()),
			},
			trainJob:      mpiTrainJob.Clone().Suspend(false).Obj(),
			workloads:     []kueue.Workload{*admittedMPIWorkloadWithRuntimeImageOnNodes.Clone().Obj()},
			wantTrainJob:  mpiTrainJob.Clone().Suspend(false).Obj(),
			wantWorkloads: []kueue.Workload{*admittedMPIWorkloadWithRuntimeImageOnNodes.Clone().Obj()},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme, jobsetapi.AddToScheme)
			kClient := clientBuilder.WithObjects(tc.trainJob, testCtr, mpiCtr, testNamespace).Build()
			indexer := utiltesting.AsIndexer(clientBuilder)
			if err := SetupIndexes(ctx, indexer); err != nil {
				t.Fatalf("Could not setup indexes: %v", err)
			}
			for i := range tc.workloads {
				wl := tc.workloads[i].DeepCopy()
				if err := ctrl.SetControllerReference(tc.trainJob, wl, kClient.Scheme()); err != nil {
					t.Fatalf("Could not setup owner reference in Workloads: %v", err)
				}
				if err := kClient.Create(ctx, wl); err != nil {
					t.Fatalf("Could not create workload: %v", err)
				}
			}
			recorder := &utiltesting.EventRecorder{}
			reconciler, err := NewReconciler(ctx, kClient, indexer, recorder, tc.reconcilerOptions...)
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			tJobKey := client.ObjectKeyFromObject(tc.trainJob)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: tJobKey,
			})
			if err != nil {
				t.Errorf("Reconcile returned error: %v", err)
			}

			var gotTrainJob kftrainerapi.TrainJob
			if err := kClient.Get(ctx, tJobKey, &gotTrainJob); err != nil {
				t.Fatalf("Could not get Job after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantTrainJob, &gotTrainJob, tjobCmpOpts); diff != "" {
				t.Errorf("TrainJob after reconcile (-want,+got):\n%s", diff)
			}
			var gotWorkloads kueue.WorkloadList
			if err := kClient.List(ctx, &gotWorkloads); err != nil {
				t.Fatalf("Could not get Workloads after reconcile: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items, workloadCmpOpts...); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNewReconcilerConcurrent(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	const workers = 4
	clients := make([]client.Client, workers)
	indexers := make([]client.FieldIndexer, workers)
	for i := range workers {
		clientBuilder := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme, jobsetapi.AddToScheme)
		indexers[i] = utiltesting.AsIndexer(clientBuilder)
		clients[i] = clientBuilder.Build()
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			recorder := &utiltesting.EventRecorder{}
			if _, err := NewReconciler(ctx, clients[i], indexers[i], recorder); err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}
		})
		wg.Go(func() {
			<-start
			_ = getAvailableRuntimes()
		})
	}
	close(start)
	wg.Wait()
}
