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

package jobframework

import (
	"context"
	"errors"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	utiltestingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
)

func TestWorkloadShouldBeSuspended(t *testing.T) {
	integrationManager := newDefaultsIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job"))
	managedNamespace := utiltesting.MakeNamespaceWrapper("managed-ns").Label(corev1.LabelMetadataName, "managed-ns").Obj()
	unmanagedNamespace := utiltesting.MakeNamespaceWrapper("unmanaged-ns").Label(corev1.LabelMetadataName, "unmanaged-ns").Obj()
	parent := utiltestingjob.MakeJob("parent", managedNamespace.Name).UID("parent").Queue("default").Obj()
	ls := utiltestingapi.MakeManagedJobsNamespaceSelector().MatchExpressions(
		utiltestingapi.MakeMatchExpression().
			Key(corev1.LabelMetadataName).
			Operator(metav1.LabelSelectorOpNotIn).
			Values(unmanagedNamespace.Name).
			Obj(),
	).Obj()
	namespaceSelector, _ := metav1.LabelSelectorAsSelector(ls)

	cases := map[string]struct {
		obj                        client.Object
		manageJobsWithoutQueueName bool
		tolerateDeleting           bool
		wantSuspend                bool
		wantErr                    error
		skipAncestorGateOff        bool
	}{
		"job with queue name ": {
			obj:                        utiltestingjob.MakeJob("test-job", managedNamespace.Name).Queue("default").Obj(),
			manageJobsWithoutQueueName: false,
			wantSuspend:                true,
		},
		"job with queue name manageJobs": {
			obj:                        utiltestingjob.MakeJob("test-job", managedNamespace.Name).Queue("default").Obj(),
			manageJobsWithoutQueueName: true,
			wantSuspend:                true,
		},
		"job without queue name": {
			obj:                        utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			manageJobsWithoutQueueName: false,
			wantSuspend:                false,
		},
		"job without queue name with manageJobs": {
			obj:                        utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			manageJobsWithoutQueueName: true,
			wantSuspend:                true,
		},
		"job without queue name but with managed parent with manageJobs": {
			obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
				OwnerReference(parent.Name, batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			manageJobsWithoutQueueName: true,
			wantSuspend:                false,
		},
		"job with ownerReference to a deleted known parent while terminating (GC teardown)": {
			obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
				OwnerReference("nonexistent-parent", batchv1.SchemeGroupVersion.WithKind("Job")).
				DeletionTimestamp(time.Now()).
				Finalizers("batch.kubernetes.io/job-tracking").
				Obj(),
			manageJobsWithoutQueueName: true,
			tolerateDeleting:           true,
			// With WithDeletingObjectTolerance (webhook call sites), the suspend check is
			// skipped entirely for an object that is being deleted, so the missing parent
			// is never looked up and no suspend is defaulted.
			wantSuspend: false,
		},
		"job with ownerReference to a deleted known parent while terminating, without tolerance": {
			obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
				OwnerReference("nonexistent-parent", batchv1.SchemeGroupVersion.WithKind("Job")).
				DeletionTimestamp(time.Now()).
				Finalizers("batch.kubernetes.io/job-tracking").
				Obj(),
			manageJobsWithoutQueueName: true,
			// Without WithDeletingObjectTolerance (reconciler predicates), a missing owner
			// fails hard even for a terminating object and even with the gate enabled.
			wantErr: ErrWorkloadOwnerNotFound,
		},
		"job with ownerReference to a deleted known parent while terminating, gate disabled": {
			obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
				OwnerReference("nonexistent-parent", batchv1.SchemeGroupVersion.WithKind("Job")).
				DeletionTimestamp(time.Now()).
				Finalizers("batch.kubernetes.io/job-tracking").
				Obj(),
			manageJobsWithoutQueueName: true,
			tolerateDeleting:           true,
			skipAncestorGateOff:        true,
			// With SkipAncestorCheckForDeletedWorkloads disabled, the previous behavior is
			// restored: a missing owner fails hard even for a terminating object.
			wantErr: ErrWorkloadOwnerNotFound,
		},
		"job with ownerReference to a missing parent while not terminating (cache lag)": {
			obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
				OwnerReference("nonexistent-parent", batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			manageJobsWithoutQueueName: true,
			wantErr:                    ErrWorkloadOwnerNotFound,
		},
		"job without queue name with manageJobs with feature disabled": {
			obj:                        utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			manageJobsWithoutQueueName: true,
			wantSuspend:                true,
		},
		"job without queue name with manageJobs in unmanaged ns": {
			obj:                        utiltestingjob.MakeJob("test-job", unmanagedNamespace.Name).Obj(),
			manageJobsWithoutQueueName: true,
			wantSuspend:                false,
		},
	}

	for tcName, tc := range cases {
		t.Run(tcName, func(t *testing.T) {
			builder := utiltesting.NewClientBuilder()
			builder.WithObjects(managedNamespace, unmanagedNamespace, tc.obj, parent)
			client := builder.Build()
			ctx, _ := utiltesting.ContextWithLog(t)

			features.SetFeatureGateDuringTest(t, features.SkipAncestorCheckForDeletedWorkloads, !tc.skipAncestorGateOff)
			var opts []WorkloadShouldBeSuspendedOption
			if tc.tolerateDeleting {
				opts = append(opts, WithDeletingObjectTolerance(true))
			}
			suspend, err := integrationManager.WorkloadShouldBeSuspended(ctx, tc.obj, client, tc.manageJobsWithoutQueueName, namespaceSelector, opts...)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Unexpected error: got %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && suspend != tc.wantSuspend {
				t.Errorf("Unexpected result: got %v wanted %v", suspend, tc.wantSuspend)
			}
		})
	}
}

func TestApplyDefaultLocalQueue(t *testing.T) {
	integrationManager := newDefaultsIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job"))
	managedNamespace := utiltesting.MakeNamespaceWrapper("managed-ns").Label(corev1.LabelMetadataName, "managed-ns").Obj()
	unmanagedNamespace := utiltesting.MakeNamespaceWrapper("unmanaged-ns").Label(corev1.LabelMetadataName, "unmanaged-ns").Obj()
	ls := utiltestingapi.MakeManagedJobsNamespaceSelector().MatchExpressions(
		utiltestingapi.MakeMatchExpression().
			Key(corev1.LabelMetadataName).
			Operator(metav1.LabelSelectorOpNotIn).
			Values(unmanagedNamespace.Name).
			Obj(),
	).Obj()
	namespaceSelector, _ := metav1.LabelSelectorAsSelector(ls)

	cases := map[string]struct {
		job            *batchv1.Job
		wantQueueLabel string
	}{
		"job in managed namespace gets default queue label": {
			job:            utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			wantQueueLabel: "default",
		},
		"job in unmanaged namespace does not get default queue label": {
			job:            utiltestingjob.MakeJob("test-job", unmanagedNamespace.Name).Obj(),
			wantQueueLabel: "",
		},
		"job in managed namespace with existing queue label is not overwritten": {
			job:            utiltestingjob.MakeJob("test-job", managedNamespace.Name).Queue("other").Obj(),
			wantQueueLabel: "other",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			builder := utiltesting.NewClientBuilder()
			builder.WithObjects(managedNamespace, unmanagedNamespace)
			cl := builder.Build()
			ctx, _ := utiltesting.ContextWithLog(t)

			defaultQueueExist := func(ns string) bool {
				return true
			}

			if err := integrationManager.ApplyDefaultLocalQueue(ctx, cl, tc.job, defaultQueueExist, namespaceSelector); err != nil {
				t.Fatalf("ApplyDefaultLocalQueue() returned error: %v", err)
			}

			got := tc.job.Labels[constants.QueueLabel]
			if got != tc.wantQueueLabel {
				t.Errorf("queue label: got %q, want %q", got, tc.wantQueueLabel)
			}
		})
	}
}

func TestApplyDefaultWorkloadPriorityClass(t *testing.T) {
	integrationManager := newDefaultsIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job"))
	managedNamespace := utiltesting.MakeNamespaceWrapper("managed-ns").Label(corev1.LabelMetadataName, "managed-ns").Obj()
	unmanagedNamespace := utiltesting.MakeNamespaceWrapper("unmanaged-ns").Label(corev1.LabelMetadataName, "unmanaged-ns").Obj()
	parent := utiltestingjob.MakeJob("parent", managedNamespace.Name).UID("parent").Queue("default").Obj()
	unmanagedNsSelector := utiltestingapi.MakeManagedJobsNamespaceSelector().MatchExpressions(
		utiltestingapi.MakeMatchExpression().
			Key(corev1.LabelMetadataName).
			Operator(metav1.LabelSelectorOpNotIn).
			Values(unmanagedNamespace.Name).
			Obj(),
	).Obj()

	defaultWPC := &kueue.WorkloadPriorityClass{
		Name:  constants.DefaultWorkloadPriorityClassName,
		Value: 100,
	}
	wpcBoomErr := errors.New("boom: workload priority class")
	nsBoomErr := errors.New("boom: namespace")

	cases := map[string]struct {
		job          client.Object
		wpcObjects   []client.Object
		featureGates map[featuregate.Feature]bool
		// Nil where the case exercises a framework configured without a selector.
		namespaceSelector      *metav1.LabelSelector
		wantPriorityClassLabel string
		wantErr                error
	}{
		"feature gate enabled, no label, default WPC exists": {
			job:                    utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: constants.DefaultWorkloadPriorityClassName,
		},
		"feature gate disabled, no label, default WPC exists": {
			job:                    utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			featureGates:           map[featuregate.Feature]bool{features.WorkloadPriorityClassDefaulting: false},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "",
		},
		"feature gate enabled, label already set": {
			job:                    utiltestingjob.MakeJob("test-job", managedNamespace.Name).WorkloadPriorityClass("high").Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "high",
		},
		"feature gate enabled, no label, default WPC does not exist": {
			job:                    utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			wpcObjects:             nil,
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "",
		},
		"feature gate enabled, owner managed by kueue": {
			job: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
				OwnerReference(parent.Name, batchv1.SchemeGroupVersion.WithKind("Job")).
				Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "",
		},
		"feature gate enabled, job in unmanaged namespace": {
			job:                    utiltestingjob.MakeJob("test-job", unmanagedNamespace.Name).Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "",
		},
		"feature gate enabled, no namespace selector configured": {
			job:                    utiltestingjob.MakeJob("test-job", unmanagedNamespace.Name).Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			wantPriorityClassLabel: constants.DefaultWorkloadPriorityClassName,
		},
		"feature gate enabled, default WorkloadPriorityClass lookup fails": {
			job:                    utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "",
			wantErr:                wpcBoomErr,
		},
		"feature gate enabled, namespace lookup fails": {
			job:                    utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			wpcObjects:             []client.Object{defaultWPC},
			namespaceSelector:      unmanagedNsSelector,
			wantPriorityClassLabel: "",
			wantErr:                nsBoomErr,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().WithObjects(managedNamespace, unmanagedNamespace)
			if len(tc.wpcObjects) > 0 {
				builder = builder.WithObjects(tc.wpcObjects...)
			}
			builder = builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isWPC := obj.(*kueue.WorkloadPriorityClass); isWPC && errors.Is(tc.wantErr, wpcBoomErr) {
						return wpcBoomErr
					} else if _, isNS := obj.(*corev1.Namespace); isNS && errors.Is(tc.wantErr, nsBoomErr) {
						return nsBoomErr
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			})
			k8sClient := builder.Build()
			// Left nil rather than converted: LabelSelectorAsSelector(nil) is
			// labels.Nothing(), which is not what an unconfigured selector means.
			var namespaceSelector labels.Selector
			if tc.namespaceSelector != nil {
				var err error
				namespaceSelector, err = metav1.LabelSelectorAsSelector(tc.namespaceSelector)
				if err != nil {
					t.Fatalf("Failed to parse namespace selector: %v", err)
				}
			}
			if err := integrationManager.ApplyDefaultWorkloadPriorityClass(ctx, k8sClient, tc.job, namespaceSelector); !errors.Is(err, tc.wantErr) {
				t.Fatalf("ApplyDefaultWorkloadPriorityClass() error = %v, want %v", err, tc.wantErr)
			}
			got := tc.job.GetLabels()[constants.WorkloadPriorityClassLabel]
			if got != tc.wantPriorityClassLabel {
				t.Errorf("unexpected priority class label: got %q, want %q", got, tc.wantPriorityClassLabel)
			}
		})
	}
}

func newDefaultsIntegrationManager(t *testing.T) *IntegrationManager {
	t.Helper()
	manager := NewIntegrationManager()
	if err := manager.RegisterIntegration("batch/job", IntegrationCallbacks{
		GVK:           batchv1.SchemeGroupVersion.WithKind("Job"),
		NewReconciler: testNewReconciler,
		SetupWebhook:  testSetupWebhook,
		JobType:       &batchv1.Job{},
	}); err != nil {
		t.Fatalf("RegisterIntegration() error = %v", err)
	}
	return manager
}

type shouldManageTestJob struct {
	GenericJob
	obj  client.Object
	skip bool
}

func (j *shouldManageTestJob) Object() client.Object     { return j.obj }
func (j *shouldManageTestJob) Skip(context.Context) bool { return j.skip }

func TestShouldManageJob(t *testing.T) {
	integrationManager := newDefaultsIntegrationManager(t)
	t.Cleanup(integrationManager.EnableIntegrationsForTest(t, "batch/job"))
	managedNamespace := utiltesting.MakeNamespaceWrapper("managed-ns").Label(corev1.LabelMetadataName, "managed-ns").Obj()
	unmanagedNamespace := utiltesting.MakeNamespaceWrapper("unmanaged-ns").Label(corev1.LabelMetadataName, "unmanaged-ns").Obj()
	parent := utiltestingjob.MakeJob("parent", managedNamespace.Name).UID("parent").Queue("default").Obj()
	ls := utiltestingapi.MakeManagedJobsNamespaceSelector().MatchExpressions(
		utiltestingapi.MakeMatchExpression().
			Key(corev1.LabelMetadataName).
			Operator(metav1.LabelSelectorOpNotIn).
			Values(unmanagedNamespace.Name).
			Obj(),
	).Obj()
	namespaceSelector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil {
		t.Fatalf("LabelSelectorAsSelector() error = %v", err)
	}

	cases := map[string]struct {
		job                        *shouldManageTestJob
		manageJobsWithoutQueueName bool
		wantManaged                bool
	}{
		"job with queue name in managed ns": {
			job: &shouldManageTestJob{
				obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).Queue("default").Obj(),
			},
			wantManaged: true,
		},
		"job with queue name in unmanaged ns": {
			job: &shouldManageTestJob{
				obj: utiltestingjob.MakeJob("test-job", unmanagedNamespace.Name).Queue("default").Obj(),
			},
			wantManaged: false,
		},
		"job without queue name when manageAll is false": {
			job: &shouldManageTestJob{
				obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			},
			wantManaged: false,
		},
		"job without queue name in managed ns when manageAll is true": {
			job: &shouldManageTestJob{
				obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).Obj(),
			},
			manageJobsWithoutQueueName: true,
			wantManaged:                true,
		},
		"job without queue name in unmanaged ns when manageAll is true": {
			job: &shouldManageTestJob{
				obj: utiltestingjob.MakeJob("test-job", unmanagedNamespace.Name).Obj(),
			},
			manageJobsWithoutQueueName: true,
			wantManaged:                false,
		},
		"job with managed ancestor": {
			job: &shouldManageTestJob{
				obj: utiltestingjob.MakeJob("test-job", managedNamespace.Name).
					Queue("default").
					OwnerReference(parent.Name, batchv1.SchemeGroupVersion.WithKind("Job")).
					Obj(),
			},
			wantManaged: false,
		},
		"job skipped via JobWithSkip": {
			job: &shouldManageTestJob{
				obj:  utiltestingjob.MakeJob("test-job", managedNamespace.Name).Queue("default").Obj(),
				skip: true,
			},
			wantManaged: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cli := utiltesting.NewClientBuilder().WithObjects(managedNamespace, unmanagedNamespace, parent, tc.job.obj).Build()
			ctx, _ := utiltesting.ContextWithLog(t)

			got, err := integrationManager.ShouldManageJob(ctx, tc.job, cli, tc.manageJobsWithoutQueueName, namespaceSelector)
			if err != nil {
				t.Fatalf("ShouldManageJob() unexpected error: %v", err)
			}
			if got != tc.wantManaged {
				t.Errorf("ShouldManageJob() = %v, want %v", got, tc.wantManaged)
			}
		})
	}
}
