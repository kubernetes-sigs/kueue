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

package jobframework_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	crzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/jobset/api/jobset/v1alpha2"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	mocks "sigs.k8s.io/kueue/internal/mocks/controller/jobframework"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobs"
	"sigs.k8s.io/kueue/pkg/controller/jobs/job"
	workloadjobset "sigs.k8s.io/kueue/pkg/controller/jobs/jobset"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/equality"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingaw "sigs.k8s.io/kueue/pkg/util/testingjobs/appwrapper"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
	testingmpijob "sigs.k8s.io/kueue/pkg/util/testingjobs/mpijob"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"

	. "sigs.k8s.io/kueue/pkg/controller/jobframework"
)

func TestReconcileGenericJob(t *testing.T) {
	var (
		testJobName        = "test-job"
		testLocalQueueName = kueue.LocalQueueName("test-lq")
		testGVK            = batchv1.SchemeGroupVersion.WithKind("Job")
	)

	baseReq := types.NamespacedName{Name: testJobName, Namespace: metav1.NamespaceDefault}
	baseJob := testingjob.MakeJob(testJobName, metav1.NamespaceDefault).UID(testJobName).Queue(testLocalQueueName)
	basePodSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("main", 1).Obj(),
	}
	baseWl := utiltestingapi.MakeWorkload("job-test-job", metav1.NamespaceDefault).
		ResourceVersion("1").
		Finalizers(kueue.ResourceInUseFinalizerName).
		Label(constants.JobUIDLabel, testJobName).
		ControllerReference(testGVK, testJobName, testJobName).
		Queue(testLocalQueueName).
		PodSets(basePodSets...).
		Priority(0)
	elasticPodSets := []kueue.PodSet{*utiltestingapi.MakePodSet("main", 10).Obj()}
	// No pod set assignments, so equivalence compares against the workload spec.
	reservedIn := &kueue.Admission{ClusterQueue: "cq"}
	reservedAt := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	runningAdmittedElasticWorkload := baseWl.Clone().Name("job-test-job-1").
		Annotations(map[string]string{
			workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
			kueue.WorkloadSliceNameAnnotation:    "job-test-job-root",
		}).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("default-cq").
				PodSets(utiltestingapi.MakePodSetAssignment("main").Obj()).
				Obj(),
			reservedAt,
		).
		AdmittedAt(true, reservedAt).
		Obj()
	wantRunningAdmittedElasticWorkload := runningAdmittedElasticWorkload.DeepCopy()
	wantRunningAdmittedElasticWorkload.Status.Admission.PodSetAssignments[0].Flavors = nil
	wantRunningAdmittedElasticWorkload.Status.Admission.PodSetAssignments[0].ResourceUsage = nil
	runningPrebuiltJobWithRuntimeClass := baseJob.Clone().Suspend(false).Active(1).PrebuiltWorkloadLabel("job-test-job-1")
	runningPrebuiltJobWithRuntimeClass.Spec.Template.Spec.RuntimeClassName = new("kata")
	runningAdmittedPrebuiltWorkload := baseWl.Clone().Name("job-test-job-1").
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("default-cq").
				PodSets(utiltestingapi.MakePodSetAssignment("main").Obj()).
				Obj(),
			reservedAt,
		).
		AdmittedAt(true, reservedAt).
		Obj()
	wantRunningAdmittedPrebuiltWorkload := runningAdmittedPrebuiltWorkload.DeepCopy()
	wantRunningAdmittedPrebuiltWorkload.Status.Admission.PodSetAssignments[0].Flavors = nil
	wantRunningAdmittedPrebuiltWorkload.Status.Admission.PodSetAssignments[0].ResourceUsage = nil

	elasticJob := baseJob.Clone().
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial)

	partiallyAdmittedWorkload := baseWl.Clone().Name("job-test-job-prev").
		PodSets(elasticPodSets...).
		Annotation(kueue.WorkloadSliceNameAnnotation, "job-test-job-prev").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("main").Count(3).Obj(),
		).Obj(), reservedAt).
		AdmittedAt(true, reservedAt).
		Obj()

	concurrentAdmissionAdmission := &kueue.Admission{
		ClusterQueue:      "default-cq",
		PodSetAssignments: []kueue.PodSetAssignment{{Name: "main", Count: new(int32(1))}},
	}
	// The Concurrent Admission controller copies the admission checks of the
	// admitted Variant to the Parent.
	concurrentAdmissionParentWl := baseWl.Clone().Name("job-test-job-1").
		ParentVariant().
		ReserveQuotaAt(concurrentAdmissionAdmission, reservedAt).
		AdmittedAt(true, reservedAt).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:               "dws-provisioning",
			State:              kueue.CheckStateReady,
			LastTransitionTime: metav1.NewTime(reservedAt),
			PodSetUpdates: []kueue.PodSetUpdate{{
				Name: "main",
				Annotations: map[string]string{
					"autoscaling.x-k8s.io/consume-provisioning-request": "job-test-job-1-dws-provisioning-1",
					"autoscaling.x-k8s.io/provisioning-class-name":      "queued-provisioning.gke.io",
				},
			}},
		}).
		Obj()
	forbiddenWorkloadCreateError := apierrors.NewForbidden(
		kueue.Resource("workloads"),
		"job-test-job-ce737",
		errors.New("preferred topology is not supported"),
	)
	transientWorkloadCreateError := apierrors.NewServiceUnavailable("API server overloaded")
	invalidStartErr := apierrors.NewInvalid(testGVK.GroupKind(), testJobName, nil)
	conflictStartErr := apierrors.NewConflict(batchv1.Resource("jobs"), testJobName, errors.New("conflict"))
	internalStartErr := apierrors.NewInternalError(errors.New("internal error"))
	admittedWorkload := baseWl.Clone().Name("job-test-job-1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj(),
		).Obj(), reservedAt).
		AdmittedAt(true, reservedAt)
	wantAdmittedWorkload := admittedWorkload.Clone()
	wantAdmittedWorkload.Status.Admission.PodSetAssignments[0].Flavors = nil
	wantAdmittedWorkload.Status.Admission.PodSetAssignments[0].ResourceUsage = nil

	const (
		maxEventMessageLength  = 1024
		truncatedMessageSuffix = " ..."
	)
	oversizedForbiddenError := apierrors.NewForbidden(
		kueue.Resource("workloads"),
		"job-test-job-ce737",
		errors.New(strings.Repeat("x", maxEventMessageLength)),
	)
	oversizedMessage := fmt.Sprintf("Failed to create Workload: %v", oversizedForbiddenError)
	truncatedOversizedMessage := oversizedMessage[:maxEventMessageLength-len(truncatedMessageSuffix)] + truncatedMessageSuffix

	testCases := map[string]struct {
		featureGates      map[featuregate.Feature]bool
		reconcilerOptions []Option
		req               types.NamespacedName
		job               *batchv1.Job
		nameExtraPart     *string
		podSets           []kueue.PodSet
		objs              []client.Object
		wantWorkloads     []kueue.Workload
		wantEvents        []utiltesting.EventRecord
		wantWorkloadNames []string
		wantPodSets       []podset.PodSetInfo
		namespaceMissing  bool
		workloadCreateErr error
		composable        bool
		startErr          error
		wantErr           error
		wantErrIs         error
	}{
		"atomic invalid start error finishes the Workload": {
			reconcilerOptions: []Option{WithClock(testingclock.NewFakeClock(reservedAt))},
			req:               baseReq,
			job:               baseJob.DeepCopy(),
			podSets:           basePodSets,
			objs:              []client.Object{admittedWorkload.DeepCopy()},
			startErr:          invalidStartErr,
			wantWorkloads: []kueue.Workload{
				*wantAdmittedWorkload.Clone().ResourceVersion("2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						Reason:             FailedToStartFinishedReason,
						Message:            invalidStartErr.Error(),
						LastTransitionTime: metav1.NewTime(reservedAt),
					}).Obj(),
			},
		},
		"atomic conflict start error is retried": {
			req:           baseReq,
			job:           baseJob.DeepCopy(),
			podSets:       basePodSets,
			objs:          []client.Object{admittedWorkload.DeepCopy()},
			startErr:      conflictStartErr,
			wantErrIs:     conflictStartErr,
			wantWorkloads: []kueue.Workload{*wantAdmittedWorkload.Obj()},
		},
		"atomic internal start error is retried": {
			req:           baseReq,
			job:           baseJob.DeepCopy(),
			podSets:       basePodSets,
			objs:          []client.Object{admittedWorkload.DeepCopy()},
			startErr:      internalStartErr,
			wantErrIs:     internalStartErr,
			wantWorkloads: []kueue.Workload{*wantAdmittedWorkload.Obj()},
		},
		"composable invalid start error is retried without finishing the Workload": {
			req:           baseReq,
			job:           baseJob.DeepCopy(),
			podSets:       basePodSets,
			objs:          []client.Object{admittedWorkload.DeepCopy()},
			composable:    true,
			startErr:      invalidStartErr,
			wantErrIs:     invalidStartErr,
			wantWorkloads: []kueue.Workload{*wantAdmittedWorkload.Obj()},
		},
		"job whose workload the cache has not seen yet is not an error": {
			req:               baseReq,
			job:               baseJob.DeepCopy(),
			podSets:           basePodSets,
			workloadCreateErr: apierrors.NewAlreadyExists(kueue.Resource("workloads"), "job-test-job-ce737"),
			wantWorkloads:     []kueue.Workload{},
			wantEvents:        []utiltesting.EventRecord{},
		},
		"elastic job whose workload slice the cache has not seen yet is not an error either": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			podSets:           basePodSets,
			workloadCreateErr: apierrors.NewAlreadyExists(kueue.Resource("workloads"), "job-test-job-3991bf2dcc"),
			wantWorkloads:     []kueue.Workload{},
			wantEvents:        []utiltesting.EventRecord{},
		},
		"requeue job when its namespace is not in the cache yet": {
			req:              baseReq,
			job:              baseJob.DeepCopy(),
			namespaceMissing: true,
			wantWorkloads:    []kueue.Workload{},
			wantErr:          apierrors.NewNotFound(corev1.Resource("namespaces"), metav1.NamespaceDefault),
		},
		"report Workload creation failure on the owning Job": {
			req:               baseReq,
			job:               baseJob.DeepCopy(),
			podSets:           basePodSets,
			workloadCreateErr: transientWorkloadCreateError,
			wantErrIs:         transientWorkloadCreateError,
			wantWorkloads:     []kueue.Workload{},
			wantEvents: []utiltesting.EventRecord{{
				Key:       baseReq,
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonFailedCreateWorkload,
				Message:   fmt.Sprintf("Failed to create Workload: %v", transientWorkloadCreateError),
			}},
		},
		"report forbidden Workload creation on the owning Job": {
			req:               baseReq,
			job:               baseJob.DeepCopy(),
			podSets:           basePodSets,
			workloadCreateErr: forbiddenWorkloadCreateError,
			wantErrIs:         forbiddenWorkloadCreateError,
			wantWorkloads:     []kueue.Workload{},
			wantEvents: []utiltesting.EventRecord{{
				Key:       baseReq,
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonFailedCreateWorkload,
				Message:   fmt.Sprintf("Failed to create Workload: %v", forbiddenWorkloadCreateError),
			}},
		},
		"truncate an oversized forbidden Workload creation event message": {
			req:               baseReq,
			job:               baseJob.DeepCopy(),
			podSets:           basePodSets,
			workloadCreateErr: oversizedForbiddenError,
			wantErrIs:         oversizedForbiddenError,
			wantWorkloads:     []kueue.Workload{},
			wantEvents: []utiltesting.EventRecord{{
				Key:       baseReq,
				EventType: corev1.EventTypeWarning,
				Reason:    ReasonFailedCreateWorkload,
				Message:   truncatedOversizedMessage,
			}},
		},
		"handle job with no workload (elasticJobsViaWorkloadSlicesEnabled = false)": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			req:          baseReq,
			job:          baseJob.DeepCopy(),
			podSets:      basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-ce737").Obj(),
			},
		},
		"handle job with no workload (elasticJobsViaWorkloadSlicesEnabled = false and elastic job annotation)": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-ce737").Obj(),
			},
		},
		"handle job with no workload (elasticJobsViaWorkloadSlicesEnabled = true)": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-ce737").Obj(),
			},
		},
		"handle job with no workload (elasticJobsViaWorkloadSlicesEnabled = true and elastic job annotation)": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-3991bf2dcc").
					Annotations(map[string]string{
						workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
						kueue.WorkloadSliceNameAnnotation:    "job-test-job-3991bf2dcc",
					}).
					Obj(),
			},
		},
		"elastic provider keeps non-probe name": {
			req:           baseReq,
			job:           elasticJob.Clone().Generation(7).Obj(),
			nameExtraPart: new("provider-gen-7"),
			podSets:       elasticPodSets,
			wantWorkloadNames: []string{
				GenerateWorkloadNameWithExtra(testJobName, types.UID(testJobName), testGVK, "provider-gen-7"),
			},
		},
		"elastic provider composes probe name": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			req:           baseReq,
			job:           elasticJob.Clone().Generation(7).Obj(),
			nameExtraPart: new("provider-gen-7"),
			podSets:       elasticPodSets,
			objs:          []client.Object{partiallyAdmittedWorkload.DeepCopy()},
			wantWorkloadNames: []string{
				"job-test-job-prev",
				GenerateWorkloadNameWithExtra(testJobName, types.UID(testJobName), testGVK, "provider-gen-7-scale-up-probe-3"),
			},
		},
		"elastic non-provider composes probe name": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			req:     baseReq,
			job:     elasticJob.Clone().Generation(7).Obj(),
			podSets: elasticPodSets,
			objs:    []client.Object{partiallyAdmittedWorkload.DeepCopy()},
			wantWorkloadNames: []string{
				"job-test-job-prev",
				GenerateWorkloadNameWithExtra(testJobName, types.UID(testJobName), testGVK, "7-scale-up-probe-3"),
			},
		},
		"elastic job scale-up produces distinct workload slice name for generations colliding in 5-char prefix": {
			req: types.NamespacedName{Name: "elastic-job", Namespace: metav1.NamespaceDefault},
			job: testingjob.MakeJob("elastic-job", metav1.NamespaceDefault).
				UID("c4c33872-1713-4984-965d-744a913433ec").
				Generation(3).
				Queue(testLocalQueueName).
				Suspend(false).
				Parallelism(2).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			podSets: []kueue.PodSet{*utiltestingapi.MakePodSet("main", 2).Obj()},
			objs: []client.Object{
				utiltestingapi.MakeWorkload(
					"job-elastic-job-9cef2c350f",
					metav1.NamespaceDefault,
				).
					Finalizers(kueue.ResourceInUseFinalizerName).
					Label(constants.JobUIDLabel, "c4c33872-1713-4984-965d-744a913433ec").
					ControllerReference(testGVK, "elastic-job", "c4c33872-1713-4984-965d-744a913433ec").
					Annotations(map[string]string{
						workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
						kueue.WorkloadSliceNameAnnotation:    "job-elastic-job-9cef2c350f",
					}).
					Queue(testLocalQueueName).
					PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("default-cq").
							PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Obj()).
							Obj(),
						reservedAt,
					).
					AdmittedAt(true, reservedAt).
					Obj(),
			},
			wantWorkloadNames: []string{
				"job-elastic-job-9cef2c350f",
				"job-elastic-job-9cef23aecd",
			},
		},
		"propagate partial preemption annotations to workload": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-ce737").
					Annotations(map[string]string{
						kueueconstants.PartialPreemptionAnnotation: "true",
					}).
					Obj(),
			},
		},
		"update workload to match job (one existing workload)": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("old", 2).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").Obj(),
			},
		},
		"update workload to match job preserves active=true": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("old", 2).Obj()).
					Active(true).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").Active(true).Obj(),
			},
		},
		"update workload to match job preserves active=false": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("old", 2).Obj()).
					Active(false).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").Active(false).Obj(),
			},
		},
		"update workload to match job with changed parallelism preserves active=false": {
			req: baseReq,
			job: baseJob.Clone().
				Parallelism(5).
				Obj(),
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("main", 5).Obj(),
			},
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
					Active(false).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet("main", 5).Obj()).
					Active(false).
					Obj(),
			},
		},
		"job with AdmissionGatedBy annotation should create workload with annotation": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-ce737").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
		},
		"job with AdmissionGatedBy annotation removed should update workload": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").Obj(),
			},
		},
		"job with multiple AdmissionGatedBy gates should create workload with annotation": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-ce737").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
					Obj(),
			},
		},
		"job with AdmissionGatedBy annotation when feature gate disabled should not propagate annotation": {
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-ce737").
					Obj(),
			},
		},
		"job with AdmissionGatedBy annotation unchanged should not emit event": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantEvents: nil,
		},
		"job with AdmissionGatedBy annotation changed should emit event": {
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testJobName, Namespace: metav1.NamespaceDefault},
					EventType: corev1.EventTypeNormal,
					Reason:    ReasonUpdatedWorkload,
					Message:   `Updated workload AdmissionGatedBy to "example.com/controller1,example.com/controller2"`,
				},
			},
		},
		"job with AdmissionGatedBy annotation changed when feature disabled should not emit event": {
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantEvents: nil,
		},
		"job with WaitForPodsReadyAnnotation annotation when feature gate disabled should not propagate annotation": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: false},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-ce737").
					Obj(),
			},
		},
		// The webhook does not validate the annotation while the feature gate is disabled,
		// so a job created then can carry an annotation that the webhook rejects later.
		"job with invalid WaitForPodsReadyAnnotation annotation creates workload with cluster-level configuration": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{}`).
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-ce737").
					Obj(),
			},
		},
		"elastic job with WaitForPodsReadyAnnotation annotation when feature gate disabled should not propagate annotation": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: false,
			},
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":200}`).
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-3991bf2dcc").
					Annotations(map[string]string{
						workloadslicing.EnabledAnnotationKey: workloadslicing.EnabledAnnotationValue,
						kueue.WorkloadSliceNameAnnotation:    "job-test-job-3991bf2dcc",
					}).
					Obj(),
			},
		},
		"should not propagate WaitForPodsReadyAnnotation annotation to an existing workload nor emit an event when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: false},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":200}`).
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").Obj(),
			},
		},
		"elastic job should not propagate WaitForPodsReadyAnnotation annotation to an existing workload nor emit an event when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: false,
			},
			req: baseReq,
			job: baseJob.Clone().
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":200}`).
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").Obj(),
			},
		},
		"running admitted elastic job does not refresh PodSets or emit another admission event": {
			req: baseReq,
			job: baseJob.Clone().
				Suspend(false).
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				runningAdmittedElasticWorkload.DeepCopy(),
			},
			wantWorkloads: []kueue.Workload{
				*wantRunningAdmittedElasticWorkload,
			},
			wantEvents: nil,
		},
		"running prebuilt job keeps its workload after a runtime class comparison upgrade": {
			req:     baseReq,
			job:     runningPrebuiltJobWithRuntimeClass.Obj(),
			podSets: []kueue.PodSet{*utiltestingapi.MakePodSet("main", 1).RuntimeClass("kata").Obj()},
			objs: []client.Object{
				runningAdmittedPrebuiltWorkload.DeepCopy(),
			},
			wantWorkloads: []kueue.Workload{
				*wantRunningAdmittedPrebuiltWorkload,
			},
		},
		"MultiKueue worker pod label is propagated to PodTemplate if workload has Multikueue origin label": {
			req: baseReq,
			job: baseJob.Clone().Label(kueue.MultiKueueOriginLabel, "origin").
				PrebuiltWorkloadLabel("job-test-job-1").
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					Label(kueue.MultiKueueOriginLabel, "origin").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						kueue.PodSetAssignment{
							Name: "main",
						},
					).Obj(), time.Now().Truncate(time.Hour)).
					AdmittedAt(true, time.Now().Truncate(time.Hour)).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							utiltestingapi.MakePodSetAssignment("main").
								Obj(),
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					Label(kueue.MultiKueueOriginLabel, "origin").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						kueue.PodSetAssignment{
							Name: "main",
						},
					).Obj(), time.Now().Truncate(time.Hour)).
					AdmittedAt(true, time.Now().Truncate(time.Hour)).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:          "main",
								Flavors:       nil,
								ResourceUsage: nil,
								Count:         new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						kueue.WorkloadAnnotation: "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel:       "default-cq",
						kueueconstants.LocalQueueLabel:         "test-lq",
						kueue.MultiKueueWorkerWorkloadPodLabel: kueue.MultiKueueWorkerWorkloadPodValue,
						kueueconstants.PodSetLabel:             "main",
					},
					Affinity:        nil,
					NodeSelector:    map[string]string{},
					Tolerations:     nil,
					SchedulingGates: nil,
				},
			},
		},
		"handle job with annotations to copy": {
			reconcilerOptions: []Option{
				WithLabelKeysToCopy(sets.New("toCopyKey")),
				WithAnnotationsToCopy(sets.New("toCopyAnnotation")),
			},
			req: baseReq,
			job: baseJob.Clone().
				Label("toCopyKey", "toCopyValue").
				Label("dontCopyKey", "dontCopyValue").
				SetAnnotation("toCopyAnnotation", "toCopyAnnValue").
				SetAnnotation("dontCopyAnnotation", "dontCopyAnnValue").
				Obj(),
			podSets: basePodSets,
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-ce737").
					Label("toCopyKey", "toCopyValue").
					Annotations(map[string]string{"toCopyAnnotation": "toCopyAnnValue"}).
					Obj(),
			},
		},
		"waitForPodsReady with scheduling tracking adds the workload annotation": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
				features.TopologyAwareScheduling:            false,
				features.SchedulerLibraryIntegration:        false,
			},
			reconcilerOptions: []Option{WithWaitForPodsReady(&configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}})},
			req:               baseReq,
			job:               baseJob.Clone().Obj(),
			podSets:           basePodSets,
			objs: []client.Object{
				baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage, LastTransitionTime: metav1.NewTime(reservedAt)}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage, LastTransitionTime: metav1.NewTime(reservedAt)}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						kueue.WorkloadAnnotation: "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel: "default-cq",
						kueueconstants.LocalQueueLabel:   "test-lq",
						kueueconstants.PodSetLabel:       "main",
					},
					NodeSelector: map[string]string{},
				},
			},
		},
		"waitForPodsReady without scheduling tracking adds the workload annotation": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
				features.TopologyAwareScheduling:            false,
				features.SchedulerLibraryIntegration:        false,
			},
			req:     baseReq,
			job:     baseJob.Clone().Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						kueue.WorkloadAnnotation: "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel: "default-cq",
						kueueconstants.LocalQueueLabel:   "test-lq",
						kueueconstants.PodSetLabel:       "main",
					},
					NodeSelector: map[string]string{},
				},
			},
		},
		"workload annotation is added when all related feature gates are disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
				features.TopologyAwareScheduling:            false,
				features.SchedulerLibraryIntegration:        false,
			},
			reconcilerOptions: []Option{WithWaitForPodsReady(&configapi.WaitForPodsReady{})},
			req:               baseReq,
			job:               baseJob.Clone().Obj(),
			podSets:           basePodSets,
			objs: []client.Object{
				baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage, LastTransitionTime: metav1.NewTime(reservedAt)}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, Message: workload.PodsNotReadyMessage, LastTransitionTime: metav1.NewTime(reservedAt)}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						kueue.WorkloadAnnotation: "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel: "default-cq",
						kueueconstants.LocalQueueLabel:   "test-lq",
						kueueconstants.PodSetLabel:       "main",
					},
					NodeSelector: map[string]string{},
				},
			},
		},
		"TopologyAwareScheduling adds the workload annotation": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
				features.SchedulerLibraryIntegration:        false,
			},
			req:     baseReq,
			job:     baseJob.Clone().Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().
					Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						kueue.WorkloadAnnotation: "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel: "default-cq",
						kueueconstants.LocalQueueLabel:   "test-lq",
						kueueconstants.PodSetLabel:       "main",
					},
					NodeSelector: map[string]string{},
				},
			},
		},
		"SchedulerLibraryIntegration adds the workload annotation": {
			featureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
				features.SchedulerLibraryIntegration:        true,
			},
			req:     baseReq,
			job:     baseJob.Clone().Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}, metav1.Condition{
						Type:   kueue.WorkloadAdmitted,
						Status: metav1.ConditionTrue,
					}).
					Admission(&kueue.Admission{
						ClusterQueue: "default-cq",
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								Name:  "main",
								Count: new(int32(1)),
							},
						},
					}).
					Obj(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						kueue.WorkloadAnnotation: "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel: "default-cq",
						kueueconstants.LocalQueueLabel:   "test-lq",
						kueueconstants.PodSetLabel:       "main",
					},
					NodeSelector: map[string]string{},
				},
			},
		},
		// Group and kind are frozen while quota is reserved.
		"quota-reserved workload is not moved onto a pod priority class": {
			req: baseReq,
			job: baseJob.DeepCopy(),
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("main", 1).PriorityClass("podpc").Obj(),
			},
			objs: []client.Object{
				&schedulingv1.PriorityClass{Name: "podpc", Value: 50},
				baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("main", 1).PriorityClass("podpc").Obj()).
					WorkloadPriorityClassRef("high").Priority(100).
					ReserveQuotaAt(reservedIn, reservedAt).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("main", 1).PriorityClass("podpc").Obj()).
					WorkloadPriorityClassRef("high").Priority(100).
					ReserveQuotaAt(reservedIn, reservedAt).
					Obj(),
			},
		},
		// A nil resolved ref is a removal, frozen while quota is reserved.
		"quota-reserved workload keeps its priority class when the owner's stops resolving": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					WorkloadPriorityClassRef("high").Priority(100).
					ReserveQuotaAt(reservedIn, reservedAt).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					WorkloadPriorityClassRef("high").Priority(100).
					ReserveQuotaAt(reservedIn, reservedAt).
					Obj(),
			},
		},
		// A Workload that merely references the job (non-controller owner
		// reference) is not matched and is not updated in place: it is left
		// to its owner and to the garbage collector, while a new owned
		// Workload is created.
		"non-controller owner reference matching the job name is ignored and a new workload is created": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			objs: []client.Object{
				utiltestingapi.MakeWorkload("job-test-job-1", metav1.NamespaceDefault).
					ResourceVersion("1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					OwnerReference(testGVK, testJobName, testJobName).
					Queue(testLocalQueueName).
					PodSets(*utiltestingapi.MakePodSet("old", 2).Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("job-test-job-1", metav1.NamespaceDefault).
					ResourceVersion("1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					OwnerReference(testGVK, testJobName, testJobName).
					Queue(testLocalQueueName).
					PodSets(*utiltestingapi.MakePodSet("old", 2).Obj()).
					Priority(0).
					Obj(),
				*baseWl.Clone().Name("job-test-job-ce737").Obj(),
			},
		},
		"workload with no owner references at all is not matched and a new workload is created": {
			req:     baseReq,
			job:     baseJob.DeepCopy(),
			podSets: basePodSets,
			objs: []client.Object{
				utiltestingapi.MakeWorkload("orphan-wl", metav1.NamespaceDefault).
					ResourceVersion("1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(testLocalQueueName).
					PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-ce737").Obj(),
				*utiltestingapi.MakeWorkload("orphan-wl", metav1.NamespaceDefault).
					ResourceVersion("1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					Queue(testLocalQueueName).
					PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
					Priority(0).
					Obj(),
			},
		},
		"start job with the pod set updates of the Concurrent Admission Parent admission checks": {
			featureGates: map[featuregate.Feature]bool{
				features.ConcurrentAdmission:         true,
				features.TopologyAwareScheduling:     false,
				features.SchedulerLibraryIntegration: false,
			},
			req:     baseReq,
			job:     baseJob.Clone().Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				concurrentAdmissionParentWl.DeepCopy(),
			},
			wantWorkloads: []kueue.Workload{
				*concurrentAdmissionParentWl.DeepCopy(),
			},
			wantPodSets: []podset.PodSetInfo{
				{
					Name:  "main",
					Count: 1,
					Annotations: map[string]string{
						"autoscaling.x-k8s.io/consume-provisioning-request": "job-test-job-1-dws-provisioning-1",
						"autoscaling.x-k8s.io/provisioning-class-name":      "queued-provisioning.gke.io",
						kueue.WorkloadAnnotation:                            "job-test-job-1",
					},
					Labels: map[string]string{
						kueueconstants.ClusterQueueLabel: "default-cq",
						kueueconstants.LocalQueueLabel:   "test-lq",
						kueueconstants.PodSetLabel:       "main",
					},
					NodeSelector: map[string]string{},
				},
			},
		},
		// Same group and kind, so the rename is legal while reserved.
		"quota-reserved workload follows the owner to another workload priority class": {
			req:     baseReq,
			job:     baseJob.Clone().WorkloadPriorityClass("low").Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				utiltestingapi.MakeWorkloadPriorityClass("low").PriorityValue(10).Obj(),
				baseWl.Clone().Name("job-test-job-1").
					WorkloadPriorityClassRef("high").Priority(100).
					ReserveQuotaAt(reservedIn, reservedAt).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").
					WorkloadPriorityClassRef("low").Priority(10).
					ReserveQuotaAt(reservedIn, reservedAt).
					Obj(),
			},
		},
		"partial preemption annotation changed should update workload": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			req:          baseReq,
			job: baseJob.Clone().
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj(),
			podSets: basePodSets,
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").ResourceVersion("2").
					Annotation(kueueconstants.PartialPreemptionAnnotation, "true").
					Obj(),
			},
		},
		"update workload to match job propagates partial preemption annotation": {
			featureGates: map[featuregate.Feature]bool{features.PartialPreemption: true},
			req:          baseReq,
			job: baseJob.Clone().
				Parallelism(5).
				SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").
				Obj(),
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("main", 5).Obj(),
			},
			objs: []client.Object{
				baseWl.Clone().Name("job-test-job-1").
					PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*baseWl.Clone().Name("job-test-job-1").
					ResourceVersion("2").
					PodSets(*utiltestingapi.MakePodSet("main", 5).Obj()).
					Annotation(kueueconstants.PartialPreemptionAnnotation, "true").
					Obj(),
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, _ := utiltesting.ContextWithLog(t)
			mockctrl := gomock.NewController(t)

			mgj := mocks.NewMockGenericJob(mockctrl)
			mgj.EXPECT().Object().Return(tc.job).AnyTimes()
			mgj.EXPECT().GVK().Return(testGVK).AnyTimes()
			mgj.EXPECT().IsSuspended().Return(ptr.Deref(tc.job.Spec.Suspend, false)).AnyTimes()
			mgj.EXPECT().IsActive().Return(tc.job.Status.Active != 0).AnyTimes()
			switch {
			case tc.startErr != nil && !tc.composable:
				mgj.EXPECT().RunWithPodSetsInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.startErr).Times(1)
			case tc.wantPodSets != nil:
				mgj.EXPECT().RunWithPodSetsInfo(gomock.Any(), gomock.Any(), tc.wantPodSets).Return(tc.startErr).Times(1)
			default:
				mgj.EXPECT().RunWithPodSetsInfo(gomock.Any(), gomock.Any(), tc.wantPodSets).Return(tc.startErr).AnyTimes()
			}
			mgj.EXPECT().PodsReady(gomock.Any(), gomock.Any(), gomock.Any()).Return(false).AnyTimes()
			mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
			mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return(tc.podSets, nil).AnyTimes()

			var genericJob GenericJob = mgj
			if tc.nameExtraPart != nil {
				provider := mocks.NewMockElasticWorkloadNameProvider(mockctrl)
				provider.EXPECT().GetWorkloadNameExtraPart().Return(*tc.nameExtraPart).AnyTimes()
				genericJob = &struct {
					*mocks.MockGenericJob
					*mocks.MockElasticWorkloadNameProvider
				}{mgj, provider}
			}
			if tc.composable {
				mockComposableJob := mocks.NewMockComposableJob(mockctrl)
				mockComposableJob.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any()).Return(NewLoadResult(false, true), nil).Times(1)
				mockComposableJob.EXPECT().FindMatchingWorkloads(gomock.Any(), gomock.Any(), gomock.Any()).Return(admittedWorkload.Obj(), nil, nil).Times(1)
				mockComposableJob.EXPECT().Run(gomock.Any(), gomock.Any(), admittedWorkload.Obj(), gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.startErr).Times(1)
				genericJob = &struct {
					GenericJob
					*mocks.MockComposableJob
				}{GenericJob: genericJob, MockComposableJob: mockComposableJob}
			}
			clBuilder := utiltesting.NewClientBuilder(batchv1.AddToScheme, kueue.AddToScheme).
				WithStatusSubresource(&kueue.Workload{})
			if !tc.namespaceMissing {
				clBuilder = clBuilder.WithObjects(utiltesting.MakeNamespace(tc.req.Namespace))
			}
			if tc.workloadCreateErr != nil {
				clBuilder = clBuilder.WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*kueue.Workload); ok {
							return tc.workloadCreateErr
						}
						return c.Create(ctx, obj, opts...)
					},
				})
			}
			cl := clBuilder.
				WithObjects(tc.objs...).
				WithObjects(tc.job).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(testGVK), indexer.WorkloadOwnerIndexFunc(testGVK)).
				Build()

			recorder := &utiltesting.EventRecorder{}
			rec := NewReconciler(cl, recorder, tc.reconcilerOptions...)
			res, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: tc.req}, genericJob)
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("Unexpected error from ReconcileGenericJob: want error matching %v, got %v", tc.wantErrIs, err)
			} else if tc.wantErrIs == nil {
				if tc.wantErr == nil {
					if err != nil {
						t.Fatalf("Unexpected error from ReconcileGenericJob: %v", err)
					}
					// ReconcileGenericJob wraps the error it returns to attach the gvk to it.
				} else if diff := cmp.Diff(tc.wantErr, errors.Unwrap(err)); diff != "" {
					t.Fatalf("Unexpected error from ReconcileGenericJob (-want +got):\n%s", diff)
				}
			}
			if res != (ctrl.Result{}) {
				t.Errorf("Unexpected requeue %+v", res)
			}

			wls := kueue.WorkloadList{}
			err = cl.List(ctx, &wls)
			if err != nil {
				t.Fatalf("Failed to List workloads: %v", err)
			}

			if tc.wantWorkloadNames != nil {
				gotNames := make([]string, len(wls.Items))
				for i := range wls.Items {
					gotNames[i] = wls.Items[i].Name
				}
				if diff := cmp.Diff(tc.wantWorkloadNames, gotNames, cmpopts.SortSlices(strings.Compare)); diff != "" {
					t.Errorf("Workload names mismatch (-want +got):\n%s", diff)
				}
			} else if diff := cmp.Diff(tc.wantWorkloads, wls.Items, cmpopts.IgnoreFields(corev1.ResourceRequirements{}, "Requests")); diff != "" {
				t.Errorf("Workloads mismatch (-want +got):\n%s", diff)
			}

			// Only check events if wantEvents is explicitly set in the test case
			if tc.wantEvents != nil {
				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected events (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// TestReconcileChildJobWithUnadoptedAncestorSlice covers a child job whose
// elastic ancestor, as on a MultiKueue worker, points at a prebuilt slice and
// owns no unfinished Workload, because it has not adopted the latest slice yet.
func TestReconcileChildJobWithUnadoptedAncestorSlice(t *testing.T) {
	jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")
	now := time.Now().Truncate(time.Second)
	sliceWrapper := func(name string) *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload(name, metav1.NamespaceDefault).
			Annotation(kueue.WorkloadSliceNameAnnotation, "slice-a").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj())
	}
	replacedSlice := sliceWrapper("slice-a").
		Condition(metav1.Condition{
			Type:   kueue.WorkloadFinished,
			Status: metav1.ConditionTrue,
			Reason: kueue.WorkloadSliceReplaced,
		}).
		Obj()
	admittedReplacement := sliceWrapper("slice-b").
		Annotation(workloadslicing.WorkloadSliceReplacementFor, metav1.NamespaceDefault+"/slice-a").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(1).Obj()).Obj(), now).
		AdmittedAt(true, now).
		Obj()
	pendingReplacement := sliceWrapper("slice-b").
		Annotation(workloadslicing.WorkloadSliceReplacementFor, metav1.NamespaceDefault+"/slice-a").
		Obj()
	suspendedEvent := []utiltesting.EventRecord{{
		Key:       types.NamespacedName{Name: "child", Namespace: metav1.NamespaceDefault},
		EventType: corev1.EventTypeNormal,
		Reason:    ReasonSuspended,
		Message:   "Kueue managed child job suspended",
	}}

	cases := map[string]struct {
		elasticJobsDisabled bool
		ancestorNotElastic  bool
		prebuiltWorkload    string
		workloads           []client.Object
		wantSuspended       bool
		wantEvents          []utiltesting.EventRecord
	}{
		"the prebuilt slice was replaced by an admitted slice that the ancestor has not adopted": {
			prebuiltWorkload: "slice-a",
			workloads:        []client.Object{replacedSlice, admittedReplacement},
		},
		"the ancestor was repointed to an admitted slice that it has not adopted": {
			prebuiltWorkload: "slice-b",
			workloads:        []client.Object{replacedSlice, admittedReplacement},
		},
		"the prebuilt slice was replaced by a slice that is not admitted": {
			prebuiltWorkload: "slice-a",
			workloads:        []client.Object{replacedSlice, pendingReplacement},
			wantSuspended:    true,
			wantEvents:       suspendedEvent,
		},
		"the prebuilt slice is not found": {
			prebuiltWorkload: "slice-a",
			wantSuspended:    true,
			wantEvents:       suspendedEvent,
		},
		"ElasticJobsViaWorkloadSlices is disabled": {
			elasticJobsDisabled: true,
			prebuiltWorkload:    "slice-a",
			workloads:           []client.Object{replacedSlice, admittedReplacement},
			wantSuspended:       true,
			wantEvents:          suspendedEvent,
		},
		"the ancestor is not elastic and has an admitted prebuilt workload that it has not adopted": {
			ancestorNotElastic: true,
			prebuiltWorkload:   "prebuilt",
			workloads: []client.Object{
				utiltestingapi.MakeWorkload("prebuilt", metav1.NamespaceDefault).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(1).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantSuspended: true,
			wantEvents:    suspendedEvent,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SkipChildJobSuspension, false)
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, !tc.elasticJobsDisabled)

			parentJobWrapper := testingjob.MakeJob("parent", metav1.NamespaceDefault).UID("parent").Queue("test-lq").
				PrebuiltWorkloadLabel(tc.prebuiltWorkload)
			if !tc.ancestorNotElastic {
				parentJobWrapper.SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)
			}
			parentJob := parentJobWrapper.Obj()
			childJob := testingjob.MakeJob("child", metav1.NamespaceDefault).UID("child").
				OwnerReference("parent", jobGVK).
				Suspend(false).
				Obj()

			integrationManager := jobs.NewIntegrationManager()
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, job.FrameworkName))

			objs := append([]client.Object{utiltesting.MakeNamespace(metav1.NamespaceDefault), parentJob, childJob}, tc.workloads...)
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(jobGVK), indexer.WorkloadOwnerIndexFunc(jobGVK)).
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				Build()

			ctx, _ := utiltesting.ContextWithLog(t)
			recorder := &utiltesting.EventRecorder{}
			rec := NewReconciler(cl, recorder, WithIntegrationManager(integrationManager))
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(childJob)}
			if _, err := rec.ReconcileGenericJob(ctx, req, (*job.Job)(childJob.DeepCopy())); err != nil {
				t.Fatalf("Unexpected error from ReconcileGenericJob: %v", err)
			}

			gotChildJob := &batchv1.Job{}
			if err := cl.Get(ctx, req.NamespacedName, gotChildJob); err != nil {
				t.Fatalf("Failed to get the child job: %v", err)
			}
			if gotSuspended := ptr.Deref(gotChildJob.Spec.Suspend, false); gotSuspended != tc.wantSuspended {
				t.Errorf("Unexpected suspend of the child job: got %t, want %t", gotSuspended, tc.wantSuspended)
			}
			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected events (-want +got):\n%s", diff)
			}
		})
	}
}

func TestReconcileGenericJobAncestorWorkloadLookupError(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SkipChildJobSuspension, false)

	errList := errors.New("listing workloads failed")
	parentJob := testingjob.MakeJob("parent", metav1.NamespaceDefault).UID("parent").Queue("test-lq").Obj()
	childJob := testingjob.MakeJob("child", metav1.NamespaceDefault).UID("child").
		OwnerReference("parent", batchv1.SchemeGroupVersion.WithKind("Job")).
		Suspend(false).
		Obj()

	integrationManager := jobs.NewIntegrationManager()
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, job.FrameworkName))

	cl := utiltesting.NewClientBuilder().
		WithObjects(utiltesting.MakeNamespace(metav1.NamespaceDefault), parentJob, childJob).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*kueue.WorkloadList); ok {
					return errList
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()

	// Log like the Kueue manager does, where CustomLogProcessor adds the values
	// carried by a returned error to the serialized JSON record that logs it.
	var logBuf bytes.Buffer
	log := crzap.New(
		crzap.WriteTo(&logBuf),
		crzap.UseDevMode(false),
		crzap.Level(zapcore.ErrorLevel),
		crzap.RawZapOpts(zap.WrapCore(utillogging.NewCustomLogProcessor)),
	)
	ctx := ctrl.LoggerInto(t.Context(), log)

	rec := NewReconciler(cl, &utiltesting.EventRecorder{}, WithIntegrationManager(integrationManager))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(childJob)}
	_, err := rec.ReconcileGenericJob(ctx, req, (*job.Job)(childJob.DeepCopy()))
	if diff := cmp.Diff(errList, err, cmpopts.EquateErrors()); diff != "" {
		t.Fatalf("Unexpected error from ReconcileGenericJob (-want +got):\n%s", diff)
	}
	// controller-runtime logs the error that Reconcile returns.
	log.Error(err, "Reconciler error")

	trimmed := strings.TrimSpace(logBuf.String())
	if trimmed == "" {
		t.Fatal("Got 0 error log records, want 1")
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) != 1 {
		t.Fatalf("Got %d error log records, want 1:\n%s", len(lines), logBuf.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("Failed to parse JSON log record %q: %v", lines[0], err)
	}
	delete(record, "ts")
	delete(record, "stacktrace")

	wantRecord := map[string]any{
		"level": "error",
		"msg":   "Reconciler error",
		"error": fmt.Sprintf("getting unfinished Workload for ancestor job %s/%s: %v", parentJob.Namespace, parentJob.Name, errList),
		"ancestorJob": map[string]any{
			"name":      parentJob.Name,
			"namespace": parentJob.Namespace,
		},
		"gvk": batchv1.SchemeGroupVersion.WithKind("Job").String(),
	}
	if diff := cmp.Diff(wantRecord, record); diff != "" {
		t.Errorf("Unexpected error log record (-want +got):\n%s", diff)
	}
}

func TestReconcileGenericJobWithCustomWorkloadActivation(t *testing.T) {
	const (
		testJobName = "test-job"
		testNS      = metav1.NamespaceDefault
	)

	var (
		testLocalQueueName = kueue.LocalQueueName("test-lq")
		testGVK            = batchv1.SchemeGroupVersion.WithKind("Job")
		req                = types.NamespacedName{Name: testJobName, Namespace: testNS}
	)

	baseJob := testingjob.MakeJob(testJobName, testNS).UID(testJobName).Queue(testLocalQueueName)
	basePodSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("main", 1).Obj(),
	}
	baseWl := utiltestingapi.MakeWorkload("job-test-job", testNS).
		ResourceVersion("1").
		Finalizers(kueue.ResourceInUseFinalizerName).
		Label(constants.JobUIDLabel, testJobName).
		ControllerReference(testGVK, testJobName, testJobName).
		Queue(testLocalQueueName).
		PodSets(basePodSets...).
		Priority(0)

	testCases := map[string]struct {
		initialActive  *bool
		jobActive      bool
		expectedActive bool
	}{
		"marks workload inactive when job requests": {
			initialActive:  nil,
			jobActive:      false,
			expectedActive: false,
		},
		"marks workload active when job requests": {
			initialActive:  new(false),
			jobActive:      true,
			expectedActive: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			mockctrl := gomock.NewController(t)

			job := baseJob.DeepCopy()
			wl := baseWl.Clone().Name("job-test-job-1").Obj()
			if tc.initialActive == nil {
				wl.Spec.Active = nil
			} else {
				wl.Spec.Active = new(*tc.initialActive)
			}

			cl := utiltesting.NewClientBuilder(batchv1.AddToScheme, kueue.AddToScheme).
				WithObjects(utiltesting.MakeNamespace(testNS)).
				WithObjects(job, wl).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(testGVK), indexer.WorkloadOwnerIndexFunc(testGVK)).
				Build()

			recorder := &utiltesting.EventRecorder{}
			reconciler := NewReconciler(cl, recorder)

			mgj := &struct {
				*mocks.MockGenericJob
				*mocks.MockJobWithCustomWorkloadActivation
			}{
				MockGenericJob:                      mocks.NewMockGenericJob(mockctrl),
				MockJobWithCustomWorkloadActivation: mocks.NewMockJobWithCustomWorkloadActivation(mockctrl),
			}
			mgj.MockGenericJob.EXPECT().Object().Return(job).AnyTimes()
			mgj.MockGenericJob.EXPECT().GVK().Return(testGVK).AnyTimes()
			mgj.MockGenericJob.EXPECT().IsSuspended().Return(ptr.Deref(job.Spec.Suspend, false)).AnyTimes()
			mgj.MockGenericJob.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
			mgj.MockGenericJob.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return(basePodSets, nil).AnyTimes()
			mgj.MockJobWithCustomWorkloadActivation.EXPECT().IsWorkloadActive().Return(tc.jobActive).MaxTimes(1)

			if _, err := reconciler.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: req}, mgj); err != nil {
				t.Fatalf("Failed to Reconcile GenericJob: %v", err)
			}

			updated := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKey{Name: wl.Name, Namespace: wl.Namespace}, updated); err != nil {
				t.Fatalf("Failed to get workload: %v", err)
			}

			if updated.Spec.Active == nil {
				t.Fatalf("Workload.Spec.Active is nil, want %t", tc.expectedActive)
			}
			if *updated.Spec.Active != tc.expectedActive {
				t.Fatalf("Workload.Spec.Active = %t, want %t", *updated.Spec.Active, tc.expectedActive)
			}
		})
	}
}

func TestFindMatchingWorkloads(t *testing.T) {
	const (
		testJobName = "test-job"
		testNS      = metav1.NamespaceDefault
		testJobUID  = "test-job-uid"
	)
	testGVK := batchv1.SchemeGroupVersion.WithKind("Job")
	basePodSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("main", 1).Obj(),
	}
	baseJob := testingjob.MakeJob(testJobName, testNS).UID(testJobUID).Obj()

	baseWl := utiltestingapi.MakeWorkload("base", testNS).PodSets(basePodSets...)

	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		workloads    []*kueue.Workload
		wantMatch    string
		wantToDelete []string
	}{
		"workload with only a non-controller owner reference is ignored": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("foreign-plain").
					OwnerReference(testGVK, testJobName, testJobUID).
					Obj(),
			},
		},
		"workload controlled by another object is ignored": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("foreign-controlled").
					OwnerReference(testGVK, testJobName, testJobUID).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("ConfigMap"), "some-config", "some-config-uid").
					Obj(),
			},
		},
		"workload controlled by a same-named object of a different kind is ignored": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("foreign-same-name").
					OwnerReference(testGVK, testJobName, testJobUID).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("ConfigMap"), testJobName, "some-config-uid").
					Obj(),
			},
		},
		"foreign workload with different pod sets is neither matched nor deleted": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("foreign-diff-pods", testNS).
					PodSets(*utiltestingapi.MakePodSet("main", 2).Obj()).
					OwnerReference(testGVK, testJobName, testJobUID).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("ConfigMap"), "some-config", "some-config-uid").
					Obj(),
			},
		},
		"owned workload with different pod sets is collected for deletion": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("owned-diff-pods", testNS).
					PodSets(*utiltestingapi.MakePodSet("main", 2).Obj()).
					ControllerReference(testGVK, testJobName, testJobUID).
					Obj(),
			},
			wantToDelete: []string{"owned-diff-pods"},
		},
		"workload controlled by the job with a stale UID is collected for deletion": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("stale-uid").
					ControllerReference(testGVK, testJobName, "old-uid").
					Obj(),
			},
			wantToDelete: []string{"stale-uid"},
		},
		"equivalent workload controlled by the job is matched": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("owned").
					ControllerReference(testGVK, testJobName, testJobUID).
					Obj(),
			},
			wantMatch: "owned",
		},
		"equivalent workload slice controlled by the job is matched": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("owned-slice").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "owned-slice").
					ControllerReference(testGVK, testJobName, testJobUID).
					Obj(),
			},
			wantMatch: "owned-slice",
		},
		"workload slice with only a non-controller owner reference is ignored": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("foreign-slice").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "foreign-slice").
					OwnerReference(testGVK, testJobName, testJobUID).
					Obj(),
			},
		},
		"foreign workloads are ignored while the owned workload is matched": {
			workloads: []*kueue.Workload{
				baseWl.Clone().Name("foreign-plain").
					OwnerReference(testGVK, testJobName, testJobUID).
					Obj(),
				baseWl.Clone().Name("foreign-controlled").
					OwnerReference(testGVK, testJobName, testJobUID).
					ControllerReference(corev1.SchemeGroupVersion.WithKind("ConfigMap"), "some-config", "some-config-uid").
					Obj(),
				baseWl.Clone().Name("owned").
					ControllerReference(testGVK, testJobName, testJobUID).
					Obj(),
			},
			wantMatch: "owned",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, _ := utiltesting.ContextWithLog(t)
			mockctrl := gomock.NewController(t)

			mockedJob := mocks.NewMockGenericJob(mockctrl)
			mockedJob.EXPECT().Object().Return(baseJob).AnyTimes()
			mockedJob.EXPECT().GVK().Return(testGVK).AnyTimes()
			mockedJob.EXPECT().IsSuspended().Return(true).AnyTimes()
			mockedJob.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return(basePodSets, nil).AnyTimes()

			objs := make([]client.Object, 0, len(tc.workloads))
			for _, wl := range tc.workloads {
				objs = append(objs, wl)
			}
			cl := utiltesting.NewClientBuilder(batchv1.AddToScheme, kueue.AddToScheme).
				WithObjects(objs...).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(testGVK), indexer.WorkloadOwnerIndexFunc(testGVK)).
				Build()

			match, toDelete, err := FindMatchingWorkloads(ctx, cl, mockedJob)
			if err != nil {
				t.Fatalf("FindMatchingWorkloads returned error: %v", err)
			}

			gotMatch := ""
			if match != nil {
				gotMatch = match.Name
			}
			if gotMatch != tc.wantMatch {
				t.Errorf("match = %q, want %q", gotMatch, tc.wantMatch)
			}

			var gotToDelete []string
			for _, wl := range toDelete {
				gotToDelete = append(gotToDelete, wl.Name)
			}
			if diff := cmp.Diff(tc.wantToDelete, gotToDelete, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("toDelete mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestEquivalentToWorkload covers the ownership checks of
// EquivalentToWorkload with concrete job GVK and Workload examples: a
// Workload is equivalent only when it is controlled by an owner reference
// whose Kind, APIVersion and Name all match the job (and whose UID matches
// when FinishOrphanedWorkloads is enabled). Each test case provides a fully
// constructed job and Workload.
type jobWithCustomEquivalence struct {
	*job.Job
	options []equality.ComparePodSetsOption
}

var _ JobWithCustomEquivalenceOptions = (*jobWithCustomEquivalence)(nil)

func (j *jobWithCustomEquivalence) CustomEquivalenceOptions(_ context.Context, _ client.Client, _ *kueue.Workload) []equality.ComparePodSetsOption {
	return j.options
}

func TestEquivalentToWorkload(t *testing.T) {
	const (
		testJobName = "test-job"
		testNS      = metav1.NamespaceDefault
		testJobUID  = "test-job-uid"
	)
	testGVK := batchv1.SchemeGroupVersion.WithKind("Job")
	configMapGVK := corev1.SchemeGroupVersion.WithKind("ConfigMap")

	baseJob := func() *job.Job {
		return (*job.Job)(testingjob.MakeJob(testJobName, testNS).UID(testJobUID).Obj())
	}

	partiallyAdmittedJob := func(suspended bool) *job.Job {
		return (*job.Job)(testingjob.MakeJob(testJobName, testNS).
			UID(testJobUID).
			Parallelism(2).
			SetAnnotation(job.JobMinParallelismAnnotation, "1").
			Suspend(suspended).
			Obj())
	}

	execTimeJob := (*job.Job)(testingjob.MakeJob(testJobName, testNS).
		UID(testJobUID).
		Label(constants.MaxExecTimeSecondsLabel, "60").
		Obj())

	invalidTASJob := (*job.Job)(testingjob.MakeJob(testJobName, testNS).
		UID(testJobUID).
		PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "not-a-bool").
		Obj())

	tasJob := (*job.Job)(testingjob.MakeJob(testJobName, testNS).
		UID(testJobUID).
		PodAnnotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
		Obj())

	preferredTASJob := func(suspended bool) *job.Job {
		return (*job.Job)(testingjob.MakeJob(testJobName, testNS).
			UID(testJobUID).
			PodAnnotation(kueue.PodSetPreferredTopologyAnnotation, "cloud.google.com/gce-topology-block").
			Suspend(suspended).
			Obj())
	}

	// A Workload created while the TopologyAwareScheduling feature gate was
	// disabled has no topology request, even though its job requests one.
	wlWithoutTopologyRequest := utiltestingapi.MakeWorkload("wl-without-topology-request", testNS).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			PodSpec(preferredTASJob(false).Spec.Template.Spec).
			Obj()).
		ControllerReference(testGVK, testJobName, testJobUID)

	wlAdmittedWithoutTAS := wlWithoutTopologyRequest.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: kueue.DefaultPodSetName},
		).Obj(), time.Now().Truncate(time.Hour)).
		AdmittedAt(true, time.Now().Truncate(time.Hour))

	baseWl := utiltestingapi.MakeWorkload("base", testNS).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			PodSpec(baseJob().Spec.Template.Spec).
			PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
			Obj())

	tasWlWithoutIndex := utiltestingapi.MakeWorkload("tas-wl", testNS).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			PodSpec(tasJob.Spec.Template.Spec).
			RequiredTopologyRequest(corev1.LabelHostname).
			Obj()).
		ControllerReference(testGVK, testJobName, testJobUID).
		Obj()

	admittedWl := baseWl.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: kueue.DefaultPodSetName},
		).Obj(), time.Now().Truncate(time.Hour)).
		AdmittedAt(true, time.Now().Truncate(time.Hour))
	runtimeClassJob := baseJob()
	runtimeClassJob.Spec.Template.Spec.RuntimeClassName = new("kata")
	runtimeClassJob.Spec.Suspend = new(true)
	runningRuntimeClassJob := baseJob()
	runningRuntimeClassJob.Spec.Template.Spec.RuntimeClassName = new("kata")
	runningRuntimeClassJob.Spec.Suspend = new(false)
	stoppingRuntimeClassJob := baseJob()
	stoppingRuntimeClassJob.Spec.Template.Spec.RuntimeClassName = new("kata")
	stoppingRuntimeClassJob.Spec.Suspend = new(true)
	stoppingRuntimeClassJob.Status.Active = 1

	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		job          GenericJob
		wl           *kueue.Workload
		want         bool
		wantErr      error
	}{
		"no controller owner reference (previously panicked)": {
			job: baseJob(),
			wl: baseWl.Clone().Name("plain-owner").
				OwnerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"without any owner references": {
			job:  baseJob(),
			wl:   baseWl.Clone().Name("no-owners").Obj(),
			want: false,
		},
		"matching UID when FinishOrphanedWorkloads is enabled": {
			job: baseJob(),
			wl: baseWl.Clone().Name("owned-matching-uid").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: true,
		},
		"stale UID is ignored when FinishOrphanedWorkloads is disabled": {
			featureGates: map[featuregate.Feature]bool{features.FinishOrphanedWorkloads: false},
			job:          baseJob(),
			wl: baseWl.Clone().Name("owned-stale-uid-gate-off").
				ControllerReference(testGVK, testJobName, "old-uid").
				Obj(),
			want: true,
		},
		"suspended job falls back to spec comparison for an admitted workload": {
			job: partiallyAdmittedJob(true),
			wl: utiltestingapi.MakeWorkload("owned-admitted-partial", testNS).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					PodSpec(partiallyAdmittedJob(true).Spec.Template.Spec).
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
					SetMinimumCount(1).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
					kueue.PodSetAssignment{Name: kueue.DefaultPodSetName, Count: new(int32(1))},
				).Obj(), time.Now().Truncate(time.Hour)).
				AdmittedAt(true, time.Now().Truncate(time.Hour)).
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: true,
		},
		// Partially admitted (1 running pod of parallelism 2): the running
		// pod sets don't match the job's, and the spec-comparison fallback
		// applies only to suspended jobs - so for a running job this
		// workload is intentionally not equivalent: the reconciler stops
		// the job and deletes the workload; a matching one is constructed
		// on the next sync.
		"running job does not fall back to spec comparison for an admitted workload": {
			job: partiallyAdmittedJob(false),
			wl: utiltestingapi.MakeWorkload("owned-admitted-partial-running", testNS).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					PodSpec(partiallyAdmittedJob(false).Spec.Template.Spec).
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
					SetMinimumCount(1).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
					kueue.PodSetAssignment{Name: kueue.DefaultPodSetName, Count: new(int32(1))},
				).Obj(), time.Now().Truncate(time.Hour)).
				AdmittedAt(true, time.Now().Truncate(time.Hour)).
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"controller with a different kind but the same name": {
			job: baseJob(),
			wl: baseWl.Clone().Name("configmap-controlled").
				OwnerReference(testGVK, testJobName, testJobUID).
				ControllerReference(configMapGVK, testJobName, "some-config-uid").
				Obj(),
			want: false,
		},
		"controller with a different apiVersion": {
			job: baseJob(),
			wl: baseWl.Clone().Name("old-api").
				ControllerReference(schema.GroupVersion{Group: "batch", Version: "v1beta1"}.WithKind("Job"), testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"controller with the same GVK but a different name": {
			job: baseJob(),
			wl: baseWl.Clone().Name("other-job").
				ControllerReference(testGVK, "other-job", "other-uid").
				Obj(),
			want: false,
		},
		"matching controller with a stale UID (FinishOrphanedWorkloads)": {
			job: baseJob(),
			wl: baseWl.Clone().Name("stale-uid").
				ControllerReference(testGVK, testJobName, "old-uid").
				Obj(),
			want: false,
		},
		"matching controller and pod sets": {
			job: baseJob(),
			wl: baseWl.Clone().Name("owned").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: true,
		},
		"matching controller but different pod sets": {
			job: baseJob(),
			wl: utiltestingapi.MakeWorkload("owned-diff-pods", testNS).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					PodSpec(baseJob().Spec.Template.Spec).
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
					Obj()).
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"matching controller but different maximum execution time": {
			job: execTimeJob,
			wl: baseWl.Clone().Name("owned-diff-exec-time").
				MaximumExecutionTimeSeconds(30).
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"admitted workload with matching running pod sets": {
			job: baseJob(),
			wl: admittedWl.Clone().Name("owned-admitted").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: true,
		},
		"suspended job with a different runtime class is out of sync": {
			job: runtimeClassJob,
			wl: baseWl.Clone().Name("owned-runtime-class-suspended").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"admitted but suspended job with no active pods is out of sync": {
			job: runtimeClassJob,
			wl: admittedWl.Clone().Name("owned-runtime-class-admitted-suspended").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"running job without a reservation is out of sync": {
			job: runningRuntimeClassJob,
			wl: baseWl.Clone().Name("owned-runtime-class-running-unreserved").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"running admitted job retains its older runtime class comparison": {
			job: runningRuntimeClassJob,
			wl: admittedWl.Clone().Name("owned-runtime-class-running-admitted").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: true,
		},
		"suspended admitted job with active pods retains its reservation": {
			job: stoppingRuntimeClassJob,
			wl: admittedWl.Clone().Name("owned-runtime-class-stopping-admitted").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: true,
		},
		"admitted workload with different pod sets and a suspended job": {
			job: baseJob(),
			wl: admittedWl.Clone().Name("owned-admitted-diff").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					PodSpec(baseJob().Spec.Template.Spec).
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
					Obj()).
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
		"error reading job pod sets is propagated": {
			job: invalidTASJob,
			wl: baseWl.Clone().Name("owned").
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			wantErr: strconv.ErrSyntax,
		},
		"custom equivalence options: WithIgnoreTopologyIndexLabels matches missing index on workload": {
			job:  &jobWithCustomEquivalence{Job: tasJob, options: []equality.ComparePodSetsOption{equality.WithIgnoreTopologyIndexLabels()}},
			wl:   tasWlWithoutIndex,
			want: true,
		},
		"without custom equivalence options: missing index on workload does not match": {
			job:  tasJob,
			wl:   tasWlWithoutIndex,
			want: false,
		},
		"workload admitted without TAS matches a running job that requests a topology": {
			job:  preferredTASJob(false),
			wl:   wlAdmittedWithoutTAS.DeepCopy(),
			want: true,
		},
		"workload with quota reserved without TAS but not admitted does not match a job that requests a topology": {
			job: preferredTASJob(true),
			wl: wlWithoutTopologyRequest.Clone().
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
					kueue.PodSetAssignment{Name: kueue.DefaultPodSetName},
				).Obj(), time.Now().Truncate(time.Hour)).
				Obj(),
			want: false,
		},
		"workload admitted with TAS does not match a running job that requests a different topology": {
			job: preferredTASJob(false),
			wl: utiltestingapi.MakeWorkload("wl-admitted-with-tas", testNS).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					PodSpec(preferredTASJob(false).Spec.Template.Spec).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
					kueue.PodSetAssignment{
						Name: kueue.DefaultPodSetName,
						TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltas.TopologyDomainAssignment{Values: []string{"node-1"}, Count: 1}).
							Obj(),
					},
				).Obj(), time.Now().Truncate(time.Hour)).
				AdmittedAt(true, time.Now().Truncate(time.Hour)).
				ControllerReference(testGVK, testJobName, testJobUID).
				Obj(),
			want: false,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder(batchv1.AddToScheme, kueue.AddToScheme).Build()

			got, err := EquivalentToWorkload(ctx, cl, tc.job, tc.wl)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("EquivalentToWorkload() error (-want,+got):\n%s", diff)
			}
			if err != nil {
				return
			}
			if got != tc.want {
				t.Errorf("EquivalentToWorkload = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestFindAncestorJobManagedByKueue(t *testing.T) {
	grandparentJobName := "test-job-grandparent"
	parentJobName := "test-job-parent"
	childJobName := "test-job-child"
	jobNamespace := "default"

	cronJob := &batchv1.CronJob{
		UID:       types.UID("cronjob"),
		Name:      "cronjob",
		Namespace: jobNamespace,
	}

	cronJobWithQueueNameLabel := cronJob.DeepCopy()
	cronJobWithQueueNameLabel.Labels = map[string]string{
		constants.QueueLabel: "test-q",
	}

	cases := map[string]struct {
		manageJobsWithoutQueueName bool
		integrations               []string
		externalFrameworks         []string
		ancestors                  []client.Object
		job                        client.Object
		wantManaged                client.Object
		wantErr                    error
		wantEvents                 []utiltesting.EventRecord
	}{
		"child job has ownerReference with unmanaged workload owner": {
			ancestors: []client.Object{cronJob.DeepCopy()},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference(cronJob.Name, batchv1.SchemeGroupVersion.WithKind("CronJob")).
				Obj(),
		},
		"child job has ownerReference with unmanaged workload owner that has a queue-name": {
			ancestors: []client.Object{cronJobWithQueueNameLabel.DeepCopy()},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference(cronJob.Name, batchv1.SchemeGroupVersion.WithKind("CronJob")).
				Obj(),
		},
		"child job has ownerReference with unknown non-existing workload owner": {
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference(cronJob.Name, kfmpi.SchemeGroupVersionKind).
				Obj(),
			wantErr: ErrWorkloadOwnerNotFound,
		},
		"child job has ownerReference with known non-existing workload owner": {
			integrations: []string{"kubeflow.org/mpijob"},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
				Obj(),
			wantErr: ErrWorkloadOwnerNotFound,
		},
		"child job has ownerReference with known existing workload owner, and the parent job has queue-name label": {
			integrations: []string{"kubeflow.org/mpijob"},
			ancestors: []client.Object{
				testingmpijob.MakeMPIJob(parentJobName, jobNamespace).
					UID(parentJobName).
					Queue("test-q").
					Obj(),
			},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
				Obj(),
			wantManaged: testingmpijob.MakeMPIJob(parentJobName, jobNamespace).
				UID(parentJobName).
				Queue("test-q").
				Obj(),
		},
		"child job has ownerReference with known existing workload owner, and the parent job doesn't has queue-name label": {
			integrations: []string{"kubeflow.org/mpijob"},
			ancestors: []client.Object{
				testingmpijob.MakeMPIJob(parentJobName, jobNamespace).
					UID(parentJobName).
					Obj(),
			},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
				Obj(),
		},
		"cyclic ownership links are properly handled": {
			integrations: []string{"kubeflow.org/mpijob", "workload.codeflare.dev/appwrapper", "batch/job"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper(grandparentJobName, jobNamespace).
					UID(grandparentJobName).
					OwnerReference(childJobName, batchv1.SchemeGroupVersion.WithKind("Job")).
					Obj(),
				testingmpijob.MakeMPIJob(parentJobName, jobNamespace).
					UID(parentJobName).
					OwnerReference(grandparentJobName, awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				UID(childJobName).
				OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
				Obj(),
			wantErr: ErrCyclicOwnership,
		},
		"cuts off ancestor traversal at the limit and generates an appropriate event": {
			integrations: []string{"batch/job"},
			ancestors: []client.Object{
				testingjob.MakeJob("ancestor-0", jobNamespace).UID("ancestor-0").Queue("test-q").Obj(),
				testingjob.MakeJob("ancestor-1", jobNamespace).UID("ancestor-1").OwnerReference("ancestor-0", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-2", jobNamespace).UID("ancestor-2").OwnerReference("ancestor-1", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-3", jobNamespace).UID("ancestor-3").OwnerReference("ancestor-2", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-4", jobNamespace).UID("ancestor-4").OwnerReference("ancestor-3", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-5", jobNamespace).UID("ancestor-5").OwnerReference("ancestor-4", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-6", jobNamespace).UID("ancestor-6").OwnerReference("ancestor-5", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-7", jobNamespace).UID("ancestor-7").OwnerReference("ancestor-6", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-8", jobNamespace).UID("ancestor-8").OwnerReference("ancestor-7", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-9", jobNamespace).UID("ancestor-9").OwnerReference("ancestor-8", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-10", jobNamespace).UID("ancestor-10").OwnerReference("ancestor-9", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
				testingjob.MakeJob("ancestor-11", jobNamespace).UID("ancestor-11").OwnerReference("ancestor-10", batchv1.SchemeGroupVersion.WithKind("Job")).Obj(),
			},
			job: testingjob.MakeJob(childJobName, jobNamespace).
				OwnerReference("ancestor-11", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			wantErr: ErrManagedOwnersChainLimitReached,
		},
		"Job -> JobSet -> AppWrapper => nil": {
			integrations: []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Obj(),
			wantManaged: nil,
		},
		"Job (queue-name) -> JobSet (queue-name) -> AppWrapper => JobSet": {
			integrations: []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Queue("test-q").
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Queue("test-q").
				Obj(),
			wantManaged: jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
				OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
				Queue("test-q").
				Obj(),
		},
		"Job (queue-name) -> JobSet -> AppWrapper (queue-name) => AppWrapper": {
			integrations: []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Queue("test-q").
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
		},
		"Job (queue-name) -> JobSet (queue-name) -> AppWrapper (queue-name) => AppWrapper": {
			integrations: []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").
					Queue("test-q").
					Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Queue("test-q").
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Queue("test-q").
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
		},
		"Job -> JobSet (disabled) -> AppWrapper (queue-name) => AppWrapper": {
			integrations: []string{"workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
		},
		"Job -> JobSet -> AppWrapper => AppWrapper (manageJobsWithoutQueueName)": {
			manageJobsWithoutQueueName: true,
			integrations:               []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
		},
		"Job (queue-name) -> JobSet (queue-name) -> AppWrapper => AppWrapper (manageJobsWithoutQueueName)": {
			manageJobsWithoutQueueName: true,
			integrations:               []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Queue("test-q").
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Queue("test-q").
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
		},
		"Job (queue-name) -> JobSet -> AppWrapper (queue-name) => AppWrapper (manageJobsWithoutQueueName)": {
			manageJobsWithoutQueueName: true,
			integrations:               []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Queue("test-q").
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
		},
		"Job (queue-name) -> JobSet (queue-name) -> AppWrapper (queue-name) => AppWrapper (manageJobsWithoutQueueName)": {
			manageJobsWithoutQueueName: true,
			integrations:               []string{"jobset.x-k8s.io/jobset", "workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Queue("test-q").
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Queue("test-q").
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
		},
		"Job -> JobSet (disabled) -> AppWrapper => AppWrapper (manageJobsWithoutQueueName)": {
			manageJobsWithoutQueueName: true,
			integrations:               []string{"workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
				jobset.MakeJobSet("jobset", jobNamespace).UID("jobset").
					OwnerReference("aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("jobset", v1alpha2.SchemeGroupVersion.WithKind("JobSet")).
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Obj(),
		},
		"Job -> CronJob (external framework, not enabled) -> AppWrapper (queue-name) => AppWrapper": {
			integrations: []string{"workload.codeflare.dev/appwrapper"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
				&batchv1.CronJob{
					Name:      "cronjob",
					Namespace: jobNamespace,
					OwnerReferences: []metav1.OwnerReference{{
						Name:       "aw",
						APIVersion: awv1beta2.GroupVersion.String(),
						Kind:       awv1beta2.AppWrapperKind,
						UID:        "aw",
						Controller: new(true),
					}},
				},
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("cronjob", batchv1.SchemeGroupVersion.WithKind("CronJob")).
				Obj(),
		},
		"Job -> CronJob (external framework, enabled) -> AppWrapper (queue-name) => AppWrapper": {
			integrations:       []string{"workload.codeflare.dev/appwrapper"},
			externalFrameworks: []string{"CronJob.v1.batch"},
			ancestors: []client.Object{
				testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
				&batchv1.CronJob{
					Name:      "cronjob",
					Namespace: jobNamespace,
					UID:       "cronjob",
					OwnerReferences: []metav1.OwnerReference{{
						Name:       "aw",
						APIVersion: awv1beta2.GroupVersion.String(),
						Kind:       awv1beta2.AppWrapperKind,
						UID:        "aw",
						Controller: new(true),
					}},
				},
			},
			job: testingjob.MakeJob("job", jobNamespace).UID("job").
				OwnerReference("cronjob", batchv1.SchemeGroupVersion.WithKind("CronJob")).
				Obj(),
			wantManaged: testingaw.MakeAppWrapper("aw", jobNamespace).UID("aw").Queue("test-q").Obj(),
		},
		"child job has ownerReference whose UID does not match the referenced object => nil": {
			integrations: []string{"kubeflow.org/mpijob"},
			ancestors: []client.Object{
				testingmpijob.MakeMPIJob(parentJobName, jobNamespace).
					UID(parentJobName).
					Queue("test-q").
					Obj(),
			},
			job: func() client.Object {
				job := testingjob.MakeJob(childJobName, jobNamespace).
					OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
					Obj()
				// Point owner reference at the real parent by name with a mismatched UID.
				job.OwnerReferences[0].UID = "forged-uid"
				return job
			}(),
			wantManaged: nil,
		},
		"Pod -> ReplicaSet -> Deployment (queue-name) => Deployment": {
			integrations: []string{"pod", "deployment"},
			ancestors: []client.Object{
				testingdeployment.MakeDeployment("deploy", jobNamespace).UID("deploy").Queue("test-q").Obj(),
				&appsv1.ReplicaSet{
					Name:      "rs",
					Namespace: jobNamespace,
					UID:       "rs",
					OwnerReferences: []metav1.OwnerReference{{
						Name:       "deploy",
						APIVersion: appsv1.SchemeGroupVersion.String(),
						Kind:       "Deployment",
						UID:        "deploy",
						Controller: new(true),
					}},
				},
			},
			job: testingjob.MakeJob("pod", jobNamespace).UID("pod").
				OwnerReference("rs", appsv1.SchemeGroupVersion.WithKind("ReplicaSet")).
				Obj(),
			wantManaged: testingdeployment.MakeDeployment("deploy", jobNamespace).UID("deploy").Queue("test-q").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			integrationManager := jobs.NewIntegrationManager()
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, tc.integrations...))
			t.Cleanup(integrationManager.EnableExternalIntegrationsForTest(t, tc.externalFrameworks...))
			ctx, _ := utiltesting.ContextWithLog(t)
			recorder := &utiltesting.EventRecorder{}
			builder := utiltesting.NewClientBuilder(kfmpi.AddToScheme, awv1beta2.AddToScheme, v1alpha2.AddToScheme)
			builder = builder.WithObjects(tc.ancestors...)
			if tc.job != nil {
				builder = builder.WithObjects(tc.job)
			}
			cl := builder.Build()
			gotManaged, gotErr := integrationManager.FindAncestorJobManagedByKueue(ctx, cl, tc.job, tc.manageJobsWithoutQueueName)
			if diff := cmp.Diff(tc.wantManaged, gotManaged, cmp.Options{
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
				cmpopts.EquateEmpty(),
			}); len(diff) != 0 {
				t.Errorf("Unexpected managed job (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); len(diff) != 0 {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents); diff != "" {
				t.Errorf("Unexpected events (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestProcessOptions(t *testing.T) {
	fakeClock := testingclock.NewFakeClock(time.Now())
	cases := map[string]struct {
		inputOpts []Option
		wantOpts  Options
	}{
		"all options are passed": {
			inputOpts: []Option{
				WithManageJobsWithoutQueueName(true),
				WithWaitForPodsReady(&configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}}),
				WithKubeServerVersion(&kubeversion.ServerVersionFetcher{}),
				WithLabelKeysToCopy(sets.New("toCopyKey")),
				WithAnnotationsToCopy(sets.New("toCopyAnnotation")),
				WithClock(fakeClock),
			},
			wantOpts: Options{
				ManageJobsWithoutQueueName: true,
				WaitForPodsReady:           true,
				WaitForPodsReadyConfig:     &configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}},
				KubeServerVersion:          &kubeversion.ServerVersionFetcher{},
				IntegrationOptions:         nil,
				LabelKeysToCopy:            sets.New("toCopyKey"),
				AnnotationsToCopy:          sets.New("toCopyAnnotation"),
				Clock:                      fakeClock,
			},
		},
		"Kueue's internal labels and annotations are dropped from the keys to copy": {
			inputOpts: []Option{
				WithLabelKeysToCopy(sets.New("toCopyKey",
					kueue.MultiKueueOriginLabel,
					constants.ConcurrentAdmissionParentLabelKey,
					constants.JobUIDLabel,
				)),
				WithAnnotationsToCopy(sets.New("toCopyAnnotation",
					constants.ComponentWorkloadIndexAnnotation,
					constants.JobOwnerGVKAnnotation,
					constants.JobOwnerNameAnnotation,
					constants.WorkloadAllowedResourceFlavorAnnotation,
					kueue.WorkloadSliceNameAnnotation,
					workloadslicing.WorkloadSliceReplacementFor,
					podconstants.IsGroupWorkloadAnnotationKey,
				)),
			},
			wantOpts: Options{
				LabelKeysToCopy:   sets.New("toCopyKey"),
				AnnotationsToCopy: sets.New("toCopyAnnotation"),
				Clock:             clock.RealClock{},
			},
		},
		"a single option is passed": {
			inputOpts: []Option{
				WithManageJobsWithoutQueueName(true),
			},
			wantOpts: Options{
				ManageJobsWithoutQueueName: true,
				WaitForPodsReady:           false,
				KubeServerVersion:          nil,
				IntegrationOptions:         nil,
				Clock:                      clock.RealClock{},
			},
		},
		"no options are passed": {
			wantOpts: Options{
				ManageJobsWithoutQueueName: false,
				WaitForPodsReady:           false,
				KubeServerVersion:          nil,
				IntegrationOptions:         nil,
				LabelKeysToCopy:            nil,
				AnnotationsToCopy:          nil,
				Clock:                      clock.RealClock{},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotOpts := ProcessOptions(tc.inputOpts...)
			if diff := cmp.Diff(tc.wantOpts, gotOpts,
				cmpopts.IgnoreUnexported(kubeversion.ServerVersionFetcher{}, testingclock.FakePassiveClock{}, testingclock.FakeClock{})); len(diff) != 0 {
				t.Errorf("Unexpected error from ProcessOptions (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNonInheritableLabelsIn(t *testing.T) {
	cases := map[string]struct {
		keys []string
		want []string
	}{
		"only user labels": {
			keys: []string{"team", "project"},
			want: []string{},
		},
		"internal labels among user labels": {
			keys: []string{
				"team",
				kueue.MultiKueueOriginLabel,
				constants.JobUIDLabel,
				constants.ConcurrentAdmissionParentLabelKey,
				kueue.MultiKueueOriginLabel,
			},
			want: []string{
				constants.ConcurrentAdmissionParentLabelKey,
				constants.JobUIDLabel,
				kueue.MultiKueueOriginLabel,
			},
		},
		"the key of an internal annotation": {
			keys: []string{constants.JobOwnerNameAnnotation},
			want: []string{},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, NonInheritableLabelsIn(tc.keys)); diff != "" {
				t.Errorf("NonInheritableLabelsIn() (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestIsReservedAnnotationKey(t *testing.T) {
	cases := map[string]bool{
		"team":                                 false,
		"example.com/team":                     false,
		"kueue.x-k8s.io.example.com/team":      false,
		"notkueue.x-k8s.io/team":               false,
		"example.com/kueue.x-k8s.io":           false,
		"kueue.x-k8s.io/priority-boost":        true,
		"provreq.kueue.x-k8s.io/max-run-time":  true,
		"alpha.kueue.x-k8s.io/some-future-key": true,
	}
	for key, want := range cases {
		t.Run(key, func(t *testing.T) {
			if got := IsReservedAnnotationKey(key); got != want {
				t.Errorf("IsReservedAnnotationKey(%q) = %t, want %t", key, got, want)
			}
		})
	}
}

func TestKeysToCopy(t *testing.T) {
	workloadKind := new(configapi.SourceKindWorkload)
	metricLabels := []configapi.ControllerMetricsCustomLabel{
		{Name: "team", SourceKind: workloadKind},
		{Name: "project", SourceKind: workloadKind, SourceLabelKey: "example.com/project"},
		{Name: "cost_center", SourceKind: workloadKind, SourceAnnotationKey: "example.com/cost-center"},
		{Name: "flavor", SourceAnnotationKey: "example.com/flavor"},
	}
	cases := map[string]struct {
		customMetricLabels bool
		// annotationKeysToCopyOff disables the AnnotationKeysToCopy gate, which is on by default.
		annotationKeysToCopyOff bool
		cfg                     *configapi.Configuration
		wantLabels              sets.Set[string]
		wantAnnotations         sets.Set[string]
	}{
		"AnnotationKeysToCopy off, field set": {
			annotationKeysToCopyOff: true,
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{
					LabelKeysToCopy:      []string{"toCopyKey"},
					AnnotationKeysToCopy: []string{"toCopyAnnotation", "example.com/owner"},
				},
				Metrics: configapi.ControllerMetrics{CustomLabels: metricLabels},
			},
			wantLabels:      sets.New("toCopyKey"),
			wantAnnotations: sets.New[string](),
		},
		"AnnotationKeysToCopy off, metric sources keep reserved keys": {
			customMetricLabels:      true,
			annotationKeysToCopyOff: true,
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{
					LabelKeysToCopy:      []string{"toCopyKey"},
					AnnotationKeysToCopy: []string{"toCopyAnnotation"},
				},
				Metrics: configapi.ControllerMetrics{CustomLabels: []configapi.ControllerMetricsCustomLabel{
					{Name: "cost_center", SourceKind: workloadKind, SourceAnnotationKey: "example.com/cost-center"},
					{Name: "gated_by", SourceKind: workloadKind, SourceAnnotationKey: "kueue.x-k8s.io/admission-gated-by"},
				}},
			},
			wantLabels:      sets.New("toCopyKey"),
			wantAnnotations: sets.New("example.com/cost-center", "kueue.x-k8s.io/admission-gated-by"),
		},
		"CustomMetricLabels off, field set": {
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{
					LabelKeysToCopy:      []string{"toCopyKey"},
					AnnotationKeysToCopy: []string{"toCopyAnnotation", "example.com/owner"},
				},
				Metrics: configapi.ControllerMetrics{CustomLabels: metricLabels},
			},
			wantLabels:      sets.New("toCopyKey"),
			wantAnnotations: sets.New("toCopyAnnotation", "example.com/owner"),
		},
		"CustomMetricLabels on, field set and metric sources": {
			customMetricLabels: true,
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{
					LabelKeysToCopy:      []string{"toCopyKey"},
					AnnotationKeysToCopy: []string{"toCopyAnnotation", "example.com/cost-center"},
				},
				Metrics: configapi.ControllerMetrics{CustomLabels: metricLabels},
			},
			wantLabels:      sets.New("toCopyKey", "team", "example.com/project"),
			wantAnnotations: sets.New("toCopyAnnotation", "example.com/cost-center"),
		},
		"CustomMetricLabels off, neither": {
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{},
			},
			wantLabels:      sets.New[string](),
			wantAnnotations: sets.New[string](),
		},
		"CustomMetricLabels on, only metric sources": {
			customMetricLabels: true,
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{},
				Metrics:      configapi.ControllerMetrics{CustomLabels: metricLabels},
			},
			wantLabels:      sets.New("team", "example.com/project"),
			wantAnnotations: sets.New("example.com/cost-center"),
		},
		"reserved sourceAnnotationKey is removed": {
			customMetricLabels: true,
			cfg: &configapi.Configuration{
				Integrations: &configapi.Integrations{
					AnnotationKeysToCopy: []string{"toCopyAnnotation"},
				},
				Metrics: configapi.ControllerMetrics{CustomLabels: []configapi.ControllerMetricsCustomLabel{
					{Name: "cost_center", SourceKind: workloadKind, SourceAnnotationKey: "example.com/cost-center"},
					{Name: "gated_by", SourceKind: workloadKind, SourceAnnotationKey: "kueue.x-k8s.io/admission-gated-by"},
					{Name: "max_run_time", SourceKind: workloadKind, SourceAnnotationKey: "provreq.kueue.x-k8s.io/max-run-time"},
					{Name: "job_uid", SourceKind: workloadKind, SourceLabelKey: constants.JobUIDLabel},
				}},
			},
			wantLabels:      sets.New(constants.JobUIDLabel),
			wantAnnotations: sets.New("toCopyAnnotation", "example.com/cost-center"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.CustomMetricLabels:   tc.customMetricLabels,
				features.AnnotationKeysToCopy: !tc.annotationKeysToCopyOff,
			})
			gotLabels, gotAnnotations := KeysToCopy(utiltesting.NewLogger(t), tc.cfg)
			if diff := cmp.Diff(tc.wantLabels, gotLabels); diff != "" {
				t.Errorf("Unexpected label keys (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantAnnotations, gotAnnotations); diff != "" {
				t.Errorf("Unexpected annotation keys (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestKeysToCopyLogsIgnoredField(t *testing.T) {
	cases := map[string]struct {
		annotationKeysToCopy []string
		wantLogs             int
	}{
		"field set":   {annotationKeysToCopy: []string{"toCopyAnnotation"}, wantLogs: 1},
		"field unset": {wantLogs: 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.AnnotationKeysToCopy, false)
			var logs []string
			log := funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{Verbosity: 1})
			KeysToCopy(log, &configapi.Configuration{
				Integrations: &configapi.Integrations{AnnotationKeysToCopy: tc.annotationKeysToCopy},
			})
			if len(logs) != tc.wantLogs {
				t.Errorf("Got %d log lines, want %d: %v", len(logs), tc.wantLogs, logs)
			}
		})
	}
}

func TestProcessOptionsWithIntegrationManager(t *testing.T) {
	manager := NewIntegrationManager()

	options := ProcessOptions(WithIntegrationManager(manager))

	if options.IntegrationManager != manager {
		t.Error("ProcessOptions() did not preserve the integration manager")
	}
}

func TestNewReconcilerInitializesIntegrationManager(t *testing.T) {
	reconciler := NewReconciler(nil, nil)
	integrationManager := reflect.ValueOf(reconciler).Elem().FieldByName("integrationManager")
	if integrationManager.IsNil() {
		t.Error("NewReconciler() integrationManager is nil")
	}
}

func TestReconcileGenericJobWithWaitForPodsReady(t *testing.T) {
	const (
		testLocalQueueName    = kueue.LocalQueueName("default")
		jobName               = "test-job"
		multiKueueCheckName   = "multikueue-check"
		readyMsg              = "All pods reached readiness and the workload is running"
		waitingForRecoveryMsg = "At least one pod has failed, waiting for recovery"
	)
	fakeClock := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
	var (
		testGVK    = batchv1.SchemeGroupVersion.WithKind("Job")
		errPatch   = apierrors.NewInternalError(errors.New("failed calling webhook"))
		admittedAt = fakeClock.Now().Add(-time.Minute)
	)
	resetWorkload := utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
		Finalizers(kueue.ResourceInUseFinalizerName).
		Label(constants.JobUIDLabel, jobName).
		ControllerReference(testGVK, jobName, jobName).
		Queue(testLocalQueueName).
		PodSets(*utiltestingapi.MakePodSet("main", 1).Obj())
	resetJob := testingjob.MakeJob(jobName, metav1.NamespaceDefault).
		UID(jobName).Queue(testLocalQueueName).Parallelism(1).Suspend(true).
		Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}})
	scheduled := metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionTrue, Reason: kueue.WorkloadAllRequiredPodsScheduled, LastTransitionTime: metav1.NewTime(admittedAt)}
	ready := metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue, Reason: kueue.WorkloadStarted, Message: readyMsg, LastTransitionTime: metav1.NewTime(admittedAt)}
	notReady := metav1.Condition{
		Type:               kueue.WorkloadPodsReady,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadWaitForStart,
		Message:            workload.PodsNotReadyMessage,
		LastTransitionTime: metav1.NewTime(admittedAt),
	}

	// The admitted slice runs 1 Pod while the scale-up slice for 2 Pods waits for quota.
	elasticWorkload := utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
		Finalizers(kueue.ResourceInUseFinalizerName).
		Annotation(kueueconstants.ElasticJobAnnotation, "true").
		Label(constants.JobUIDLabel, jobName).
		ControllerReference(testGVK, jobName, jobName).
		Queue(testLocalQueueName)
	admittedSlice := elasticWorkload.Clone().
		Creation(admittedAt.Add(-time.Hour)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("default-cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(1).Obj()).
				Obj(),
			admittedAt,
		).
		AdmittedAt(true, admittedAt)
	pendingSlice := elasticWorkload.Clone().
		Name("job-"+jobName+"-scale-up").
		Annotation(kueue.WorkloadSliceNameAnnotation, "job-"+jobName).
		Annotation(workloadslicing.WorkloadSliceReplacementFor, metav1.NamespaceDefault+"/job-"+jobName).
		Creation(admittedAt).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj())
	elasticJob := testingjob.MakeJob(jobName, metav1.NamespaceDefault).
		UID(jobName).
		Label(constants.QueueLabel, string(testLocalQueueName)).
		SetAnnotation(kueueconstants.ElasticJobAnnotation, "true").
		Parallelism(2).
		Completions(2).
		Suspend(false).
		Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}})

	testCases := map[string]struct {
		configuration *configapi.WaitForPodsReady
		features      map[featuregate.Feature]bool
		workload      *kueue.Workload
		// extraWorkloads must never get a PodsReady condition.
		extraWorkloads   []client.Object
		job              GenericJob
		wantError        error
		wantPodCondition *metav1.Condition
	}{
		"pending scale-up probe with the default atomic strategy: readiness uses the admitted count": {
			workload:         admittedSlice.Clone().Obj(),
			extraWorkloads:   []client.Object{pendingSlice.Clone().Obj()},
			job:              (*job.Job)(elasticJob.Clone().Ready(1).Obj()),
			wantPodCondition: &ready,
		},
		"pending slice without an admitted slice: PodsReady=False stays on the pending slice": {
			workload:         elasticWorkload.Clone().PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).Obj(),
			job:              (*job.Job)(elasticJob.Clone().Ready(0).Obj()),
			wantPodCondition: &notReady,
		},
		"non-admitted workload resets readiness without changing scheduling": {
			features:         map[featuregate.Feature]bool{features.WaitForPodsReadyUnscheduledTimeout: true},
			workload:         resetWorkload.Clone().Condition(ready).Condition(scheduled).Obj(),
			job:              (*job.Job)(resetJob.Clone().Obj()),
			wantPodCondition: &notReady,
		},
		"non-admitted workload with readiness already false does not patch scheduling": {
			features:         map[featuregate.Feature]bool{features.WaitForPodsReadyUnscheduledTimeout: true},
			workload:         resetWorkload.Clone().Condition(notReady).Condition(scheduled).Obj(),
			job:              (*job.Job)(resetJob.Clone().Obj()),
			wantPodCondition: &notReady,
		},
		"update podready condition failed": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(1).
					Obj(),
			),
			wantError: errPatch,
			wantPodCondition: &metav1.Condition{
				Type:   kueue.WorkloadPodsReady,
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForStart,
			},
		},
		"update podready condition success": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(1).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: readyMsg,
			},
		},
		"update podready condition recovery success": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForRecovery, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(1).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadRecovered,
				Message: readyMsg,
			},
		},
		"pods not ready, no PodsReady condition, a pod of the current admission is not scheduled": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForScheduling,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"pods not ready, a pod of the current admission is not scheduled": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForScheduling,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"gate off ignores leftover PodsScheduled and replaces WaitForScheduling when tracking is disabled": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"pods not ready, all pods of the current admission are scheduled": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionTrue, Reason: kueue.WorkloadAllRequiredPodsScheduled, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"pods not ready, PodsScheduled reset by the tracker is not an observation": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForStart, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"pods not ready, PodsScheduled=False of a previous admission is ignored": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"pods ready, a pod of the current admission is not scheduled": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(1).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: readyMsg,
			},
		},
		"pods not ready after being ready, a pod of the current admission is not scheduled": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue, Reason: kueue.WorkloadStarted, LastTransitionTime: metav1.NewTime(admittedAt)}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForRecovery,
				Message: waitingForRecoveryMsg,
			},
		},
		"MultiKueue manager waits for worker job readiness without local scheduling observations": {
			features: map[featuregate.Feature]bool{features.WaitForPodsReadyUnscheduledTimeout: true},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				AdmissionCheck(kueue.AdmissionCheckState{Name: multiKueueCheckName, State: kueue.CheckStateReady}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: workload.PodsNotReadyMessage,
			},
		},
		"MultiKueue manager reports readiness from the synced worker job status": {
			features: map[featuregate.Feature]bool{features.WaitForPodsReadyUnscheduledTimeout: true},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				AdmissionCheck(kueue.AdmissionCheckState{Name: multiKueueCheckName, State: kueue.CheckStateReady}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(1).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: readyMsg,
			},
		},
		"PodsReady=False/WaitForRecovery with a current unscheduled PodsScheduled and a not-ready job keeps WaitForRecovery": {
			features: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			workload: utiltestingapi.MakeWorkload("job-"+jobName, metav1.NamespaceDefault).
				Finalizers(kueue.ResourceInUseFinalizerName).
				Label(constants.JobUIDLabel, jobName).
				ControllerReference(testGVK, jobName, jobName).
				Queue(testLocalQueueName).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
				Admission(&kueue.Admission{ClusterQueue: "default-cq"}).
				AdmittedAt(true, admittedAt).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadPodsReady,
					Status:             metav1.ConditionFalse,
					Reason:             kueue.WorkloadWaitForRecovery,
					Message:            waitingForRecoveryMsg,
					LastTransitionTime: metav1.NewTime(admittedAt.Add(2 * time.Second)),
				}).
				Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionFalse, Reason: kueue.WorkloadWaitForScheduling, LastTransitionTime: metav1.NewTime(admittedAt.Add(time.Second))}).
				Obj(),
			job: (*job.Job)(
				testingjob.MakeJob(jobName, metav1.NamespaceDefault).
					UID(jobName).
					Label(constants.QueueLabel, string(testLocalQueueName)).
					Parallelism(1).
					Suspend(false).
					Containers(corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Requests: make(corev1.ResourceList)}}).
					Ready(0).
					Obj(),
			),
			wantPodCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForRecovery,
				Message: waitingForRecoveryMsg,
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.features)
			wantScheduled := apimeta.FindStatusCondition(tc.workload.Status.Conditions, kueue.WorkloadPodsScheduled).DeepCopy()
			ctx, _ := utiltesting.ContextWithLog(t)
			managedNamespace := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).
				Label("managed-by-kueue", "true").
				Obj()
			objs := []client.Object{tc.workload, tc.job.Object(), managedNamespace}
			objs = append(objs, tc.extraWorkloads...)
			builder := utiltesting.NewClientBuilder(batchv1.AddToScheme, kueue.AddToScheme).
				WithObjects(objs...).
				WithStatusSubresource(&kueue.Workload{}, tc.job.Object()).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(testGVK), indexer.WorkloadOwnerIndexFunc(testGVK)).
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResourceName == "status" && tc.wantError != nil {
							return tc.wantError
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, client, subResourceName, applyConf, opts...)
					},
				})
			cl := builder.Build()

			configuration := ptr.Deref(tc.configuration, configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}})
			options := []Option{
				WithClock(fakeClock),
				WithWaitForPodsReady(&configuration),
				WithCache(schdcache.New(cl)),
			}
			recorder := &utiltesting.EventRecorder{}
			r := NewReconciler(cl, recorder, options...)
			_, err := r.ReconcileGenericJob(ctx, ctrl.Request{
				Name:      tc.job.Object().GetName(),
				Namespace: tc.job.Object().GetNamespace()}, tc.job)
			if !errors.Is(err, tc.wantError) {
				t.Errorf("unexpected reconcile error want %s got %s)", tc.wantError, err)
			}

			var gotWl kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.workload), &gotWl); err != nil {
				t.Fatalf("failed to get workload: %v", err)
			}
			if diff := cmp.Diff(wantScheduled, apimeta.FindStatusCondition(gotWl.Status.Conditions, kueue.WorkloadPodsScheduled)); diff != "" {
				t.Errorf("unexpected PodsScheduled condition (-want,+got):\n%s", diff)
			}
			gotPodCondition := apimeta.FindStatusCondition(gotWl.Status.Conditions, kueue.WorkloadPodsReady)
			if diff := cmp.Diff(tc.wantPodCondition, gotPodCondition, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime", "ObservedGeneration")); diff != "" {
				t.Errorf("unexpected PodsReady condition (-want,+got):\n%s", diff)
			}
			for _, extra := range tc.extraWorkloads {
				var gotExtra kueue.Workload
				if err := cl.Get(ctx, client.ObjectKeyFromObject(extra), &gotExtra); err != nil {
					t.Fatalf("failed to get workload %q: %v", extra.GetName(), err)
				}
				if cond := apimeta.FindStatusCondition(gotExtra.Status.Conditions, kueue.WorkloadPodsReady); cond != nil {
					t.Errorf("workload %q must not get a PodsReady condition, got %v", extra.GetName(), cond)
				}
			}
		})
	}
}

func TestReconcileGenericJob_EvictionClearsQuotaReservation(t *testing.T) {
	scenarios := []map[featuregate.Feature]bool{
		{
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for _, scenario := range scenarios {
		t.Run(fmt.Sprintf("UnadmittedWorkloadsObservability enabled: %t", scenario[features.UnadmittedWorkloadsObservability]), func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, scenario)
			ctx, _ := utiltesting.ContextWithLog(t)
			mockctrl := gomock.NewController(t)

			podSets := []kueue.PodSet{
				*utiltestingapi.MakePodSet("main", 1).Obj(),
			}

			job := testingjob.MakeJob("job-1", "ns").Queue("cq").UID("job-1").Suspend(true).Obj()

			wl := utiltestingapi.MakeWorkload("job-1", "ns").
				PodSets(podSets...).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now()).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadEvictedByPreemption,
				}).
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job-1", "job-1").
				Obj()

			mgj := mocks.NewMockGenericJob(mockctrl)
			mgj.EXPECT().Object().Return(job).AnyTimes()
			mgj.EXPECT().GVK().Return(batchv1.SchemeGroupVersion.WithKind("Job")).AnyTimes()
			mgj.EXPECT().IsSuspended().Return(true).AnyTimes()
			mgj.EXPECT().IsActive().Return(false).AnyTimes()
			mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
			mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return(podSets, nil).AnyTimes()

			ns := &corev1.Namespace{Name: "ns"}
			gvk := batchv1.SchemeGroupVersion.WithKind("Job")
			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(job, wl, ns).
				WithStatusSubresource(job, wl).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk))
			cl := clientBuilder.Build()

			recorder := &utiltesting.EventRecorder{}
			r := NewReconciler(cl, recorder)

			req := ctrl.Request{Namespace: "ns", Name: "job-1"}
			_, err := r.ReconcileGenericJob(ctx, req, mgj)
			if err != nil {
				t.Fatalf("ReconcileGenericJob() error: %v", err)
			}

			var gotWl kueue.Workload
			if err := cl.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "job-1"}, &gotWl); err != nil {
				t.Fatalf("failed to get workload: %v", err)
			}

			wantReason := kueue.WorkloadPending //nolint:staticcheck // SA1019: fallback
			if scenario[features.UnadmittedWorkloadsObservability] {
				wantReason = kueue.WorkloadQuotaReservedReasonPendingEvaluation
			}

			cond := apimeta.FindStatusCondition(gotWl.Status.Conditions, kueue.WorkloadQuotaReserved)
			if cond == nil {
				t.Fatalf("QuotaReserved condition not found")
			}
			if cond.Status != metav1.ConditionFalse || cond.Reason != wantReason {
				t.Errorf("Unexpected QuotaReserved condition status/reason: got %s/%s, want False/%s", cond.Status, cond.Reason, wantReason)
			}
		})
	}
}

// TestReconcileJobSetReclaimablePods covers how the reconciler updates a workload's
// reclaimablePods depending on its eviction/quota state (kueue#14811). It uses a JobSet
// because that is the job type that actually produces a reclaimable decrease: a Recreate
// restart moves a succeeded child back to running, dropping its Succeeded count to zero.
func TestReconcileJobSetReclaimablePods(t *testing.T) {
	gvk := v1alpha2.GroupVersion.WithKind("JobSet")
	reclaimableOne := []kueue.ReclaimablePod{{Name: "rj", Count: 1}}

	testCases := map[string]struct {
		evicted         bool
		wantReclaimable []kueue.ReclaimablePod
	}{
		"evicted and holding quota: reclaimable pods are retained": {
			evicted:         true,
			wantReclaimable: reclaimableOne,
		},
		"not evicted: reclaimable pods are removed": {
			evicted:         false,
			wantReclaimable: nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			// A suspended JobSet whose replicated job has one active pod and none succeeded:
			// IsActive() is true (so the workload keeps holding quota), and ReclaimablePods() is
			// empty.
			jobSetObj := jobset.MakeJobSet("job-1", "ns").
				ReplicatedJobs(jobset.ReplicatedJobRequirements{Name: "rj", Replicas: 2, Parallelism: 1, Completions: 1}).
				Queue("cq").UID("job-1").Suspend(true).
				JobsStatus(v1alpha2.ReplicatedJobStatus{Name: "rj", Active: 1}).
				Obj()
			genericJob := (*workloadjobset.JobSet)(jobSetObj)
			basePodSets, err := genericJob.PodSets(ctx, nil)
			if err != nil {
				t.Fatalf("getting job pod sets: %v", err)
			}

			wlWrapper := utiltestingapi.MakeWorkload("job-1", "ns").
				PodSets(basePodSets...).
				ControllerReference(gvk, "job-1", "job-1")
			if tc.evicted {
				wlWrapper = wlWrapper.ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now())
				wlWrapper = wlWrapper.Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadEvictedByPodsReadyTimeout,
				})
			}
			wl := wlWrapper.Obj()

			cl := utiltesting.NewClientBuilder(v1alpha2.AddToScheme).
				WithObjects(jobSetObj, wl, utiltesting.MakeNamespace("ns")).
				WithStatusSubresource(jobSetObj, wl).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
				Build()

			// Seed the reclaimable pods through the reconciler's own field manager so a later
			// empty apply can actually remove them.
			if err := workload.UpdateReclaimablePods(ctx, cl, wl, reclaimableOne); err != nil {
				t.Fatalf("seeding reclaimable pods: %v", err)
			}

			r := NewReconciler(cl, &utiltesting.EventRecorder{})
			req := ctrl.Request{Namespace: "ns", Name: "job-1"}
			if _, err := r.ReconcileGenericJob(ctx, req, genericJob); err != nil {
				t.Fatalf("ReconcileGenericJob() unexpected error: %v", err)
			}

			var gotWl kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &gotWl); err != nil {
				t.Fatalf("failed to get workload: %v", err)
			}
			if diff := cmp.Diff(tc.wantReclaimable, gotWl.Status.ReclaimablePods, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("unexpected reclaimablePods (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestConstructWorkloadForPartialScaleUp(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)

	ctx, _ := utiltesting.ContextWithLog(t)
	gvk := batchv1.SchemeGroupVersion.WithKind("Job")
	now := time.Now()

	job := testingjob.MakeJob("job-multi", "ns").
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
		Queue("cq").
		UID("job-uid-multi").
		Obj()

	prevWl := utiltestingapi.MakeWorkload("job-multi-prev", "ns").
		PodSets(
			kueue.PodSet{Name: kueue.PodSetReference("head"), Count: 1},
			kueue.PodSet{Name: kueue.PodSetReference("workers-reservation"), Count: 4, MinCount: new(int32(4))},
			kueue.PodSet{Name: kueue.PodSetReference("workers-spot"), Count: 20, MinCount: new(int32(20))},
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment(kueue.PodSetReference("head")).
				Assignment(corev1.ResourceCPU, "default", "1").
				Count(1).
				Obj(),
			utiltestingapi.MakePodSetAssignment(kueue.PodSetReference("workers-reservation")).
				Assignment(corev1.ResourceCPU, "default", "1").
				Count(1).
				Obj(),
			utiltestingapi.MakePodSetAssignment(kueue.PodSetReference("workers-spot")).
				Assignment(corev1.ResourceCPU, "default", "1").
				Count(4).
				Obj(),
		).Obj(), now).
		ControllerReference(gvk, "job-multi", "job-uid-multi").
		Obj()

	cases := map[string]struct {
		job             client.Object
		podSets         []kueue.PodSet
		existingObjects []client.Object
		wantCounts      map[kueue.PodSetReference]int32
		wantMinCounts   map[kueue.PodSetReference]*int32
		// wantExtra, when non-nil, is the full extra string the constructed workload's name
		// should be generated from (job generation, plus a "-scale-up-probe-<admitted>" suffix
		// for a continued chain).
		wantExtra *string
	}{
		"initial creation without previous admitted workload": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 4, MinCount: new(int32(4))},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20, MinCount: new(int32(20))},
			},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 4,
				kueue.PodSetReference("workers-spot"):        20,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(4)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
			},
		},
		"scale-up with previous admitted workload copies minCount forward from its own recorded floor": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 4},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20},
			},
			existingObjects: []client.Object{job, prevWl},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 4,
				kueue.PodSetReference("workers-spot"):        20,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				// Copied forward from prevWl's own MinCount, not recomputed from what it was
				// actually granted (1 and 4 respectively) - the predecessor's own floor traces
				// back to the chain's origin, which a live grant snapshot wouldn't.
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(4)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
			},
		},
		"scale-up with reordered podsets copies minCount by name": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20, MinCount: new(int32(20))},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 8, MinCount: new(int32(8))},
			},
			existingObjects: []client.Object{job, prevWl},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 8,
				kueue.PodSetReference("workers-spot"):        20,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(4)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
			},
		},
		"defensive: an unmatched podset retains its initialized minCount": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 8, MinCount: new(int32(8))},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20, MinCount: new(int32(20))},
				{Name: kueue.PodSetReference("workers-new"), Count: 2, MinCount: new(int32(2))},
			},
			existingObjects: []client.Object{job, prevWl},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 8,
				kueue.PodSetReference("workers-spot"):        20,
				kueue.PodSetReference("workers-new"):         2,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(4)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
				kueue.PodSetReference("workers-new"):         new(int32(2)),
			},
		},
		"an added podset alone does not break the scale-up-probe naming chain": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 4},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20},
				{Name: kueue.PodSetReference("workers-new"), Count: 1},
			},
			existingObjects: []client.Object{job, prevWl},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 4,
				kueue.PodSetReference("workers-spot"):        20,
				kueue.PodSetReference("workers-new"):         1,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(4)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
				kueue.PodSetReference("workers-new"):         nil,
			},
			// prevWl's own granted counts: head=1, workers-reservation=1, workers-spot=4.
			wantExtra: new("0-scale-up-probe-6"),
		},
		"a genuine count mismatch on a matched podset still breaks the naming chain, even alongside an added podset": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 9},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20},
				{Name: kueue.PodSetReference("workers-new"), Count: 1},
			},
			existingObjects: []client.Object{job, prevWl},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 9,
				kueue.PodSetReference("workers-spot"):        20,
				kueue.PodSetReference("workers-new"):         1,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(4)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
				kueue.PodSetReference("workers-new"):         nil,
			},
			wantExtra: new("0"),
		},
		"a matched podset shrinking below the predecessor's own floor caps minCount at its new count": {
			job: job,
			podSets: []kueue.PodSet{
				{Name: kueue.PodSetReference("head"), Count: 1},
				{Name: kueue.PodSetReference("workers-reservation"), Count: 2},
				{Name: kueue.PodSetReference("workers-spot"), Count: 20},
			},
			existingObjects: []client.Object{job, prevWl},
			wantCounts: map[kueue.PodSetReference]int32{
				kueue.PodSetReference("head"):                1,
				kueue.PodSetReference("workers-reservation"): 2,
				kueue.PodSetReference("workers-spot"):        20,
			},
			wantMinCounts: map[kueue.PodSetReference]*int32{
				kueue.PodSetReference("head"):                nil,
				kueue.PodSetReference("workers-reservation"): new(int32(2)),
				kueue.PodSetReference("workers-spot"):        new(int32(20)),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mockctrl := gomock.NewController(t)
			mgj := mocks.NewMockGenericJob(mockctrl)
			mgj.EXPECT().Object().Return(tc.job).AnyTimes()
			mgj.EXPECT().GVK().Return(gvk).AnyTimes()
			mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return(tc.podSets, nil).AnyTimes()

			ns := &corev1.Namespace{Name: "ns"}
			objects := append([]client.Object{ns}, tc.existingObjects...)
			cl := utiltesting.NewClientBuilder().
				WithObjects(objects...).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
				Build()

			wl, err := ConstructWorkload(ctx, cl, mgj, nil, nil)
			if err != nil {
				t.Fatalf("ConstructWorkload failed: %v", err)
			}
			if wl == nil {
				t.Fatal("expected non-nil workload")
			}
			if len(wl.Spec.PodSets) != len(tc.wantCounts) {
				t.Fatalf("expected %d podsets, got %d", len(tc.wantCounts), len(wl.Spec.PodSets))
			}
			for _, ps := range wl.Spec.PodSets {
				wantCount, expected := tc.wantCounts[ps.Name]
				if !expected {
					t.Errorf("unexpected podset %q in constructed workload", ps.Name)
					continue
				}
				if ps.Count != wantCount {
					t.Errorf("expected count=%d for podset %q, got %d", wantCount, ps.Name, ps.Count)
				}

				wantMin := tc.wantMinCounts[ps.Name]
				if wantMin == nil {
					if ps.MinCount != nil {
						t.Errorf("expected minCount=nil for podset %q, got %d", ps.Name, *ps.MinCount)
					}
				} else {
					if ps.MinCount == nil {
						t.Errorf("expected minCount=%d for podset %q, got nil", *wantMin, ps.Name)
					} else if *ps.MinCount != *wantMin {
						t.Errorf("expected minCount=%d for podset %q, got %d", *wantMin, ps.Name, *ps.MinCount)
					}
				}

				if tc.wantExtra != nil {
					wantName := GenerateWorkloadNameWithExtra(tc.job.GetName(), tc.job.GetUID(), gvk, *tc.wantExtra)
					if wl.Name != wantName {
						t.Errorf("expected workload name %q, got %q", wantName, wl.Name)
					}
				}
			}
		})
	}
}

func TestReconcilePrebuiltWorkloadFinishesReplacedSlice(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := time.Now().Truncate(time.Second)
	gvk := batchv1.SchemeGroupVersion.WithKind("Job")
	obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(false).
		PrebuiltWorkloadLabel("new").
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj()
	// The scheduler admitted the replacement but failed to finish the old slice.
	old := utiltestingapi.MakeWorkload("old", "ns").
		ControllerReference(gvk, obj.Name, string(obj.UID)).
		PodSets(*utiltestingapi.MakePodSet("main", 1).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).AdmittedAt(true, now).Obj()
	// The successor starts without an owner reference and must be adopted by the job.
	replacement := utiltestingapi.MakeWorkload("new", "ns").Queue("q").
		Annotation(kueue.WorkloadSliceNameAnnotation, "old").
		Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/old").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).AdmittedAt(true, now).Obj()
	workloads := []*kueue.Workload{old, replacement}

	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), obj, old, replacement).
		WithStatusSubresource(&kueue.Workload{}).
		WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration}).
		Build()
	mgj := mocks.NewMockGenericJob(gomock.NewController(t))
	mgj.EXPECT().Object().Return(obj).AnyTimes()
	mgj.EXPECT().GVK().Return(gvk).AnyTimes()
	mgj.EXPECT().IsSuspended().Return(false).AnyTimes()
	mgj.EXPECT().IsActive().Return(true).AnyTimes()
	mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
	mgj.EXPECT().PodsReady(gomock.Any(), gomock.Any(), gomock.Any()).Return(false).AnyTimes()
	mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return(replacement.Spec.PodSets, nil).AnyTimes()
	rec := NewReconciler(cl, &utiltesting.EventRecorder{})
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}

	if _, err := rec.ReconcileGenericJob(ctx, req, mgj); err != nil {
		t.Fatal(err)
	}

	list := &kueue.WorkloadList{}
	if err := cl.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != len(workloads) {
		t.Fatalf("workload count = %d, want %d", len(list.Items), len(workloads))
	}
	for _, before := range workloads {
		got := &kueue.Workload{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(before), got); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(before.Spec.PodSets, got.Spec.PodSets, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("PodSets changed: %s", diff)
		}
		if before.Name == replacement.Name && !metav1.IsControlledBy(got, obj) {
			t.Error("prebuilt workload was not adopted by the worker job")
		}
		if before.Name == old.Name && !metav1.IsControlledBy(got, obj) {
			t.Error("predecessor workload lost its controller reference")
		}
		wantFinished := before.Name == old.Name
		if workload.IsFinished(got) != wantFinished {
			t.Errorf("%s Finished = %v, want %v", got.Name, workload.IsFinished(got), wantFinished)
		}
	}
}

func TestReconcileWorkloadSliceSingleDecision(t *testing.T) {
	gvk := batchv1.SchemeGroupVersion.WithKind("Job")
	now := time.Now().Truncate(time.Second)

	t.Run("count and priority class change are written in a single update with one list", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
		ctx, _ := utiltesting.ContextWithLog(t)

		baseWPC := utiltestingapi.MakeWorkloadPriorityClass("base-wpc").PriorityValue(10).Obj()
		highWPC := utiltestingapi.MakeWorkloadPriorityClass("high-wpc").PriorityValue(100).Obj()
		obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(true).
			Parallelism(10).
			WorkloadPriorityClass(highWPC.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj()
		wl := utiltestingapi.MakeWorkload("job-slice", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-slice").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj()).
			WorkloadPriorityClassRef(baseWPC.Name).
			Priority(baseWPC.Value).
			Obj()

		var listCalls, updateCalls int
		cl := utiltesting.NewClientBuilder().
			WithObjects(utiltesting.MakeNamespace("ns"), baseWPC, highWPC, obj, wl).
			WithStatusSubresource(&kueue.Workload{}).
			WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*kueue.WorkloadList); ok {
						listCalls++
					}
					return c.List(ctx, list, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, u client.Object, opts ...client.UpdateOption) error {
					if _, ok := u.(*kueue.Workload); ok {
						updateCalls++
					}
					return c.Update(ctx, u, opts...)
				},
			}).
			Build()

		mgj := mocks.NewMockGenericJob(gomock.NewController(t))
		mgj.EXPECT().Object().Return(obj).AnyTimes()
		mgj.EXPECT().GVK().Return(gvk).AnyTimes()
		mgj.EXPECT().IsSuspended().Return(true).AnyTimes()
		mgj.EXPECT().IsActive().Return(false).AnyTimes()
		mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
		mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return([]kueue.PodSet{
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 10).Obj(),
		}, nil).AnyTimes()

		rec := NewReconciler(cl, &utiltesting.EventRecorder{})
		if _, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, mgj); err != nil {
			t.Fatalf("ReconcileGenericJob failed: %v", err)
		}

		if listCalls != 1 {
			t.Errorf("Workload List calls = %d, want 1", listCalls)
		}
		if updateCalls != 1 {
			t.Errorf("Workload Update calls = %d, want 1", updateCalls)
		}
		got := &kueue.Workload{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), got); err != nil {
			t.Fatalf("Get workload failed: %v", err)
		}
		if got.Spec.PodSets[0].Count != 10 {
			t.Errorf("PodSet count = %d, want 10", got.Spec.PodSets[0].Count)
		}
		if got.Spec.PriorityClassRef == nil || got.Spec.PriorityClassRef.Name != highWPC.Name {
			t.Errorf("PriorityClassRef = %v, want %q", got.Spec.PriorityClassRef, highWPC.Name)
		}
		if got.Spec.Priority == nil || *got.Spec.Priority != highWPC.Value {
			t.Errorf("Priority = %v, want %d", got.Spec.Priority, highWPC.Value)
		}
	})

	t.Run("missing priority class leaves podset count unwritten", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
		ctx, _ := utiltesting.ContextWithLog(t)

		baseWPC := utiltestingapi.MakeWorkloadPriorityClass("base-wpc").PriorityValue(10).Obj()
		obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(true).
			Parallelism(10).
			WorkloadPriorityClass("missing-wpc").
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj()
		wl := utiltestingapi.MakeWorkload("job-slice", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-slice").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj()).
			WorkloadPriorityClassRef(baseWPC.Name).
			Priority(baseWPC.Value).
			Obj()

		var updateCalls int
		cl := utiltesting.NewClientBuilder().
			WithObjects(utiltesting.MakeNamespace("ns"), baseWPC, obj, wl).
			WithStatusSubresource(&kueue.Workload{}).
			WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, u client.Object, opts ...client.UpdateOption) error {
					if _, ok := u.(*kueue.Workload); ok {
						updateCalls++
					}
					return c.Update(ctx, u, opts...)
				},
			}).
			Build()

		mgj := mocks.NewMockGenericJob(gomock.NewController(t))
		mgj.EXPECT().Object().Return(obj).AnyTimes()
		mgj.EXPECT().GVK().Return(gvk).AnyTimes()
		mgj.EXPECT().IsSuspended().Return(true).AnyTimes()
		mgj.EXPECT().IsActive().Return(false).AnyTimes()
		mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
		mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return([]kueue.PodSet{
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 10).Obj(),
		}, nil).AnyTimes()

		rec := NewReconciler(cl, &utiltesting.EventRecorder{})
		_, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, mgj)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("ReconcileGenericJob error = %v, want NotFound", err)
		}

		if updateCalls != 0 {
			t.Errorf("Workload Update calls = %d, want 0", updateCalls)
		}
		got := &kueue.Workload{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), got); err != nil {
			t.Fatalf("Get workload failed: %v", err)
		}
		if got.Spec.PodSets[0].Count != 5 {
			t.Errorf("PodSet count = %d, want 5 (unchanged)", got.Spec.PodSets[0].Count)
		}
		if got.Spec.PriorityClassRef == nil || got.Spec.PriorityClassRef.Name != baseWPC.Name {
			t.Errorf("PriorityClassRef = %v, want %q", got.Spec.PriorityClassRef, baseWPC.Name)
		}
	})

	t.Run("count-only update failure is returned", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
		ctx, _ := utiltesting.ContextWithLog(t)

		errUpdate := errors.New("update failed")
		obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(true).
			Parallelism(1).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj()
		wl := utiltestingapi.MakeWorkload("job-slice", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-slice").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).
			Obj()

		cl := utiltesting.NewClientBuilder().
			WithObjects(utiltesting.MakeNamespace("ns"), obj, wl).
			WithStatusSubresource(&kueue.Workload{}).
			WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, u client.Object, opts ...client.UpdateOption) error {
					if _, ok := u.(*kueue.Workload); ok {
						return errUpdate
					}
					return c.Update(ctx, u, opts...)
				},
			}).
			Build()

		mgj := mocks.NewMockGenericJob(gomock.NewController(t))
		mgj.EXPECT().Object().Return(obj).AnyTimes()
		mgj.EXPECT().GVK().Return(gvk).AnyTimes()
		mgj.EXPECT().IsSuspended().Return(true).AnyTimes()
		mgj.EXPECT().IsActive().Return(false).AnyTimes()
		mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
		mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return([]kueue.PodSet{
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj(),
		}, nil).AnyTimes()

		rec := NewReconciler(cl, &utiltesting.EventRecorder{})
		_, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, mgj)
		if !errors.Is(err, errUpdate) {
			t.Fatalf("ReconcileGenericJob error = %v, want %v", err, errUpdate)
		}
	})

	t.Run("scale-up after finishing surplus slice lists chain once and links retained slice", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
		ctx, _ := utiltesting.ContextWithLog(t)

		obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(false).
			Parallelism(5).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).Obj()
		obj.Generation = 2

		slice1 := utiltestingapi.MakeWorkload("job-1", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Creation(now.Add(-time.Minute)).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-1").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
				utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(1).Obj(),
			).Obj(), now.Add(-time.Minute)).
			Obj()
		slice2 := utiltestingapi.MakeWorkload("job-2", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Creation(now).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-1").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
				utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(3).Obj(),
			).Obj(), now).
			Obj()

		var listCalls int
		cl := utiltesting.NewClientBuilder().
			WithObjects(utiltesting.MakeNamespace("ns"), obj, slice1, slice2).
			WithStatusSubresource(&kueue.Workload{}).
			WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*kueue.WorkloadList); ok {
						listCalls++
					}
					return c.List(ctx, list, opts...)
				},
			}).
			Build()

		mgj := mocks.NewMockGenericJob(gomock.NewController(t))
		mgj.EXPECT().Object().Return(obj).AnyTimes()
		mgj.EXPECT().GVK().Return(gvk).AnyTimes()
		mgj.EXPECT().IsSuspended().Return(false).AnyTimes()
		mgj.EXPECT().IsActive().Return(true).AnyTimes()
		mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
		mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return([]kueue.PodSet{
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj(),
		}, nil).AnyTimes()

		rec := NewReconciler(cl, &utiltesting.EventRecorder{})
		if _, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, mgj); err != nil {
			t.Fatalf("ReconcileGenericJob failed: %v", err)
		}

		if listCalls != 1 {
			t.Errorf("Workload List calls = %d, want 1", listCalls)
		}

		gotSlice1 := &kueue.Workload{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(slice1), gotSlice1); err != nil {
			t.Fatalf("Get slice1 failed: %v", err)
		}
		if !workload.IsFinished(gotSlice1) {
			t.Error("expected surplus slice1 to be marked Finished")
		}

		var created *kueue.Workload
		list := &kueue.WorkloadList{}
		if err := cl.List(ctx, list, client.InNamespace("ns")); err != nil {
			t.Fatalf("List workloads failed: %v", err)
		}
		for i := range list.Items {
			w := &list.Items[i]
			if w.Name != slice1.Name && w.Name != slice2.Name {
				created = w
				break
			}
		}
		if created == nil {
			t.Fatal("expected a new replacement slice to be created")
		}
		if got := created.Annotations[workloadslicing.WorkloadSliceReplacementFor]; got != string(workload.Key(slice2)) {
			t.Errorf("WorkloadSliceReplacementFor = %q, want %q", got, workload.Key(slice2))
		}
		if got := created.Annotations[kueue.WorkloadSliceNameAnnotation]; got != "job-1" {
			t.Errorf("WorkloadSliceNameAnnotation = %q, want %q", got, "job-1")
		}
	})

	t.Run("suspended job with pending replacement reuses retained admitted slice without re-listing", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
		ctx, _ := utiltesting.ContextWithLog(t)

		obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(true).
			Parallelism(5).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj()
		admitted := utiltestingapi.MakeWorkload("job-1", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Creation(now.Add(-time.Minute)).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-1").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
				utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(2).Obj(),
			).Obj(), now.Add(-time.Minute)).
			AdmittedAt(true, now.Add(-time.Minute)).
			Obj()
		pending := utiltestingapi.MakeWorkload("job-2", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Creation(now).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-1").
			Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(admitted))).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj()).
			Obj()

		var listCalls int
		cl := utiltesting.NewClientBuilder().
			WithObjects(utiltesting.MakeNamespace("ns"), obj, admitted, pending).
			WithStatusSubresource(&kueue.Workload{}).
			WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*kueue.WorkloadList); ok {
						listCalls++
					}
					return c.List(ctx, list, opts...)
				},
			}).
			Build()

		mgj := mocks.NewMockGenericJob(gomock.NewController(t))
		mgj.EXPECT().Object().Return(obj).AnyTimes()
		mgj.EXPECT().GVK().Return(gvk).AnyTimes()
		mgj.EXPECT().IsSuspended().Return(true).AnyTimes()
		mgj.EXPECT().IsActive().Return(false).AnyTimes()
		mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
		mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return([]kueue.PodSet{
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Obj(),
		}, nil).AnyTimes()
		mgj.EXPECT().RunWithPodSetsInfo(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)

		rec := NewReconciler(cl, &utiltesting.EventRecorder{})
		if _, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, mgj); err != nil {
			t.Fatalf("ReconcileGenericJob failed: %v", err)
		}

		if listCalls != 1 {
			t.Errorf("Workload List calls = %d, want 1", listCalls)
		}
	})

	t.Run("incompatible slice applies cleanup before fallback suspension patch fails", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
		features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
		ctx, _ := utiltesting.ContextWithLog(t)

		errSuspend := errors.New("suspend patch failed")
		obj := testingjob.MakeJob("job", "ns").UID("job-uid").Queue("q").Suspend(false).
			Parallelism(5).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj()
		admitted := utiltestingapi.MakeWorkload("job-1", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Creation(now.Add(-time.Minute)).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-1").
			Annotation(kueueconstants.PartialPreemptionAnnotation, "true").
			PodSets(*utiltestingapi.MakePodSet("workers", 3).Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
				utiltestingapi.MakePodSetAssignment("workers").Count(3).Obj(),
			).Obj(), now.Add(-time.Minute)).
			AdmittedAt(true, now.Add(-time.Minute)).
			Obj()
		retainedCount := int32(1)
		admitted.Status.Admission.PodSetAssignments[0].PartialPreemption = &kueue.PodSetPartialPreemptionStatus{
			RetainedCount: &retainedCount,
		}
		replacement := utiltestingapi.MakeWorkload("job-2", "ns").
			ControllerReference(gvk, obj.Name, string(obj.UID)).
			Queue("q").
			Creation(now).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Annotation(kueue.WorkloadSliceNameAnnotation, "job-1").
			Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(admitted))).
			PodSets(*utiltestingapi.MakePodSet("workers", 5).Obj()).
			Obj()

		cl := utiltesting.NewClientBuilder().
			WithObjects(utiltesting.MakeNamespace("ns"), obj, admitted, replacement).
			WithStatusSubresource(&kueue.Workload{}).
			WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, o client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := o.(*batchv1.Job); ok {
						return errSuspend
					}
					return c.Patch(ctx, o, patch, opts...)
				},
			}).
			Build()

		mgj := mocks.NewMockGenericJob(gomock.NewController(t))
		mgj.EXPECT().Object().Return(obj).AnyTimes()
		mgj.EXPECT().GVK().Return(gvk).AnyTimes()
		mgj.EXPECT().IsSuspended().Return(false).AnyTimes()
		mgj.EXPECT().IsActive().Return(true).AnyTimes()
		mgj.EXPECT().Finished(gomock.Any()).Return("", false, false).AnyTimes()
		mgj.EXPECT().PodSets(gomock.Any(), gomock.Any()).Return([]kueue.PodSet{
			*utiltestingapi.MakePodSet("workers-renamed", 5).Obj(),
		}, nil).AnyTimes()
		mgj.EXPECT().Suspend().Do(func() {
			obj.Spec.Suspend = new(true)
		}).Times(1)
		mgj.EXPECT().RestorePodSetsInfo(gomock.Any(), gomock.Any()).Return(true).Times(1)

		rec := NewReconciler(cl, &utiltesting.EventRecorder{})
		_, err := rec.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, mgj)
		if !errors.Is(err, errSuspend) {
			t.Fatalf("ReconcileGenericJob error = %v, want %v", err, errSuspend)
		}

		gotReplacement := &kueue.Workload{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(replacement), gotReplacement); !apierrors.IsNotFound(err) {
			t.Errorf("withdrawn replacement slice should be deleted before fallback suspension fails, get error = %v", err)
		}
		gotAdmitted := &kueue.Workload{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(admitted), gotAdmitted); err != nil {
			t.Errorf("admitted slice should remain after failed suspension patch, get error = %v", err)
		}
	})
}
