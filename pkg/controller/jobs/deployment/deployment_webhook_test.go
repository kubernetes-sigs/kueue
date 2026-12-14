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

package deployment

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	admissionGatedByAnnotationsPath = field.NewPath("metadata", "annotations").Key(kueueconstants.AdmissionGatedByAnnotation)
)

func TestDefault(t *testing.T) {
	const (
		staleWFPR = `{"timeoutSeconds":60,"recoveryTimeoutSeconds":40}`
		validWFPR = `{"timeoutSeconds":20,"recoveryTimeoutSeconds":20}`
	)
	managedNamespace := utiltesting.MakeNamespaceWrapper("managed-ns").Label("managed", "true").Obj()
	unmanagedNamespace := utiltesting.MakeNamespace("unmanaged-ns")
	managedJobsNamespaceSelector := labels.SelectorFromSet(labels.Set{"managed": "true"})
	testCases := map[string]struct {
		initObjs                     []client.Object
		oldDeployment                *appsv1.Deployment
		deployment                   *appsv1.Deployment
		defaultLqExist               bool
		defaultWPCExist              bool
		manageJobsWithoutQueueName   bool
		managedJobsNamespaceSelector labels.Selector
		want                         *appsv1.Deployment
		featureGates                 map[featuregate.Feature]bool
	}{
		"deployment with queue in a namespace matching managedJobsNamespaceSelector": {
			initObjs:                     []client.Object{managedNamespace, unmanagedNamespace},
			managedJobsNamespaceSelector: managedJobsNamespaceSelector,
			deployment: testingdeployment.MakeDeployment("test-pod", managedNamespace.Name).
				Queue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", managedNamespace.Name).
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		// The Pod reconciler skips Pods in a namespace that managedJobsNamespaceSelector
		// doesn't match, so marking the Pod template as managed there would leave its
		// Pods gated forever.
		"deployment with queue in a namespace not matching managedJobsNamespaceSelector": {
			initObjs:                     []client.Object{managedNamespace, unmanagedNamespace},
			managedJobsNamespaceSelector: managedJobsNamespaceSelector,
			deployment: testingdeployment.MakeDeployment("test-pod", unmanagedNamespace.Name).
				Queue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", unmanagedNamespace.Name).
				Queue("test-queue").
				Obj(),
		},
		"deployment with queue in a namespace not matching managedJobsNamespaceSelector with manageJobsWithoutQueueName": {
			initObjs:                     []client.Object{managedNamespace, unmanagedNamespace},
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: managedJobsNamespaceSelector,
			deployment: testingdeployment.MakeDeployment("test-pod", unmanagedNamespace.Name).
				Queue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", unmanagedNamespace.Name).
				Queue("test-queue").
				Obj(),
		},
		"deployment without queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want:       testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"deployment with queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"deployment with queue and pod template spec queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("new-test-queue").
				PodTemplateSpecQueue("test-queue").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("new-test-queue").
				PodTemplateSpecQueue("new-test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"deployment without queue with pod template spec queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").PodTemplateSpecQueue("test-queue").Obj(),
			want:       testingdeployment.MakeDeployment("test-pod", "").PodTemplateSpecQueue("test-queue").Obj(),
		},
		"default lq is created, job doesn't have queue label": {
			defaultLqExist: true,
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				PodTemplateSpecManagedByKueue().
				Queue("default").
				PodTemplateSpecQueue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq is created, job has queue label": {
			defaultLqExist: true,
			deployment:     testingdeployment.MakeDeployment("test-pod", "").Queue("test-queue").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"default lq isn't created, job doesn't have queue label": {
			defaultLqExist: false,
			deployment:     testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Obj(),
		},
		"update of a not ready deployment sets the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				PodTemplateSpecManagedByKueue().
				Queue("default").
				PodTemplateSpecQueue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"update of a ready deployment without the queue-name label does not set the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			want:           testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
		},
		"update of a ready deployment without the queue-name label and an annotation update does not set the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			deployment: testingdeployment.MakeDeployment("test-pod", "default").
				SetAnnotation("example.com/touched", "true").
				ReadyReplicas(1).
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				SetAnnotation("example.com/touched", "true").
				ReadyReplicas(1).
				Obj(),
		},
		"update of a ready deployment that drops a non-default queue-name label does not set the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").Queue("foo").ReadyReplicas(1).Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			want:           testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
		},
		"update of a ready deployment that drops the default queue-name label sets the default LocalQueue": {
			defaultLqExist: true,
			oldDeployment:  testingdeployment.MakeDeployment("test-pod", "default").Queue("default").ReadyReplicas(1).Obj(),
			deployment:     testingdeployment.MakeDeployment("test-pod", "default").ReadyReplicas(1).Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "default").
				PodTemplateSpecManagedByKueue().
				Queue("default").
				PodTemplateSpecQueue("default").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				ReadyReplicas(1).
				Obj(),
		},
		"create sets the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			deployment:      testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				Obj(),
		},
		"update of a not ready deployment sets the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment:   testingdeployment.MakeDeployment("test-pod", "").Obj(),
			deployment:      testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				Obj(),
		},
		"update of a ready deployment without the priority class label does not set the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment:   testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			deployment:      testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			want:            testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
		},
		"update that marks a ready deployment as not ready does not set the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment:   testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			deployment:      testingdeployment.MakeDeployment("test-pod", "").Obj(),
			want:            testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"update of a ready deployment that drops the priority class label sets the default WorkloadPriorityClass": {
			defaultWPCExist: true,
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ReadyReplicas(1).
				Obj(),
			deployment: testingdeployment.MakeDeployment("test-pod", "").ReadyReplicas(1).Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
				ReadyReplicas(1).
				Obj(),
		},
		"deployment with queue and priority class": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
		},
		"deployment with queue, priority class and pod template spec queue, priority class": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("new-test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				PodTemplateSpecQueue("test-queue").
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("new-test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				PodTemplateSpecQueue("new-test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "new-test").
				Obj(),
		},
		"deployment without queue with pod template spec queue and priority class": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecQueue("test-queue").
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecQueue("test-queue").
				PodTemplateSpecLabel(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
		},
		"shouldn't propagate top-level annotation when no queue is set": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			want: testingdeployment.MakeDeployment("test-pod", "").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
		},
		"removes template-only annotation": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				PodTemplateAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				Obj(),
		},
		"syncs stale template annotation to updated top-level value": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, validWFPR).
				PodTemplateAnnotation(constants.WaitForPodsReadyAnnotation, staleWFPR).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			want: testingdeployment.MakeDeployment("test-pod", "").
				PodTemplateSpecManagedByKueue().
				Queue("test-queue").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, validWFPR).
				PodTemplateSpecQueue("test-queue").
				PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
				PodTemplateAnnotation(constants.WaitForPodsReadyAnnotation, validWFPR).
				Obj(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			if tc.oldDeployment != nil {
				ctx = utiltesting.ContextWithUpdateRequest(ctx, t, tc.oldDeployment)
			}
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "pod"))
			builder := utiltesting.NewClientBuilder().WithObjects(tc.initObjs...)
			if tc.defaultWPCExist {
				builder = builder.WithObjects(utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj())
			}
			cli := builder.Build()
			cqCache := schdcache.New(cli)
			queueManager := qcache.NewManagerForUnitTests(cli, cqCache)
			if tc.defaultLqExist {
				if err := queueManager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("default", "default").
					ClusterQueue("cluster-queue").
					Obj()); err != nil {
					t.Fatalf("failed to create default local queue: %s", err)
				}
			}
			w := &Webhook{
				integrationManager:           integrationManager,
				client:                       cli,
				queues:                       queueManager,
				manageJobsWithoutQueueName:   tc.manageJobsWithoutQueueName,
				managedJobsNamespaceSelector: tc.managedJobsNamespaceSelector,
			}

			if err := w.Default(ctx, tc.deployment); err != nil {
				t.Errorf("failed to set defaults for v1/deployment: %s", err)
			}
			if diff := cmp.Diff(tc.want, tc.deployment); len(diff) != 0 {
				t.Errorf("Default() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateCreate(t *testing.T) {
	testCases := map[string]struct {
		deployment   *appsv1.Deployment
		wantErr      error
		wantWarns    admission.Warnings
		featureGates map[featuregate.Feature]bool
	}{
		"without queue": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"valid queue name": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"invalid queue name": {
			deployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test/queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"AdmissionGatedBy annotation - single gate": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - trailing space": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space before comma": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate ,example.com/gate2").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - space after comma": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate, example.com/gate2").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - leading space": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, " example.com/gate").
				Obj(),
			wantErr: nil,
		},
		"AdmissionGatedBy annotation - multiple gates": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/a,not.example.com/b").
				Obj(),
			wantErr: nil,
		},
		"invalid AdmissionGatedBy annotation - not in subdomain/path format": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "this is an invalid value", `must be a domain-prefixed path (such as "acme.io/foo")`),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - duplicate gates": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "duplicates.are/invalid,duplicates.are/invalid").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "duplicates.are/invalid,duplicates.are/invalid", "duplicate gate name: duplicates.are/invalid"),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - gate name too long": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "cannot.be.too.long/"+strings.Repeat("but-this-is-too-long", 20)).
				Obj(),
			wantErr: field.ErrorList{
				field.TooLong(admissionGatedByAnnotationsPath, "", webhook.MaxGateNameLengthForAdmissionGatedBy),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in path component": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate name").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "gate name", utiltesting.InvalidPathMessage),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - space in domain component": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example .com/gate").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "example .com", utiltesting.InvalidRFC1123Message),
			}.ToAggregate(),
		},
		"invalid AdmissionGatedBy annotation - multiple gates with one containing space": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "valid.com/gate,invalid gate.com/controller").
				Obj(),
			wantErr: field.ErrorList{
				field.Invalid(admissionGatedByAnnotationsPath, "invalid gate.com", utiltesting.InvalidRFC1123Message),
			}.ToAggregate(),
		},
		"AdmissionGatedBy annotation with feature gate disabled - valid value": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/gate").
				Obj(),
			wantErr:      nil,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate disabled - invalid value": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "this is an invalid value").
				Obj(),
			wantErr:      nil,
			featureGates: map[featuregate.Feature]bool{features.AdmissionGatedBy: false},
		},
		"AdmissionGatedBy annotation with feature gate enabled - empty string": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "").
				Obj(),
			wantErr: nil,
		},
		"elastic job annotation is rejected on create": {
			deployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			builder := utiltesting.NewClientBuilder()
			client := builder.Build()

			w := &Webhook{client: client}

			ctx, _ := utiltesting.ContextWithLog(t)

			warns, err := w.ValidateCreate(ctx, tc.deployment)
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
	testCases := map[string]struct {
		oldDeployment *appsv1.Deployment
		newDeployment *appsv1.Deployment
		wantErr       error
		wantWarns     admission.Warnings
		featureGates  map[featuregate.Feature]bool
	}{
		"without queue (no changes)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
		},
		"without queue": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"with queue (no changes)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"with queue": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
		},
		"with queue (invalid)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test/queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test/queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"change queue (ready replicas)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue-new").
				ReadyReplicas(1).
				Obj(),
		},
		"add queue (ready replicas)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				ReadyReplicas(1).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
		},
		"delete queue (ready replicas)": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(1).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				ReadyReplicas(1).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/queue-name]",
				},
			}.ToAggregate(),
		},
		"update priority-class when suspended": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				Obj(),
		},
		"set priority-class when replicas ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(int32(1)).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				ReadyReplicas(int32(1)).
				Obj(),
		},
		"update priority-class when replicas ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				ReadyReplicas(int32(1)).
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				ReadyReplicas(int32(1)).
				Obj(),
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"delete priority-class when replicas ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(int32(1)).
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				ReadyReplicas(int32(1)).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/priority-class]",
				},
			}.ToAggregate(),
		},
		"set priority-class when replicas not ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"update priority-class when replicas not ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "new-test").
				Obj(),
			wantErr: field.ErrorList{}.ToAggregate(),
		},
		"delete priority-class when replicas not ready": {
			oldDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Label(constants.WorkloadPriorityClassLabel, "test").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-pod", "").
				Queue("test-queue").
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/priority-class]",
				},
			}.ToAggregate(),
		},
		"reject adding AdmissionGatedBy annotation after Deployment creation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationsPath, "cannot add admission gate after creation"),
			}.ToAggregate(),
		},
		"allow removing AdmissionGatedBy annotation with single gate": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			wantErr: nil,
		},
		"allow removing AdmissionGatedBy annotation with multiple gates": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			wantErr: nil,
		},
		"allow removing one gate from AdmissionGatedBy annotation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2").
				Obj(),
			wantErr: nil,
		},
		"reject injecting new gate in AdmissionGatedBy annotation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller3").
				Obj(),
			wantErr: field.ErrorList{
				field.Forbidden(admissionGatedByAnnotationsPath, "can only remove gates, not add new ones"),
			}.ToAggregate(),
		},
		"allow reordering gates in AdmissionGatedBy annotation": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller1,example.com/controller2").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(kueueconstants.AdmissionGatedByAnnotation, "example.com/controller2,example.com/controller1").
				Obj(),
			wantErr: nil,
		},
		"elastic job annotation is rejected on update": {
			oldDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				Obj(),
			newDeployment: testingdeployment.MakeDeployment("test-deployment", "default").
				Queue("queue").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: "metadata.annotations[" + workloadslicing.EnabledAnnotationKey + "]",
				},
			}.ToAggregate(),
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			builder := utiltesting.NewClientBuilder()
			client := builder.Build()

			w := &Webhook{client: client}

			ctx, _ := utiltesting.ContextWithLog(t)

			warns, err := w.ValidateUpdate(ctx, tc.oldDeployment, tc.newDeployment)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(warns, tc.wantWarns); diff != "" {
				t.Errorf("Expected different list of warnings (-want,+got):\n%s", diff)
			}
		})
	}
}

func newTestIntegrationManager(t *testing.T) *jobframework.IntegrationManager {
	t.Helper()
	manager := jobframework.NewIntegrationManager()
	if err := RegisterIntegration(manager); err != nil {
		t.Fatalf("RegisterIntegration() error = %v", err)
	}
	return manager
}
