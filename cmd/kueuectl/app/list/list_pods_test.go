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

package list

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/resource"
	restfake "k8s.io/client-go/rest/fake"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"
	"sigs.k8s.io/yaml"

	kueuecmdtesting "sigs.k8s.io/kueue/cmd/kueuectl/app/testing"
	"sigs.k8s.io/kueue/pkg/constants"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

type podTestCase struct {
	job        runtime.Object
	pods       []corev1.Pod
	mapperGVKs []schema.GroupVersionKind
	args       []string
	// wantPodsQuery, when set, is compared against the query of the pods list request.
	wantPodsQuery map[string]string
	// wantPodsPath, when set, is compared against the path of the pods list request.
	wantPodsPath string
	// forObjectReturnsList makes the fake API use a Kubernetes list response for --for.
	forObjectReturnsList bool
	// forObjectListItems, when set, is returned as a list for the --for lookup
	// instead of the single job object (used for ambiguous --for with -A).
	forObjectListItems []runtime.Object
	wantOut            string
	wantPodListNames   []string
	podListFormat      string
	wantOutErr         string
	wantErr            string
}

func TestPodCmd(t *testing.T) {
	testStartTime := time.Now()
	basePod := testingpod.MakePod("", metav1.NamespaceDefault).
		CreationTimestamp(testStartTime.Add(-time.Hour).Truncate(time.Second))

	testCases := map[string]podTestCase{
		"should reject a positional argument for pods": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
			},
			mapperGVKs: []schema.GroupVersionKind{batchv1.SchemeGroupVersion.WithKind("Job"), corev1.SchemeGroupVersion.WithKind("Pod")},
			args:       []string{"--for", "job/test-job", "pod1"},
			wantErr:    `unknown command "pod1" for "pods"`,
		},
		"invalid --for without slash": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
			},
			args:    []string{"--for", "job"},
			wantErr: "invalid value 'job' used in --for flag; value must be in the format TYPE[.API-GROUP]/NAME",
		},
		"invalid --for with trailing slash": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
			},
			mapperGVKs: []schema.GroupVersionKind{batchv1.SchemeGroupVersion.WithKind("Job")},
			args:       []string{"--for", "job/"},
			wantErr:    "invalid value 'job/' used in --for flag; value must be in the format TYPE[.API-GROUP]/NAME",
		},
		"invalid --for with multiple slashes": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
			},
			args:    []string{"--for", "job/test/extra"},
			wantErr: "arguments in resource/name form may not have more than one slash",
		},
		"list pods of batch/job with wide output": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
				*basePod.Clone().
					Name("valid-pod-2").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "job/test-job", "-o", "wide"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE         IP       NODE     NOMINATED NODE   READINESS GATES
valid-pod-1   1/1     Running   0          <unknown>   <none>   <none>   <none>           <none>
valid-pod-2   1/1     Running   0          <unknown>   <none>   <none>   <none>           <none>
`,
		},
		"list pods of batch/job with json output": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
				*basePod.Clone().
					Name("valid-pod-2").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:             []string{"--for", "job/test-job", "-o", "json"},
			wantPodListNames: []string{"valid-pod-1", "valid-pod-2"},
			podListFormat:    "json",
		},
		"list pods of batch/job with yaml output": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
				*basePod.Clone().
					Name("valid-pod-2").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:             []string{"--for", "job/test-job", "-o", "yaml"},
			wantPodListNames: []string{"valid-pod-1", "valid-pod-2"},
			podListFormat:    "yaml",
		},
		"list pods of a pod group": {
			job: &corev1.Pod{
				Kind:      "Pod",
				Name:      "group-pod-1",
				Namespace: metav1.NamespaceDefault,
				Labels:    map[string]string{podconstants.GroupNameLabel: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").Label(podconstants.GroupNameLabel, "test-group").Obj(),
				*basePod.Clone().Name("group-pod-2").Label(podconstants.GroupNameLabel, "test-group").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
group-pod-1   1/1     Running   0          <unknown>
group-pod-2   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
`,
		},
		"list mixed pod group members from a label-based pod": {
			job: &corev1.Pod{
				Kind:      "Pod",
				Name:      "group-pod-1",
				Namespace: metav1.NamespaceDefault,
				Labels:    map[string]string{podconstants.GroupNameLabel: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").Label(podconstants.GroupNameLabel, "test-group").Obj(),
				*basePod.Clone().Name("group-pod-2").GroupNameAnnotation("test-group").Obj(),
				*basePod.Clone().Name("other-label-group-pod").Label(podconstants.GroupNameLabel, "other-group").Obj(),
				*basePod.Clone().Name("other-annotation-group-pod").GroupNameAnnotation("other-group").Obj(),
				*basePod.Clone().Name("conflicting-group-pod").Label(podconstants.GroupNameLabel, "test-group").GroupNameAnnotation("other-group").Obj(),
				*basePod.Clone().Name("standalone-pod").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
group-pod-1   1/1     Running   0          <unknown>
group-pod-2   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
`,
		},
		"list mixed pod group members with annotation taking precedence over label": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-2",
				Namespace:   metav1.NamespaceDefault,
				Labels:      map[string]string{podconstants.GroupNameLabel: "other-group"},
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").Label(podconstants.GroupNameLabel, "test-group").Obj(),
				*basePod.Clone().Name("group-pod-2").Label(podconstants.GroupNameLabel, "other-group").GroupNameAnnotation("test-group").Obj(),
				*basePod.Clone().Name("conflicting-group-pod").Label(podconstants.GroupNameLabel, "test-group").GroupNameAnnotation("other-group").Obj(),
				*basePod.Clone().Name("other-group-pod").Label(podconstants.GroupNameLabel, "other-group").Obj(),
				*basePod.Clone().Name("standalone-pod").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-2", "-o", "json"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantPodListNames: []string{"group-pod-1", "group-pod-2"},
			podListFormat:    "json",
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
`,
		},
		"list pods of a pod group identified by annotation is not treated as standalone": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			// The API server cannot select on annotations, so it returns every pod in the
			// namespace and the non-members are dropped client-side.
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").GroupNameAnnotation("test-group").Obj(),
				*basePod.Clone().Name("group-pod-2").Label(podconstants.GroupNameLabel, "test-group").Obj(),
				*basePod.Clone().Name("other-group-pod").GroupNameAnnotation("other-group").Obj(),
				*basePod.Clone().Name("standalone-pod").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
group-pod-1   1/1     Running   0          <unknown>
group-pod-2   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
`,
		},
		"list pods of a pod group identified by annotation with a label selector": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").GroupNameAnnotation("test-group").Label("app", "trainer").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1", "--selector", "app=trainer"},
			wantPodsQuery: map[string]string{
				"labelSelector": "app=trainer",
				"fieldSelector": "",
			},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
group-pod-1   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing Pods matching label selector "app=trainer" in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation.
`,
		},
		"list pods of an annotation-based pod group in all namespaces with a label selector": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").GroupNameAnnotation("test-group").Label("app", "trainer").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1", "-A", "--selector", "app=trainer"},
			wantPodsQuery: map[string]string{
				"labelSelector": "app=trainer",
				"fieldSelector": "",
			},
			wantPodsPath:         "/namespaces/default/pods",
			forObjectReturnsList: true,
			wantOut: `NAMESPACE   NAME          READY   STATUS    RESTARTS   AGE
default     group-pod-1   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing Pods matching label selector "app=trainer" in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation.
`,
		},
		"list pods of a pod group identified by annotation with a field selector": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").GroupNameAnnotation("test-group").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1", "--field-selector", "status.phase=Running"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "status.phase=Running",
			},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
group-pod-1   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing Pods matching field selector "status.phase=Running" in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation.
`,
		},
		"list pods of a pod group identified by annotation with json output": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").GroupNameAnnotation("test-group").Obj(),
				*basePod.Clone().Name("group-pod-2").Label(podconstants.GroupNameLabel, "test-group").Obj(),
				*basePod.Clone().Name("other-group-pod").GroupNameAnnotation("other-group").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1", "-o", "json"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantPodListNames: []string{"group-pod-1", "group-pod-2"},
			podListFormat:    "json",
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
`,
		},
		"list pods of an annotation-based pod group in all namespaces": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("group-pod-1").GroupNameAnnotation("test-group").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1", "-A"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantPodsPath:         "/namespaces/default/pods",
			forObjectReturnsList: true,
			wantOut: `NAMESPACE   NAME          READY   STATUS    RESTARTS   AGE
default     group-pod-1   1/1     Running   0          <unknown>
`,
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
`,
		},
		"no pods of a pod group identified by annotation": {
			job: &corev1.Pod{
				Kind:        "Pod",
				Name:        "group-pod-1",
				Namespace:   metav1.NamespaceDefault,
				Annotations: map[string]string{podconstants.GroupNameAnnotation: "test-group"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("other-group-pod").GroupNameAnnotation("other-group").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/group-pod-1"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "",
			},
			wantOut: "",
			wantOutErr: `Warning: listing all Pods in namespace "default" and filtering them client-side to find the members of Pod group "test-group", because members may store the group name in a label or an annotation. Use --selector to narrow the list when the group Pods share a label.
No resources found in default namespace.
`,
		},
		"list a standalone pod by name": {
			job: &corev1.Pod{
				Kind:      "Pod",
				Name:      "single-pod",
				Namespace: metav1.NamespaceDefault,
				Labels:    map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue},
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("single-pod").Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/single-pod"},
			wantPodsQuery: map[string]string{
				"labelSelector": "",
				"fieldSelector": "metadata.namespace=default,metadata.name=single-pod",
			},
			wantOut: `NAME         READY   STATUS    RESTARTS   AGE
single-pod   1/1     Running   0          <unknown>
`,
		},
		"list a standalone pod by name merged with user selectors": {
			job: &corev1.Pod{
				Kind:      "Pod",
				Name:      "single-pod",
				Namespace: metav1.NamespaceDefault,
			},
			pods: []corev1.Pod{
				*basePod.Clone().Name("single-pod").Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{{Group: "", Version: "v1", Kind: "Pod"}},
			args:       []string{"--for", "pod/single-pod", "--field-selector", "status.phase=Running", "--selector", "app=foo"},
			wantPodsQuery: map[string]string{
				"labelSelector": "app=foo",
				"fieldSelector": "status.phase=Running,metadata.namespace=default,metadata.name=single-pod",
			},
			wantOut: `NAME         READY   STATUS    RESTARTS   AGE
single-pod   1/1     Running   0          <unknown>
`,
		},
		"list pods with JSONPath containing wide": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Label("wide", "selected-value").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:    []string{"--for", "job/test-job", "-o", "jsonpath={.metadata.labels.wide}"},
			wantOut: "selected-value",
		},
		"list pods for valid batch/job type": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
				*basePod.Clone().
					Name("valid-pod-2").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "job/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
valid-pod-2   1/1     Running   0          <unknown>
`,
		},
		"no valid pods for batch/job type in current namespace": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:    []string{"--for", "job/test-job"},
			wantOut: "",
			wantOutErr: `No resources found in default namespace.
`,
		},
		"no valid pods for batch/job type in all namespaces": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:    []string{"--for", "job/test-job", "-A"},
			wantOut: "",
			wantOutErr: `No resources found.
`,
		},
		"list pods for every --for match across all namespaces": {
			forObjectListItems: []runtime.Object{
				testingjob.MakeJob("train", "team-a").UID("uid-a").SetTypeMeta().Obj(),
				testingjob.MakeJob("train", "team-b").UID("uid-b").SetTypeMeta().Obj(),
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("train-a").
					Namespace("team-a").
					Label(batchv1.JobNameLabel, "train").
					Obj(),
				*basePod.Clone().
					Name("train-b").
					Namespace("team-b").
					Label(batchv1.JobNameLabel, "train").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "job/train", "-A"},
			wantOut: `NAMESPACE   NAME      READY   STATUS    RESTARTS   AGE
team-a      train-a   1/1     Running   0          <unknown>
team-b      train-b   1/1     Running   0          <unknown>
`,
		},
		"valid pods for batch/job type in all namespaces": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "sample-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "sample-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Namespace(metav1.NamespaceDefault).
					Label(batchv1.JobNameLabel, "sample-job").
					Obj(),
				*basePod.Clone().
					Name("valid-pod-2").
					Namespace(metav1.NamespaceDefault).
					Label(batchv1.JobNameLabel, "sample-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "batch",
					Version: "v1",
					Kind:    "Job",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "job/sample-job", "-A"},
			wantOut: `NAMESPACE   NAME          READY   STATUS    RESTARTS   AGE
default     valid-pod-1   1/1     Running   0          <unknown>
default     valid-pod-2   1/1     Running   0          <unknown>
`,
		},
		"list pods for kubeflow.org/PyTorchJob type": {
			job: &kftraining.PyTorchJob{
				Kind:      "PyTorchJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					kftraining.OperatorNameLabel: "pytorchjob-controller",
					kftraining.JobNameLabel:      "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(kftraining.OperatorNameLabel, "pytorchjob-controller").
					Label(kftraining.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "kubeflow.org",
					Version: "v1",
					Kind:    "PyTorchJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "pytorchjob/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for kubeflow.org/paddlejob type": {
			job: &kftraining.PaddleJob{
				Kind:      "PaddleJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					kftraining.OperatorNameLabel: "paddlejob-controller",
					kftraining.JobNameLabel:      "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(kftraining.OperatorNameLabel, "paddlejob-controller").
					Label(kftraining.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "kubeflow.org",
					Version: "v1",
					Kind:    "PaddleJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "paddlejob/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for kubeflow.org/tfjob type": {
			job: &kftraining.TFJob{
				Kind:      "TFJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					kftraining.OperatorNameLabel: "tfjob-controller",
					kftraining.JobNameLabel:      "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(kftraining.OperatorNameLabel, "tfjob-controller").
					Label(kftraining.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "kubeflow.org",
					Version: "v1",
					Kind:    "TFJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "tfjob/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for kubeflow.org/mpijob type": {
			job: &kftraining.MPIJob{
				Kind:      "MPIJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					kftraining.OperatorNameLabel: "mpijob-controller",
					kftraining.JobNameLabel:      "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(kftraining.OperatorNameLabel, "mpijob-controller").
					Label(kftraining.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "kubeflow.org",
					Version: "v2beta1",
					Kind:    "MPIJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "mpijob/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for kubeflow.org/xgboostjob type": {
			job: &kftraining.XGBoostJob{
				Kind:      "XGBoostJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					kftraining.OperatorNameLabel: "xgboostjob-controller",
					kftraining.JobNameLabel:      "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(kftraining.OperatorNameLabel, "xgboostjob-controller").
					Label(kftraining.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "kubeflow.org",
					Version: "v1",
					Kind:    "XGBoostJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "xgboostjob/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for ray.io/rayjob type": {
			job: &rayv1.RayJob{
				Kind:      "RayJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
				Status: rayv1.RayJobStatus{RayClusterName: "test-cluster"},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "ray.io",
					Version: "v1",
					Kind:    "RayJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "rayjob/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for running rayjob when another matching rayjob is still pending": {
			forObjectListItems: []runtime.Object{
				&rayv1.RayJob{
					TypeMeta: metav1.TypeMeta{APIVersion: "ray.io/v1", Kind: "RayJob"},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "train",
						Namespace: "team-a",
					},
					Status: rayv1.RayJobStatus{RayClusterName: "train-cluster"},
				},
				&rayv1.RayJob{
					TypeMeta: metav1.TypeMeta{APIVersion: "ray.io/v1", Kind: "RayJob"},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "train",
						Namespace: "team-b",
					},
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("train-a").
					Namespace("team-a").
					Label(rayutils.RayClusterLabelKey, "train-cluster").
					Obj(),
				*basePod.Clone().
					Name("unrelated-b").
					Namespace("team-b").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "ray.io",
					Version: "v1",
					Kind:    "RayJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "rayjob/train", "-A"},
			wantOut: `NAMESPACE   NAME      READY   STATUS    RESTARTS   AGE
team-a      train-a   1/1     Running   0          <unknown>
`,
		},
		"pending rayjob with no cluster yet prints no resources found": {
			job: &rayv1.RayJob{
				Kind:      "RayJob",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
			},
			pods: []corev1.Pod{},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "ray.io",
					Version: "v1",
					Kind:    "RayJob",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:    []string{"--for", "rayjob/test-job"},
			wantOut: "",
			wantOutErr: `No resources found in default namespace.
`,
		},
		"unsupported --for kind still errors": {
			job: &corev1.ConfigMap{
				Kind:      "ConfigMap",
				Name:      "test-cm",
				Namespace: metav1.NamespaceDefault,
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "",
					Version: "v1",
					Kind:    "ConfigMap",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args:    []string{"--for", "configmap/test-cm"},
			wantErr: "unsupported kind: ConfigMap",
		},
		"list pods for ray.io/raycluster type": {
			job: &rayv1.RayCluster{
				Kind:      "RayCluster",
				Name:      "test-cluster",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					rayutils.RayClusterLabelKey: "test-cluster",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(rayutils.RayClusterLabelKey, "test-cluster").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "ray.io",
					Version: "v1",
					Kind:    "RayCluster",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "raycluster/test-cluster"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods for jobset.x-k8s.io/jobset type": {
			job: &jobsetapi.JobSet{
				Kind:      "JobSet",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					jobsetapi.JobSetNameKey: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(jobsetapi.JobSetNameKey, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "jobset.x-k8s.io",
					Version: "v1alpha2",
					Kind:    "JobSet",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "jobset/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods with api-group filter": {
			job: &jobsetapi.JobSet{
				Kind:      "JobSet",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					jobsetapi.JobSetNameKey: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(jobsetapi.JobSetNameKey, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				{
					Group:   "jobset.x-k8s.io",
					Version: "v1alpha2",
					Kind:    "JobSet",
				}, {
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
			},
			args: []string{"--for", "jobset.jobset.x-k8s.io/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
		"list pods with api-group filter when another group serves the same kind": {
			job: &batchv1.Job{
				Kind:      "Job",
				Name:      "test-job",
				Namespace: metav1.NamespaceDefault,
				Labels: map[string]string{
					batchv1.JobNameLabel: "test-job",
				},
			},
			pods: []corev1.Pod{
				*basePod.Clone().
					Name("valid-pod-1").
					Label(batchv1.JobNameLabel, "test-job").
					Obj(),
			},
			mapperGVKs: []schema.GroupVersionKind{
				batchv1.SchemeGroupVersion.WithKind("Job"),
				{Group: "batch.volcano.sh", Version: "v1alpha1", Kind: "Job"},
				corev1.SchemeGroupVersion.WithKind("Pod"),
			},
			args: []string{"--for", "job.batch/test-job"},
			wantOut: `NAME          READY   STATUS    RESTARTS   AGE
valid-pod-1   1/1     Running   0          <unknown>
`,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			streams, _, out, outErr := genericiooptions.NewTestIOStreams()

			mapper := func() *apimeta.DefaultRESTMapper {
				m := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{})
				for _, gvk := range tc.mapperGVKs {
					m.Add(gvk, apimeta.RESTScopeNamespace)
				}
				return m
			}()

			scheme, err := buildTestRuntimeScheme()
			if err != nil {
				t.Errorf("Unexpected error\n%s", err)
			}

			codec := serializer.NewCodecFactory(scheme).LegacyCodec(scheme.PrioritizedVersionsAllGroups()...)

			var gotPodsQuery url.Values
			var gotPodsPath string
			restClient, err := mockRESTClient(codec, tc, &gotPodsQuery, &gotPodsPath)
			if err != nil {
				t.Fatal(err)
			}

			tcg := kueuecmdtesting.NewTestClientGetter().
				WithNamespace(metav1.NamespaceDefault).
				WithRESTMapper(mapper).
				WithRESTClient(restClient)

			cmd := NewPodCmd(tcg, streams)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetArgs(tc.args)

			gotErr := cmd.Execute()
			var gotErrStr string
			if gotErr != nil {
				gotErrStr = gotErr.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErrStr); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			gotOut := out.String()
			if tc.wantPodListNames != nil {
				var podList corev1.PodList
				var err error
				switch tc.podListFormat {
				case "json":
					err = json.Unmarshal([]byte(gotOut), &podList)
				case "yaml":
					err = yaml.Unmarshal([]byte(gotOut), &podList)
				default:
					t.Fatalf("Unsupported PodList output format: %q", tc.podListFormat)
				}
				if err != nil {
					t.Fatalf("Unexpected %s output: %v", tc.podListFormat, err)
				}
				if diff := cmp.Diff(metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, podList.TypeMeta); diff != "" {
					t.Errorf("Unexpected type meta (-want,+got):\n%s", diff)
				}
				gotPodNames := make([]string, len(podList.Items))
				for i := range podList.Items {
					gotPodNames[i] = podList.Items[i].Name
				}
				if diff := cmp.Diff(tc.wantPodListNames, gotPodNames); diff != "" {
					t.Errorf("Unexpected Pod names (-want/+got)\n%s", diff)
				}
			} else if diff := cmp.Diff(tc.wantOut, gotOut); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}

			gotOutErr := outErr.String()
			if diff := cmp.Diff(tc.wantOutErr, gotOutErr); diff != "" {
				t.Errorf("Unexpected output (-want/+got)\n%s", diff)
			}

			if tc.wantPodsQuery != nil {
				gotQuery := make(map[string]string, len(tc.wantPodsQuery))
				for key := range tc.wantPodsQuery {
					gotQuery[key] = gotPodsQuery.Get(key)
				}
				if diff := cmp.Diff(tc.wantPodsQuery, gotQuery); diff != "" {
					t.Errorf("Unexpected pods list query (-want/+got)\n%s", diff)
				}
			}

			if tc.wantPodsPath != "" {
				if diff := cmp.Diff(tc.wantPodsPath, gotPodsPath); diff != "" {
					t.Errorf("Unexpected pods list path (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

func buildTestRuntimeScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()

	scheme.AddKnownTypes(metav1.SchemeGroupVersion, &metav1.Table{})
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := rayv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := kftraining.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := jobsetapi.AddToScheme(scheme); err != nil {
		return nil, err
	}

	return scheme, nil
}

// mockRESTClient serves the --for object and the pod list. The two requests
// share a path when --for is a Pod, so the pod list is recognized by the
// Table content negotiation that only the list request performs. The query
// of the pod list request is stored in gotPodsQuery and gotPodsPath.
func mockRESTClient(codec runtime.Codec, tc podTestCase, gotPodsQuery *url.Values, gotPodsPath *string) (*restfake.RESTClient, error) {
	reqPathPrefix := fmt.Sprintf("/namespaces/%s", metav1.NamespaceDefault)
	if slices.Contains(tc.args, "-A") || slices.Contains(tc.args, "all-namespaces") {
		reqPathPrefix = ""
	}

	forObj := tc.job
	if forObj == nil && len(tc.forObjectListItems) > 0 {
		forObj = tc.forObjectListItems[0]
	}
	if forObj == nil {
		return nil, errors.New("test case missing --for object fixture")
	}
	forMeta, ok := forObj.(metav1.Object)
	if !ok {
		return nil, fmt.Errorf("expected metav1.Object --for fixture, got %T", forObj)
	}

	reqJobKind := strings.ToLower(forObj.GetObjectKind().GroupVersionKind().Kind) + "s"
	podListPath := fmt.Sprintf("%s/pods", reqPathPrefix)
	if tc.wantPodsPath != "" {
		podListPath = tc.wantPodsPath
	}

	var err error
	mockRestClient := &restfake.RESTClient{
		NegotiatedSerializer: resource.UnstructuredPlusDefaultContentConfig().NegotiatedSerializer,
		Client: restfake.CreateHTTPClient(func(request *http.Request) (*http.Response, error) {
			// When --for points to a Pod both requests share a path, so they are told
			// apart by the metadata.name field selector only the --for lookup sends.
			isForObjectRequest := request.URL.Query().Get("fieldSelector") == fmt.Sprintf("metadata.name=%s", forMeta.GetName())
			switch {
			case isForObjectRequest && request.URL.Path == fmt.Sprintf("%s/%s", reqPathPrefix, reqJobKind):
				forObject := forObj
				if len(tc.forObjectListItems) > 0 {
					list, err := forObjectList(tc.forObjectListItems)
					if err != nil {
						return nil, err
					}
					forObject = list
				} else if tc.forObjectReturnsList {
					pod, ok := tc.job.(*corev1.Pod)
					if !ok {
						return nil, fmt.Errorf("expected Pod --for object, got %T", tc.job)
					}
					pod = pod.DeepCopy()
					pod.APIVersion = "v1"
					pod.Kind = "Pod"
					podList := &corev1.PodList{Items: []corev1.Pod{*pod}}
					podList.APIVersion = "v1"
					podList.Kind = "PodList"
					forObject = podList
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     getDefaultHeader(),
					Body:       io.NopCloser(strings.NewReader(runtime.EncodeOrDie(codec, forObject))),
				}, nil
			case request.URL.Path == podListPath || strings.HasSuffix(request.URL.Path, "/pods"):
				*gotPodsQuery = request.URL.Query()
				*gotPodsPath = request.URL.Path
				listedPods := podsForRequest(tc.pods, request.URL.Path)
				var podRespBody io.ReadCloser
				if strings.Contains(request.Header.Get("Accept"), "as=Table") {
					if len(listedPods) == 0 {
						podRespBody = emptyTableObjBody(codec)
					} else {
						podRespBody = podTableObjBody(codec, listedPods...)
					}
				} else {
					podRespBody = io.NopCloser(strings.NewReader(runtime.EncodeOrDie(codec, &corev1.PodList{Items: listedPods})))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     getDefaultHeader(),
					Body:       podRespBody,
				}, nil
			default:
				err = fmt.Errorf("request URL: %#v, and request: %#v", request.URL, request)
				return nil, nil
			}
		}),
	}

	return mockRestClient, err
}

func forObjectList(items []runtime.Object) (runtime.Object, error) {
	switch items[0].(type) {
	case *batchv1.Job:
		jobs := make([]batchv1.Job, 0, len(items))
		for _, obj := range items {
			job, ok := obj.(*batchv1.Job)
			if !ok {
				return nil, fmt.Errorf("expected *batchv1.Job in forObjectListItems, got %T", obj)
			}
			jobs = append(jobs, *job)
		}
		jobList := &batchv1.JobList{Items: jobs}
		jobList.APIVersion = "batch/v1"
		jobList.Kind = "JobList"
		return jobList, nil
	case *rayv1.RayJob:
		jobs := make([]rayv1.RayJob, 0, len(items))
		for _, obj := range items {
			job, ok := obj.(*rayv1.RayJob)
			if !ok {
				return nil, fmt.Errorf("expected *rayv1.RayJob in forObjectListItems, got %T", obj)
			}
			jobs = append(jobs, *job)
		}
		jobList := &rayv1.RayJobList{Items: jobs}
		jobList.APIVersion = "ray.io/v1"
		jobList.Kind = "RayJobList"
		return jobList, nil
	default:
		return nil, fmt.Errorf("unsupported --for list item type %T", items[0])
	}
}

func podsForRequest(pods []corev1.Pod, path string) []corev1.Pod {
	const prefix = "/namespaces/"
	if !strings.HasPrefix(path, prefix) {
		return pods
	}
	rest := strings.TrimPrefix(path, prefix)
	ns, _, found := strings.Cut(rest, "/")
	if !found || ns == "" {
		return pods
	}
	filtered := make([]corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if pod.Namespace == ns {
			filtered = append(filtered, pod)
		}
	}
	return filtered
}

func getDefaultHeader() http.Header {
	header := http.Header{}
	header.Set("Content-Type", runtime.ContentTypeJSON)
	return header
}

var podColumns = []metav1.TableColumnDefinition{
	{Name: "Name", Type: "string", Format: "name"},
	{Name: "Ready", Type: "string", Format: ""},
	{Name: "Status", Type: "string", Format: ""},
	{Name: "Restarts", Type: "integer", Format: ""},
	{Name: "Age", Type: "string", Format: ""},
	{Name: "IP", Type: "string", Format: "", Priority: 1},
	{Name: "Node", Type: "string", Format: "", Priority: 1},
	{Name: "Nominated Node", Type: "string", Format: "", Priority: 1},
	{Name: "Readiness Gates", Type: "string", Format: "", Priority: 1},
}

// podTableObjBody builds a table with the given list of pods
func podTableObjBody(codec runtime.Codec, pods ...corev1.Pod) io.ReadCloser {
	table := &metav1.Table{
		APIVersion: "meta.k8s.io/v1", Kind: "Table",
		ColumnDefinitions: podColumns,
	}

	for i := range pods {
		b := bytes.NewBuffer(nil)
		_ = codec.Encode(&pods[i], b)
		table.Rows = append(table.Rows, metav1.TableRow{
			Object: runtime.RawExtension{Raw: b.Bytes()},
			Cells:  []any{pods[i].Name, "1/1", "Running", int64(0), "<unknown>", "<none>", "<none>", "<none>", "<none>"},
		})
	}

	data, err := json.Marshal(table)
	if err != nil {
		panic(err)
	}
	if !strings.Contains(string(data), `"meta.k8s.io/v1"`) {
		panic("expected v1, got " + string(data))
	}
	return io.NopCloser(bytes.NewReader(data))
}

// emptyTableObjBody builds an empty table response
func emptyTableObjBody(codec runtime.Codec) io.ReadCloser {
	table := &metav1.Table{
		ColumnDefinitions: podColumns,
	}
	return io.NopCloser(strings.NewReader(runtime.EncodeOrDie(codec, table)))
}
