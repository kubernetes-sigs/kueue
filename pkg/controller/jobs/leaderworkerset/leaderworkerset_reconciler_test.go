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

package leaderworkerset

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/disaggregatedset"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	utiltestingjobs "sigs.k8s.io/kueue/pkg/util/testingjobs"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingjobspod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
)

var (
	baseCmpOpts = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
	}
)

const (
	testNS  = "test-ns"
	testLWS = "test-lws"
	testSTS = "test-sts"
)

var (
	stsGVK = appsv1.SchemeGroupVersion.WithKind("StatefulSet")
)

func TestReconciler(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := reconcile.Request{Name: testLWS, Namespace: testNS}
	workloadUpdateErr := errors.New("workload update failed")
	nsGetErr := errors.New("failed to get namespace")
	unexpectedSTSListErr := errors.New("unexpected StatefulSet list")
	dsGVK := disaggregatedsetv1.SchemeGroupVersion.WithKind("DisaggregatedSet")
	deletingLWS := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj()
	deletingLWS.DeletionTimestamp = new(metav1.NewTime(now))
	deletingLWS.Finalizers = []string{"test-finalizer"}
	workloadName := GetWorkloadName(testLWS, testLWS, "0")
	invalidWorkloadCreateErr := apierrors.NewInvalid(
		schema.GroupKind{Group: kueue.Resource("workloads").Group, Kind: "Workload"},
		workloadName,
		field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), "bad", "invalid podSet")},
	)
	forbiddenWorkloadCreateErr := apierrors.NewForbidden(
		kueue.Resource("workloads"),
		workloadName,
		errors.New("preferred topology is not supported"),
	)
	transientWorkloadCreateErr := apierrors.NewServiceUnavailable("API server overloaded")

	const (
		maxEventMessageLength  = 1024
		truncatedMessageSuffix = " ..."
	)
	oversizedForbiddenWorkloadCreateErr := apierrors.NewForbidden(
		kueue.Resource("workloads"),
		workloadName,
		errors.New(strings.Repeat("x", maxEventMessageLength)),
	)
	oversizedMessage := fmt.Sprintf("Failed to create Workload: %v", oversizedForbiddenWorkloadCreateErr)
	truncatedOversizedMessage := oversizedMessage[:maxEventMessageLength-len(truncatedMessageSuffix)] + truncatedMessageSuffix

	cases := map[string]struct {
		featureGates                      map[featuregate.Feature]bool
		labelKeysToCopy                   sets.Set[string]
		annotationsToCopy                 sets.Set[string]
		disableManageJobsWithoutQueueName bool
		managedJobsNamespaceSelector      labels.Selector
		objects                           []client.Object
		leaderWorkerSet                   *leaderworkersetv1.LeaderWorkerSet
		statefulSets                      []appsv1.StatefulSet
		workloads                         []kueue.Workload
		pods                              []corev1.Pod
		workloadPriorityClasses           []kueue.WorkloadPriorityClass
		// staleWorkloadCache makes the reconciler list no Workloads, as a cache
		// that has not seen an earlier create would.
		staleWorkloadCache    bool
		forbidStatefulSetList bool
		nsGetErr              error
		workloadCreateErr     error
		wantLeaderWorkerSets  []leaderworkersetv1.LeaderWorkerSet
		wantWorkloads         []kueue.Workload
		wantPods              []corev1.Pod
		wantEvents            []utiltesting.EventRecord
		wantErr               error
	}{
		"should create prebuilt workload": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should copy configured labels into the created workload": {
			labelKeysToCopy: sets.New("toCopyKey"),
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Label("toCopyKey", "toCopyValue").
				Label("doNotCopyKey", "doNotCopyValue").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Label("toCopyKey", "toCopyValue").
					Label("doNotCopyKey", "doNotCopyValue").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Label("toCopyKey", "toCopyValue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should copy configured annotations into the created workload when CustomMetricLabels is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.CustomMetricLabels: false,
			},
			annotationsToCopy: sets.New("toCopyAnnotation"),
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation("toCopyAnnotation", "toCopyValue").
				Annotation("doNotCopyAnnotation", "doNotCopyValue").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation("toCopyAnnotation", "toCopyValue").
					Annotation("doNotCopyAnnotation", "doNotCopyValue").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation("toCopyAnnotation", "toCopyValue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should not fail when the workload cache has not seen an earlier create": {
			leaderWorkerSet:    leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			staleWorkloadCache: true,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Obj(),
			},
		},
		"should report invalid Workload creation error on the owning LeaderWorkerSet": {
			leaderWorkerSet:   leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			workloadCreateErr: invalidWorkloadCreateErr,
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantErr: invalidWorkloadCreateErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v", invalidWorkloadCreateErr),
				},
			},
		},
		"should report forbidden Workload creation error on the owning LeaderWorkerSet": {
			leaderWorkerSet:   leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			workloadCreateErr: forbiddenWorkloadCreateErr,
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantErr: forbiddenWorkloadCreateErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v", forbiddenWorkloadCreateErr),
				},
			},
		},
		"should report transient Workload creation error on the owning LeaderWorkerSet": {
			leaderWorkerSet:   leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			workloadCreateErr: transientWorkloadCreateErr,
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantErr: transientWorkloadCreateErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonFailedCreateWorkload,
					Message:   fmt.Sprintf("Failed to create Workload: %v", transientWorkloadCreateErr),
				},
			},
		},
		"should truncate an oversized Workload creation failure event message": {
			leaderWorkerSet:   leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			workloadCreateErr: oversizedForbiddenWorkloadCreateErr,
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantErr: oversizedForbiddenWorkloadCreateErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonFailedCreateWorkload,
					Message:   truncatedOversizedMessage,
				},
			},
		},
		"should create prebuilt workload with leader template": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Size(3).
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Size(3).
					LeaderTemplate(corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 2).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should create prebuilt workloads with leader template": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Replicas(2).
				Size(3).
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Replicas(2).
					Size(3).
					LeaderTemplate(corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 2).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj(),
					).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 2).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "1"),
					),
				},
			},
		},
		"should create prebuilt workload with custom annotations propagated to podsets": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Replicas(1).
				Size(3).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						"custom-leader-annotation":                  "leader-value",
						"leaderworkerset.sigs.k8s.io/template-hash": "12345",
					},
					Labels: map[string]string{
						"leaderworkerset.sigs.k8s.io/name":        testLWS,
						"leaderworkerset.sigs.k8s.io/group-index": "1",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						"custom-worker-annotation":                  "worker-value",
						"leaderworkerset.sigs.k8s.io/template-hash": "12345",
					},
					Labels: map[string]string{
						"leaderworkerset.sigs.k8s.io/name":        testLWS,
						"leaderworkerset.sigs.k8s.io/group-index": "1",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Replicas(1).
					Size(3).
					LeaderTemplate(corev1.PodTemplateSpec{
						Annotations: map[string]string{
							"custom-leader-annotation":                  "leader-value",
							"leaderworkerset.sigs.k8s.io/template-hash": "12345",
						},
						Labels: map[string]string{
							"leaderworkerset.sigs.k8s.io/name":        testLWS,
							"leaderworkerset.sigs.k8s.io/group-index": "1",
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					WorkerTemplate(corev1.PodTemplateSpec{
						Annotations: map[string]string{
							"custom-worker-annotation":                  "worker-value",
							"leaderworkerset.sigs.k8s.io/template-hash": "12345",
						},
						Labels: map[string]string{
							"leaderworkerset.sigs.k8s.io/name":        testLWS,
							"leaderworkerset.sigs.k8s.io/group-index": "1",
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							Annotations(map[string]string{"custom-leader-annotation": "leader-value"}).
							Labels(map[string]string{"leaderworkerset.sigs.k8s.io/name": testLWS}).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 2).
							Annotations(map[string]string{"custom-worker-annotation": "worker-value"}).
							Labels(map[string]string{"leaderworkerset.sigs.k8s.io/name": testLWS}).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should create prebuilt workload with required topology annotation": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Size(3).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Size(3).
					LeaderTemplate(corev1.PodTemplateSpec{
						Annotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					WorkerTemplate(corev1.PodTemplateSpec{
						Annotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Annotations(map[string]string{kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block"}).
							RequiredTopologyRequest("cloud.com/block").
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 2).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Annotations(map[string]string{kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block"}).
							RequiredTopologyRequest("cloud.com/block").
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should create prebuilt workload without topology request if TAS is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TopologyAwareScheduling: false,
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Size(3).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
						},
					},
				}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Size(3).
					LeaderTemplate(corev1.PodTemplateSpec{
						Annotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					WorkerTemplate(corev1.PodTemplateSpec{
						Annotations: map[string]string{
							kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block",
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "c", Image: utiltestingjobs.TestDefaultContainerImage},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Annotations(map[string]string{kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block"}).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 2).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Annotations(map[string]string{kueue.PodSetRequiredTopologyAnnotation: "cloud.com/block"}).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should create prebuilt workload with workload priority": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				WorkloadPriorityClass("high-priority").
				UID(testLWS).
				Obj(),
			workloadPriorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("high-priority").PriorityValue(5000).Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					WorkloadPriorityClass("high-priority").
					UID(testLWS).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					WorkloadPriorityClassRef("high-priority").
					Priority(5000).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		// Two replicas, and each component resolves the class for itself, so the
		// warning arrives once per component. The fix for #13820 collapses those
		// into a single resolution, and the event follows it.
		"should report a missing workload priority class when creating the workloads": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				WorkloadPriorityClass("missing-wpc").
				Replicas(2).
				UID(testLWS).
				Obj(),
			// missing-wpc is deliberately not created.
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					WorkloadPriorityClass("missing-wpc").
					Replicas(2).
					UID(testLWS).
					Obj(),
			},
			wantErr: cmpopts.AnyError,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonWorkloadPriorityClassNotFound,
					Message:   `WorkloadPriorityClass "missing-wpc" not found`,
				},
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonWorkloadPriorityClassNotFound,
					Message:   `WorkloadPriorityClass "missing-wpc" not found`,
				},
			},
		},
		// The label is changed on a set that already has Workloads, so the class
		// is resolved once for the whole set and the warning arrives once. Neither
		// Workload is rewritten.
		"should report a missing workload priority class when the label is changed": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				WorkloadPriorityClass("missing-wpc").
				Replicas(2).
				UID(testLWS).
				Obj(),
			workloadPriorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("existing-wpc").PriorityValue(1000).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("existing-wpc").
					Priority(1000).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("existing-wpc").
					Priority(1000).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					WorkloadPriorityClass("missing-wpc").
					Replicas(2).
					UID(testLWS).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("existing-wpc").
					Priority(1000).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("existing-wpc").
					Priority(1000).
					Obj(),
			},
			wantErr: cmpopts.AnyError,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonWorkloadPriorityClassNotFound,
					Message:   `WorkloadPriorityClass "missing-wpc" not found`,
				},
			},
		},
		// Workload 0 already names high-wpc but holds an old value of it. When
		// workload 1 moves to the class, workload 0 gets the current value too.
		"should give every workload the same priority when the label is changed": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				WorkloadPriorityClass("high-wpc").
				Replicas(2).
				UID(testLWS).
				Obj(),
			workloadPriorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("low-wpc").PriorityValue(100).Obj(),
				*utiltestingapi.MakeWorkloadPriorityClass("high-wpc").PriorityValue(1000).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("high-wpc").
					Priority(500).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("low-wpc").
					Priority(100).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					WorkloadPriorityClass("high-wpc").
					Replicas(2).
					UID(testLWS).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("high-wpc").
					Priority(1000).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("high-wpc").
					Priority(1000).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   fmt.Sprintf("Updated workload priority class: %s/%s", testNS, GetWorkloadName(testLWS, testLWS, "0")),
				},
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   fmt.Sprintf("Updated workload priority class: %s/%s", testNS, GetWorkloadName(testLWS, testLWS, "1")),
				},
			},
		},
		"should update the workload priority when the queue update fails": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				WorkloadPriorityClass("high-wpc").
				Obj(),
			workloadPriorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("low-wpc").PriorityValue(100).Obj(),
				*utiltestingapi.MakeWorkloadPriorityClass("high-wpc").PriorityValue(1000).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("low-wpc").
					Priority(100).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					WorkloadPriorityClass("high-wpc").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("high-wpc").
					Priority(1000).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantErr: workloadUpdateErr,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   fmt.Sprintf("Updated workload priority class: %s/%s", testNS, GetWorkloadName(testLWS, testLWS, "0")),
				},
			},
		},
		"should update the workload queue when the workload priority class is missing": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				WorkloadPriorityClass("missing-wpc").
				Obj(),
			workloadPriorityClasses: []kueue.WorkloadPriorityClass{
				*utiltestingapi.MakeWorkloadPriorityClass("existing-wpc").PriorityValue(1000).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("existing-wpc").
					Priority(1000).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					WorkloadPriorityClass("missing-wpc").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					WorkloadPriorityClassRef("existing-wpc").
					Priority(1000).
					Obj(),
			},
			wantErr: cmpopts.AnyError,
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonWorkloadPriorityClassNotFound,
					Message:   `WorkloadPriorityClass "missing-wpc" not found`,
				},
			},
		},
		"should update prebuilt workload if queue-name label is set": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantEvents: nil,
		},
		"should update tolerations on workload without quota reservation": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				LeaderTemplate(corev1.PodTemplateSpec{}).
				LeaderTemplateSpecToleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
				LeaderTemplateSpecToleration(corev1.Toleration{Key: "leader", Operator: corev1.TolerationOpExists}).
				WorkerTemplateSpecToleration(corev1.Toleration{Key: "worker", Operator: corev1.TolerationOpExists}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					LeaderTemplate(corev1.PodTemplateSpec{}).
					LeaderTemplateSpecToleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
					LeaderTemplateSpecToleration(corev1.Toleration{Key: "leader", Operator: corev1.TolerationOpExists}).
					WorkerTemplateSpecToleration(corev1.Toleration{Key: "worker", Operator: corev1.TolerationOpExists}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 1).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							Toleration(corev1.Toleration{Key: "old", Operator: corev1.TolerationOpExists}).
							Toleration(corev1.Toleration{Key: "leader", Operator: corev1.TolerationOpExists}).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 1).
							Toleration(corev1.Toleration{Key: "worker", Operator: corev1.TolerationOpExists}).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
		},
		"should update tolerations on workload with quota reservation": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				WorkerTemplateSpecToleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					WorkerTemplateSpecToleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Toleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
						Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"should not update tolerations on workload when the feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.AllowAddingPodTemplateTolerations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				WorkerTemplateSpecToleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					WorkerTemplateSpecToleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					Priority(0).
					Obj(),
			},
		},
		"should not update tolerations on workload of a MultiKueue remote leaderworkerset": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Label(kueue.MultiKueueOriginLabel, "origin").
				WorkerTemplateSpecToleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Label(kueue.MultiKueueOriginLabel, "origin").
					WorkerTemplateSpecToleration(corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					Priority(0).
					Obj(),
			},
		},
		"should update prebuilt workload if queue-name label is updated": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantEvents: nil,
		},
		"should atomically update prebuilt workload queue name and AdmissionGatedBy": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Queue("queue").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonUpdatedWorkload,
					Message:   `Updated workload AdmissionGatedBy to "example.com/controller1"`,
				},
			},
		},
		"should not persist workload metadata when the combined update fails": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantErr: workloadUpdateErr,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		// Simulates a scale-down (spec.Replicas=1) while status.Replicas=2 hasn't caught up yet.
		// During scale-down, the LWS controller updates status.Replicas asynchronously, so
		// there is a window where status.Replicas > spec.Replicas. Without isRollingUpdateWithSurge,
		// maxSurge > 0 alone would cause filterWorkloads to use stale status.Replicas, keeping the
		// excess workload in toUpdate instead of toDelete.
		"should delete excess workload on scale down with maxSurge configured but no active rolling update": {
			leaderWorkerSet: func() *leaderworkersetv1.LeaderWorkerSet {
				lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Replicas(1).Obj()
				lws.Status.Replicas = 2
				lws.Status.UpdatedReplicas = 1
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{
					MaxSurge: intstr.FromInt32(1),
				}
				return lws
			}(),
			wantLeaderWorkerSets: func() []leaderworkersetv1.LeaderWorkerSet {
				lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Replicas(1).Obj()
				lws.Status.Replicas = 2
				lws.Status.UpdatedReplicas = 1
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{
					MaxSurge: intstr.FromInt32(1),
				}
				return []leaderworkersetv1.LeaderWorkerSet{*lws}
			}(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
		},
		// During an active rolling update (UpdatedReplicas < spec.Replicas), surge workloads
		// must be kept. This, paired with the test above, proves that maxSurge > 0 alone is
		// not sufficient — the UpdatedReplicas check is needed to distinguish the two cases.
		"should keep surge workloads during active rolling update with maxSurge": {
			leaderWorkerSet: func() *leaderworkersetv1.LeaderWorkerSet {
				lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Replicas(2).Obj()
				lws.Status.Replicas = 3
				lws.Status.UpdatedReplicas = 1
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{
					MaxSurge: intstr.FromInt32(1),
				}
				return lws
			}(),
			wantLeaderWorkerSets: func() []leaderworkersetv1.LeaderWorkerSet {
				lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Replicas(2).Obj()
				lws.Status.Replicas = 3
				lws.Status.UpdatedReplicas = 1
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{
					MaxSurge: intstr.FromInt32(1),
				}
				return []leaderworkersetv1.LeaderWorkerSet{*lws}
			}(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "2"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "2"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
		},
		// LeaderWorkerSet documents maxSurge as an absolute number or a percentage of the
		// replicas at the start of the update, so the case above has to hold in both forms.
		"should keep surge workloads during active rolling update with a percentage maxSurge": {
			leaderWorkerSet: func() *leaderworkersetv1.LeaderWorkerSet {
				lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Replicas(2).Obj()
				lws.Status.Replicas = 3
				lws.Status.UpdatedReplicas = 1
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{
					MaxSurge: intstr.FromString("50%"),
				}
				return lws
			}(),
			wantLeaderWorkerSets: func() []leaderworkersetv1.LeaderWorkerSet {
				lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Replicas(2).Obj()
				lws.Status.Replicas = 3
				lws.Status.UpdatedReplicas = 1
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{
					MaxSurge: intstr.FromString("50%"),
				}
				return []leaderworkersetv1.LeaderWorkerSet{*lws}
			}(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "2"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "2"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
		},
		"should delete LeaderWorkerSet ownerReference from the redundant prebuilt workload": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "test-pod1", "test-pod1-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "1"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "test-pod2", "test-pod2-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					OwnerReference(gvk, testLWS, testLWS).
					OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "test-pod1", "test-pod1-uid").
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
		},
		"should create prebuilt workload with AdmissionGatedBy annotation": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should create prebuilt workload with multiple AdmissionGatedBy gates": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should not propagate AdmissionGatedBy annotation when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.AdmissionGatedBy: false,
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should not propagate WaitForPodsReadyAnnotation annotation to an existing workload nor emit an event when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: false,
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
		},
		"should warn about an invalid WaitForPodsReadyAnnotation annotation when nothing else changes on an existing workload": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":0}`).
				Obj(),
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":0}`).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeWarning,
					Reason:    jobframework.ReasonInvalidWaitForPodsReady,
					Message:   "Ignored invalid WaitForPodsReady annotation: timeoutSeconds must be greater than 0",
				},
			},
		},
		"should not propagate WaitForPodsReadyAnnotation annotation when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: false,
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
				Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should backfill queue-name on an already adopted pod": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			// Migration case: the pod was already adopted but carries a stale queue name,
			// because it came from a template the webhook never stamped.
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					Queue("old-queue").
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					KueueSchedulingGate().
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					Queue("queue").
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					KueueSchedulingGate().
					KueueFinalizer().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should not backfill queue-name on an ungated pod": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			// The pod is already ungated, so the pod webhook rejects a queue-name
			// change as immutable. Leave it alone: it is running and does not need it.
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					KueueFinalizer().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should set queue-name when adopting a pod without it": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				Queue("queue").
				Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			// Migration case: unlike the test above, this pod comes from a template the
			// webhook never stamped, so the reconciler sets the queue name while adopting
			// it instead of leaving the pod unlabelled for a later reconcile to backfill.
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					KueueSchedulingGate().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					Queue("queue").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					Queue("queue").
					GroupNameAnnotation(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadAnnotation(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					KueueSchedulingGate().
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							PodIndexLabel(new(leaderworkersetv1.WorkerIndexLabelKey)).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Name: testLWS, Namespace: testNS},
					EventType: corev1.EventTypeNormal,
					Reason:    jobframework.ReasonCreatedWorkload,
					Message: fmt.Sprintf(
						"Created Workload: %s/%s",
						testNS,
						GetWorkloadName(testLWS, testLWS, "0"),
					),
				},
			},
		},
		"should ungate pods if leaderworkerset is deleted": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: nil,
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: nil,
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: nil,
			wantWorkloads:        nil,
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					KueueFinalizer().
					Obj(),
			},
		},
		"should ungate pods if statefulSet is deleted": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets:    nil,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					KueueFinalizer().
					Obj(),
			},
		},
		"should keep gates on current revision pods during a statefulSet rollout": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					CurrentRevision("revision-1").
					UpdateRevision("revision-2").
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Gate(podconstants.SchedulingGateName).
					KueueFinalizer().
					Obj(),
			},
		},
		"should ignore succeeded pod": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					StatusPhase(corev1.PodSucceeded).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					StatusPhase(corev1.PodSucceeded).
					KueueFinalizer().
					Obj(),
			},
		},
		"should ignore failed pod": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					StatusPhase(corev1.PodFailed).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					StatusPhase(corev1.PodFailed).
					KueueFinalizer().
					Obj(),
			},
		},
		"should ignore deleted pod": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					DeletionTimestamp(now).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					DeletionTimestamp(now).
					KueueFinalizer().
					Obj(),
			},
		},
		"shouldn't set default values with managed-by-kueue label": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					ManagedByKueueLabel().
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					ManagedByKueueLabel().
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Obj(),
			},
		},
		"shouldn't set default values without group index label": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					KueueFinalizer().
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					KueueFinalizer().
					Obj(),
			},
		},
		"should set default values even if queue-name changed and workload has quota reservation": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("old-queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			// Normal case: the webhook stamped the queue name on the pod template, so the
			// pod already carries it when the reconciler adopts it.
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Queue("queue").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					Queue("queue").
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
		},
		// Leader pod doesn't have a leaderworkerset.sigs.k8s.io/leader-name annotation.
		"should set default values (worker template, leader pod)": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
		},
		// Worker pod has a leaderworkerset.sigs.k8s.io/leader-name annotation.
		"should set default values (worker template, worker pod)": {
			featureGates:    map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(leaderworkersetv1.LeaderPodNameAnnotationKey, "lws-0").
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(leaderworkersetv1.LeaderPodNameAnnotationKey, "lws-0").
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
		},
		// Leader pod doesn't have a leaderworkerset.sigs.k8s.io/leader-name annotation.
		"should set default values (leader+worker template, leader pod)": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:      "c",
								Image:     utiltestingjobs.TestDefaultContainerImage,
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
					},
				}).
				Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 0).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).
					LeaderTemplate(corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:      "c",
									Image:     utiltestingjobs.TestDefaultContainerImage,
									Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
								},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 0).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, leaderPodSetName).
					Obj(),
			},
		},
		// Worker pod has a leaderworkerset.sigs.k8s.io/leader-name annotation.
		"should set default values (leader+worker template, worker pod)": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:      "c",
								Image:     utiltestingjobs.TestDefaultContainerImage,
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
					},
				}).
				Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 0).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(leaderworkersetv1.LeaderPodNameAnnotationKey, "lws-0").
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).
					LeaderTemplate(corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:      "c",
									Image:     utiltestingjobs.TestDefaultContainerImage,
									Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
								},
							},
						},
					}).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(leaderPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
						*utiltestingapi.MakePodSet(workerPodSetName, 0).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj(),
					).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName(testLWS, testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName(testLWS, testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(leaderworkersetv1.LeaderPodNameAnnotationKey, "lws-0").
					Annotation(podconstants.RoleHashAnnotation, workerPodSetName).
					Obj(),
			},
		},
		"should set default values using origin UID in MultiKueue scenario": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).
				Label(kueue.MultiKueueOriginLabel, "origin1").
				Annotation(kueue.MultiKueueOriginUIDAnnotation, "origin-uid").
				Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("origin-uid", testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Annotation(kueue.MultiKueueOriginUIDAnnotation, "origin-uid").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName("origin-uid", testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					ManagedByKueueLabel().
					GroupNameLabel(GetWorkloadName("origin-uid", testLWS, "0")).
					GroupTotalCount("1").
					PrebuiltWorkloadLabel(GetWorkloadName("origin-uid", testLWS, "0")).
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Annotation(podconstants.GroupServingAnnotationKey, podconstants.GroupServingAnnotationValue).
					Annotation(podconstants.RoleHashAnnotation, string(kueue.DefaultPodSetName)).
					Obj(),
			},
		},
		"should not ungate pods without matching suspended-by-parent annotation when leaderworkerset is deleted": {
			leaderWorkerSet: nil,
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod-unannotated", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Gate(podconstants.SchedulingGateName).
					Obj(),
				*testingjobspod.MakePod("pod-disaggregatedset", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Gate(kueue.TopologySchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod-disaggregatedset", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Gate(kueue.TopologySchedulingGate).
					Obj(),
				*testingjobspod.MakePod("pod-unannotated", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
		},
		"should not ungate pods without matching suspended-by-parent annotation when statefulSet is deleted": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj(),
			statefulSets:    nil,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod-unannotated", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Gate(podconstants.SchedulingGateName).
					Obj(),
				*testingjobspod.MakePod("pod-disaggregatedset", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Gate(kueue.TopologySchedulingGate).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod-disaggregatedset", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Gate(kueue.TopologySchedulingGate).
					Obj(),
				*testingjobspod.MakePod("pod-unannotated", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
		},
		"should not adopt pods without matching suspended-by-parent annotation": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod-unannotated", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Gate(podconstants.SchedulingGateName).
					Obj(),
				*testingjobspod.MakePod("pod-disaggregatedset", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Queue("queue").Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "0"), testNS).
					JobUID(testLWS).
					OwnerReference(gvk, testLWS, testLWS).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					Annotation(constants.JobOwnerGVKAnnotation, gvk.String()).
					Annotation(constants.JobOwnerNameAnnotation, testLWS).
					Annotation(constants.ComponentWorkloadIndexAnnotation, "0").
					Queue("queue").
					Finalizers(kueue.ResourceInUseFinalizerName).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							RestartPolicy("").
							Image(utiltestingjobs.TestDefaultContainerImage).
							Obj()).
					Priority(0).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod-disaggregatedset", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
				*testingjobspod.MakePod("pod-unannotated", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
		},
		"should skip unmanaged leaderworkerset without queue name": {
			disableManageJobsWithoutQueueName: true,
			leaderWorkerSet:                   leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
		},
		"should skip unmanaged leaderworkerset when namespace selector does not match": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"managed": "true"}),
			objects: []client.Object{
				utiltesting.MakeNamespaceWrapper(testNS).Label("managed", "false").Obj(),
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
		},
		"should skip leaderworkerset owned by a managed disaggregatedset": {
			objects: []client.Object{
				testingds.MakeDisaggregatedSet("test-ds", testNS).UID("ds-uid").Queue("queue").Obj(),
			},
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
				UID(testLWS).
				OwnerReferenceWithUID("test-ds", dsGVK, "ds-uid").
				Obj(),
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
					UID(testLWS).
					OwnerReferenceWithUID("test-ds", dsGVK, "ds-uid").
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
		},
		"should skip deleting leaderworkerset": {
			leaderWorkerSet: deletingLWS.DeepCopy(),
			statefulSets: []appsv1.StatefulSet{
				*statefulset.MakeStatefulSet(testSTS, testNS).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Obj(),
			},
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*deletingLWS.DeepCopy(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Obj(),
			},
		},
		"should return error when determining if leaderworkerset is managed fails": {
			managedJobsNamespaceSelector: labels.SelectorFromSet(labels.Set{"managed": "true"}),
			nsGetErr:                     nsGetErr,
			leaderWorkerSet:              leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			wantLeaderWorkerSets: []leaderworkersetv1.LeaderWorkerSet{
				*leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).UID(testLWS).Obj(),
			},
			wantErr: nsGetErr,
		},
		"should not list statefulsets when leaderworkerset is deleted": {
			leaderWorkerSet:       nil,
			forbidStatefulSetList: true,
			pods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Gate(podconstants.SchedulingGateName).
					Gate(kueue.TopologySchedulingGate).
					Obj(),
			},
			wantPods: []corev1.Pod{
				*testingjobspod.MakePod("pod1", testNS).
					OwnerReference(testSTS, stsGVK).
					Label(leaderworkersetv1.SetNameLabelKey, testLWS).
					Label(leaderworkersetv1.GroupIndexLabelKey, "0").
					Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder(leaderworkersetv1.AddToScheme, disaggregatedsetv1.AddToScheme)
			staleWorkloadCache := tc.staleWorkloadCache
			clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Namespace); ok && tc.nsGetErr != nil {
						return tc.nsGetErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*kueue.Workload); ok && tc.workloadCreateErr != nil {
						return tc.workloadCreateErr
					}
					return c.Create(ctx, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*appsv1.StatefulSetList); ok && tc.forbidStatefulSetList {
						return unexpectedSTSListErr
					}
					if _, ok := list.(*kueue.WorkloadList); ok && staleWorkloadCache {
						return nil
					}
					return c.List(ctx, list, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					// Refuse a queueName change while quota is reserved, as the Workload CEL rule does.
					if wl, ok := obj.(*kueue.Workload); ok && errors.Is(tc.wantErr, workloadUpdateErr) {
						stored := &kueue.Workload{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(wl), stored); err != nil {
							return err
						}
						if workload.HasQuotaReservation(stored) && stored.Spec.QueueName != wl.Spec.QueueName {
							return workloadUpdateErr
						}
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			indexer := utiltesting.AsIndexer(clientBuilder)

			objs := make([]client.Object, 0, len(tc.objects)+len(tc.workloads)+len(tc.workloadPriorityClasses)+1)
			objs = append(objs, tc.objects...)
			if tc.leaderWorkerSet != nil {
				objs = append(objs, tc.leaderWorkerSet)
			}
			for _, sts := range tc.statefulSets {
				objs = append(objs, &sts)
			}
			for _, wl := range tc.workloads {
				objs = append(objs, &wl)
			}
			for _, pod := range tc.pods {
				objs = append(objs, &pod)
			}
			for _, wpc := range tc.workloadPriorityClasses {
				objs = append(objs, &wpc)
			}

			kClient := clientBuilder.WithObjects(objs...).Build()
			recorder := &utiltesting.EventRecorder{}
			integrationManager := newTestIntegrationManager(t)
			if err := disaggregatedset.RegisterIntegration(integrationManager); err != nil {
				t.Fatalf("RegisterIntegration(disaggregatedset) error = %v", err)
			}
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, FrameworkName, disaggregatedset.FrameworkName))

			reconciler, err := NewReconciler(ctx, kClient, indexer, recorder,
				jobframework.WithIntegrationManager(integrationManager),
				jobframework.WithManageJobsWithoutQueueName(!tc.disableManageJobsWithoutQueueName),
				jobframework.WithManagedJobsNamespaceSelector(tc.managedJobsNamespaceSelector),
				jobframework.WithLabelKeysToCopy(tc.labelKeysToCopy),
				jobframework.WithAnnotationsToCopy(tc.annotationsToCopy),
			)
			if err != nil {
				t.Errorf("Error creating the reconciler: %v", err)
			}

			_, err = reconciler.Reconcile(ctx, request)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Reconcile returned error (-want,+got):\n%s", diff)
			}
			// The checks below read the stored Workloads.
			staleWorkloadCache = false

			gotLeaderWorkerSets := &leaderworkersetv1.LeaderWorkerSetList{}
			if err := kClient.List(ctx, gotLeaderWorkerSets, client.InNamespace(request.Namespace)); err != nil {
				t.Fatalf("Could not list LeaderWorkerSets after reconcile: %v", err)
			}

			if diff := cmp.Diff(tc.wantLeaderWorkerSets, gotLeaderWorkerSets.Items, baseCmpOpts...); diff != "" {
				t.Errorf("LeaderWorkerSets after reconcile (-want,+got):\n%s", diff)
			}

			gotWorkloads := kueue.WorkloadList{}
			err = kClient.List(ctx, &gotWorkloads, client.InNamespace(request.Namespace))
			if err != nil {
				t.Fatalf("Could not get Workloads after reconcile: %v", err)
			}

			if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items, baseCmpOpts...); diff != "" {
				t.Errorf("Workloads after reconcile (-want,+got):\n%s", diff)
			}

			gotPods := corev1.PodList{}
			err = kClient.List(ctx, &gotPods, client.InNamespace(request.Namespace))
			if err != nil {
				t.Fatalf("Could not get Pods after reconcile: %v", err)
			}

			if diff := cmp.Diff(tc.wantPods, gotPods.Items, baseCmpOpts...); diff != "" {
				t.Errorf("Pods after reconcile (-want,+got):\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.SortSlices(utiltesting.SortEvents)); diff != "" {
				t.Errorf("Unexpected events (-want/+got):\n%s", diff)
			}
		})
	}
}

// TestReconcileWorkloadsDoesNotCancelTheOtherBranches pins that a failing
// branch leaves the others' context alone. The three hold disjoint sets of
// Workloads, and parallelize.Until checks for cancellation before each item,
// so under a derived context a delete that failed first could stop the create
// and update branches before they ran at all.
func TestReconcileWorkloadsDoesNotCancelTheOtherBranches(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	lws := leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).
		UID(testLWS).
		Replicas(1).
		Queue("lq").
		WorkloadPriorityClass("wpc").
		Obj()
	// Not among the names replicas=1 asks for, so the delete branch takes it.
	surplus := utiltestingapi.MakeWorkload(GetWorkloadName(testLWS, testLWS, "7"), testNS).
		JobUID(testLWS).
		OwnerReference(gvk, testLWS, testLWS).
		Obj()
	wpc := utiltestingapi.MakeWorkloadPriorityClass("wpc").PriorityValue(100).Obj()

	var (
		createReached = make(chan struct{})
		deleteFailed  = make(chan struct{})
		reachedOnce   sync.Once
		failedOnce    sync.Once
		cancelledHere atomic.Bool
		errNotOrdered = errors.New("the delete branch never failed")
		errDeleting   = errors.New("deleting the surplus workload")
	)

	clientBuilder := utiltesting.NewClientBuilder(leaderworkersetv1.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
		// The class lookup stands in for the create branch: it announces that
		// the branch is inside a work item, then waits for the delete to fail,
		// so a cancellation would have landed by the time it looks.
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isClass := obj.(*kueue.WorkloadPriorityClass); isClass {
				reachedOnce.Do(func() { close(createReached) })
				if !utiltesting.AwaitBranch(deleteFailed) {
					return errNotOrdered
				}
				if utiltesting.ObserveCancellation(ctx) {
					cancelledHere.Store(true)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, isWorkload := obj.(*kueue.Workload); isWorkload {
				if !utiltesting.AwaitBranch(createReached) {
					return errNotOrdered
				}
				failedOnce.Do(func() { close(deleteFailed) })
				return errDeleting
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	indexer := utiltesting.AsIndexer(clientBuilder)
	kClient := clientBuilder.WithObjects(lws, surplus, wpc).Build()

	reconciler, err := NewReconciler(ctx, kClient, indexer, &utiltesting.EventRecorder{})
	if err != nil {
		t.Fatalf("Creating the reconciler: %v", err)
	}
	_, err = reconciler.Reconcile(ctx, reconcile.Request{Name: testLWS, Namespace: testNS})
	if errors.Is(err, errNotOrdered) {
		t.Fatalf("Reconcile() error = %v, so the branches never interleaved and the ordering below was not exercised", err)
	}
	if !errors.Is(err, errDeleting) {
		t.Fatalf("Reconcile() error = %v, want %v", err, errDeleting)
	}
	if cancelledHere.Load() {
		t.Error("the create branch ran under a context the delete failure had cancelled")
	}
	// An uncancelled context is only half of it: the branch also has to have finished its work.
	created := &kueue.Workload{}
	if err := kClient.Get(ctx, types.NamespacedName{Name: GetWorkloadName(testLWS, testLWS, "0"), Namespace: testNS}, created); err != nil {
		t.Fatalf("Getting the Workload the create branch was to make: %v", err)
	}
	if created.Spec.Priority == nil || *created.Spec.Priority != 100 {
		t.Errorf("created Workload priority = %v, want the class value 100", created.Spec.Priority)
	}
}

func TestWorkloadPriorityClassHandlerCreate(t *testing.T) {
	cases := map[string]struct {
		leaderWorkerSet            *leaderworkersetv1.LeaderWorkerSet
		manageJobsWithoutQueueName bool
		wantRequests               []reconcile.Request
	}{
		"a LeaderWorkerSet with a queue name is enqueued": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("lq").WorkloadPriorityClass("high").Obj(),
			wantRequests:    []reconcile.Request{{Namespace: testNS, Name: testLWS}},
		},
		"a LeaderWorkerSet without a queue name is skipped": {
			leaderWorkerSet: leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).WorkloadPriorityClass("high").Obj(),
		},
		"a LeaderWorkerSet without a queue name is enqueued when Kueue manages those": {
			leaderWorkerSet:            leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).WorkloadPriorityClass("high").Obj(),
			manageJobsWithoutQueueName: true,
			wantRequests:               []reconcile.Request{{Namespace: testNS, Name: testLWS}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clientBuilder := utiltesting.NewClientBuilder(leaderworkersetv1.AddToScheme).WithObjects(tc.leaderWorkerSet)
			indexer := utiltesting.AsIndexer(clientBuilder)
			cl := clientBuilder.Build()
			reconciler, err := NewReconciler(ctx, cl, indexer, &utiltesting.EventRecorder{},
				jobframework.WithIntegrationManager(newTestIntegrationManager(t)),
				jobframework.WithManageJobsWithoutQueueName(tc.manageJobsWithoutQueueName),
			)
			if err != nil {
				t.Fatalf("Creating the reconciler: %v", err)
			}
			lwsReconciler := reconciler.(*Reconciler)
			h := jobframework.NewWorkloadPriorityClassHandler(cl, gvk, lwsReconciler.managedRequests)
			q := &utiltesting.MockTypedRateLimitingInterface{}

			h.Create(ctx, event.CreateEvent{Object: utiltestingapi.MakeWorkloadPriorityClass("high").Obj()}, q)

			if diff := cmp.Diff(tc.wantRequests, q.Items); diff != "" {
				t.Errorf("Unexpected reconcile requests (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestIsRollingUpdateWithSurge(t *testing.T) {
	cases := map[string]struct {
		maxSurge intstr.IntOrString
		want     bool
		wantErr  error
	}{
		"absolute":        {maxSurge: intstr.FromInt32(1), want: true},
		"absolute zero":   {maxSurge: intstr.FromInt32(0)},
		"percentage":      {maxSurge: intstr.FromString("30%"), want: true},
		"percentage all":  {maxSurge: intstr.FromString("100%"), want: true},
		"percentage zero": {maxSurge: intstr.FromString("0%")},
		"quoted number":   {maxSurge: intstr.FromString("2"), wantErr: errInvalidMaxSurge},
		"neither":         {maxSurge: intstr.FromString("some"), wantErr: errInvalidMaxSurge},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lws := &leaderworkersetv1.LeaderWorkerSet{}
			lws.Spec.Replicas = new(int32(4))
			lws.Status.UpdatedReplicas = 1
			lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &leaderworkersetv1.RollingUpdateConfiguration{MaxSurge: tc.maxSurge}
			got, err := isRollingUpdateWithSurge(lws)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("isRollingUpdateWithSurge() error (-want,+got):\n%s", diff)
			}
			if got != tc.want {
				t.Errorf("isRollingUpdateWithSurge() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSyncWorkload(t *testing.T) {
	baseWl := utiltestingapi.MakeWorkload("wl", testNS).
		Queue("queue").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj())
	toleration := corev1.Toleration{Key: "new", Operator: corev1.TolerationOpExists}

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		lws          *leaderworkersetv1.LeaderWorkerSet
		wl           *kueue.Workload
		wantResult   workloadSyncResult
		wantWl       *kueue.Workload
	}{
		"no changes": {
			lws:    leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").Obj(),
			wl:     baseWl.Clone().Obj(),
			wantWl: baseWl.Clone().Obj(),
		},
		"queue name changed": {
			lws:        leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("new-queue").Obj(),
			wl:         baseWl.Clone().Obj(),
			wantResult: workloadSyncResult{updated: true, queueNameUpdated: true},
			wantWl:     baseWl.Clone().Queue("new-queue").Obj(),
		},
		"tolerations added when feature gate is enabled": {
			lws:        leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").WorkerTemplateSpecToleration(toleration).Obj(),
			wl:         baseWl.Clone().Obj(),
			wantResult: workloadSyncResult{updated: true, tolerationsUpdated: true},
			wantWl: baseWl.Clone().
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Toleration(toleration).Obj()).
				Obj(),
		},
		"tolerations not synced when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.AllowAddingPodTemplateTolerations: false,
			},
			lws:    leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").WorkerTemplateSpecToleration(toleration).Obj(),
			wl:     baseWl.Clone().Obj(),
			wantWl: baseWl.Clone().Obj(),
		},
		"tolerations not synced on MultiKueue worker": {
			lws:    leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").Label(kueue.MultiKueueOriginLabel, "origin").WorkerTemplateSpecToleration(toleration).Obj(),
			wl:     baseWl.Clone().Obj(),
			wantWl: baseWl.Clone().Obj(),
		},
		"AdmissionGatedBy annotation changed when feature gate is enabled": {
			lws:        leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").Obj(),
			wl:         baseWl.Clone().Obj(),
			wantResult: workloadSyncResult{updated: true, admissionGatedByUpdated: true},
			wantWl:     baseWl.Clone().Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").Obj(),
		},
		"AdmissionGatedBy annotation not propagated when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.AdmissionGatedBy: false,
			},
			lws:    leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").Obj(),
			wl:     baseWl.Clone().Obj(),
			wantWl: baseWl.Clone().Obj(),
		},
		"WaitForPodsReady annotation synced when feature gate is enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			},
			lws:        leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			wl:         baseWl.Clone().Obj(),
			wantResult: workloadSyncResult{updated: true, waitForPodsReadyEvent: jobframework.WaitForPodsReadyEventUpdated},
			wantWl:     baseWl.Clone().WaitForPodsReady(&kueue.WaitForPodsReady{TimeoutSeconds: new(int64(30))}).Obj(),
		},
		"WaitForPodsReady annotation not synced when feature gate is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: false,
			},
			lws:    leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("queue").Annotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":30}`).Obj(),
			wl:     baseWl.Clone().Obj(),
			wantWl: baseWl.Clone().Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)

			lws := tc.lws.DeepCopy()
			wl := tc.wl.DeepCopy()
			got := syncWorkload(ctx, lws, wl)
			if diff := cmp.Diff(tc.wantResult, got, cmp.AllowUnexported(workloadSyncResult{})); diff != "" {
				t.Errorf("syncWorkload() result (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantWl, wl, baseCmpOpts...); diff != "" {
				t.Errorf("workload after syncWorkload() (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestReconcilerDeletePredicate(t *testing.T) {
	cases := map[string]struct {
		obj  client.Object
		want bool
	}{
		"managed LeaderWorkerSet": {
			obj:  leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Queue("lq").Obj(),
			want: true,
		},
		"unmanaged LeaderWorkerSet": {
			obj:  leaderworkerset.MakeLeaderWorkerSet(testLWS, testNS).Obj(),
			want: true,
		},
	}

	r := &Reconciler{}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := r.Delete(event.DeleteEvent{Object: tc.obj}); got != tc.want {
				t.Errorf("Reconciler.Delete() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStatefulSetHandler(t *testing.T) {
	labeledSTS := statefulset.MakeStatefulSet(testSTS, testNS).
		Label(leaderworkersetv1.SetNameLabelKey, testLWS).
		Obj()

	cases := map[string]struct {
		fire         func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request])
		wantRequests []reconcile.Request
	}{
		"delete StatefulSet with LeaderWorkerSet label enqueues after batch period": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Delete(ctx, event.DeleteEvent{Object: labeledSTS}, q)
			},
			wantRequests: []reconcile.Request{{Namespace: testNS, Name: testLWS}},
		},
		"delete StatefulSet without LeaderWorkerSet label is ignored": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Delete(ctx, event.DeleteEvent{Object: statefulset.MakeStatefulSet(testSTS, testNS).Obj()}, q)
			},
		},
		"delete StatefulSet with empty LeaderWorkerSet label is ignored": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Delete(ctx, event.DeleteEvent{
					Object: statefulset.MakeStatefulSet(testSTS, testNS).
						Label(leaderworkersetv1.SetNameLabelKey, "").
						Obj(),
				}, q)
			},
		},
		"delete non-StatefulSet object is ignored": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Delete(ctx, event.DeleteEvent{
					Object: testingjobspod.MakePod("pod1", testNS).
						Label(leaderworkersetv1.SetNameLabelKey, testLWS).
						Obj(),
				}, q)
			},
		},
		"create StatefulSet is ignored": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Create(ctx, event.CreateEvent{Object: labeledSTS}, q)
			},
		},
		"update StatefulSet is ignored": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Update(ctx, event.UpdateEvent{ObjectOld: labeledSTS, ObjectNew: labeledSTS}, q)
			},
		},
		"generic StatefulSet event is ignored": {
			fire: func(ctx context.Context, h handler.EventHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				h.Generic(ctx, event.GenericEvent{Object: labeledSTS}, q)
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				clock := testingclock.NewFakeClock(time.Now())
				q := workqueue.NewTypedRateLimitingQueueWithConfig(
					workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
					workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{Clock: clock},
				)
				defer q.ShutDown()

				tc.fire(ctx, &lwsStatefulSetHandler{}, q)
				synctest.Wait()
				if q.Len() != 0 {
					t.Fatal("StatefulSet event was not batched")
				}

				clock.Step(kueueconstants.UpdatesBatchPeriod)
				synctest.Wait()

				var got []reconcile.Request
				for q.Len() > 0 {
					req, _ := q.Get()
					got = append(got, req)
					q.Done(req)
				}
				if diff := cmp.Diff(tc.wantRequests, got, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected reconcile requests (-want,+got):\n%s", diff)
				}
			})
		})
	}
}
