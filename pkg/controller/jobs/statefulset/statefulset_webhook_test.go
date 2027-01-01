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

package statefulset

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/appwrapper"
	"sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	"sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingappwrapper "sigs.k8s.io/kueue/pkg/util/testingjobs/appwrapper"
	testingleaderworkerset "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	admissionGatedByAnnotationsPath = field.NewPath("metadata", "annotations").Key(kueueconstants.AdmissionGatedByAnnotation)
)

func TestDefault(t *testing.T) {
	defaultWPC := utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj()
	testCases := map[string]struct {
		initObjs                   []client.Object
		oldStatefulSet             *appsv1.StatefulSet
		statefulset                *appsv1.StatefulSet
		manageJobsWithoutQueueName bool
		defaultLqExist             bool
		enableIntegrations         []string
		want                       *appsv1.StatefulSet
	}{
		"statefulset without queue with manageJobsWithoutQueueName": {
			enableIntegrations:         []string{"pod"},
			manageJobsWithoutQueueName: true,
			initObjs:                   []client.Object{utiltesting.MakeNamespace("test-ns")},
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "test-ns").
				Replicas(10).
				Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "test-ns").
				Replicas(10).
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"statefulset with queue": {
			enableIntegrations: []string{"pod"},
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "").
				Replicas(10).
				Queue("test-queue").
				Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Replicas(10).
				Queue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"statefulset managed by another framework": {
			enableIntegrations: []string{"pod"},
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "").
				Replicas(10).
				Queue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Replicas(10).
				Queue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				Obj(),
		},
		"statefulset with queue and priority class": {
			enableIntegrations: []string{"pod"},
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "").
				Replicas(10).
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Replicas(10).
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"statefulset without replicas": {
			enableIntegrations: []string{"pod"},
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "").
				Queue("test-queue").
				Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Queue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "default").Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "default").
				Queue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "").Queue("test-queue").Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Queue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
			want:           testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
		},
		"update of a not ready statefulset sets the default LocalQueue": {
			defaultLqExist: true,
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "default").Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "default").Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "default").
				Queue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"update of a ready statefulset without the queue-name label does not set the default LocalQueue": {
			defaultLqExist: true,
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "default").ReadyReplicas(1).Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "default").ReadyReplicas(1).Obj(),
			want:           testingstatefulset.MakeStatefulSet("test-pod", "default").ReadyReplicas(1).Obj(),
		},
		"update of a ready statefulset that drops a non-default queue-name label does not set the default LocalQueue": {
			defaultLqExist: true,
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "default").Queue("foo").ReadyReplicas(1).Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "default").ReadyReplicas(1).Obj(),
			want:           testingstatefulset.MakeStatefulSet("test-pod", "default").ReadyReplicas(1).Obj(),
		},
		"update of a ready statefulset that drops the default queue-name label sets the default LocalQueue": {
			defaultLqExist: true,
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "default").Queue("default").ReadyReplicas(1).Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "default").ReadyReplicas(1).Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "default").
				Queue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				ReadyReplicas(1).
				Obj(),
		},
		"create sets the default WorkloadPriorityClass": {
			initObjs:    []client.Object{defaultWPC},
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				Obj(),
		},
		"update of a not ready statefulset sets the default WorkloadPriorityClass": {
			initObjs:       []client.Object{defaultWPC},
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				Obj(),
		},
		"update of a ready statefulset without the priority class label does not set the default WorkloadPriorityClass": {
			initObjs:       []client.Object{defaultWPC},
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "").ReadyReplicas(1).Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "").ReadyReplicas(1).Obj(),
			want:           testingstatefulset.MakeStatefulSet("test-pod", "").ReadyReplicas(1).Obj(),
		},
		"update that marks a ready statefulset as not ready does not set the default WorkloadPriorityClass": {
			initObjs:       []client.Object{defaultWPC},
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "").ReadyReplicas(1).Obj(),
			statefulset:    testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
			want:           testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
		},
		"update of a ready statefulset that drops the priority class label sets the default WorkloadPriorityClass": {
			initObjs: []client.Object{defaultWPC},
			oldStatefulSet: testingstatefulset.MakeStatefulSet("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ReadyReplicas(1).
				Obj(),
			statefulset: testingstatefulset.MakeStatefulSet("test-pod", "").ReadyReplicas(1).Obj(),
			want: testingstatefulset.MakeStatefulSet("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ReadyReplicas(1).
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, tc.enableIntegrations...))
			ctx, _ := utiltesting.ContextWithLog(t)
			if tc.oldStatefulSet != nil {
				ctx = utiltesting.ContextWithUpdateRequest(ctx, t, tc.oldStatefulSet)
			}

			builder := utiltesting.NewClientBuilder().WithObjects(tc.initObjs...)
			cli := builder.Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}

			w := &Webhook{
				integrationManager:         integrationManager,
				client:                     cli,
				manageJobsWithoutQueueName: tc.manageJobsWithoutQueueName,
				queues:                     queueManager,
			}

			if err := w.Default(ctx, tc.statefulset); err != nil {
				t.Errorf("failed to set defaults for v1/statefulset: %s", err)
			}
			if diff := cmp.Diff(tc.want, tc.statefulset); len(diff) != 0 {
				t.Errorf("Default() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	testCases := map[string]struct {
		objs         []runtime.Object
		sts          *appsv1.StatefulSet
		wantErr      error
		wantWarns    admission.Warnings
		featureGates map[featuregate.Feature]bool
	}{
		"without queue": {
			sts: testingstatefulset.MakeStatefulSet("test-pod", "").Obj(),
		},
		"valid queue name": {
			sts: testingstatefulset.MakeStatefulSet("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"invalid queue name": {
			sts: testingstatefulset.MakeStatefulSet("test-pod", "").
				Queue("test/queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"statefulset managed by another framework": {
			sts: testingstatefulset.MakeStatefulSet("test-pod", "").
				Queue("test/queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				Obj(),
		},
		"AdmissionGatedBy annotation - single gate": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - trailing space": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space before comma": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ,example.com/gate2").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space after comma": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate, example.com/gate2").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - leading space": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, " example.com/gate").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - multiple gates": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/a,not.example.com/b").
				Obj(),
			wantErr: nil,
		},
		"invalid AdmissionGatedBy annotation - not in subdomain/path format": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "this is an invalid value", `must be a domain-prefixed path (such as "acme.io/foo")`),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - duplicate gates": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "duplicates.are/invalid,duplicates.are/invalid").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "duplicates.are/invalid,duplicates.are/invalid", "duplicate gate name: duplicates.are/invalid"),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - gate name too long": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "cannot.be.too.long/"+strings.Repeat("but-this-is-too-long", 20)).
				Obj(),
			wantErr: field.ErrorList{
				field.TooLong(admissionGatedByAnnotationsPath, "", webhook.MaxGateNameLengthForAdmissionGatedBy),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in path component": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate name").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "gate name", utiltesting.InvalidPathMessage),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in domain component": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example .com/gate").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "example .com", utiltesting.InvalidRFC1123Message),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - multiple gates with one containing space": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "valid.com/gate,invalid gate.com/controller").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "invalid gate.com", utiltesting.InvalidRFC1123Message),
			}.ToAggregate(),
		},
		"AdmissionGatedBy annotation with feature gate disabled - valid value": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").
				Obj(),
			wantErr:      nil,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate disabled - invalid value": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantErr:      nil,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate enabled - empty string": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "").
				Obj(),
			wantErr: nil,
		},
		"elastic job annotation is rejected": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
		"unconstrained topology false with required topology": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "false").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations",
				},
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetUnconstrainedTopologyAnnotation + "]",
				},
			}.ToAggregate(),
			featureGates: map[featuregate.Feature]bool{
				features.TASRejectFalseUnconstrainedTopology: true,
			},
		},
		"multi-layer slices that do not evenly divide the replicas are rejected": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetSliceRequiredTopologyConstraintsAnnotation + "]",
				},
			}.ToAggregate(),
		},
		"slice size greater than the replicas is rejected": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetSliceSizeAnnotation + "]",
				},
			}.ToAggregate(),
		},
		"slice size is not checked when TAS is disabled": {
			sts: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
		"slice size is not checked for the leader StatefulSet of a LeaderWorkerSet inside an AppWrapper": {
			objs: []runtime.Object{
				testingappwrapper.MakeAppWrapper("test-aw", "test-ns").
					UID("test-aw").
					Queue("test-queue").
					Obj(),
				testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "test-ns").
					UID("test-lws").
					Size(4).
					OwnerReference("test-aw", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
					Obj(),
			},
			sts: testingstatefulset.MakeStatefulSet("test-lws", "test-ns").
				Queue("test-queue").
				OwnerReference("test-lws", leaderworkersetv1.GroupVersion.WithKind("LeaderWorkerSet")).
				Replicas(1).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "pod", appwrapper.FrameworkName, leaderworkerset.FrameworkName))
			builder := utiltesting.NewClientBuilder(awv1beta2.AddToScheme, leaderworkersetv1.AddToScheme).
				WithRuntimeObjects(tc.objs...)
			client := builder.Build()
			w := &Webhook{integrationManager: integrationManager, client: client}
			ctx, _ := utiltesting.ContextWithLog(t)
			warns, err := w.ValidateCreate(ctx, tc.sts)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(warns, tc.wantWarns); diff != "" {
				t.Errorf("Expected different list of warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	now := time.Now()
	testCases := map[string]struct {
		integrations []string
		objs         []runtime.Object
		oldObj       *appsv1.StatefulSet
		newObj       *appsv1.StatefulSet
		// failLimitRangeList makes listing the LimitRanges fail, as before the cache of the manager starts.
		failLimitRangeList bool
		wantErr            error
		featureGates       map[featuregate.Feature]bool
	}{
		"no changes": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:        "queue1",
					podconstants.GroupNameLabel: "group1",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{
								constants.QueueLabel: "queue1",
							},
						},
					},
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:        "queue1",
					podconstants.GroupNameLabel: "group1",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{
								constants.QueueLabel: "queue1",
							},
						},
					},
				},
			},
			wantErr: nil,
		},
		"change in queue label": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue-new").
				Obj(),
		},
		"change in queue label with quota reserved but no ready replicas": {
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload(GetWorkloadName("test-uid", "test-sts"), "test-ns").
					Queue("test-queue").
					Admission(&kueue.Admission{ClusterQueue: "cluster-queue"}).
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue-new").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: queueNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"change in queue label with quota reserved in legacy workload when fallback enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableStatefulSetWorkloadNameFallback: false,
			},
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload(GetWorkloadName("", "test-sts"), "test-ns").
					Queue("test-queue").
					Admission(&kueue.Admission{ClusterQueue: "cluster-queue"}).
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue-new").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: queueNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"change in queue label with quota reserved in legacy workload when fallback disabled (default)": {
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload(GetWorkloadName("", "test-sts"), "test-ns").
					Queue("test-queue").
					Admission(&kueue.Admission{ClusterQueue: "cluster-queue"}).
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionTrue,
					}).
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue-new").
				Obj(),
		},
		"change in queue label after quota released": {
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload(GetWorkloadName("test-uid", "test-sts"), "test-ns").
					Queue("test-queue").
					Conditions(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
					}).
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-uid").
				Queue("test-queue-new").
				Obj(),
		},
		"change in queue label (ReadyReplicas > 0)": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue-new").
				ReadyReplicas(1).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: queueNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"set queue label": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Obj(),
		},
		"set queue label (ReadyReplicas > 0)": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				ReadyReplicas(1).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: queueNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"delete queue name": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: queueNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"statefulset managed by another framework": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "test-framework").
				Obj(),
		},
		"change in priority class label when suspended": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority1",
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority2",
				},
			},
		},
		"set in priority class label when replicas ready": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel: "queue1",
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: int32(1),
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority2",
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: int32(1),
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: priorityClassNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"change in priority class label when replicas ready": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority1",
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: int32(1),
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority2",
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: int32(1),
				},
			},
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"delete in priority class label when replicas ready": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority1",
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: int32(1),
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel: "queue1",
				},
				Status: appsv1.StatefulSetStatus{
					ReadyReplicas: int32(1),
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: priorityClassNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"set in priority class label when replicas not ready": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel: "queue1",
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority2",
				},
			},
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"change in priority class label when replicas not ready": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority1",
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority2",
				},
			},
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"delete in priority class label when replicas not ready": {
			oldObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel:                 "queue1",
					constants.WorkloadPriorityClassLabel: "priority1",
				},
			},
			newObj: &appsv1.StatefulSet{
				Labels: map[string]string{
					constants.QueueLabel: "queue1",
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: priorityClassNameLabelPath.String(),
				},
			}.ToAggregate(),
		},
		"change in replicas (scale down to zero)": {
			oldObj: &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
				},
			},
			newObj: &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(0)),
				},
			},
		},
		"change in replicas (scale up from zero)": {
			oldObj: &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(0)),
				},
			},
			newObj: &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(3)),
				},
			},
		},
		"change in replicas (scale up while the previous scaling operation is still in progress)": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(0).
				StatusReplicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				StatusReplicas(1).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},
		"change in replicas (scale up)": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(4).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},

		"change in replicas (scale up without queue-name while the previous scaling operation is still in progress)": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(0).
				StatusReplicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(3).
				StatusReplicas(1).
				Obj(),
		},
		"change in replicas (scale up without queue-name)": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(4).
				Obj(),
		},
		"change in replicas (scale up with AppWrapper ownerReference while the previous scaling operation is still in progress)": {
			integrations: []string{appwrapper.FrameworkName},
			objs: []runtime.Object{
				testingappwrapper.MakeAppWrapper("test-app-wrapper", "test-ns").
					UID("test-app-wrapper").
					Queue("test-queue").
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(0).
				StatusReplicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				OwnerReference("test-app-wrapper", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
				Queue("test-queue").
				Replicas(3).
				StatusReplicas(1).
				Obj(),
		},
		"change in replicas (scale up with AppWrapper ownerReference)": {
			integrations: []string{appwrapper.FrameworkName},
			objs: []runtime.Object{
				testingappwrapper.MakeAppWrapper("test-app-wrapper", "test-ns").
					UID("test-app-wrapper").
					Queue("test-queue").
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				OwnerReference("test-app-wrapper", awv1beta2.GroupVersion.WithKind(awv1beta2.AppWrapperKind)).
				Queue("test-queue").
				Replicas(4).
				Obj(),
		},
		"change in replicas (scale up with LeaderWorkerSet ownerReference while the previous scaling operation is still in progress)": {
			integrations: []string{leaderworkerset.FrameworkName},
			objs: []runtime.Object{
				testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "test-ns").
					UID("test-lws").
					Queue("test-queue").
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(0).
				StatusReplicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				OwnerReference("test-lws", leaderworkersetv1.GroupVersion.WithKind("LeaderWorkerSet")).
				Queue("test-queue").
				Replicas(3).
				StatusReplicas(1).
				Obj(),
		},
		"change in replicas (scale up with LeaderWorkerSet ownerReference)": {
			integrations: []string{leaderworkerset.FrameworkName},
			objs: []runtime.Object{
				testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "test-ns").
					UID("test-lws").
					Queue("test-queue").
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				OwnerReference("test-lws", leaderworkersetv1.GroupVersion.WithKind("LeaderWorkerSet")).
				Queue("test-queue").
				Replicas(4).
				Obj(),
		},
		"attempt to change resources in container": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Template(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:      "c",
								Image:     "pause:0.1.1",
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
						InitContainers: []corev1.Container{
							{
								Name:      "ic",
								Image:     "pause:0.1.1",
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
					},
				}).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Template(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: "pause:0.1.1",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("1"),
									},
								},
							},
						},
						InitContainers: []corev1.Container{
							{
								Name:      "ic",
								Image:     "pause:0.1.1",
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: podSpecPath.Child("containers").Index(0).Child("resources", "requests").String(),
				},
			}.ToAggregate(),
		},
		"attempt to change resources in init container": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Template(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:      "c",
								Image:     "pause:0.1.1",
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
						InitContainers: []corev1.Container{
							{
								Name:      "ic",
								Image:     "pause:0.1.1",
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
					},
				}).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Template(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: "pause:0.1.1",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("1"),
									},
								},
							},
						},
						InitContainers: []corev1.Container{
							{
								Name:      "ic",
								Image:     "pause:0.1.1",
								Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{}},
							},
						},
					},
				}).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: podSpecPath.Child("containers").Index(0).Child("resources", "requests").String(),
				},
			}.ToAggregate(),
		},
		"attempt to add a limit of a resource that the container does not request": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"attempt to remove a limit of a resource that the container does not request": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"attempt to raise the limit of an init container above the largest container request": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceLimit(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceLimit(corev1.ResourceCPU, "2").Obj()).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"attempt to change an init container into a sidecar container": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"allow changing the limit of a resource that the container requests": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceCPU, "2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceCPU, "3").
				Obj(),
		},
		"allow changing the limit of an init container that stays below the largest container request": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "2").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceLimit(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "2").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceLimit(corev1.ResourceCPU, "1500m").Obj()).
				Obj(),
		},
		"attempt to add a pod-level limit of a resource that the pod does not request": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceMemory, "4Gi").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"allow changing a pod-level limit of a resource that the pod requests": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceCPU, "6").
				Obj(),
		},
		"attempt to raise a pod-level limit of a resource that the container requests": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "6").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"allow changing an init container into a sidecar container under a pod-level limit": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
				Obj(),
		},
		"allow raising the limit of a resource that the container does not request under a higher pod-level limit": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Limit(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Limit(corev1.ResourceCPU, "3").
				PodLevelLimit(corev1.ResourceCPU, "4").
				Obj(),
		},
		"allow adding a limit of a resource that the container does not request when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
		},
		"allow removing a limit of a resource that the container does not request when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
		},
		"allow raising the limit of an init container above the largest container request when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceLimit(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceLimit(corev1.ResourceCPU, "2").Obj()).
				Obj(),
		},
		"allow changing an init container into a sidecar container when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("ic").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
				Obj(),
		},
		"allow adding a pod-level limit of a resource that the pod does not request when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelRequest(corev1.ResourceCPU, "2").
				PodLevelLimit(corev1.ResourceMemory, "4Gi").
				Obj(),
		},
		"allow raising a pod-level limit of a resource that the pod does not request when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceMemory, "4Gi").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				PodLevelLimit(corev1.ResourceMemory, "8Gi").
				Obj(),
		},
		"allow changing the image without listing the LimitRanges": {
			failLimitRangeList: true,
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Image("new-image", nil).
				Obj(),
		},
		"listing the LimitRanges fails when a limit changes": {
			failLimitRangeList: true,
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
			wantErr: &ctrlcache.ErrCacheNotStarted{},
		},
		"allow adding a limit that equals the LimitRange default request of a resource that the container does not request": {
			objs: []runtime.Object{
				utiltesting.MakeLimitRange("limits", "test-ns").WithValue("DefaultRequest", corev1.ResourceMemory, "1Gi").Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "1Gi").
				Obj(),
		},
		"attempt to add a limit above the LimitRange default request of a resource that the container does not request": {
			objs: []runtime.Object{
				utiltesting.MakeLimitRange("limits", "test-ns").WithValue("DefaultRequest", corev1.ResourceMemory, "1Gi").Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceMemory, "2Gi").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: podSpecPath.String(),
				},
			}.ToAggregate(),
		},
		"scale up from zero blocked by existing workload": {
			objs: []runtime.Object{
				utiltestingapi.MakeWorkload(GetWorkloadName("test-uid", "test-statefulset"), "test-ns").Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-statefulset", "test-ns").
				UID("test-uid").
				Queue("test-queue").
				Replicas(0).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-statefulset", "test-ns").
				UID("test-uid").
				Queue("test-queue").
				Replicas(3).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: replicasPath.String(),
				},
			}.ToAggregate(),
		},
		"scale up from zero allowed when workload does not exist": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-sts-uid").
				Queue("test-queue").
				Replicas(0).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				UID("test-sts-uid").
				Queue("test-queue").
				Replicas(3).
				Obj(),
		},
		"reject adding AdmissionGatedBy annotation after StatefulSet creation": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationsPath, "cannot add admission gate after creation"),
			}.ToAggregate(),
		},
		"allow removing AdmissionGatedBy annotation with single gate": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Obj(),
			wantErr: nil,
		},
		"allow removing AdmissionGatedBy annotation with multiple gates": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Obj(),
			wantErr: nil,
		},
		"allow removing one gate from AdmissionGatedBy annotation": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
				Obj(),
			wantErr: nil,
		},
		"reject injecting new gate in AdmissionGatedBy annotation": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller3").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationsPath, "can only remove gates, not add new ones"),
			}.ToAggregate(),
		},
		"allow reordering gates in AdmissionGatedBy annotation": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2,example.com/controller1").
				Obj(),
			wantErr: nil,
		},
		"elastic job annotation is rejected on update": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "default").
				Queue("queue").
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
		"adding conflicting TAS annotations is rejected": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations",
				},
			}.ToAggregate(),
		},
		"correcting invalid TAS annotations is accepted": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
		},
		"adding multi-layer slices that do not evenly divide the replicas is rejected": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetSliceRequiredTopologyConstraintsAnnotation + "]",
				},
			}.ToAggregate(),
		},
		"increasing the slice size above the replicas is rejected": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "3").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetSliceSizeAnnotation + "]",
				},
			}.ToAggregate(),
		},
		"scaling up from zero with invalid slices is rejected": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(0).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetSliceRequiredTopologyConstraintsAnnotation + "]",
				},
			}.ToAggregate(),
		},
		"adding a queue name with invalid slices is rejected": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "spec.template.metadata.annotations[" + kueue.PodSetSliceRequiredTopologyConstraintsAnnotation + "]",
				},
			}.ToAggregate(),
		},
		"removing a finalizer with unchanged invalid slices is accepted": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				Finalizers(metav1.FinalizerDeleteDependents).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(3).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
		},
		"removing a finalizer while terminating is accepted when the queue name is defaulted": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(3).
				DeletionTimestamp(now).
				Finalizers(metav1.FinalizerDeleteDependents).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("default").
				Replicas(3).
				DeletionTimestamp(now).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
		},
		"removing a finalizer while terminating is accepted when the queue name is defaulted and SkipAncestorCheckForDeletedWorkloads is disabled": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Replicas(3).
				DeletionTimestamp(now).
				Finalizers(metav1.FinalizerDeleteDependents).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("default").
				Replicas(3).
				DeletionTimestamp(now).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.SkipAncestorCheckForDeletedWorkloads: false},
		},
		"scaling down to zero with multi-layer slices is accepted": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(4).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Replicas(0).
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2},{"topology":"kubernetes.io/hostname","size":1}]`).
				Obj(),
		},
		"slice size is not checked when scaling the leader StatefulSet of a LeaderWorkerSet without a queue name": {
			integrations: []string{leaderworkerset.FrameworkName},
			objs: []runtime.Object{
				testingleaderworkerset.MakeLeaderWorkerSet("test-lws", "test-ns").
					UID("test-lws").
					Size(4).
					Obj(),
			},
			oldObj: testingstatefulset.MakeStatefulSet("test-lws", "test-ns").
				OwnerReference("test-lws", leaderworkersetv1.GroupVersion.WithKind("LeaderWorkerSet")).
				Replicas(1).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-lws", "test-ns").
				OwnerReference("test-lws", leaderworkersetv1.GroupVersion.WithKind("LeaderWorkerSet")).
				Replicas(2).
				PodTemplateAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				PodTemplateAnnotation(kueue.PodSetSliceSizeAnnotation, "4").
				Obj(),
		},
		"conflicting TAS annotations are accepted when TAS is disabled": {
			oldObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				Obj(),
			newObj: testingstatefulset.MakeStatefulSet("test-sts", "test-ns").
				Queue("test-queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				PodTemplateAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, tc.integrations...))

			clientBuilder := utiltesting.NewClientBuilder(awv1beta2.AddToScheme, leaderworkersetv1.AddToScheme).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithRuntimeObjects(tc.objs...)
			if tc.failLimitRangeList {
				clientBuilder = clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*corev1.LimitRangeList); ok {
							return &ctrlcache.ErrCacheNotStarted{}
						}
						return c.List(ctx, list, opts...)
					},
				})
			}
			client := clientBuilder.Build()

			wh := &Webhook{
				integrationManager: integrationManager,
				client:             client,
			}

			ctx, _ := utiltesting.ContextWithLog(t)
			warns, err := wh.ValidateUpdate(ctx, tc.oldObj, tc.newObj)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(admission.Warnings(nil), warns); diff != "" {
				t.Errorf("Unexpected warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func newTestIntegrationManager(t *testing.T) *jobframework.IntegrationManager {
	t.Helper()
	manager := jobframework.NewIntegrationManager()
	for _, registerIntegration := range []func(*jobframework.IntegrationManager) error{
		RegisterIntegration,
		appwrapper.RegisterIntegration,
		leaderworkerset.RegisterIntegration,
		pod.RegisterIntegration,
	} {
		if err := registerIntegration(manager); err != nil {
			t.Fatalf("RegisterIntegration() error = %v", err)
		}
	}
	return manager
}
