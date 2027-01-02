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
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	"go.uber.org/mock/gomock"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	mocks "sigs.k8s.io/kueue/internal/mocks/controller/jobframework"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/limitrange"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	testPath = field.NewPath("spec")
)

func TestValidateQueueNameUpdate(t *testing.T) {
	lookupErr := errors.New("quota lookup failed")
	queuePath := field.NewPath("metadata", "labels").Key(constants.QueueLabel)
	testCases := map[string]struct {
		oldQueueName    kueue.LocalQueueName
		newQueueName    kueue.LocalQueueName
		isSuspended     bool
		reserved        bool
		lookupErr       error
		wantLookupCalls int
		wantErrs        field.ErrorList
	}{
		"unchanged queue while suspended": {
			oldQueueName: "old", newQueueName: "old", isSuspended: true, reserved: true, lookupErr: lookupErr,
		},
		"unchanged queue while running": {
			oldQueueName: "old", newQueueName: "old", reserved: true, lookupErr: lookupErr,
		},
		"unchanged empty queue": {
			isSuspended: true, lookupErr: lookupErr,
		},
		"ready replicas prevent change": {
			oldQueueName: "old", newQueueName: "new", lookupErr: lookupErr,
			wantErrs: field.ErrorList{field.Invalid(queuePath, kueue.LocalQueueName("new"), apivalidation.FieldImmutableErrorMsg)},
		},
		"removing queue is forbidden": {
			oldQueueName: "old", isSuspended: true, lookupErr: lookupErr,
			wantErrs: field.ErrorList{field.Invalid(queuePath, kueue.LocalQueueName(""), apivalidation.FieldImmutableErrorMsg)},
		},
		"unreserved workload permits change": {
			oldQueueName: "old", newQueueName: "new", isSuspended: true, wantLookupCalls: 1,
		},
		"reserved workload prevents change": {
			oldQueueName: "old", newQueueName: "new", isSuspended: true, reserved: true, wantLookupCalls: 1,
			wantErrs: field.ErrorList{field.Invalid(queuePath, kueue.LocalQueueName("new"), apivalidation.FieldImmutableErrorMsg)},
		},
		"setting queue without quota reservation": {
			newQueueName: "new", isSuspended: true, wantLookupCalls: 1,
		},
		"setting queue with quota reservation": {
			newQueueName: "new", isSuspended: true, reserved: true, wantLookupCalls: 1,
			wantErrs: field.ErrorList{field.Invalid(queuePath, kueue.LocalQueueName("new"), apivalidation.FieldImmutableErrorMsg)},
		},
		"lookup error is returned": {
			oldQueueName: "old", newQueueName: "new", isSuspended: true, lookupErr: lookupErr, wantLookupCalls: 1,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			lookupCalls := 0
			gotErrs, err := jobframework.ValidateQueueNameUpdate(tc.oldQueueName, tc.newQueueName, tc.isSuspended, func() (bool, error) {
				lookupCalls++
				return tc.reserved, tc.lookupErr
			})
			var wantErr error
			if tc.wantLookupCalls > 0 {
				wantErr = tc.lookupErr
			}
			if !errors.Is(err, wantErr) {
				t.Errorf("Unexpected lookup error: got %v, want %v", err, wantErr)
			}
			if lookupCalls != tc.wantLookupCalls {
				t.Errorf("Unexpected lookup calls: got %d, want %d", lookupCalls, tc.wantLookupCalls)
			}
			if diff := cmp.Diff(tc.wantErrs, gotErrs); diff != "" {
				t.Errorf("Unexpected validation errors (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateImmutablePodSpec(t *testing.T) {
	testCases := map[string]struct {
		newPodSpec   *corev1.PodSpec
		oldPodSpec   *corev1.PodSpec
		in           workload.AdjustmentInputs
		featureGates map[featuregate.Feature]bool
		wantErr      field.ErrorList
	}{
		"add container": {
			oldPodSpec: &corev1.PodSpec{},
			newPodSpec: &corev1.PodSpec{Containers: []corev1.Container{{Image: "busybox"}}},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("containers").String(),
				},
			},
		},
		"remove container": {
			oldPodSpec: &corev1.PodSpec{Containers: []corev1.Container{{Image: "busybox"}}},
			newPodSpec: &corev1.PodSpec{},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("containers").String(),
				},
			},
		},
		"change image on container": {
			oldPodSpec: &corev1.PodSpec{Containers: []corev1.Container{{Image: "other"}}},
			newPodSpec: &corev1.PodSpec{Containers: []corev1.Container{{Image: "busybox"}}},
		},
		"change request on container": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("100m"),
							},
						},
					},
				},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("200m"),
							},
						},
					},
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("containers").Index(0).Child("resources", "requests").String(),
				},
			},
		},
		"add init container": {
			oldPodSpec: &corev1.PodSpec{},
			newPodSpec: &corev1.PodSpec{InitContainers: []corev1.Container{{Image: "busybox"}}},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("initContainers").String(),
				},
			},
		},
		"remove init container": {
			oldPodSpec: &corev1.PodSpec{InitContainers: []corev1.Container{{Image: "busybox"}}},
			newPodSpec: &corev1.PodSpec{},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("initContainers").String(),
				},
			},
		},
		"change request on init container": {
			oldPodSpec: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{
								corev1.ResourceCPU: resource.MustParse("100m"),
							},
						},
					},
				},
			},
			newPodSpec: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: map[corev1.ResourceName]resource.Quantity{},
						},
					},
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("initContainers").Index(0).Child("resources", "requests").String(),
				},
			},
		},
		"change nodeTemplate": {
			oldPodSpec: &corev1.PodSpec{},
			newPodSpec: &corev1.PodSpec{
				NodeSelector: map[string]string{"key": "value"},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("nodeSelector").String(),
				},
			},
		},
		"add toleration": {
			oldPodSpec: &corev1.PodSpec{},
			newPodSpec: &corev1.PodSpec{
				Tolerations: []corev1.Toleration{{
					Key:      "example.com/gpu",
					Value:    "present",
					Operator: corev1.TolerationOpEqual,
				}},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("tolerations").String(),
				},
			},
		},
		"change toleration": {
			oldPodSpec: &corev1.PodSpec{
				Tolerations: []corev1.Toleration{{
					Key:      "example.com/gpu",
					Value:    "present",
					Operator: corev1.TolerationOpEqual,
				}},
			},
			newPodSpec: &corev1.PodSpec{
				Tolerations: []corev1.Toleration{{
					Key:      "example.com/gpu",
					Value:    "new",
					Operator: corev1.TolerationOpEqual,
				}},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("tolerations").String(),
				},
			},
		},
		"delete toleration": {
			oldPodSpec: &corev1.PodSpec{
				Tolerations: []corev1.Toleration{{
					Key:      "example.com/gpu",
					Value:    "present",
					Operator: corev1.TolerationOpEqual,
				}},
			},
			newPodSpec: &corev1.PodSpec{},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("tolerations").String(),
				},
			},
		},
		"change runtimeClassName": {
			oldPodSpec: &corev1.PodSpec{
				RuntimeClassName: new("new"),
			},
			newPodSpec: &corev1.PodSpec{},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("runtimeClassName").String(),
				},
			},
		},
		"change priority": {
			oldPodSpec: &corev1.PodSpec{},
			newPodSpec: &corev1.PodSpec{
				Priority: new(int32(1)),
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: testPath.Child("priority").String(),
				},
			},
		},
		"add limit without request on container": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
					},
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: testPath.String(),
				},
			},
		},
		"change limit of a requested resource on container": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
						},
					},
				},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
						},
					},
				},
			},
		},
		"change init container to a sidecar container": {
			oldPodSpec: &corev1.PodSpec{
				InitContainers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
				Containers:     []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
			},
			newPodSpec: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{RestartPolicy: new(corev1.ContainerRestartPolicyAlways), Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}},
				},
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: testPath.String(),
				},
			},
		},
		"add pod-level limit without request": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
				Resources:  &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
				},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: testPath.String(),
				},
			},
		},
		"raise pod-level limit of a resource that the containers request": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
				Resources:  &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
				Resources:  &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")}},
			},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: testPath.String(),
				},
			},
		},
		"raise limit without request on container under a higher pod-level limit": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
				Resources:  &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")}}}},
				Resources:  &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}},
			},
		},
		"add limit that equals the LimitRange default request on container": {
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
					},
				},
			},
			in: workload.AdjustmentInputs{
				LimitRangeSummary: limitrange.Summarize(*utiltesting.MakeLimitRange("limits", "").WithValue("DefaultRequest", corev1.ResourceMemory, "1Gi").Obj()),
			},
		},
		"add limit without request on container when ValidateEffectiveRequestsOnPodTemplateUpdate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ValidateEffectiveRequestsOnPodTemplateUpdate: false},
			oldPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}},
			},
			newPodSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			gotErr := jobframework.ValidateImmutablePodGroupPodSpec(tc.newPodSpec, tc.oldPodSpec, tc.in, testPath)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateJobOnUpdate(t *testing.T) {
	fieldString := field.NewPath("metadata").Child("labels").Key(constants.QueueLabel).String()
	maxExecTimeField := field.NewPath("metadata").Child("labels").Key(constants.MaxExecTimeSecondsLabel).String()
	testCases := map[string]struct {
		oldJob               *batchv1.Job
		newJob               *batchv1.Job
		nsHasDefaultQueue    bool
		featureGates         map[featuregate.Feature]bool
		wantErr              field.ErrorList
		maxTimeoutOnWorkload *metav1.Duration
	}{
		"local queue cannot be changed if job is not suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldJob:       utiltestingjob.MakeJob("test-job", "ns1").Queue("lq1").Suspend(false).Obj(),
			newJob:       utiltestingjob.MakeJob("test-job", "ns1").Queue("lq2").Suspend(false).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: fieldString,
				},
			},
		},
		"local queue can be changed": {
			featureGates:      map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldJob:            utiltestingjob.MakeJob("test-job", "ns1").Queue("lq1").Suspend(true).Obj(),
			newJob:            utiltestingjob.MakeJob("test-job", "ns1").Queue("lq2").Suspend(true).Obj(),
			nsHasDefaultQueue: true,
		},
		"local queue cannot be changed to an invalid name": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Queue("lq1").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Queue("Bad_Queue").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: fieldString,
				},
			},
		},
		"local queue cannot be added with an invalid name": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Queue("Bad_Queue").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: fieldString,
				},
			},
		},
		"unchanged invalid local queue name is allowed": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Queue("Bad_Queue").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Queue("Bad_Queue").Suspend(true).Obj(),
		},
		"max exec time cannot be changed to zero on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "10").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "0").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: maxExecTimeField,
				},
			},
		},
		"max exec time cannot be added with a non-numeric value on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "NaN").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: maxExecTimeField,
				},
			},
		},
		"max exec time cannot be changed beyond int32 on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "10").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "2147483648").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: maxExecTimeField,
				},
			},
		},
		"max exec time can be changed to a valid value on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "10").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "20").Suspend(true).Obj(),
		},
		"unchanged invalid max exec time is allowed on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "0").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "0").Suspend(true).Obj(),
		},
		"max exec time can be removed from a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "10").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Obj(),
		},
		"max exec time cannot be added with an empty value on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: maxExecTimeField,
				},
			},
		},
		"max exec time can be added with a valid value on a suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "10").Suspend(true).Obj(),
		},
		"max exec time cannot be changed on a non-suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "10").Suspend(false).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "20").Suspend(false).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: maxExecTimeField,
				},
			},
		},
		"max exec time cannot be added with an empty value on a non-suspended job": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(false).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Label(constants.MaxExecTimeSecondsLabel, "").Suspend(false).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: maxExecTimeField,
				},
			},
		},
		"local queue label can be deleted if default queue does not exist": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Queue("lq1").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Obj(),
		},
		"local queue can be changed from default": {
			featureGates:      map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldJob:            utiltestingjob.MakeJob("test-job", "ns1").Queue("default").Suspend(true).Obj(),
			newJob:            utiltestingjob.MakeJob("test-job", "ns1").Queue("lq2").Suspend(true).Obj(),
			nsHasDefaultQueue: true,
		},
		"local queue cannot be removed if default queue exists and feature is enabled": {
			featureGates:      map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldJob:            utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Queue("lq1").Obj(),
			newJob:            utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Queue("").Obj(),
			nsHasDefaultQueue: true,
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: fieldString,
				},
			},
		},
		"local queue can be removed if default queue does not exists and feature is enabled": {
			featureGates:      map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldJob:            utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Queue("lq1").Obj(),
			newJob:            utiltestingjob.MakeJob("test-job", "ns1").Suspend(true).Queue("").Obj(),
			nsHasDefaultQueue: false,
		},
		"elastic job enabled annotation cannot be removed on update": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata.annotations["+workloadslicing.EnabledAnnotationKey+"]"), "false", "field is immutable"),
			},
		},
		"elastic job enabled annotation cannot be added on update": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata.annotations["+workloadslicing.EnabledAnnotationKey+"]"), "false", "field is immutable"),
			},
		},
		"partial preemption annotation cannot be removed on update": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption: true,
			},
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata.annotations["+kueueconstants.PartialPreemptionAnnotation+"]"), "false", "field is immutable"),
			},
		},
		"partial preemption annotation cannot be added on update": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption: true,
			},
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata.annotations["+kueueconstants.PartialPreemptionAnnotation+"]"), "false", "field is immutable"),
			},
		},
		"partial preemption annotation cannot be disabled on update": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "false").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption: true,
			},
			wantErr: field.ErrorList{
				field.Invalid(field.NewPath("metadata.annotations["+kueueconstants.PartialPreemptionAnnotation+"]"), "false", "field is immutable"),
			},
		},
		"partial preemption annotation unchanged on update": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption: true,
			},
		},
		"partial preemption annotation can change while the feature gate is off": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").SetAnnotation(kueueconstants.PartialPreemptionAnnotation, "true").Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption: false,
			},
		},
		"prebuilt workload label valid on update": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			oldJob:       utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload-name").Suspend(true).Obj(),
			newJob:       utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload-name").Suspend(true).Obj(),
		},
		"prebuilt workload annotation valid on update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name").Suspend(true).Obj(),
		},
		"prebuilt workload label fallback valid on update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload-name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload-name").Suspend(true).Obj(),
		},
		"prebuilt workload same label and annotation on update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				PrebuiltWorkloadLabel("workload-name").
				PrebuiltWorkloadAnnotation("workload-name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				PrebuiltWorkloadLabel("workload-name").
				PrebuiltWorkloadAnnotation("workload-name").Suspend(true).Obj(),
		},
		"prebuilt workload invalid label format with fallback on update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload name").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.labels[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			},
		},
		"prebuilt workload invalid annotation format, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload name").Suspend(true).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			},
		},
		"prebuilt workload annotation update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name-new").Suspend(true).Obj(),
		},
		"prebuilt workload annotation valid for long names > 63 chars when WorkloadIdentifierAnnotations disabled": {
			oldJob:       utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name-that-is-very-long-and-exceeds-the-63-character-label-limit-value").Suspend(true).Obj(),
			newJob:       utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name-that-is-very-long-and-exceeds-the-63-character-label-limit-value").Suspend(true).Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
		},
		"prebuilt workload annotation update not suspended, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name").Suspend(false).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name-new").Suspend(false).Obj(),
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/prebuilt-workload-name]",
				},
			},
		},
		"prebuilt workload label to annotation update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload-name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name-new").Suspend(true).Obj(),
		},
		"prebuilt workload annotation to label update, WorkloadIdentifierAnnotations enabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadAnnotation("workload-name").Suspend(true).Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").PrebuiltWorkloadLabel("workload-name-new").Suspend(true).Obj(),
		},
		"do not treat JSON blocks with same content but different formatting as a change in WaitForPodsReady annotation": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, "{\n  \"timeoutSeconds\": 20,\n  \"recoveryTimeoutSeconds\": 40\n}\n").
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds": 20, "recoveryTimeoutSeconds":40}`).
				Obj(),
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 10 * time.Second},
		},
		"invalid new value is caught in WaitForPodsReady annotation": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, "{\n  \"timeoutSeconds\": 20,\n  \"recoveryTimeoutSeconds\": 40\n}\n").
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, "{\n  \"timeoutSeconds\": 0,\n  \"recoveryTimeoutSeconds\": 40\n}\n").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/wait-for-pods-ready]",
				},
			},
		},
		"update annotation when old object has invalid annotation and new has correct formatting": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds": "20"}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds": 20}`).
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			wantErr:      nil,
		},
		"update annotation when old object has invalid annotation and new has no annotation": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds": "20"}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				Obj(),
			featureGates: map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			wantErr:      nil,
		},
		"unchanged wait-for-pods-ready timeout exceeding maxTimeoutOnWorkload is rejected when the job gains a queue": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				Queue("lq").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).
				Obj(),
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/wait-for-pods-ready]",
				},
			},
		},
		"unchanged wait-for-pods-ready recovery timeout exceeding maxTimeoutOnWorkload is rejected when the job gains a queue": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"recoveryTimeoutSeconds":3600}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				Queue("lq").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"recoveryTimeoutSeconds":3600}`).
				Obj(),
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeInvalid,
					Field: "metadata.annotations[kueue.x-k8s.io/wait-for-pods-ready]",
				},
			},
		},
		"unchanged wait-for-pods-ready annotation within maxTimeoutOnWorkload is allowed when the job gains a queue": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":60}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				Queue("lq").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":60}`).
				Obj(),
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is allowed when the job gains a queue and the feature gate is disabled": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				Queue("lq").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).
				Obj(),
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: false},
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
		},
		"unchanged wait-for-pods-ready annotation exceeding maxTimeoutOnWorkload is not re-validated when the job already has a queue": {
			oldJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				Queue("lq").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).
				Obj(),
			newJob: utiltestingjob.MakeJob("test-job", "ns1").
				Suspend(true).
				Queue("lq").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":3600}`).
				Obj(),
			featureGates:         map[featuregate.Feature]bool{features.WorkloadLevelWaitForPodsReady: true},
			maxTimeoutOnWorkload: &metav1.Duration{Duration: 60 * time.Second},
		},
	}

	for tcName, tc := range testCases {
		t.Run(tcName, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			mockctrl := gomock.NewController(t)

			newMockJob := func(job *batchv1.Job) *mocks.MockGenericJob {
				mj := mocks.NewMockGenericJob(mockctrl)
				mj.EXPECT().Object().Return(job).AnyTimes()
				mj.EXPECT().IsSuspended().Return(ptr.Deref(job.Spec.Suspend, false)).AnyTimes()
				mj.EXPECT().GVK().Return(batchv1.SchemeGroupVersion.WithKind("Job")).AnyTimes()
				return mj
			}

			oldMJ := newMockJob(tc.oldJob)
			newMJ := newMockJob(tc.newJob)

			gotErr := jobframework.ValidateJobOnUpdate(oldMJ, newMJ, func(string) bool { return tc.nsHasDefaultQueue }, tc.maxTimeoutOnWorkload)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateJobOnCreate(t *testing.T) {
	elasticAnnotationPath := field.NewPath("metadata", "annotations").Key(workloadslicing.EnabledAnnotationKey)
	scaleUpStrategyPath := field.NewPath("metadata", "annotations").Key(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey)
	testCases := map[string]struct {
		job          *batchv1.Job
		gvk          schema.GroupVersionKind
		featureGates map[featuregate.Feature]bool
		wantErr      field.ErrorList
	}{
		"prebuilt workload label on JAXJob is allowed": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				PrebuiltWorkloadLabel("workload-name").
				Obj(),
			gvk: kftraining.SchemeGroupVersion.WithKind(kftraining.JAXJobKind),
		},
		"elastic annotation on batch/v1.Job is allowed": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
		},
		"elastic annotation on unsupported framework is rejected": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			gvk: schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
			wantErr: field.ErrorList{
				&field.Error{
					Type:  field.ErrorTypeForbidden,
					Field: elasticAnnotationPath.String(),
				},
			},
		},
		"elastic annotation without feature gate is ignored": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Obj(),
			gvk:          schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"scale-up strategy atomic is allowed with elastic job and feature gate": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyAtomic).
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
		},
		"scale-up strategy partial is allowed with elastic job and feature gate": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
		},
		"scale-up strategy is ignored when partial replica scale-up gate is disabled": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
		},
		"scale-up strategy without elastic job is rejected": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			wantErr: field.ErrorList{
				field.Forbidden(scaleUpStrategyPath,
					fmt.Sprintf("requires the %q annotation set to %q", workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)),
			},
		},
		"scale-up strategy is ignored when partial replica scale-up gate is disabled and ElasticJobsViaWorkloadSlices is off": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, kueueconstants.ElasticJobScaleUpStrategyPartial).
				Obj(),
			gvk:          batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
		},
		"scale-up strategy with invalid value is rejected": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "Partial").
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			wantErr: field.ErrorList{
				field.NotSupported(scaleUpStrategyPath, "Partial", []string{kueueconstants.ElasticJobScaleUpStrategyAtomic, kueueconstants.ElasticJobScaleUpStrategyPartial}),
			},
		},
		"scale-up strategy with empty value is rejected": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "").
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: true,
			},
			wantErr: field.ErrorList{
				field.NotSupported(scaleUpStrategyPath, "", []string{kueueconstants.ElasticJobScaleUpStrategyAtomic, kueueconstants.ElasticJobScaleUpStrategyPartial}),
			},
		},
		"scale-up strategy with invalid value is ignored when partial replica scale-up gate is disabled": {
			job: utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				SetAnnotation(kueueconstants.ElasticJobScaleUpStrategyAnnotationKey, "Partial").
				Obj(),
			gvk: batchv1.SchemeGroupVersion.WithKind("Job"),
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp: false,
			},
		},
	}

	for tcName, tc := range testCases {
		t.Run(tcName, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			mockctrl := gomock.NewController(t)
			mj := mocks.NewMockGenericJob(mockctrl)
			mj.EXPECT().Object().Return(tc.job).AnyTimes()
			mj.EXPECT().GVK().Return(tc.gvk).AnyTimes()

			gotErr := jobframework.ValidateJobOnCreate(mj, nil)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "BadValue", "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestValidateJobOnCreateWaitForPodsReadyAnnotation(t *testing.T) {
	maxTimeout := &metav1.Duration{Duration: configapi.DefaultMaxTimeoutOnWorkload}
	annotationPath := field.NewPath("metadata", "annotations").Key(constants.WaitForPodsReadyAnnotation)

	testCases := map[string]struct {
		annotation string
		wantErr    field.ErrorList
	}{
		"valid timeout only": {
			annotation: `{"timeoutSeconds": 10}`,
		},
		"valid timeout and recoveryTimeout": {
			annotation: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 20}`,
		},
		"only recoveryTimeout without timeout is accepted": {
			annotation: `{"recoveryTimeoutSeconds": 20}`,
		},
		"no timeouts is rejected": {
			annotation: `{}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{}`,
					Detail:   "at least one of timeoutSeconds or recoveryTimeoutSeconds must be set",
				},
			},
		},
		"zero timeout is rejected": {
			annotation: `{"timeoutSeconds": 0}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 0}`,
					Detail:   "timeoutSeconds must be greater than 0",
				},
			},
		},
		"zero recoveryTimeoutSeconds is rejected": {
			annotation: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 0}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 0}`,
					Detail:   "recoveryTimeoutSeconds must be greater than 0 seconds",
				},
			},
		},
		"timeout exceeding MaxTimeoutOnWorkload is rejected": {
			annotation: `{"timeoutSeconds": 7201}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 7201}`,
					Detail:   "timeoutSeconds must be less than or equal to 7200 seconds",
				},
			},
		},
		"recoveryTimeout exceeding MaxTimeoutOnWorkload is rejected": {
			annotation: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 7201}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 7201}`,
					Detail:   "recoveryTimeoutSeconds must be less than or equal to 7200 seconds",
				},
			},
		},
		"recoveryTimeout alone exceeding MaxTimeoutOnWorkload is rejected": {
			annotation: `{"recoveryTimeoutSeconds": 7201}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"recoveryTimeoutSeconds": 7201}`,
					Detail:   "recoveryTimeoutSeconds must be less than or equal to 7200 seconds",
				},
			},
		},
		// 36028797018963969 is 2^55+1: it used to wrap around to 1s and pass validation.
		"timeout that would wrap around to a small duration is rejected": {
			annotation: `{"timeoutSeconds": 36028797018963969}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 36028797018963969}`,
					Detail:   "timeoutSeconds must be less than or equal to 7200 seconds",
				},
			},
		},
		"max int64 timeout is rejected as exceeding MaxTimeoutOnWorkload": {
			annotation: `{"timeoutSeconds": 9223372036854775807}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 9223372036854775807}`,
					Detail:   "timeoutSeconds must be less than or equal to 7200 seconds",
				},
			},
		},
		"recoveryTimeout that would wrap around to a small duration is rejected": {
			annotation: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 36028797018963969}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": 10, "recoveryTimeoutSeconds": 36028797018963969}`,
					Detail:   "recoveryTimeoutSeconds must be less than or equal to 7200 seconds",
				},
			},
		},
		"timeoutSeconds set to string is rejected at admission time": {
			annotation: `{"timeoutSeconds": "foo"}`,
			wantErr: field.ErrorList{
				&field.Error{
					Type:     field.ErrorTypeInvalid,
					Field:    annotationPath.String(),
					BadValue: `{"timeoutSeconds": "foo"}`,
					Detail:   "must be a valid JSON object: json: cannot unmarshal string into Go struct field .timeoutSeconds of type int64",
				},
			},
		},
	}

	for tcName, tc := range testCases {
		t.Run(tcName, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			})
			job := utiltestingjob.MakeJob("test-job", "ns1").
				SetAnnotation(constants.WaitForPodsReadyAnnotation, tc.annotation).
				Obj()

			mockctrl := gomock.NewController(t)
			mj := mocks.NewMockGenericJob(mockctrl)
			mj.EXPECT().Object().Return(job).AnyTimes()
			mj.EXPECT().GVK().Return(batchv1.SchemeGroupVersion.WithKind("Job")).AnyTimes()

			gotErr := jobframework.ValidateJobOnCreate(mj, maxTimeout)
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestShouldValidateRayOrSparkJob covers ShouldValidateRayOrSparkJob, and
// ShouldValidateRayOrSparkJobOnUpdate in the cases that set oldJob.
func TestShouldValidateRayOrSparkJob(t *testing.T) {
	managedNamespace := utiltesting.MakeNamespaceWrapper("managed").
		Label("kueue.x-k8s.io/managed-namespace", "true").
		Obj()
	unmanagedNamespace := utiltesting.MakeNamespace("unmanaged")
	selector := labels.SelectorFromSet(map[string]string{"kueue.x-k8s.io/managed-namespace": "true"})

	testCases := map[string]struct {
		oldJob                       *batchv1.Job
		job                          *batchv1.Job
		manageJobsWithoutQueueName   bool
		managedJobsNamespaceSelector labels.Selector
		want                         bool
		wantErr                      func(error) bool
	}{
		"queue name without manageJobsWithoutQueueName": {
			job:                          utiltestingjob.MakeJob("job", "unmanaged").Queue("queue").Obj(),
			managedJobsNamespaceSelector: selector,
			want:                         true,
		},
		"queue name in a namespace that the selector does not match": {
			job:                          utiltestingjob.MakeJob("job", "unmanaged").Queue("queue").Obj(),
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: selector,
			want:                         true,
		},
		"no queue name without manageJobsWithoutQueueName": {
			job:                          utiltestingjob.MakeJob("job", "managed").Obj(),
			managedJobsNamespaceSelector: selector,
			want:                         false,
		},
		"no queue name in a namespace that the selector matches": {
			job:                          utiltestingjob.MakeJob("job", "managed").Obj(),
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: selector,
			want:                         true,
		},
		"no queue name in a namespace that the selector does not match": {
			job:                          utiltestingjob.MakeJob("job", "unmanaged").Obj(),
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: selector,
			want:                         false,
		},
		"no queue name with a nil selector": {
			job:                        utiltestingjob.MakeJob("job", "unmanaged").Obj(),
			manageJobsWithoutQueueName: true,
			want:                       true,
		},
		"no queue name in a missing namespace": {
			job:                          utiltestingjob.MakeJob("job", "missing").Obj(),
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: selector,
			wantErr:                      apierrors.IsNotFound,
		},
		"update that removes the queue name in a namespace that the selector does not match": {
			oldJob:                       utiltestingjob.MakeJob("job", "unmanaged").Queue("queue").Obj(),
			job:                          utiltestingjob.MakeJob("job", "unmanaged").Obj(),
			manageJobsWithoutQueueName:   true,
			managedJobsNamespaceSelector: selector,
			want:                         true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().WithObjects(managedNamespace, unmanagedNamespace).Build()

			var got bool
			var err error
			if tc.oldJob == nil {
				got, err = jobframework.ShouldValidateRayOrSparkJob(ctx, cl, (*job.Job)(tc.job),
					tc.manageJobsWithoutQueueName, tc.managedJobsNamespaceSelector)
			} else {
				got, err = jobframework.ShouldValidateRayOrSparkJobOnUpdate(ctx, cl, (*job.Job)(tc.oldJob), (*job.Job)(tc.job),
					tc.manageJobsWithoutQueueName, tc.managedJobsNamespaceSelector)
			}
			if tc.wantErr != nil {
				if !tc.wantErr(err) {
					t.Fatalf("Unexpected error: got %v, want the expected API error", err)
				}
			} else if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("Unexpected result: got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateWorkloadPriorityClassNameNotRemoved(t *testing.T) {
	priorityClassPath := field.NewPath("metadata", "labels").Key(constants.WorkloadPriorityClassLabel)
	withPriorityClass := func(name string) *batchv1.Job {
		return utiltestingjob.MakeJob("job", "ns").WorkloadPriorityClass(name).Obj()
	}
	withoutPriorityClass := utiltestingjob.MakeJob("job", "ns").Obj()

	testCases := map[string]struct {
		oldObj  *batchv1.Job
		newObj  *batchv1.Job
		wantErr field.ErrorList
	}{
		"adding the priority class is allowed": {
			oldObj: withoutPriorityClass,
			newObj: withPriorityClass("high"),
		},
		"changing the priority class is allowed": {
			oldObj: withPriorityClass("high"),
			newObj: withPriorityClass("low"),
		},
		"keeping the priority class is allowed": {
			oldObj: withPriorityClass("high"),
			newObj: withPriorityClass("high"),
		},
		"having no priority class is allowed": {
			oldObj: withoutPriorityClass,
			newObj: withoutPriorityClass,
		},
		"removing the priority class is rejected": {
			oldObj: withPriorityClass("high"),
			newObj: withoutPriorityClass,
			wantErr: field.ErrorList{
				field.Invalid(priorityClassPath, "", "WorkloadPriorityClass cannot be removed from a workload"),
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			gotErr := jobframework.ValidateWorkloadPriorityClassNameNotRemoved(tc.oldObj, tc.newObj)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.IgnoreFields(field.Error{}, "Detail")); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestResolveLimitRangeForPodSpecUpdates(t *testing.T) {
	const ns = "ns"
	listErr := errors.New("list LimitRanges failed")
	limitRange := utiltesting.MakeLimitRange("limits", ns).WithValue("DefaultRequest", corev1.ResourceCPU, "2").Obj()

	testCases := map[string]struct {
		updates       []jobframework.PodSpecUpdate
		listErr       error
		wantListCalls int
		wantSummary   bool
		wantErr       error
	}{
		"no updates": {},
		"identical PodSpecs": {
			updates: []jobframework.PodSpecUpdate{{
				New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
				Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
			}},
		},
		"change of a field that does not affect the effective requests": {
			updates: []jobframework.PodSpecUpdate{{
				New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").NodeSelector("zone", "a").Obj().Spec,
				Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
			}},
			listErr: listErr,
		},
		"container requests change": {
			updates: []jobframework.PodSpecUpdate{{
				New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "2").Obj().Spec,
				Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").Obj().Spec,
			}},
			wantListCalls: 1,
			wantSummary:   true,
		},
		"pod-level resources change only": {
			updates: []jobframework.PodSpecUpdate{{
				New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "8").Obj().Spec,
				Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
			}},
			wantListCalls: 1,
			wantSummary:   true,
		},
		"only one of the updates changes the effective request inputs": {
			updates: []jobframework.PodSpecUpdate{
				{
					New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").Obj().Spec,
					Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").Obj().Spec,
				},
				{
					New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "8").Obj().Spec,
					Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
				},
			},
			wantListCalls: 1,
			wantSummary:   true,
		},
		"several updates change the effective request inputs": {
			updates: []jobframework.PodSpecUpdate{
				{
					New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "2").Obj().Spec,
					Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").Obj().Spec,
				},
				{
					New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "8").Obj().Spec,
					Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
				},
			},
			wantListCalls: 1,
			wantSummary:   true,
		},
		"list error is returned": {
			updates: []jobframework.PodSpecUpdate{{
				New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "2").Obj().Spec,
				Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").Obj().Spec,
			}},
			listErr:       listErr,
			wantListCalls: 1,
			wantErr:       listErr,
		},
		"list error is returned for a change of pod-level resources only": {
			updates: []jobframework.PodSpecUpdate{{
				New: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "8").Obj().Spec,
				Old: &testingpod.MakePod("p", ns).Request(corev1.ResourceCPU, "1").PodLevelLimit(corev1.ResourceCPU, "4").Obj().Spec,
			}},
			listErr:       listErr,
			wantListCalls: 1,
			wantErr:       listErr,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			listCalls := 0
			cl := utiltesting.NewClientBuilder().
				WithObjects(limitRange).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						listCalls++
						if tc.listErr != nil {
							return tc.listErr
						}
						return c.List(ctx, list, opts...)
					},
				}).
				Build()

			got, err := jobframework.ResolveLimitRangeForPodSpecUpdates(ctx, cl, ns, tc.updates...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Unexpected adjustment error: got %v, want %v", err, tc.wantErr)
			}
			if listCalls != tc.wantListCalls {
				t.Errorf("Unexpected number of List calls: got %d, want %d", listCalls, tc.wantListCalls)
			}
			var wantSummary limitrange.Summary
			if tc.wantSummary {
				wantSummary = limitrange.Summarize(*limitRange)
			}
			if diff := cmp.Diff(workload.AdjustmentInputs{LimitRangeSummary: wantSummary}, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected adjustment inputs (-want,+got):\n%s", diff)
			}
		})
	}
}
