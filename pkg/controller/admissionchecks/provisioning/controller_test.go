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

package provisioning

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

// placeholderImage is the image that admissioncheck.PreparePodSpecForPodTemplate
// sets on containers without one.
const placeholderImage = "kueue.x-k8s.io/placeholder-image:placeholder"

var (
	errInvalidPodTemplate         = errors.New("invalid PodTemplate error")
	errGetResourceFlavor          = errors.New("get ResourceFlavor error")
	errRequestChanged             = errors.New("ProvisioningRequest changed before its deletion")
	errGetPodTemplate             = errors.New("get PodTemplate error")
	errListWorkloads              = errors.New("list Workloads error")
	errInvalidProvisioningRequest = errors.New("invalid ProvisioningRequest error")
	errProvisioningRequestExists  = apierrors.NewAlreadyExists(
		schema.GroupResource{Group: "autoscaling.x-k8s.io", Resource: "provisioningrequests"}, "wl-check1-1")
)

func TestSanitizeProvisioningRequestPodTemplate(t *testing.T) {
	staleAnnotations := map[string]string{
		autoscaling.ProvisioningRequestPodAnnotationKey: "old-request",
		autoscaling.ProvisioningClassPodAnnotationKey:   "old-class",
		kueue.WorkloadAnnotation:                        "old-workload",
		kueue.WorkloadSliceNameAnnotation:               "old-slice",
		"example.com/preserved":                         "true",
	}
	cases := map[string]struct {
		featureEnabled   bool
		elastic          bool
		wantAnnos        map[string]string
		wantGatesCleared bool
	}{
		"elastic workload removes stale annotations": {
			featureEnabled:   true,
			elastic:          true,
			wantAnnos:        map[string]string{"example.com/preserved": "true"},
			wantGatesCleared: true,
		},
		"feature disabled preserves annotations": {
			featureEnabled: false,
			elastic:        true,
			wantAnnos:      staleAnnotations,
		},
		"non-elastic workload preserves annotations": {
			featureEnabled: true,
			wantAnnos:      staleAnnotations,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, tc.featureEnabled)
			template := corev1.PodTemplateSpec{
				Annotations: maps.Clone(staleAnnotations),
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{
						{Name: kueue.ElasticJobSchedulingGate},
						{Name: "example.com/other-gate"},
					},
					Containers: []corev1.Container{{
						Name:  "c",
						Image: "img",
					}},
				},
			}
			wl := utiltestingapi.MakeWorkload("wl", TestNamespace)
			if tc.elastic {
				wl.Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)
			}

			sanitizeProvisioningRequestPodTemplate(&template, wl.Obj())

			if diff := cmp.Diff(tc.wantAnnos, template.Annotations); diff != "" {
				t.Errorf("Unexpected annotations (-want,+got):\n%s", diff)
			}
			if tc.wantGatesCleared && len(template.Spec.SchedulingGates) != 0 {
				t.Errorf("expected all scheduling gates cleared, got %#v", template.Spec.SchedulingGates)
			}
			if !tc.wantGatesCleared && len(template.Spec.SchedulingGates) != 2 {
				t.Errorf("expected scheduling gates preserved, got %#v", template.Spec.SchedulingGates)
			}
		})
	}
}

func TestBuildPodTemplateVolumeDevices(t *testing.T) {
	pvc := corev1.Volume{
		Name:                  "data",
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
	}
	ephemeral := corev1.Volume{
		Name:      "scratch",
		Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{}},
	}
	emptyDir := corev1.Volume{Name: "state", EmptyDir: &corev1.EmptyDirVolumeSource{}}
	dataDevice := corev1.VolumeDevice{Name: "data", DevicePath: "/dev/data"}
	scratchDevice := corev1.VolumeDevice{Name: "scratch", DevicePath: "/dev/scratch"}
	stateDevice := corev1.VolumeDevice{Name: "state", DevicePath: "/dev/state"}
	stateMount := corev1.VolumeMount{Name: "state", MountPath: "/state"}
	cases := map[string]struct {
		podSet   *kueue.PodSet
		wantSpec corev1.PodSpec
	}{
		"devices backed by PersistentVolumeClaim or Ephemeral volumes are kept": {
			podSet: utiltestingapi.MakePodSet("workers", 1).Volumes(pvc, ephemeral).
				InitContainers(corev1.Container{Name: "init", Image: "image", VolumeDevices: []corev1.VolumeDevice{scratchDevice}}).
				Containers(corev1.Container{Name: "c", Image: "image", VolumeDevices: []corev1.VolumeDevice{dataDevice, scratchDevice}}).Obj(),
			wantSpec: corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				Volumes:        []corev1.Volume{pvc, ephemeral},
				InitContainers: []corev1.Container{{Name: "init", Image: "image", VolumeDevices: []corev1.VolumeDevice{scratchDevice}}},
				Containers:     []corev1.Container{{Name: "c", Image: "image", VolumeDevices: []corev1.VolumeDevice{dataDevice, scratchDevice}}},
			},
		},
		"devices without a volume are dropped from init and regular containers": {
			podSet: utiltestingapi.MakePodSet("workers", 1).Volumes(pvc).
				InitContainers(corev1.Container{Name: "init", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice}}).
				Containers(
					corev1.Container{Name: "c1", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice, dataDevice}},
					corev1.Container{Name: "c2", Image: "image", VolumeDevices: []corev1.VolumeDevice{scratchDevice}},
				).Obj(),
			wantSpec: corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				Volumes:        []corev1.Volume{pvc},
				InitContainers: []corev1.Container{{Name: "init", Image: "image"}},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeDevices: []corev1.VolumeDevice{dataDevice}},
					{Name: "c2", Image: "image"},
				},
			},
		},
		// A StatefulSet volumeClaimTemplate replaces a pod template volume with the same name, so the Workload can keep an emptyDir for a device.
		"device whose volume is an emptyDir is dropped": {
			podSet: utiltestingapi.MakePodSet("workers", 1).Volumes(emptyDir).
				Containers(corev1.Container{Name: "c", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice}}).Obj(),
			wantSpec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Volumes:       []corev1.Volume{emptyDir},
				Containers:    []corev1.Container{{Name: "c", Image: "image"}},
			},
		},
		"device of a volume that another container mounts is dropped after the placeholder is added": {
			podSet: utiltestingapi.MakePodSet("workers", 1).Containers(
				corev1.Container{Name: "c1", Image: "image", VolumeMounts: []corev1.VolumeMount{stateMount}},
				corev1.Container{Name: "c2", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice}},
			).Obj(),
			wantSpec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Volumes:       []corev1.Volume{emptyDir},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeMounts: []corev1.VolumeMount{stateMount}},
					{Name: "c2", Image: "image"},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			c := &Controller{client: builder.Build()}
			wl := utiltestingapi.MakeWorkload("wl", TestNamespace).Obj()
			original := tc.podSet.DeepCopy()
			got, err := c.buildPodTemplate(ctx, wl, "template", tc.podSet, &kueue.PodSetAssignment{Name: "workers"})
			if err != nil {
				t.Fatalf("buildPodTemplate: %v", err)
			}
			wantMeta := metav1.ObjectMeta{
				Name: "template", Namespace: TestNamespace,
				Labels:          map[string]string{constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(wl, kueue.SchemeGroupVersion.WithKind("Workload"))},
			}
			want := &corev1.PodTemplate{
				ObjectMeta: wantMeta,
				Template:   corev1.PodTemplateSpec{Spec: tc.wantSpec},
			}
			if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected pod template (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(original, tc.podSet); diff != "" {
				t.Errorf("PodSet changed (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClearStaleAdmissionAnnotations(t *testing.T) {
	template := corev1.PodTemplateSpec{
		Annotations: map[string]string{
			autoscaling.ProvisioningRequestPodAnnotationKey: "old-request",
			autoscaling.ProvisioningClassPodAnnotationKey:   "old-class",
			kueue.WorkloadAnnotation:                        "old-workload",
			kueue.WorkloadSliceNameAnnotation:               "old-slice",
			"example.com/preserved":                         "true",
		},
	}

	clearStaleAdmissionAnnotations(&template)

	want := map[string]string{"example.com/preserved": "true"}
	if diff := cmp.Diff(want, template.Annotations); diff != "" {
		t.Errorf("Unexpected annotations after clearing stale admission metadata (-want,+got):\n%s", diff)
	}
}

func TestMergePodSetsOmitsUnchangedElasticSlicePodSets(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, true)
	prcSpec := &kueue.ProvisioningRequestConfigSpec{}
	now := time.Now()

	makeWL := func(headCount, workerCount int) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", TestNamespace).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			PodSets(
				*utiltestingapi.MakePodSet("head", headCount).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakePodSet("default", workerCount).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
				kueue.PodSetAssignment{
					Name:  "head",
					Count: new(int32(headCount)),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "flv1",
					},
				},
				kueue.PodSetAssignment{
					Name:  "default",
					Count: new(int32(workerCount)),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "flv2",
					},
				},
			).Obj(), now).
			Obj()
	}

	cases := map[string]struct {
		wl              *kueue.Workload
		previousCounts  workload.PodSetsCounts
		wantPodSetNames []kueue.PodSetReference
		wantCounts      []int32
	}{
		"first slice includes head and skips zero workers": {
			wl:              makeWL(1, 0),
			wantPodSetNames: []kueue.PodSetReference{"head"},
			wantCounts:      []int32{1},
		},
		"elastic worker scale-up omits unchanged head": {
			wl: makeWL(1, 2),
			previousCounts: workload.PodSetsCounts{
				"head":    1,
				"default": 0,
			},
			wantPodSetNames: []kueue.PodSetReference{"default"},
			wantCounts:      []int32{2},
		},
		"elastic worker scale 2 to 4 requests only the increment": {
			wl: makeWL(1, 4),
			previousCounts: workload.PodSetsCounts{
				"head":    1,
				"default": 2,
			},
			wantPodSetNames: []kueue.PodSetReference{"default"},
			wantCounts:      []int32{2},
		},
		"fully covered previous counts request nothing": {
			wl: makeWL(1, 2),
			previousCounts: workload.PodSetsCounts{
				"head":    1,
				"default": 2,
			},
			wantPodSetNames: []kueue.PodSetReference{},
			wantCounts:      []int32{},
		},
		"no previous counts keeps both podSets": {
			wl:              makeWL(1, 2),
			wantPodSetNames: []kueue.PodSetReference{"head", "default"},
			wantCounts:      []int32{1, 2},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			got, err := mergePodSets(ctx, builder.Build(), tc.wl, prcSpec, tc.previousCounts)
			if err != nil {
				t.Fatalf("mergePodSets: %v", err)
			}
			gotNames := make([]kueue.PodSetReference, len(got))
			gotCounts := make([]int32, len(got))
			for i := range got {
				gotNames[i] = got[i].Name
				gotCounts[i] = got[i].Count
			}
			if diff := cmp.Diff(tc.wantPodSetNames, gotNames); diff != "" {
				t.Errorf("unexpected podSet names (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCounts, gotCounts); diff != "" {
				t.Errorf("unexpected counts (-want +got):\n%s", diff)
			}
		})
	}
}

// TestPreviousSlicePodSetCounts covers the gating only; the baseline
// computation itself is tested in workloadslicing.TestPreviousAdmittedPodSetCounts.
func TestPreviousSlicePodSetCounts(t *testing.T) {
	now := time.Now()
	admitted := utiltestingapi.MakeWorkload("admitted", TestNamespace).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
		PodSets(*utiltestingapi.MakePodSet("workers", 2).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			kueue.PodSetAssignment{Name: "workers", Count: new(int32(2))},
		).Obj(), now).
		AdmittedAt(true, now).
		FinishedAt(now).
		Obj()
	elastic := utiltestingapi.MakeWorkload("current", TestNamespace).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
		Obj()

	cases := map[string]struct {
		featureEnabled bool
		current        *kueue.Workload
		wantCounts     workload.PodSetsCounts
	}{
		"elastic workload with the feature enabled gets the admitted baseline": {
			featureEnabled: true,
			current:        elastic,
			wantCounts:     workload.PodSetsCounts{"workers": 2},
		},
		"feature disabled requests the full size": {
			featureEnabled: false,
			current:        elastic,
		},
		"non-elastic workload requests the full size": {
			featureEnabled: true,
			current:        utiltestingapi.MakeWorkload("non-elastic", TestNamespace).Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, tc.featureEnabled)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			c := &Controller{client: builder.WithObjects(admitted).Build()}
			got, err := c.previousSlicePodSetCounts(ctx, tc.current)
			if err != nil {
				t.Fatalf("previousSlicePodSetCounts: %v", err)
			}
			if diff := cmp.Diff(tc.wantCounts, got); diff != "" {
				t.Errorf("unexpected effective counts (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestPodSetUpdates calls podSetUpdates directly: Reconcile lists the slices in
// reqIsNeeded first, so only here can the slice that a workload replaces be
// deleted right after the List in requestBaseline returns it.
func TestPodSetUpdates(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		mergePolicy *kueue.ProvisioningRequestConfigPodSetMergePolicy
		slices      []*kueue.Workload
		// deletedAfterRead is the slice that is deleted right after a List first returns it.
		deletedAfterRead string
		listErr          error
		templates        []*corev1.PodTemplate
		workload         *kueue.Workload
		request          *autoscaling.ProvisioningRequest
		want             []kueue.PodSetUpdate
		wantErr          error
	}{
		"slice that the workload replaces is deleted after its counts are read": {
			// The request was created for two more ps1 pods while wl-prev held one ps1 pod and two ps2 pods.
			// Counted from wl-older instead, ps1 and ps2 would each add one pod, which matches the request.
			mergePolicy: new(kueue.IdenticalPodTemplates),
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-older", TestNamespace).
					Creation(now.Add(-2*time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Creation(now.Add(-time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
			},
			deletedAfterRead: "wl-prev",
			templates: []*corev1.PodTemplate{
				utiltesting.MakePodTemplate("ppt-wl-check1-1-ps1", TestNamespace).
					Containers(*utiltesting.MakeContainer().Name("c").Image(placeholderImage).WithResourceReq(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
				Annotation(workloadslicing.WorkloadSliceReplacementFor, TestNamespace+"/wl-prev").
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				).Obj(), now).
				Obj(),
			request: utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
				PodSet("ppt-wl-check1-1-ps1", 2).
				ProvisioningClass("class1").
				Obj(),
			want: []kueue.PodSetUpdate{
				{
					Name: "ps1",
					Annotations: map[string]string{
						autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
						autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
					},
				},
			},
		},
		"listing the slices fails for a workload that replaces another": {
			mergePolicy: new(kueue.IdenticalPodTemplates),
			listErr:     errListWorkloads,
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
				Annotation(workloadslicing.WorkloadSliceReplacementFor, TestNamespace+"/wl-prev").
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				).Obj(), now).
				Obj(),
			request: utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
				PodSet("ppt-wl-check1-1-ps1", 2).
				ProvisioningClass("class1").
				Obj(),
			wantErr: errListWorkloads,
		},
		"listing the slices fails for a workload that replaces none": {
			mergePolicy: new(kueue.IdenticalPodTemplates),
			listErr:     errListWorkloads,
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				).Obj(), now).
				Obj(),
			request: utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
				PodSet("ppt-wl-check1-1-ps1", 5).
				ProvisioningClass("class1").
				Obj(),
			wantErr: errListWorkloads,
		},
		"without a merge policy, the slices are not listed": {
			listErr: errListWorkloads,
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
				Annotation(workloadslicing.WorkloadSliceReplacementFor, TestNamespace+"/wl-prev").
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				).Obj(), now).
				Obj(),
			request: utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
				PodSet("ppt-wl-check1-1-ps1", 2).
				ProvisioningClass("class1").
				Obj(),
			want: []kueue.PodSetUpdate{
				{
					Name: "ps1",
					Annotations: map[string]string{
						autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
						autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
					},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesForProvisioningRequests, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			builder = builder.WithObjects(utiltestingapi.MakeResourceFlavor("flv1").Obj())
			for _, slice := range tc.slices {
				builder = builder.WithObjects(slice)
			}
			for _, tmpl := range tc.templates {
				builder = builder.WithObjects(tmpl)
			}
			builder = builder.WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*kueue.WorkloadList); ok && tc.listErr != nil {
						return tc.listErr
					}
					if err := client.List(ctx, list, opts...); err != nil {
						return err
					}
					wls, ok := list.(*kueue.WorkloadList)
					if !ok || !slices.ContainsFunc(wls.Items, func(wl kueue.Workload) bool { return wl.Name == tc.deletedAfterRead }) {
						return nil
					}
					return client.Delete(ctx, utiltestingapi.MakeWorkload(tc.deletedAfterRead, TestNamespace).Obj())
				},
			})
			c := &Controller{client: builder.Build()}
			prc := utiltestingapi.MakeProvisioningRequestConfig("config1").Obj()
			prc.Spec.PodSetMergePolicy = tc.mergePolicy
			got, err := c.podSetUpdates(ctx, tc.workload, tc.request, prc)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("unexpected PodSetUpdates (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestCanKeepPodSets(t *testing.T) {
	now := time.Now()
	// wl replaces wl-prev, which holds one ps1 pod and two ps2 pods, so a new request
	// asks for two more ps1 pods.
	wl := utiltestingapi.MakeWorkload("wl", TestNamespace).
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
		Annotation(workloadslicing.WorkloadSliceReplacementFor, TestNamespace+"/wl-prev").
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
			utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
			utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
		).Obj(), now).
		Obj()
	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		slices       []*kueue.Workload
		listErr      error
		podTemplate  string
		count        int32
		want         bool
	}{
		"request created against the slice that is still admitted": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true},
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Creation(now.Add(-time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			podTemplate: "ppt-wl-check1-1-ps1",
			count:       2,
			want:        true,
		},
		"request whose count differs from merging against that slice": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true},
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Creation(now.Add(-time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			podTemplate: "ppt-wl-check1-1-ps1",
			count:       3,
			want:        false,
		},
		"request whose PodTemplate is named after another PodSet": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true},
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Creation(now.Add(-time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			podTemplate: "ppt-wl-check1-1-ps2",
			count:       2,
			want:        false,
		},
		"slice the request was created against is gone": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true},
			// Counted from wl-older, ps1 and ps2 would add three pods.
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-older", TestNamespace).
					Creation(now.Add(-2*time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			podTemplate: "ppt-wl-check1-1-ps1",
			count:       2,
			want:        true,
		},
		"request created with the gate off, against all pods of the Workload": {
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Creation(now.Add(-time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			podTemplate: "ppt-wl-check1-1-ps1",
			count:       5,
			want:        true,
		},
		"listing the slices fails": {
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true},
			slices: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Creation(now.Add(-time.Hour)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			listErr:     errListWorkloads,
			podTemplate: "ppt-wl-check1-1-ps1",
			count:       3,
			want:        true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for featureGate, enabled := range tc.featureGates {
				features.SetFeatureGateDuringTest(t, featureGate, enabled)
			}
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			builder = builder.WithObjects(utiltestingapi.MakeResourceFlavor("flv1").Obj())
			for _, slice := range tc.slices {
				builder = builder.WithObjects(slice)
			}
			builder = builder.WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, client client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*kueue.WorkloadList); ok && tc.listErr != nil {
						return tc.listErr
					}
					return client.List(ctx, list, opts...)
				},
			})
			c := &Controller{client: builder.Build()}
			prc := utiltestingapi.MakeProvisioningRequestConfig("config1").PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()
			req := utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
				PodSet(tc.podTemplate, tc.count).
				ProvisioningClass("class1").
				Obj()
			if diff := cmp.Diff(tc.want, c.canKeepPodSets(ctx, wl, req, prc)); diff != "" {
				t.Errorf("canKeepPodSets() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

var (
	wlCmpOptions = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreTypes(metav1.ObjectMeta{}, metav1.TypeMeta{}),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(kueue.RequeueState{}, "RequeueAt"),
		cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"),
	}

	reqCmpOptions = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreTypes(metav1.ObjectMeta{}, metav1.TypeMeta{}),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	}

	tmplCmpOptions = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreTypes(metav1.TypeMeta{}),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
		cmpopts.IgnoreFields(corev1.PodSpec{}, "RestartPolicy"),
	}

	// tmplCmpOptions without RestartPolicy ignore — for tests that assert skip-on-equivalent preserves spec.
	tmplCmpOptionsWithRestartPolicy = cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.IgnoreTypes(metav1.TypeMeta{}),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	}

	acCmpOptions = cmp.Options{
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	}
)

func requestWithConditions(r *autoscaling.ProvisioningRequest, conditions []metav1.Condition) *autoscaling.ProvisioningRequest {
	r = r.DeepCopy()
	for _, condition := range conditions {
		apimeta.SetStatusCondition(&r.Status.Conditions, condition)
	}
	return r
}

func requestWithCondition(r *autoscaling.ProvisioningRequest, conditionType string, status metav1.ConditionStatus) *autoscaling.ProvisioningRequest {
	r = r.DeepCopy()
	apimeta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{
		Type:    conditionType,
		Status:  status,
		Message: "By test",
	})
	return r
}

func TestMergePodSetsSkipsZeroCounts(t *testing.T) {
	makeWorkload := func(specCounts, admissionCounts []int32) *kueue.Workload {
		podSets := make([]kueue.PodSet, len(specCounts))
		assignments := make([]kueue.PodSetAssignment, len(admissionCounts))
		for i := range specCounts {
			name := kueue.PodSetReference(fmt.Sprintf("ps%d", i))
			podSets[i] = *utiltestingapi.MakePodSet(name, int(specCounts[i])).
				Request(corev1.ResourceCPU, "1").
				Obj()
			assignments[i] = kueue.PodSetAssignment{
				Name:  name,
				Count: new(admissionCounts[i]),
			}
		}
		return utiltestingapi.MakeWorkload("wl", TestNamespace).
			PodSets(podSets...).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("q").PodSets(assignments...).Obj(), time.Now()).
			Obj()
	}

	cases := map[string]struct {
		workload    *kueue.Workload
		mergePolicy *kueue.ProvisioningRequestConfigPodSetMergePolicy
		wantNames   []kueue.PodSetReference
		wantGroups  [][]kueue.PodSetReference
		wantCounts  []int32
	}{
		"zero spec count": {
			workload:   makeWorkload([]int32{0, 2}, []int32{0, 2}),
			wantNames:  []kueue.PodSetReference{"ps1"},
			wantGroups: [][]kueue.PodSetReference{{"ps1"}},
			wantCounts: []int32{2},
		},
		"zero admission count override": {
			workload:   makeWorkload([]int32{1, 2}, []int32{0, 2}),
			wantNames:  []kueue.PodSetReference{"ps1"},
			wantGroups: [][]kueue.PodSetReference{{"ps1"}},
			wantCounts: []int32{2},
		},
		"zero count does not block compatible merging": {
			workload:    makeWorkload([]int32{1, 2, 3}, []int32{0, 2, 3}),
			mergePolicy: new(kueue.IdenticalPodTemplates),
			wantNames:   []kueue.PodSetReference{"ps1"},
			wantGroups:  [][]kueue.PodSetReference{{"ps1", "ps2"}},
			wantCounts:  []int32{5},
		},
		"zero count between compatible podSets is not a group member": {
			workload:    makeWorkload([]int32{2, 1, 3}, []int32{2, 0, 3}),
			mergePolicy: new(kueue.IdenticalPodTemplates),
			wantNames:   []kueue.PodSetReference{"ps0"},
			wantGroups:  [][]kueue.PodSetReference{{"ps0", "ps2"}},
			wantCounts:  []int32{5},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			got, err := mergePodSets(ctx, builder.Build(), tc.workload, &kueue.ProvisioningRequestConfigSpec{
				PodSetMergePolicy: tc.mergePolicy,
			}, nil)
			if err != nil {
				t.Fatalf("mergePodSets() error = %v", err)
			}
			gotNames := make([]kueue.PodSetReference, len(got))
			gotGroups := make([][]kueue.PodSetReference, len(got))
			gotCounts := make([]int32, len(got))
			for i := range got {
				gotNames[i] = got[i].Name
				gotGroups[i] = got[i].Names
				gotCounts[i] = got[i].Count
			}
			if diff := cmp.Diff(tc.wantNames, gotNames); diff != "" {
				t.Errorf("unexpected PodSet names (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantGroups, gotGroups); diff != "" {
				t.Errorf("unexpected PodSet groups (-want/+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCounts, gotCounts); diff != "" {
				t.Errorf("unexpected PodSet counts (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestMergePodSetsComparesEffectiveTemplates(t *testing.T) {
	tolerationA := corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "a", Effect: corev1.TaintEffectNoSchedule}
	tolerationB := corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "b", Effect: corev1.TaintEffectNoSchedule}

	type mergedPodSet struct {
		Name  kueue.PodSetReference
		Count int32
	}

	cases := map[string]struct {
		flavors     []kueue.ResourceFlavor
		podSets     []kueue.PodSet
		assignments []kueue.PodSetAssignment
		want        []mergedPodSet
	}{
		"same flavor": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 4}},
		},
		"flavors with different node labels": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
				*utiltestingapi.MakeResourceFlavor("flv2").NodeLabel("zone", "b").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv2", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 2}, {Name: "ps1", Count: 2}},
		},
		"different flavors with the same node labels and tolerations": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Toleration(tolerationA).Obj(),
				*utiltestingapi.MakeResourceFlavor("flv2").NodeLabel("zone", "a").Toleration(tolerationA).Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv2", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 4}},
		},
		"flavors with the same node labels and different tolerations": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Toleration(tolerationA).Obj(),
				*utiltestingapi.MakeResourceFlavor("flv2").NodeLabel("zone", "a").Toleration(tolerationB).Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv2", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 2}, {Name: "ps1", Count: 2}},
		},
		"same CPU flavor and memory flavors with different node labels": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("cpu").NodeLabel("cpu", "fast").Obj(),
				*utiltestingapi.MakeResourceFlavor("mem1").NodeLabel("memory", "a").Obj(),
				*utiltestingapi.MakeResourceFlavor("mem2").NodeLabel("memory", "b").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Request(corev1.ResourceMemory, "1Gi").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Request(corev1.ResourceMemory, "1Gi").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "cpu", "1").Assignment(corev1.ResourceMemory, "mem1", "1Gi").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "cpu", "1").Assignment(corev1.ResourceMemory, "mem2", "1Gi").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 2}, {Name: "ps1", Count: 2}},
		},
		"node selector of a PodSet equal to the node labels of its flavor": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").NodeSelector(map[string]string{"zone": "a"}).Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 4}},
		},
		"GPU only in the limits of one PodSet": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 1).Request(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Limit("example.com/gpu", "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Assignment("example.com/gpu", "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 1}, {Name: "ps1", Count: 2}},
		},
		"GPU only in the limits of an init container of one PodSet": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").WithResourceLimit("example.com/gpu", "1").Obj()).
					Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Assignment("example.com/gpu", "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 1}, {Name: "ps1", Count: 2}},
		},
		"GPU in the requests of one PodSet and only in the limits of another": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Request("example.com/gpu", "1").Limit("example.com/gpu", "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Limit("example.com/gpu", "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Assignment("example.com/gpu", "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Assignment("example.com/gpu", "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 2}, {Name: "ps1", Count: 2}},
		},
		"GPU only in the limits of both PodSets": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Limit("example.com/gpu", "1").Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Limit("example.com/gpu", "1").Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Assignment("example.com/gpu", "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Assignment("example.com/gpu", "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 4}},
		},
		"different overheads": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}).Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}).Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 2}, {Name: "ps1", Count: 2}},
		},
		"same overheads": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}).Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").PodOverHead(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}).Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 4}},
		},
		"same tolerations in a different order": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 2).Request(corev1.ResourceCPU, "1").Toleration(tolerationA).Toleration(tolerationB).Obj(),
				*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Toleration(tolerationB).Toleration(tolerationA).Obj(),
			},
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 4}},
		},
		"init containers with the same requests and a sidecar in only one PodSet": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
					Obj(),
			},
			// The Pod of ps0 requests 1 CPU and the Pod of ps1 2 CPU.
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "2").Count(1).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 1}, {Name: "ps1", Count: 1}},
		},
		"sidecars with the same requests": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
					Obj(),
				*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(*utiltesting.MakeContainer().Name("init").WithResourceReq(corev1.ResourceCPU, "1").AsSidecar().Obj()).
					Obj(),
			},
			// The Pod of each PodSet requests 2 CPU.
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "2").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "2").Count(1).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 2}},
		},
		"init containers with the same requests and sidecars at different positions": {
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("zone", "a").Obj(),
			},
			podSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("ps0", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(
						*utiltesting.MakeContainer().Name("first").WithResourceReq(corev1.ResourceCPU, "2").AsSidecar().Obj(),
						*utiltesting.MakeContainer().Name("second").WithResourceReq(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").
					InitContainers(
						*utiltesting.MakeContainer().Name("first").WithResourceReq(corev1.ResourceCPU, "2").Obj(),
						*utiltesting.MakeContainer().Name("second").WithResourceReq(corev1.ResourceCPU, "2").AsSidecar().Obj(),
					).
					Obj(),
			},
			// The Pod of ps0 requests 4 CPU and the Pod of ps1 3 CPU.
			assignments: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("ps0").Assignment(corev1.ResourceCPU, "flv1", "4").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "3").Count(1).Obj(),
			},
			want: []mergedPodSet{{Name: "ps0", Count: 1}, {Name: "ps1", Count: 1}},
		},
	}

	for name, tc := range cases {
		for _, mergePolicy := range []kueue.ProvisioningRequestConfigPodSetMergePolicy{kueue.IdenticalPodTemplates, kueue.IdenticalWorkloadSchedulingRequirements} {
			t.Run(fmt.Sprintf("%s, %s", name, mergePolicy), func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				builder, ctx := getClientBuilder(ctx)
				cl := builder.WithLists(&kueue.ResourceFlavorList{Items: tc.flavors}).Build()
				wl := utiltestingapi.MakeWorkload("wl", TestNamespace).
					PodSets(tc.podSets...).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q").PodSets(tc.assignments...).Obj(), time.Now()).
					Obj()

				got, err := mergePodSets(ctx, cl, wl, &kueue.ProvisioningRequestConfigSpec{
					PodSetMergePolicy: &mergePolicy,
				}, nil)
				if err != nil {
					t.Fatalf("mergePodSets() error = %v", err)
				}
				gotMerged := make([]mergedPodSet, len(got))
				for i := range got {
					gotMerged[i] = mergedPodSet{Name: got[i].Name, Count: got[i].Count}
				}
				if diff := cmp.Diff(tc.want, gotMerged); diff != "" {
					t.Errorf("unexpected merged PodSets (-want/+got):\n%s", diff)
				}
			})
		}
	}
}

func TestReqIsNeeded(t *testing.T) {
	makeWorkload := func(specCount int32, admissionCount *int32, includeAssignment bool) *kueue.Workload {
		builder := utiltestingapi.MakeWorkload("wl", TestNamespace).
			PodSets(*utiltestingapi.MakePodSet("ps", int(specCount)).
				Request(corev1.ResourceCPU, "1").
				Obj())
		admission := utiltestingapi.MakeAdmission("q")
		if includeAssignment {
			admission = admission.PodSets(kueue.PodSetAssignment{
				Name:  "ps",
				Count: admissionCount,
			})
		}
		return builder.ReserveQuotaAt(admission.Obj(), time.Now()).Obj()
	}
	draOnlyWorkload := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(*utiltestingapi.MakePodSet("ps", 1).
			ResourceClaimTemplate("gpu", "gpu-template").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("q").
				PodSets(utiltestingapi.MakePodSetAssignment("ps").
					Assignment("example.com/gpu", "gpu-flavor", "1").
					Count(1).
					Obj()).
				Obj(),
			time.Now(),
		).
		Obj()

	cases := map[string]struct {
		workload         *kueue.Workload
		managedResources []corev1.ResourceName
		want             bool
		wantErr          error
	}{
		"positive admitted count needs request": {
			workload:         makeWorkload(1, new(int32(1)), true),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
			want:             true,
		},
		"missing admitted count falls back to spec count": {
			workload:         makeWorkload(1, nil, true),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
			want:             true,
		},
		"zero admitted count does not need request": {
			workload:         makeWorkload(1, new(int32(0)), true),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
		},
		"zero spec count does not require assignment": {
			workload:         makeWorkload(0, nil, false),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
		},
		"missing assignment returns inconsistency error": {
			workload:         makeWorkload(1, nil, false),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
			wantErr:          errInconsistentPodSetAssignments,
		},
		"missing assignment for a later managed podset is an inconsistency": {
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 1).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 1).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q").
						PodSets(kueue.PodSetAssignment{Name: "ps1", Count: new(int32(1))}).
						Obj(),
					time.Now(),
				).
				Obj(),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
			wantErr:          errInconsistentPodSetAssignments,
		},
		"missing assignment with empty managedResources returns inconsistency error": {
			workload: makeWorkload(1, nil, false),
			wantErr:  errInconsistentPodSetAssignments,
		},
		"missing assignment for a podset without managed resources is skipped": {
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 1).
						Request(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 1).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q").
						PodSets(kueue.PodSetAssignment{Name: "ps2", Count: new(int32(1))}).
						Obj(),
					time.Now(),
				).
				Obj(),
			managedResources: []corev1.ResourceName{corev1.ResourceCPU},
			want:             true,
		},
		"DRA-only podset needs request for its logical resource": {
			workload:         draOnlyWorkload,
			managedResources: []corev1.ResourceName{"example.com/gpu"},
			want:             true,
		},
		"DRA-only podset does not need request for another resource": {
			workload:         draOnlyWorkload,
			managedResources: []corev1.ResourceName{"google.com/tpu"},
		},
		"podset with zero admitted usage of the managed resource does not need request": {
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				PodSets(*utiltestingapi.MakePodSet("leader", 1).Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("q").
						PodSets(utiltestingapi.MakePodSetAssignment("leader").
							Assignment("example.com/gpu", "tas-flavor", "0").
							Count(1).
							Obj()).
						Obj(),
					time.Now(),
				).
				Obj(),
			managedResources: []corev1.ResourceName{"example.com/gpu"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			prc := utiltestingapi.MakeProvisioningRequestConfig("config").
				ManagedResources(tc.managedResources).
				Obj()
			got, err := (&Controller{}).reqIsNeeded(t.Context(), tc.workload, prc)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}
			if got != tc.want {
				t.Errorf("reqIsNeeded() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestReconcile(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	baseWorkload := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 4).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			*utiltestingapi.MakePodSet("ps2", 4).
				Request(corev1.ResourceMemory, "1M").
				Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
			kueue.PodSetAssignment{
				Name: "ps1",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: "flv1",
				},
				ResourceUsage: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("4"),
				},
				Count: new(int32(4)),
			},
			kueue.PodSetAssignment{
				Name: "ps2",
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: "flv2",
				},
				ResourceUsage: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("3M"),
				},
				Count: new(int32(3)),
			},
		).
			Obj(), now).
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "check1",
			State: kueue.CheckStatePending,
		}, kueue.AdmissionCheckState{
			Name:  "not-provisioning",
			State: kueue.CheckStatePending,
		})

	baseWorkloadWithCheck1Ready := baseWorkload.DeepCopy()
	workloadpatching.SetAdmissionCheckState(&baseWorkloadWithCheck1Ready.Status.AdmissionChecks, kueue.AdmissionCheckState{
		Name:  "check1",
		State: kueue.CheckStateReady,
	}, fakeClock)

	elasticProvisioningGates := map[featuregate.Feature]bool{
		features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
	}

	baseFlavor1 := utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("f1l1", "v1").
		Toleration(corev1.Toleration{
			Key:      "f1t1k",
			Value:    "f1t1v",
			Operator: corev1.TolerationOpEqual,
			Effect:   corev1.TaintEffectNoSchedule,
		}).
		Obj()
	baseFlavor2 := utiltestingapi.MakeResourceFlavor("flv2").NodeLabel("f2l1", "v1").Obj()

	workloadOwnerGVK := schema.GroupVersionKind{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: "Workload"}
	baseRequest := utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
		Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
		OwnerReference(workloadOwnerGVK, "wl", "").
		PodSet("ppt-wl-check1-1-ps1", 4).
		PodSet("ppt-wl-check1-1-ps2", 3).
		ProvisioningClass("class1").
		WithParameter("p1", "v1")

	// ps1 and ps2 merged into one PodSet, which the current merge keeps apart.
	staleMergedRequest := utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
		Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
		OwnerReference(workloadOwnerGVK, "wl", "").
		PodSet("ppt-wl-check1-1-ps1", 7).
		ProvisioningClass("class1").
		WithParameter("p1", "v1").
		Obj()

	baseRequestAttempt2 := utiltestingapi.MakeProvisioningRequest("wl-check1-2", TestNamespace).
		Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
		OwnerReference(workloadOwnerGVK, "wl", "").
		PodSet("ppt-wl-check1-1-ps1", 4).
		PodSet("ppt-wl-check1-1-ps2", 3).
		ProvisioningClass("class1").
		WithParameter("p1", "v1").
		Obj()

	baseTemplate1 := utiltesting.MakePodTemplate("ppt-wl-check1-1-ps1", TestNamespace).
		Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
		Containers(corev1.Container{
			Name:  "c",
			Image: placeholderImage,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"),
				},
			},
		}).
		NodeSelector("f1l1", "v1").
		Toleration(corev1.Toleration{
			Key:      "f1t1k",
			Value:    "f1t1v",
			Operator: corev1.TolerationOpEqual,
			Effect:   corev1.TaintEffectNoSchedule,
		})

	baseTemplate2 := utiltesting.MakePodTemplate("ppt-wl-check1-1-ps2", TestNamespace).
		Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
		Containers(corev1.Container{
			Name:  "c",
			Image: placeholderImage,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("1M"),
				},
			},
		}).
		NodeSelector("f2l1", "v1")

	podLevelWorkload := baseWorkload.Clone().PodSets(
		*utiltestingapi.MakePodSet("ps1", 4).Request(corev1.ResourceCPU, "1").Obj(),
		*utiltestingapi.MakePodSet("ps2", 3).PodLevelRequest(corev1.ResourceMemory, "1M").Obj(),
	).Obj()
	podLevelWorkload.Status.Admission.PodSetAssignments[1] = utiltestingapi.MakePodSetAssignment("ps2").
		Assignment(corev1.ResourceMemory, "flv2", "3M").Count(3).Obj()
	podLevelTemplate := baseTemplate2.Clone().
		Containers(*utiltesting.MakeContainer().Name("c").Image(placeholderImage).Obj()).
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").Obj()
	podLevelTemplate.Template.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1M")},
	}

	draWorkload := baseWorkload.Clone().PodSets(
		*utiltestingapi.MakePodSet("ps1", 4).Request(corev1.ResourceCPU, "1").Obj(),
		*utiltestingapi.MakePodSet("ps2", 3).ResourceClaimTemplate("gpu", "gpu-template").Obj(),
	).Obj()
	draWorkload.Status.Admission.PodSetAssignments[1] = utiltestingapi.MakePodSetAssignment("ps2").
		Assignment("example.com/gpu", "flv2", "3").Count(3).Obj()
	draTemplate := baseTemplate2.Clone().
		Containers(*utiltesting.MakeContainer().Name("c").Image(placeholderImage).Obj()).
		ResourceClaimTemplate("gpu", "gpu-template").
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").Obj()

	// Tenant-precreated PodTemplate at the deterministic name; must be replaced, not reused.
	foreignTemplate1 := utiltesting.MakePodTemplate("ppt-wl-check1-1-ps1", TestNamespace).
		Containers(corev1.Container{
			Name: "c",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1000"),
					"example.com/gpu":  resource.MustParse("8"),
				},
			},
		})

	// Kueue-derived PodTemplates already created for this attempt (skip content Update).
	identicalTemplate1 := baseTemplate1.Clone().ControllerReference(workloadOwnerGVK, "wl", "").Obj()
	identicalTemplate1.Template.Spec.RestartPolicy = corev1.RestartPolicyNever
	identicalTemplate2 := baseTemplate2.Clone().ControllerReference(workloadOwnerGVK, "wl", "").Obj()
	identicalTemplate2.Template.Spec.RestartPolicy = corev1.RestartPolicyNever

	identicalWantTemplate1 := baseTemplate1.Clone().
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
		Obj()
	identicalWantTemplate1.Template.Spec.RestartPolicy = corev1.RestartPolicyNever
	identicalWantTemplate2 := baseTemplate2.Clone().
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
		Obj()
	identicalWantTemplate2.Template.Spec.RestartPolicy = corev1.RestartPolicyNever

	// A PodTemplate already handed to the request. IsControlledBy compares only UIDs, so the request needs one.
	requestOwnedTemplate1 := baseTemplate1.Clone().
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "pr-uid").
		Obj()
	requestOwnedTemplate1.Template.Spec.RestartPolicy = corev1.RestartPolicyNever

	apiDefaultedTemplate1 := identicalTemplate1.DeepCopy()
	apiDefaultedTemplate2 := identicalTemplate2.DeepCopy()
	apiDefaultedWantTemplate1 := identicalWantTemplate1.DeepCopy()
	apiDefaultedWantTemplate2 := identicalWantTemplate2.DeepCopy()
	for _, pt := range []*corev1.PodTemplate{apiDefaultedTemplate1, apiDefaultedTemplate2, apiDefaultedWantTemplate1, apiDefaultedWantTemplate2} {
		pt.Template.Spec.DNSPolicy = corev1.DNSClusterFirst
		pt.Template.Spec.SchedulerName = corev1.DefaultSchedulerName
		pt.Template.Spec.SecurityContext = &corev1.PodSecurityContext{}
		pt.Template.Spec.TerminationGracePeriodSeconds = new(int64(corev1.DefaultTerminationGracePeriodSeconds))
		pt.Template.Spec.Containers[0].ImagePullPolicy = corev1.PullIfNotPresent
		pt.Template.Spec.Containers[0].TerminationMessagePath = corev1.TerminationMessagePathDefault
		pt.Template.Spec.Containers[0].TerminationMessagePolicy = corev1.TerminationMessageReadFile
	}

	divergentPullPolicyTemplate1 := apiDefaultedTemplate1.DeepCopy()
	divergentPullPolicyTemplate1.Template.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways
	replacedPullPolicyWantTemplate1 := baseTemplate1.Clone().
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
		Obj()
	replacedPullPolicyWantTemplate1.Template.Spec.RestartPolicy = corev1.RestartPolicyNever

	// Same spec as identicalTemplate1, but a non-Workload controller owns it.
	identicalForeignOwnedTemplate1 := baseTemplate1.Clone().
		ControllerReference(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, "foreign-deploy", "foreign-uid").
		Obj()
	identicalForeignOwnedTemplate1.Template.Spec.RestartPolicy = corev1.RestartPolicyNever

	baseConfig := utiltestingapi.MakeProvisioningRequestConfig("config1").ProvisioningClass("class1").WithParameter("p1", "v1")

	var backoffBaseSeconds int32 = 60
	baseConfigWithRetryStrategy := baseConfig.Clone().RetryStrategy(&kueue.ProvisioningRequestRetryStrategy{
		BackoffLimitCount:  new(int32(3)),
		BackoffBaseSeconds: new(backoffBaseSeconds),
		BackoffMaxSeconds:  new(int32(1800)),
	})

	mergingConfig := baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalWorkloadSchedulingRequirements)

	baseConfigWithPodSetUpdates := baseConfigWithRetryStrategy.Clone().PodSetUpdate(kueue.ProvisioningRequestPodSetUpdates{
		NodeSelector: []kueue.ProvisioningRequestPodSetUpdatesNodeSelector{
			{
				Key:                              "node-selector-key",
				ValueFromProvisioningClassDetail: "node-selector-value",
			},
		},
	})

	zeroCountPodSetWorkload := baseWorkload.DeepCopy()
	zeroCountPodSetWorkload.Spec.PodSets[1].Count = 0
	zeroCountPodSetWorkload.Status.Admission.PodSetAssignments[1].Count = new(int32(0))

	zeroEffectiveCountPodSetWorkload := baseWorkload.DeepCopy()
	zeroEffectiveCountPodSetWorkload.Status.Admission.PodSetAssignments[1].Count = new(int32(0))

	ephemeralContainersWorkload := baseWorkload.DeepCopy()
	ephemeralContainersWorkload.Spec.PodSets[0].Template.Spec.EphemeralContainers = []corev1.EphemeralContainer{{Name: "debugger", Image: "busybox"}}
	ephemeralContainersWorkload.Status.AdmissionChecks[0].Message = "Error creating PodTemplate: ephemeral containers not allowed"

	allZeroCountWorkload := zeroCountPodSetWorkload.DeepCopy()
	allZeroCountWorkload.Spec.PodSets[0].Count = 0
	allZeroCountWorkload.Status.Admission.PodSetAssignments[0].Count = new(int32(0))

	baseCheck := utiltestingapi.MakeAdmissionCheck("check1").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, ConfigKind, "config1").
		Obj()
	check2 := utiltestingapi.MakeAdmissionCheck("check2").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, ConfigKind, "config1").
		Obj()
	check2Request := utiltestingapi.MakeProvisioningRequest("wl-check2-1", TestNamespace).
		Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
		OwnerReference(workloadOwnerGVK, "wl", "").
		PodSet("ppt-wl-check2-1-ps1", 4).
		PodSet("ppt-wl-check2-1-ps2", 3).
		ProvisioningClass("class1").
		WithParameter("p1", "v1").
		Obj()

	podSetMergePolicyAssignemnt := []kueue.PodSetAssignment{
		{
			Name: "ps1",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "flv1",
			},
			ResourceUsage: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU: resource.MustParse("1"),
			},
			Count: new(int32(1)),
		},
		{
			Name: "ps2",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "flv1",
			},
			ResourceUsage: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU: resource.MustParse("1"),
			},
			Count: new(int32(2)),
		},
		{
			Name: "ps3",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "flv2",
			},
			ResourceUsage: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceMemory: resource.MustParse("1M"),
			},
			Count: new(int32(2)),
		},
		{
			Name: "ps4",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "flv2",
			},
			ResourceUsage: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceMemory: resource.MustParse("1M"),
			},
			Count: new(int32(1)),
		},
		{
			Name: "ps5",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "flv2",
			},
			ResourceUsage: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceMemory: resource.MustParse("1M"),
			},
			Count: new(int32(1)),
		},
	}

	logsMount := []corev1.VolumeMount{{Name: "logs", MountPath: "/logs"}}
	workloadWithEmptyImage := baseWorkload.DeepCopy()
	workloadWithEmptyImage.Spec.PodSets[0].Template.Spec.Containers = []corev1.Container{
		{
			Name:  "c",
			Image: "ray:2.9.0",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"),
				},
			},
		},
		{
			Name:         "autoscaler",
			VolumeMounts: logsMount,
		},
	}
	filledImageTemplate := baseTemplate1.Clone().
		Containers(
			corev1.Container{
				Name:  "c",
				Image: "ray:2.9.0",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
				},
			},
			corev1.Container{
				Name:         "autoscaler",
				Image:        placeholderImage,
				VolumeMounts: logsMount,
			},
		).
		ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
		Obj()
	filledImageTemplate.Template.Spec.Volumes = []corev1.Volume{{
		Name:     "logs",
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}}

	mergeablePodSetsWorkload := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 1).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			*utiltestingapi.MakePodSet("ps2", 2).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			*utiltestingapi.MakePodSet("ps3", 2).
				Request(corev1.ResourceMemory, "1M").
				Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(podSetMergePolicyAssignemnt[:3]...).Obj(), now).
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "check1",
			State: kueue.CheckStatePending,
		}, kueue.AdmissionCheckState{
			Name:  "not-provisioning",
			State: kueue.CheckStatePending,
		})

	regroupedPodSetsWorkload := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet("ps3", 2).Request(corev1.ResourceCPU, "1").Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
			utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv2", "1").Count(1).Obj(),
			utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "2").Count(2).Obj(),
			utiltestingapi.MakePodSetAssignment("ps3").Assignment(corev1.ResourceCPU, "flv3", "2").Count(2).Obj(),
		).Obj(), now).
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "check1",
			State: kueue.CheckStatePending,
		})

	elasticMergeableWorkload := utiltestingapi.MakeWorkload("wl", TestNamespace).
		Annotations(map[string]string{
			"kueue.x-k8s.io/workload-slice-replacement-for": TestNamespace + "/wl-prev",
			workloadslicing.EnabledAnnotationKey:            workloadslicing.EnabledAnnotationValue,
			kueue.WorkloadSliceNameAnnotation:               "chain",
		}).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
			utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
			utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
		).Obj(), now).
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "check1",
			State: kueue.CheckStatePending,
		}, kueue.AdmissionCheckState{
			Name:  "not-provisioning",
			State: kueue.CheckStatePending,
		})

	cases := map[string]struct {
		interceptorFuncsGet    func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
		interceptorFuncsCreate func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error
		interceptorFuncsUpdate func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.UpdateOption) error
		interceptorFuncsDelete func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.DeleteOption) error

		requests             []autoscaling.ProvisioningRequest
		templates            []corev1.PodTemplate
		checks               []kueue.AdmissionCheck
		configs              []kueue.ProvisioningRequestConfig
		flavors              []kueue.ResourceFlavor
		workload             *kueue.Workload
		additionalWorkloads  []*kueue.Workload
		featureGates         map[featuregate.Feature]bool
		wantReconcileError   error
		wantWorkloads        map[string]*kueue.Workload
		wantRequests         map[string]*autoscaling.ProvisioningRequest
		wantTemplates        map[string]*corev1.PodTemplate
		templateCmpOptions   cmp.Options
		wantRequestsNotFound []string
		wantEvents           []utiltesting.EventRecord
		// Non-nil: listed PodTemplates Updated once for ownership; others Updated zero times.
		wantPodTemplateOwnershipUpdates []string
	}{
		"unrelated workload": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
		},
		"unrelated workload with reservation": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				Obj(),
		},
		"unrelated admitted workload": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				AdmittedAt(true, now).
				Obj(),
		},
		"missing config": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStatePending,
						Message: CheckInactiveMessage,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
		},
		"missing config keeps the ready check of an admitted workload and its request": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks: []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
		},
		"missing config resets the ready check of a workload that is not admitted and deletes its request": {
			workload: baseWorkloadWithCheck1Ready.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStatePending,
						Message: CheckInactiveMessage,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequestsNotFound: []string{baseRequest.Name},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   "Admission check check1 updated state from Ready to Pending with message: " + CheckInactiveMessage,
				},
			},
		},
		"missing config rejects the ready check of an admitted workload whose request reports revoked capacity": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks: []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateRejected,
						Message: "By test",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   "Admission check check1 updated state from Ready to Rejected with message: By test",
				},
			},
		},
		"missing config keeps the rejected check of an admitted workload and its request": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:    "check1",
					State:   kueue.CheckStateRejected,
					Message: "By test",
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				AdmittedAt(true, now).
				Obj(),
			checks: []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateRejected,
						Message: "By test",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
		},
		"config that no longer needs a request rejects the ready check of an admitted workload whose request reports revoked capacity": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{
				*baseConfigWithRetryStrategy.Clone().ManagedResources([]corev1.ResourceName{"example.com/gpu"}).Obj(),
			},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateRejected,
						Message: "By test",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   "Admission check check1 updated state from Ready to Rejected with message: By test",
				},
			},
		},
		"changed config keeps the ready check of an admitted workload and its request": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Clone().WithParameter("p1", "v0").Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: requestWithCondition(baseRequest.Clone().WithParameter("p1", "v0").Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
		},
		"concurrent admission parent keeps the check mirrored from the variant when the config is missing": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
				Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
				AdmittedAt(true, now).
				Obj(),
			checks: []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
					Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
					AdmittedAt(true, now).
					Obj(),
			},
		},
		"concurrent admission parent with a pending check does not create a ProvisioningRequest": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
					Obj(),
			},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"concurrent admission parent removes the requests it owns when finished": {
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
			requests:             []autoscaling.ProvisioningRequest{*baseRequest.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"with config": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"check added to the ClusterQueue of an admitted workload is ready without a request": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: AdmittedBeforeCheckMessage,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantRequestsNotFound: []string{baseRequest.Name},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   "Admission check check1 updated state from Pending to Ready with message: " + AdmittedBeforeCheckMessage,
				},
			},
		},
		"replaces a request in progress whose PodSets were merged differently": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*mergingConfig.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{*staleMergedRequest.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"keeps a provisioned request whose PodSets were merged differently": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*mergingConfig.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(staleMergedRequest, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				staleMergedRequest.Name: requestWithCondition(staleMergedRequest, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"keeps retrying a failed request whose PodSets were merged differently": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*mergingConfig.Clone().RetryLimit(2).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(staleMergedRequest, autoscaling.Failed, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:                "check1",
						State:               kueue.CheckStateRetry,
						Message:             "Retrying after failure: By test",
						RequeueAfterSeconds: new(backoffBaseSeconds),
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				staleMergedRequest.Name: requestWithCondition(staleMergedRequest, autoscaling.Failed, metav1.ConditionTrue),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Retry with message: Retrying after failure: By test`,
				},
			},
		},
		"keeps retrying a request whose booking expired and whose PodSets were merged differently": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*mergingConfig.Clone().RetryLimit(2).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(staleMergedRequest, autoscaling.BookingExpired, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:                "check1",
						State:               kueue.CheckStateRetry,
						Message:             "Retrying after booking expired: By test",
						RequeueAfterSeconds: new(backoffBaseSeconds),
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				staleMergedRequest.Name: requestWithCondition(staleMergedRequest, autoscaling.BookingExpired, metav1.ConditionTrue),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Retry with message: Retrying after booking expired: By test`,
				},
			},
		},
		"rejects the check of a request whose capacity was revoked and whose PodSets were merged differently": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*mergingConfig.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(staleMergedRequest, autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateRejected,
						Message: "By test",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				staleMergedRequest.Name: requestWithCondition(staleMergedRequest, autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   "Admission check check1 updated state from Pending to Rejected with message: By test",
				},
			},
		},
		"keeps a request in progress whose PodSets cannot be merged again": {
			interceptorFuncsGet: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*kueue.ResourceFlavor); ok {
					return errGetResourceFlavor
				}
				return client.Get(ctx, key, obj, opts...)
			},
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*mergingConfig.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{*staleMergedRequest.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				staleMergedRequest.Name: staleMergedRequest.DeepCopy(),
			},
		},
		"keeps a request in progress that is provisioned before Kueue deletes it": {
			interceptorFuncsDelete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if req, ok := obj.(*autoscaling.ProvisioningRequest); ok {
					// The autoscaler provisions the request after Kueue read it.
					if err := cl.Update(ctx, requestWithCondition(req, autoscaling.Provisioned, metav1.ConditionTrue)); err != nil {
						return err
					}
				}
				err := cl.Delete(ctx, obj, opts...)
				if apierrors.IsConflict(err) {
					return errRequestChanged
				}
				return err
			},
			workload:           baseWorkload.DeepCopy(),
			checks:             []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:            []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:            []kueue.ProvisioningRequestConfig{*mergingConfig.DeepCopy()},
			requests:           []autoscaling.ProvisioningRequest{*staleMergedRequest.DeepCopy()},
			wantReconcileError: errRequestChanged,
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				staleMergedRequest.Name: requestWithCondition(staleMergedRequest, autoscaling.Provisioned, metav1.ConditionTrue),
			},
		},
		"creates ProvisioningRequest for a previously stuck Workload with ephemeral containers": {
			workload: ephemeralContainersWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				ephemeralContainersWorkload.GetName(): ephemeralContainersWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(ephemeralContainersWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"strips elastic scheduling gates from ProvisioningRequest PodTemplates": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 4).
						Request(corev1.ResourceCPU, "1").
						SchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 4).
						Request(corev1.ResourceMemory, "1M").
						SchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					kueue.PodSetAssignment{
						Name: "ps1",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv1",
						},
						ResourceUsage: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
						Count: new(int32(4)),
					},
					kueue.PodSetAssignment{
						Name: "ps2",
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv2",
						},
						ResourceUsage: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU: resource.MustParse("3M"),
						},
						Count: new(int32(3)),
					},
				).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				// Templates must match ungated base templates — gates are for
				// real pods only, not CA capacity simulation.
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: TestNamespace, Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"with zero-count PodSet": {
			workload: zeroCountPodSetWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				zeroCountPodSetWorkload.GetName(): zeroCountPodSetWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 4).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(zeroCountPodSetWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"with zero effective-count PodSet": {
			workload: zeroEffectiveCountPodSetWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				zeroEffectiveCountPodSetWorkload.GetName(): zeroEffectiveCountPodSetWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 4).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(zeroEffectiveCountPodSetWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"with only zero-count PodSets": {
			workload: allZeroCountWorkload.DeepCopy(),
			requests: []autoscaling.ProvisioningRequest{
				*baseRequest.DeepCopy(),
			},
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				allZeroCountWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *allZeroCountWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: NoRequestNeeded,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequestsNotFound: []string{baseRequest.Name},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(allZeroCountWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: the provisioning request is not needed`,
				},
			},
		},
		"workload with provreq annotation": {
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotations(map[string]string{
					"provreq.kueue.x-k8s.io/ValidUntilSeconds": "0",
					"invalid-provreq-prefix/Foo1":              "Bar1",
					"another-invalid-provreq-prefix/Foo2":      "Bar2"}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending}).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*utiltestingapi.MakeProvisioningRequestConfig("config1").Obj()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				ProvisioningRequestName("wl", kueue.AdmissionCheckReference(baseCheck.Name), 1): utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-main", 1).
					WithParameter("ValidUntilSeconds", "0").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"remove unnecessary requests": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*utiltestingapi.MakeProvisioningRequest("wl-check2", TestNamespace).
					OwnerReference(workloadOwnerGVK, "wl", "").
					Obj(),
			},
			wantWorkloads:        map[string]*kueue.Workload{baseWorkload.GetName(): baseWorkload.DeepCopy()},
			wantRequestsNotFound: []string{"wl-check2"},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"one template already created": {
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*identicalTemplate1},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing foreign PodTemplate is replaced": {
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*foreignTemplate1.Clone().Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing PodTemplate with different nodeSelector is replaced": {
			// ComparePodTemplate ignores nodeSelector; flavor labels must still force replace.
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{
				*baseTemplate1.Clone().
					NodeSelector("foreign-key", "foreign-value").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing PodTemplate with different Affinity is replaced": {
			// ComparePodTemplate ignores Affinity; leftover placement must still force replace.
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{
				*baseTemplate1.Clone().
					RequiredNodeSelectorRequirement("topology.kubernetes.io/zone", corev1.NodeSelectorOpIn, "zone-a").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing foreign PodTemplate is reused when Retry FG is disabled": {
			// Gate off: reuse divergent PodTemplate and transfer ownership (legacy behavior).
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*foreignTemplate1.Clone().Obj()},
			featureGates: map[featuregate.Feature]bool{
				features.EnforceProvisioningPodTemplateContents: false,
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				foreignTemplate1.Name: foreignTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				foreignTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing divergent Kueue-managed PodTemplate is replaced": {
			// Stale ManagedByKueue template from a prior admission: replace in place.
			// Divergence must be in containers/tolerations (ComparePodTemplate strategy).
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{
				*baseTemplate1.Clone().
					Containers(corev1.Container{
						Name: "c",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("999"),
							},
						},
					}).
					ControllerReference(workloadOwnerGVK, "wl", "").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing identical PodTemplates are not rewritten": {
			// ComparePodTemplate matches existing vs desired; RestartPolicyNever must be preserved (not rewritten).
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*identicalTemplate1, *identicalTemplate2},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: identicalWantTemplate1,
				baseTemplate2.Name: identicalWantTemplate2,
			},
			templateCmpOptions: tmplCmpOptionsWithRestartPolicy,
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing API-defaulted PodTemplates are not rewritten": {
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*apiDefaultedTemplate1, *apiDefaultedTemplate2},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: apiDefaultedWantTemplate1,
				baseTemplate2.Name: apiDefaultedWantTemplate2,
			},
			templateCmpOptions: tmplCmpOptionsWithRestartPolicy,
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing PodTemplate with different ImagePullPolicy is replaced": {
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*divergentPullPolicyTemplate1, *apiDefaultedTemplate2},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: replacedPullPolicyWantTemplate1,
				baseTemplate2.Name: apiDefaultedWantTemplate2,
			},
			templateCmpOptions: tmplCmpOptionsWithRestartPolicy,
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing PodTemplate with forged workload owner is replaced": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{
				*foreignTemplate1.Clone().
					ControllerReference(schema.GroupVersionKind{
						Group:   "kueue.x-k8s.io",
						Version: "v1beta2",
						Kind:    "Workload",
					}, "wl", "").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"pre-existing identical PodTemplate with foreign controller is replaced": {
			// Spec matches identicalTemplate1, but a non-Workload controller owns it.
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{},
			templates: []corev1.PodTemplate{*identicalForeignOwnedTemplate1},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"steady-state reconcile does not update PodTemplates": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 4).
					PodSet("ppt-wl-check1-1-ps2", 3).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			// Already owned by the ProvReq (matching UID): no ownership transfer.
			templates: []corev1.PodTemplate{
				*baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "pr-uid").
					Obj(),
				*baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "pr-uid").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "pr-uid").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "pr-uid").
					Obj(),
			},
			// Empty non-nil slice: assert zero ownership Updates.
			wantPodTemplateOwnershipUpdates: []string{},
		},
		"request out of sync": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-main", 1).
					ProvisioningClass("class1").
					WithParameter("p1", "v0").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"request removed on workload finished": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
				}).
				Obj(),

			checks:               []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:              []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:              []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:             []autoscaling.ProvisioningRequest{*baseRequest.DeepCopy()},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"only the request with a live booking is kept on replaced workload slice": {
			featureGates: elasticProvisioningGates,
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadSliceReplaced,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(), []metav1.Condition{
					{Type: autoscaling.Provisioned, Status: metav1.ConditionTrue},
					{Type: autoscaling.BookingExpired, Status: metav1.ConditionTrue},
				}),
				*requestWithCondition(baseRequestAttempt2, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequestAttempt2.Name: requestWithCondition(baseRequestAttempt2, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"booked request removed on replaced workload slice that was never admitted": {
			// Quota was reserved and the request provisioned, but another check
			// kept the slice from being admitted before a bigger slice replaced
			// it. The next slice's increment is computed from the last admitted
			// slice, so keeping this booking would request the capacity twice.
			featureGates: elasticProvisioningGates,
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				AdmittedAt(false, now).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadSliceReplaced,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"booked request removed on replaced workload slice when elastic provisioning is disabled": {
			// Without ElasticJobsViaWorkloadSlicesForProvisioningRequests no pod
			// is bound to the request, so there is nothing to keep the booking for.
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: false,
			},
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadSliceReplaced,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"unprovisioned request removed on replaced workload slice": {
			featureGates: elasticProvisioningGates,
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadSliceReplaced,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Accepted, metav1.ConditionTrue),
			},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"request with revoked capacity removed on replaced workload slice": {
			featureGates: elasticProvisioningGates,
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadSliceReplaced,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(), []metav1.Condition{
					{Type: autoscaling.Provisioned, Status: metav1.ConditionTrue},
					{Type: autoscaling.CapacityRevoked, Status: metav1.ConditionTrue},
				}),
			},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"booked request removed on admitted elastic slice finished for another reason": {
			// Same admitted elastic slice and live booking as the kept case above;
			// only the Finished reason differs, so this pins the keep to
			// WorkloadSliceReplaced.
			featureGates: elasticProvisioningGates,
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadFinished,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadFinishedReasonSucceeded,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"request removed on workload evicted": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadEvictedByPreemption,
				}).
				Obj(),

			checks:               []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:              []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:              []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:             []autoscaling.ProvisioningRequest{*baseRequest.DeepCopy()},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"request removed on workload evicted by admission check": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadEvictedByAdmissionCheck,
				}).
				Obj(),

			checks:               []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:              []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:              []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:             []autoscaling.ProvisioningRequest{*baseRequest.DeepCopy()},
			templates:            []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantRequestsNotFound: []string{baseRequest.Name},
		},
		"request preserved on workload evicted when cleanup is disabled": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Status: metav1.ConditionTrue,
					Reason: kueue.WorkloadEvictedByAdmissionCheck,
				}).
				Obj(),

			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{*baseRequest.DeepCopy()},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			featureGates: map[featuregate.Feature]bool{
				features.CleanupProvisioningRequestsOnEviction: false,
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
		},
		"when retry count is preserved but provisioning request was cleaned up": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:       "check1",
					State:      kueue.CheckStatePending,
					RetryCount: new(int32(1)),
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:       "check1",
						State:      kueue.CheckStatePending,
						RetryCount: new(int32(1)),
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				ProvisioningRequestName("wl", kueue.AdmissionCheckReference(baseCheck.Name), 2): utiltestingapi.MakeProvisioningRequest("wl-check1-2", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					PodSet("ppt-wl-check1-2-ps1", 4).
					PodSet("ppt-wl-check1-2-ps2", 3).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-2"`,
				},
			},
		},
		"when request fails and is retried": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().RetryLimit(2).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Failed, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:                "check1",
						State:               kueue.CheckStateRetry,
						Message:             "Retrying after failure: By test",
						RequeueAfterSeconds: new(backoffBaseSeconds),
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Retry with message: Retrying after failure: By test`,
				},
			},
		},
		"when request fails, and there is no retry": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().RetryLimit(0).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Failed, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateRejected,
						Message: "By test",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Rejected with message: By test`,
				},
			},
		},
		"when request is provisioned": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned after its flavors are deleted, the check becomes ready": {
			// Without podSetMergePolicy the PodSets are not merged again, so the flavors are not read.
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when no request is needed": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfig.Clone().WithManagedResource("example.org/gpu").Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: NoRequestNeeded,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: the provisioning request is not needed`,
				},
			},
		},
		"when no request is needed and the check is already ready": {
			workload: baseWorkloadWithCheck1Ready.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfig.Clone().WithManagedResource("example.org/gpu").Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkloadWithCheck1Ready.DeepCopy(),
			},
		},
		"when request is provisioned and the check is already ready": {
			workload: baseWorkloadWithCheck1Ready.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkloadWithCheck1Ready.DeepCopy(),
			},
		},
		"when request is accepted without a provisioned condition the check message is kept": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:    "check1",
					State:   kueue.CheckStatePending,
					Message: "previous message",
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Accepted, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStatePending,
						Message: "previous message",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
		},
		"when an already retried request fails only the check message is updated": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:       "check1",
					State:      kueue.CheckStatePending,
					RetryCount: new(int32(1)),
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().RetryLimit(2).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Failed, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:       "check1",
						State:      kueue.CheckStatePending,
						Message:    "Retrying after failure: By test",
						RetryCount: new(int32(1)),
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-2"`,
				},
			},
		},
		"when capacity is revoked for an inactive workload the check is not rejected": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Active(false).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.CapacityRevoked, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					Active(false).
					Obj(),
			},
		},
		"when request is needed for one PodSet (resource request)": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfig.Clone().WithManagedResource(corev1.ResourceMemory).Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				"wl-check1-1": utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					PodSet("ppt-wl-check1-1-ps2", 3).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"when a PodSet requests managed memory at pod level": {
			workload: podLevelWorkload,
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfig.Clone().WithManagedResource(corev1.ResourceMemory).Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				podLevelWorkload.Name: podLevelWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				"wl-check1-1": utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					PodSet("ppt-wl-check1-1-ps2", 3).
					ProvisioningClass("class1").WithParameter("p1", "v1").Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				podLevelTemplate.Name: podLevelTemplate,
			},
			wantEvents: []utiltesting.EventRecord{{
				Key:       client.ObjectKeyFromObject(podLevelWorkload),
				EventType: corev1.EventTypeNormal,
				Reason:    "ProvisioningRequestCreated",
				Message:   `Created ProvisioningRequest: "wl-check1-1"`,
			}},
		},
		"when a PodSet gets the managed resource only from a DRA claim": {
			workload: draWorkload,
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfig.Clone().WithManagedResource("example.com/gpu").Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				draWorkload.Name: draWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				"wl-check1-1": utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					PodSet("ppt-wl-check1-1-ps2", 3).
					ProvisioningClass("class1").WithParameter("p1", "v1").Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				draTemplate.Name: draTemplate,
			},
			wantEvents: []utiltesting.EventRecord{{
				Key:       client.ObjectKeyFromObject(draWorkload),
				EventType: corev1.EventTypeNormal,
				Reason:    "ProvisioningRequestCreated",
				Message:   `Created ProvisioningRequest: "wl-check1-1"`,
			}},
		},
		"when request is needed for one PodSet (resource limit)": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).Limit("example.com/gpu", "1").Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfig.Clone().WithManagedResource("example.com/gpu").Obj()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).Limit("example.com/gpu", "1").Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				"wl-check1-1": utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					PodSet("ppt-wl-check1-1-ps1", 4).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
								"example.com/gpu":  resource.MustParse("1"),
							},
							Limits: corev1.ResourceList{
								"example.com/gpu": resource.MustParse("1"),
							},
						},
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"when the request is removed while the check is ready; don't create the ProvReq and keep Ready state": {
			workload: baseWorkloadWithCheck1Ready.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkloadWithCheck1Ready.DeepCopy(),
			},
			wantRequestsNotFound: []string{
				ProvisioningRequestName("wl", "check1", 1),
				ProvisioningRequestName("wl", "check2", 1),
			},
		},
		"when check1 is ready without a request; check2 is still synced from its provisioned request": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStateReady,
				}, kueue.AdmissionCheckState{
					Name:  "check2",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy(), *check2.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(check2Request, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkloadWithCheck1Ready.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStateReady,
					}, kueue.AdmissionCheckState{
						Name:    "check2",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check2-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check2-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check2 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"missing ProvisioningRequest keeps its check and still applies the other check's update": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "check2",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy(), *check2.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(check2Request, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStatePending,
					}, kueue.AdmissionCheckState{
						Name:    "check2",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check2-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check2-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name:   baseRequest.DeepCopy(),
				check2Request.Name: requestWithCondition(check2Request, autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check2 updated state from Pending to Ready with message: By test`,
				},
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"workloads status gets updated based on the provisioning request": {
			workload:  baseWorkload.DeepCopy(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:    autoscaling.Provisioned,
							Status:  metav1.ConditionFalse,
							Message: "Provisioning Request wasn't provisioned. ETA: 2024-02-22T10:36:40Z",
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStatePending,
						Message: "Provisioning Request wasn't provisioned. ETA: 2024-02-22T10:36:40Z",
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
		},
		"workload sets AdmissionCheck status to Rejected when it is not finished and receives the provisioning request's CapacityRevoked condition": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.CapacityRevoked,
							Status: metav1.ConditionTrue,
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStateRejected,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(true, now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Rejected`,
				},
			},
		},
		"workload sets AdmissionCheck status to Rejected when it is not admitted and receives the provisioning request's CapacityRevoked condition": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmittedAt(false, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.CapacityRevoked,
							Status: metav1.ConditionTrue,
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStateRejected,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(false, now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Rejected`,
				},
			},
		},
		"workload does not set AdmissionCheck status to Rejected when it is finished and receives the provisioning request's CapacityRevoked condition": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "ByTest",
					Message: "Finished by test",
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.CapacityRevoked,
							Status: metav1.ConditionTrue,
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStatePending,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Finished().
					Obj(),
			},
		},
		"workload does nothing when admitted and receives the provisioning request's BookingExpired condition": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmittedAt(true, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.BookingExpired,
							Status: metav1.ConditionTrue,
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmittedAt(true, now).
					Obj(),
			},
		},
		"workload retries the admission check when is not admitted and receives the provisioning request's BookingExpired condition": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmittedAt(false, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().RetryLimit(1).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
						{
							Type:    autoscaling.BookingExpired,
							Status:  metav1.ConditionTrue,
							Message: "Expired By test",
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:                "check1",
						State:               kueue.CheckStateRetry,
						Message:             "Retrying after booking expired: Expired By test",
						RequeueAfterSeconds: new(backoffBaseSeconds),
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(false, now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Retry with message: Retrying after booking expired: Expired By test`,
				},
			},
		},
		"workload rejects the admission check when is not admitted and receives the provisioning request's BookingExpired condition": {
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmittedAt(false, now).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().RetryLimit(0).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(),
					[]metav1.Condition{
						{
							Type:   autoscaling.Failed,
							Status: metav1.ConditionFalse,
						},
						{
							Type:   autoscaling.Provisioned,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.Accepted,
							Status: metav1.ConditionTrue,
						},
						{
							Type:   autoscaling.BookingExpired,
							Status: metav1.ConditionTrue,
						},
					}),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStateRejected,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					AdmittedAt(false, now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Rejected`,
				},
			},
		},
		"when pod template creation error": {
			interceptorFuncsCreate: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.PodTemplate); ok {
					return errInvalidPodTemplate
				}
				return client.Create(ctx, obj, opts...)
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotations(map[string]string{
					"provreq.kueue.x-k8s.io/ValidUntilSeconds": "0",
					"invalid-provreq-prefix/Foo1":              "Bar1",
					"another-invalid-provreq-prefix/Foo2":      "Bar2"}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending}).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
				Obj(),
			checks:             []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs:            []kueue.ProvisioningRequestConfig{*utiltestingapi.MakeProvisioningRequestConfig("config1").Obj()},
			wantReconcileError: errInvalidPodTemplate,
			wantWorkloads: map[string]*kueue.Workload{
				"wl": utiltestingapi.MakeWorkload("wl", TestNamespace).
					Annotations(map[string]string{
						"provreq.kueue.x-k8s.io/ValidUntilSeconds": "0",
						"invalid-provreq-prefix/Foo1":              "Bar1",
						"another-invalid-provreq-prefix/Foo2":      "Bar2",
					}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStatePending,
						Message: `Error creating PodTemplate "ppt-wl-check1-1-main": invalid PodTemplate error`,
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").Obj(), now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeWarning,
					Reason:    "FailedCreate",
					Message:   `Error creating PodTemplate "ppt-wl-check1-1-main": invalid PodTemplate error`,
				},
			},
		},
		"with podSetMergePolicy when reading a flavor fails": {
			interceptorFuncsGet: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*kueue.ResourceFlavor); ok {
					return errGetResourceFlavor
				}
				return client.Get(ctx, key, obj, opts...)
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
				).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending}).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				).Obj(), now).
				Obj(),
			checks:             []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs:            []kueue.ProvisioningRequestConfig{*utiltestingapi.MakeProvisioningRequestConfig("config1").PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			wantReconcileError: errGetResourceFlavor,
			wantWorkloads: map[string]*kueue.Workload{
				"wl": utiltestingapi.MakeWorkload("wl", TestNamespace).
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStatePending,
						Message: "Error merging PodSets: get ResourceFlavor error",
					}).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeWarning,
					Reason:    "FailedCreate",
					Message:   "Error merging PodSets: get ResourceFlavor error",
				},
			},
		},
		"when provisioning request creation error": {
			interceptorFuncsCreate: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*autoscaling.ProvisioningRequest); ok {
					return errInvalidProvisioningRequest
				}
				return client.Create(ctx, obj, opts...)
			},
			workload:           baseWorkload.DeepCopy(),
			checks:             []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:            []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:            []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:           []autoscaling.ProvisioningRequest{},
			templates:          []corev1.PodTemplate{},
			wantReconcileError: errInvalidProvisioningRequest,
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.
					Clone().
					AdmissionChecks(
						kueue.AdmissionCheckState{
							Name:    "check1",
							State:   kueue.CheckStatePending,
							Message: `Error creating ProvisioningRequest "wl-check1-1": invalid ProvisioningRequest error`,
						},
						kueue.AdmissionCheckState{
							Name:  "not-provisioning",
							State: kueue.CheckStatePending,
						},
					).
					Obj(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: {},
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(schema.GroupVersionKind{
						Group:   "kueue.x-k8s.io",
						Version: "v1beta2",
						Kind:    "Workload",
					}, "wl", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(schema.GroupVersionKind{
						Group:   "kueue.x-k8s.io",
						Version: "v1beta2",
						Kind:    "Workload",
					}, "wl", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeWarning,
					Reason:    "FailedCreate",
					Message:   `Error creating ProvisioningRequest "wl-check1-1": invalid ProvisioningRequest error`,
				},
			},
		},
		"when the provisioning request already exists": {
			// The interceptor rejects the create without persisting anything, so the lookup in
			// isMissingInCache misses as well - this simulates the reconcile that lost the race to
			// a cache that has not caught up.
			interceptorFuncsCreate: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*autoscaling.ProvisioningRequest); ok {
					return errProvisioningRequestExists
				}
				return client.Create(ctx, obj, opts...)
			},
			workload:           baseWorkload.DeepCopy(),
			checks:             []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:            []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:            []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:           []autoscaling.ProvisioningRequest{},
			templates:          []corev1.PodTemplate{},
			wantReconcileError: errProvisioningRequestExists,
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(schema.GroupVersionKind{
						Group:   "kueue.x-k8s.io",
						Version: "v1beta2",
						Kind:    "Workload",
					}, "wl", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(schema.GroupVersionKind{
						Group:   "kueue.x-k8s.io",
						Version: "v1beta2",
						Kind:    "Workload",
					}, "wl", "").
					Obj(),
			},
		},
		"when the existing request is already visible in the cache": {
			// The request below carries no ownerReferences, so indexRequestsOwner keeps it out of
			// the List and the controller creates over it. The cache can see it, so there is no
			// evidence that retrying resolves anything and the collision is reported.
			interceptorFuncsCreate: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*autoscaling.ProvisioningRequest); ok {
					return errProvisioningRequestExists
				}
				return client.Create(ctx, obj, opts...)
			},
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				{
					Namespace: TestNamespace,
					Name:      "wl-check1-1",
				},
			},
			templates:          []corev1.PodTemplate{},
			wantReconcileError: errProvisioningRequestExists,
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.
					Clone().
					AdmissionChecks(
						kueue.AdmissionCheckState{
							Name:    "check1",
							State:   kueue.CheckStatePending,
							Message: `Error creating ProvisioningRequest "wl-check1-1": provisioningrequests.autoscaling.x-k8s.io "wl-check1-1" already exists`,
						},
						kueue.AdmissionCheckState{
							Name:  "not-provisioning",
							State: kueue.CheckStatePending,
						},
					).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeWarning,
					Reason:    "FailedCreate",
					Message:   `Error creating ProvisioningRequest "wl-check1-1": provisioningrequests.autoscaling.x-k8s.io "wl-check1-1" already exists`,
				},
			},
		},
		"when the request has no conditions yet the previous check message is cleared": {
			// The autoscaler has not reported anything about the request below, so there is no
			// condition message to propagate and nothing the earlier one still describes.
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:    "check1",
					State:   kueue.CheckStatePending,
					Message: `Error creating ProvisioningRequest "wl-check1-1": provisioningrequests.autoscaling.x-k8s.io "wl-check1-1" already exists`,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:    []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:   []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:   []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests:  []autoscaling.ProvisioningRequest{*baseRequest.DeepCopy()},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStatePending,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
		},
		"when the request is provisioned the previous check message is cleared": {
			// The Provisioned condition below deliberately carries no message, which is what the
			// autoscaler reports once provisioning succeeds and there is nothing left to say.
			workload: (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:    "check1",
					State:   kueue.CheckStatePending,
					Message: `Error creating ProvisioningRequest "wl-check1-1": provisioningrequests.autoscaling.x-k8s.io "wl-check1-1" already exists`,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithConditions(baseRequest.Obj(), []metav1.Condition{{
					Type:   autoscaling.Provisioned,
					Status: metav1.ConditionTrue,
					Reason: autoscaling.Provisioned,
				}}),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:  "check1",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready`,
				},
			},
		},
		"when request is provisioned and has NodeSelector specified via ProvisioningClassDetail": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithPodSetUpdates.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				func() autoscaling.ProvisioningRequest {
					pr := *requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue)
					pr.Status.ProvisioningClassDetails = map[string]autoscaling.Detail{
						"node-selector-value": "nodes-selector-xyz",
					}
					return pr
				}(),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
								NodeSelector: map[string]string{
									"node-selector-key": "nodes-selector-xyz",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
								NodeSelector: map[string]string{
									"node-selector-key": "nodes-selector-xyz",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned and has NodeSelector missing in the ProvisioningClassDetail": {
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithPodSetUpdates.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				func() autoscaling.ProvisioningRequest {
					pr := *requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue)
					pr.Status.ProvisioningClassDetails = map[string]autoscaling.Detail{
						"some-detail": "xyz",
					}
					return pr
				}(),
			},
			templates: []corev1.PodTemplate{*baseTemplate1.DeepCopy(), *baseTemplate2.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned, every podSet merged into a podTemplate gets the update": {
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps3",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned after a flavor changes its node labels, a podSet merged into its podTemplate gets no update": {
			// flv1 set f1l1 to v1 when the request was created, so the nodes it provisioned no longer match ps2.
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flv1").NodeLabel("f1l1", "v2").
					Toleration(corev1.Toleration{
						Key:      "f1t1k",
						Value:    "f1t1v",
						Operator: corev1.TolerationOpEqual,
						Effect:   corev1.TaintEffectNoSchedule,
					}).
					Obj(),
				*baseFlavor2.DeepCopy(),
			},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps3",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned after its podTemplate is deleted, a podSet merged into that podTemplate gets no update": {
			// Without the ps1 PodTemplate, Kueue cannot tell whether the nodes provisioned for it suit ps2.
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps3",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned, a podSet with its own podTemplate gets the update after it merges into another podSet": {
			// The request was created before podSetMergePolicy was set, so each PodSet has a PodTemplate of its own.
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 1).
					PodSet("ppt-wl-check1-1-ps2", 2).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps3",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned but reading a flavor to merge its podSets fails, the check stays pending": {
			interceptorFuncsGet: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*kueue.ResourceFlavor); ok {
					return errGetResourceFlavor
				}
				return client.Get(ctx, key, obj, opts...)
			},
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantReconcileError: errGetResourceFlavor,
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().Obj(),
			},
		},
		"when request is provisioned but reading its podTemplate fails, the check stays pending": {
			interceptorFuncsGet: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PodTemplate); ok {
					return errGetPodTemplate
				}
				return client.Get(ctx, key, obj, opts...)
			},
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantReconcileError: errGetPodTemplate,
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().Obj(),
			},
		},
		"when request is provisioned and no podSets merge, a failed podTemplate read does not keep the check pending": {
			// ps1 and ps2 never merge, so their podTemplates are read only when the request's podTemplates are synced, after the check is updated.
			interceptorFuncsGet: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PodTemplate); ok {
					return errGetPodTemplate
				}
				return client.Get(ctx, key, obj, opts...)
			},
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantReconcileError: errGetPodTemplate,
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): (&utiltestingapi.WorkloadWrapper{Workload: *baseWorkload.DeepCopy()}).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						Message: "By test",
						State:   kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned but a flavor now conflicts with a podSet, the podSets its podTemplates are named after get the update": {
			// flv1 sets node label f1l1, which ps1 selects with another value.
			workload: mergeablePodSetsWorkload.Clone().
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").NodeSelector(map[string]string{"f1l1": "v2"}).Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps3", 2).Request(corev1.ResourceMemory, "1M").Obj(),
				).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").NodeSelector(map[string]string{"f1l1": "v2"}).Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps3", 2).Request(corev1.ResourceMemory, "1M").Obj(),
					).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps3",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when the first slice of an elastic workload is provisioned, every podSet merged into its podTemplate gets the update": {
			// A first slice replaces no other slice, so its request counts all its pods.
			featureGates: elasticProvisioningGates,
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
					utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
				).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).
				Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 5).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				"wl": utiltestingapi.MakeWorkload("wl", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 3).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 2).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(3).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
					).Obj(), now).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when an elastic request is provisioned, every podSet merged into its podTemplate gets the update": {
			featureGates: elasticProvisioningGates,
			additionalWorkloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
			},
			workload: elasticMergeableWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				elasticMergeableWorkload.GetName(): elasticMergeableWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when an elastic request is provisioned after the slice it replaces reclaimed a pod, every podSet merged into its podTemplate gets the update": {
			// One of the two ps1 pods of wl-prev was reclaimed, so the request counts two more ps1 pods and one more ps2 pod.
			featureGates: elasticProvisioningGates,
			additionalWorkloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					ReclaimablePods(kueue.ReclaimablePod{Name: "ps1", Count: 1}).
					FinishedAt(now).
					Obj(),
			},
			workload: elasticMergeableWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				elasticMergeableWorkload.GetName(): elasticMergeableWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when an elastic request is provisioned after the previous slice is gone, a podSet it skipped gets no update": {
			// The request was created for two more ps1 pods while wl-prev, gone now, held one ps1 pod and two ps2 pods.
			featureGates: elasticProvisioningGates,
			workload:     elasticMergeableWorkload.Clone().Obj(),
			checks:       []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:      []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:      []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantWorkloads: map[string]*kueue.Workload{
				elasticMergeableWorkload.GetName(): elasticMergeableWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when an elastic request is provisioned after the slice it replaces is gone, a podSet it skipped gets no update from an older slice": {
			// The request was created for two more ps1 pods while wl-prev, gone now, held one ps1 pod and two ps2 pods.
			// Counted from wl-older instead, ps1 and ps2 each add one pod, which matches the count in the request.
			featureGates: elasticProvisioningGates,
			additionalWorkloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-older", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("ps1", 2).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("ps2", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						utiltestingapi.MakePodSetAssignment("ps1").Assignment(corev1.ResourceCPU, "flv1", "1").Count(2).Obj(),
						utiltestingapi.MakePodSetAssignment("ps2").Assignment(corev1.ResourceCPU, "flv1", "1").Count(1).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					FinishedAt(now).
					Obj(),
			},
			workload: elasticMergeableWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				elasticMergeableWorkload.GetName(): elasticMergeableWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned with a podTemplate that no podSet is named after, the check stays pending": {
			// The request still names PodSet gone, which the workload dropped while it had no quota reserved.
			workload: mergeablePodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-gone", 3).
					PodSet("ppt-wl-check1-1-ps3", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantReconcileError: errUnknownPodTemplate,
			wantWorkloads: map[string]*kueue.Workload{
				mergeablePodSetsWorkload.GetName(): mergeablePodSetsWorkload.Clone().Obj(),
			},
		},
		"when an elastic request without elastic provisioning is provisioned after the slice it replaces is gone, every merged podSet gets the update": {
			// Without ElasticJobsViaWorkloadSlicesForProvisioningRequests the request counts all pods, not the increment.
			workload: elasticMergeableWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 5).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{*requestOwnedTemplate1.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				elasticMergeableWorkload.GetName(): elasticMergeableWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"when request is provisioned after a flavor change regroups its podSets, a podSet that joined another group gets no update": {
			// flv3 matched flv1 when the request was created, so the ps2 PodTemplate counts the ps3 pods.
			// ps3 now merges into ps1 instead and no longer fits the nodes provisioned for ps2.
			workload: regroupedPodSetsWorkload.Clone().Obj(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{
				*baseFlavor1.DeepCopy(),
				*baseFlavor2.DeepCopy(),
				*utiltestingapi.MakeResourceFlavor("flv3").NodeLabel("f2l1", "v1").Obj(),
			},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.Clone().PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					UID("pr-uid").
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 1).
					PodSet("ppt-wl-check1-1-ps2", 4).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{
				*utiltesting.MakePodTemplate("ppt-wl-check1-1-ps1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(*utiltesting.MakeContainer().Name("c").Image(placeholderImage).WithResourceReq(corev1.ResourceCPU, "1").Obj()).
					NodeSelector("f2l1", "v1").
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "pr-uid").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				regroupedPodSetsWorkload.GetName(): regroupedPodSetsWorkload.Clone().
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: "By test",
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "ps1",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
							{
								Name: "ps2",
								Annotations: map[string]string{
									autoscaling.ProvisioningRequestPodAnnotationKey: "wl-check1-1",
									autoscaling.ProvisioningClassPodAnnotationKey:   "class1",
								},
							},
						},
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: By test`,
				},
			},
		},
		"with podSetMergePolicy IdenticalPodTemplates": {
			// podSets 1 and 2 can be merged as they are identical,
			// podSets 3 and 4 can be merged as they are identical,
			// podSet 5 however have different priority class even though everything else match with podSets 3 and 4
			// PodSetMergePolicy IdenticalPodTemplates prevents the ability to merge it
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending}).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 2).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					*utiltestingapi.MakePodSet("ps3", 2).
						Request(corev1.ResourceMemory, "1M").
						PriorityClass("pc-100").
						Obj(),
					*utiltestingapi.MakePodSet("ps4", 2).
						Request(corev1.ResourceMemory, "1M").
						PriorityClass("pc-100").
						Obj(),
					*utiltestingapi.MakePodSet("ps5", 1).
						Request(corev1.ResourceMemory, "1M").
						PriorityClass("pc-200").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(podSetMergePolicyAssignemnt...).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*utiltestingapi.MakeProvisioningRequestConfig("config1").PodSetMergePolicy(kueue.IdenticalPodTemplates).Obj()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				ProvisioningRequestName("wl", kueue.AdmissionCheckReference(baseCheck.Name), 1): utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 3).
					PodSet("ppt-wl-check1-1-ps5", 1).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				"ppt-wl-check1-1-ps1": utiltesting.MakePodTemplate("ppt-wl-check1-1-ps1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							},
						},
					}).
					NodeSelector("f1l1", "v1").
					Toleration(corev1.Toleration{
						Key:      "f1t1k",
						Value:    "f1t1v",
						Operator: corev1.TolerationOpEqual,
						Effect:   corev1.TaintEffectNoSchedule,
					}).
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				"ppt-wl-check1-1-ps3": utiltesting.MakePodTemplate("ppt-wl-check1-1-ps3", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("1M"),
							},
						},
					}).
					NodeSelector("f2l1", "v1").
					PriorityClass("pc-100").
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				"ppt-wl-check1-1-ps5": utiltesting.MakePodTemplate("ppt-wl-check1-1-ps5", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("1M"),
							},
						},
					}).
					NodeSelector("f2l1", "v1").
					PriorityClass("pc-200").
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
		},
		"with podSetMergePolicy IdenticalWorkloadSchedulingRequirements": {
			// podSets 1 and 2 can be merged as they are similar, PriorityClass is not taken into account with this PodSetMergePolicy,
			// podSets 3 and 4 can be merged as they are similar despite different PriorityClass and TopologyRequest,
			// podSet 5 however have defined an extraAffinity and although everything else match with podSets can't be merged with others
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending}).
				PodSets(
					*utiltestingapi.MakePodSet("ps1", 2).
						Request(corev1.ResourceCPU, "1").
						PriorityClass("pc-100").
						Obj(),
					*utiltestingapi.MakePodSet("ps2", 2).
						Request(corev1.ResourceCPU, "1").
						PriorityClass("pc-200").
						Obj(),
					*utiltestingapi.MakePodSet("ps3", 2).
						Request(corev1.ResourceMemory, "1M").
						PriorityClass("pc-100").
						RequiredTopologyRequest("default1").
						Obj(),
					*utiltestingapi.MakePodSet("ps4", 2).
						Request(corev1.ResourceMemory, "1M").
						PriorityClass("pc-200").
						RequiredTopologyRequest("default2").
						Obj(),
					*utiltestingapi.MakePodSet("ps5", 1).
						Request(corev1.ResourceMemory, "1M").
						PriorityClass("pc-300").
						RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "type",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{"two"},
									},
								},
							},
						}).
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(podSetMergePolicyAssignemnt...).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*utiltestingapi.MakeProvisioningRequestConfig("config1").PodSetMergePolicy(kueue.IdenticalWorkloadSchedulingRequirements).Obj()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				ProvisioningRequestName("wl", kueue.AdmissionCheckReference(baseCheck.Name), 1): utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-ps1", 3).
					PodSet("ppt-wl-check1-1-ps3", 3).
					PodSet("ppt-wl-check1-1-ps5", 1).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				"ppt-wl-check1-1-ps1": utiltesting.MakePodTemplate("ppt-wl-check1-1-ps1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							},
						},
					}).
					NodeSelector("f1l1", "v1").
					PriorityClass("pc-100").
					Toleration(corev1.Toleration{
						Key:      "f1t1k",
						Value:    "f1t1v",
						Operator: corev1.TolerationOpEqual,
						Effect:   corev1.TaintEffectNoSchedule,
					}).
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				"ppt-wl-check1-1-ps3": utiltesting.MakePodTemplate("ppt-wl-check1-1-ps3", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("1M"),
							},
						},
					}).
					NodeSelector("f2l1", "v1").
					PriorityClass("pc-100").
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				"ppt-wl-check1-1-ps5": utiltesting.MakePodTemplate("ppt-wl-check1-1-ps5", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("1M"),
							},
						},
					}).
					NodeSelector("f2l1", "v1").
					PriorityClass("pc-300").
					RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "type",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"two"},
								},
							},
						},
					}).
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
		},
		"with podSetMergePolicy but no PodSetAssignments": {
			// podSets 1 and 2 can be merged as they are similar, PriorityClass is not taken into account with this PodSetMergePolicy,
			// podSets 3 and 4 can be merged as they are similar despite different PriorityClass and TopologyRequest,
			// podSet 5 however have defined an extraAffinity and although everything else match with podSets can't be merged with others
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending}).
				PodSets(
					*utiltestingapi.MakePodSet("ps11", 2).
						Request(corev1.ResourceCPU, "1").
						PriorityClass("pc-100").
						Obj(),
					*utiltestingapi.MakePodSet("ps22", 2).
						Request(corev1.ResourceCPU, "1").
						PriorityClass("pc-200").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(podSetMergePolicyAssignemnt...).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:             []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			configs:            []kueue.ProvisioningRequestConfig{*utiltestingapi.MakeProvisioningRequestConfig("config1").PodSetMergePolicy(kueue.IdenticalWorkloadSchedulingRequirements).Obj()},
			flavors:            []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			wantReconcileError: errInconsistentPodSetAssignments,
		},
		"elastic scale-up omits unchanged head from ProvisioningRequest": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			additionalWorkloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("default", 0).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						kueue.PodSetAssignment{
							Name:  "head",
							Count: new(int32(1)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv1",
							},
						},
						kueue.PodSetAssignment{
							Name:  "default",
							Count: new(int32(0)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv2",
							},
						},
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotations(map[string]string{
					"kueue.x-k8s.io/workload-slice-replacement-for": TestNamespace + "/wl-prev",
					workloadslicing.EnabledAnnotationKey:            workloadslicing.EnabledAnnotationValue,
					kueue.WorkloadSliceNameAnnotation:               "chain",
				}).
				PodSets(
					*utiltestingapi.MakePodSet("head", 1).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					*utiltestingapi.MakePodSet("default", 2).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					kueue.PodSetAssignment{
						Name:  "head",
						Count: new(int32(1)),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv1",
						},
					},
					kueue.PodSetAssignment{
						Name:  "default",
						Count: new(int32(2)),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv2",
						},
					},
				).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				"wl-check1-1": utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-default", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				"ppt-wl-check1-1-default": utiltesting.MakePodTemplate("ppt-wl-check1-1-default", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							},
						},
					}).
					NodeSelector("f2l1", "v1").
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: TestNamespace, Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"elastic re-scale after scale-down uses previous Spec not stale assignment": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			// Reproduces default-dev: finished previous slice Spec workers=0 but
			// Admission still assigns workers=2. Comparing assignments would skip
			// the PRQ; Spec must win so scale-up provisions again.
			additionalWorkloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("default", 0).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						kueue.PodSetAssignment{
							Name:  "head",
							Count: new(int32(1)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv1",
							},
						},
						kueue.PodSetAssignment{
							Name:  "default",
							Count: new(int32(2)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv2",
							},
						},
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotations(map[string]string{
					"kueue.x-k8s.io/workload-slice-replacement-for": TestNamespace + "/wl-prev",
					workloadslicing.EnabledAnnotationKey:            workloadslicing.EnabledAnnotationValue,
					kueue.WorkloadSliceNameAnnotation:               "chain",
				}).
				PodSets(
					*utiltestingapi.MakePodSet("head", 1).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					*utiltestingapi.MakePodSet("default", 2).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					kueue.PodSetAssignment{
						Name:  "head",
						Count: new(int32(1)),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv1",
						},
					},
					kueue.PodSetAssignment{
						Name:  "default",
						Count: new(int32(2)),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv2",
						},
					},
				).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				"wl-check1-1": utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					OwnerReference(workloadOwnerGVK, "wl", "").
					PodSet("ppt-wl-check1-1-default", 2).
					ProvisioningClass("class1").
					WithParameter("p1", "v1").
					Obj(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				"ppt-wl-check1-1-default": utiltesting.MakePodTemplate("ppt-wl-check1-1-default", TestNamespace).
					Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
					Containers(corev1.Container{
						Name:  "c",
						Image: placeholderImage,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("1"),
							},
						},
					}).
					NodeSelector("f2l1", "v1").
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: TestNamespace, Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"elastic fully covered by admitted predecessor needs no request": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesForProvisioningRequests: true,
			},
			additionalWorkloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-prev", TestNamespace).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(kueue.WorkloadSliceNameAnnotation, "chain").
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("default", 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						kueue.PodSetAssignment{
							Name:  "head",
							Count: new(int32(1)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv1",
							},
						},
						kueue.PodSetAssignment{
							Name:  "default",
							Count: new(int32(2)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv2",
							},
						},
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", TestNamespace).
				Annotations(map[string]string{
					"kueue.x-k8s.io/workload-slice-replacement-for": TestNamespace + "/wl-prev",
					workloadslicing.EnabledAnnotationKey:            workloadslicing.EnabledAnnotationValue,
					kueue.WorkloadSliceNameAnnotation:               "chain",
				}).
				PodSets(
					*utiltestingapi.MakePodSet("head", 1).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					*utiltestingapi.MakePodSet("default", 2).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
					kueue.PodSetAssignment{
						Name:  "head",
						Count: new(int32(1)),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv1",
						},
					},
					kueue.PodSetAssignment{
						Name:  "default",
						Count: new(int32(2)),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "flv2",
						},
					},
				).Obj(), now).
				AdmissionChecks(kueue.AdmissionCheckState{
					Name:  "check1",
					State: kueue.CheckStatePending,
				}, kueue.AdmissionCheckState{
					Name:  "not-provisioning",
					State: kueue.CheckStatePending,
				}).Obj(),
			checks:  []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors: []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs: []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				"wl": utiltestingapi.MakeWorkload("wl", TestNamespace).
					Annotations(map[string]string{
						"kueue.x-k8s.io/workload-slice-replacement-for": TestNamespace + "/wl-prev",
						workloadslicing.EnabledAnnotationKey:            workloadslicing.EnabledAnnotationValue,
						kueue.WorkloadSliceNameAnnotation:               "chain",
					}).
					PodSets(
						*utiltestingapi.MakePodSet("head", 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("default", 2).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
						kueue.PodSetAssignment{
							Name:  "head",
							Count: new(int32(1)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv1",
							},
						},
						kueue.PodSetAssignment{
							Name:  "default",
							Count: new(int32(2)),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flv2",
							},
						},
					).Obj(), now).
					AdmissionChecks(kueue.AdmissionCheckState{
						Name:    "check1",
						State:   kueue.CheckStateReady,
						Message: NoRequestNeeded,
					}, kueue.AdmissionCheckState{
						Name:  "not-provisioning",
						State: kueue.CheckStatePending,
					}).Obj(),
			},
			wantRequestsNotFound: []string{"wl-check1-1"},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: TestNamespace, Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "UpdatedAdmissionCheck",
					Message:   `Admission check check1 updated state from Pending to Ready with message: the provisioning request is not needed`,
				},
			},
		},
		"fills empty container images on the PodTemplate and leaves the Workload unchanged": {
			workload: workloadWithEmptyImage.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				"wl": workloadWithEmptyImage.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: filledImageTemplate,
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       types.NamespacedName{Namespace: TestNamespace, Name: "wl"},
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"transfers PodTemplate ownership when PodTemplate is not yet in cache": {
			interceptorFuncsGet: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PodTemplate); ok {
					return apierrors.NewNotFound(corev1.Resource("podtemplates"), key.Name)
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			workload: baseWorkload.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkload.GetName(): baseWorkload.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: baseRequest.DeepCopy(),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
			wantEvents: []utiltesting.EventRecord{
				{
					Key:       client.ObjectKeyFromObject(baseWorkload),
					EventType: corev1.EventTypeNormal,
					Reason:    "ProvisioningRequestCreated",
					Message:   `Created ProvisioningRequest: "wl-check1-1"`,
				},
			},
		},
		"transfers PodTemplate ownership when admission check is Ready": {
			workload: baseWorkloadWithCheck1Ready.DeepCopy(),
			checks:   []kueue.AdmissionCheck{*baseCheck.DeepCopy()},
			flavors:  []kueue.ResourceFlavor{*baseFlavor1.DeepCopy(), *baseFlavor2.DeepCopy()},
			configs:  []kueue.ProvisioningRequestConfig{*baseConfigWithRetryStrategy.DeepCopy()},
			requests: []autoscaling.ProvisioningRequest{
				*requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			templates: []corev1.PodTemplate{
				*baseTemplate1.Clone().
					ControllerReference(workloadOwnerGVK, "wl", "").
					Obj(),
				*baseTemplate2.Clone().
					ControllerReference(workloadOwnerGVK, "wl", "").
					Obj(),
			},
			wantWorkloads: map[string]*kueue.Workload{
				baseWorkloadWithCheck1Ready.GetName(): baseWorkloadWithCheck1Ready.DeepCopy(),
			},
			wantRequests: map[string]*autoscaling.ProvisioningRequest{
				baseRequest.Name: requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue),
			},
			wantTemplates: map[string]*corev1.PodTemplate{
				baseTemplate1.Name: baseTemplate1.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
				baseTemplate2.Name: baseTemplate2.Clone().
					ControllerReference(autoscaling.SchemeGroupVersion.WithKind("ProvisioningRequest"), "wl-check1-1", "").
					Obj(),
			},
			wantPodTemplateOwnershipUpdates: []string{
				baseTemplate1.Name,
				baseTemplate2.Name,
			},
		},
	}

	staleOwner := cases["request out of sync"]
	staleRequest := requestWithCondition(baseRequest.Obj(), autoscaling.Provisioned, metav1.ConditionTrue)
	staleRequest.OwnerReferences[0].UID = "previous-workload"
	staleRequest.Spec.PodSets[0].Count = 1
	staleOwner.requests = []autoscaling.ProvisioningRequest{*staleRequest}
	cases["provisioned request belonging to a previous workload UID is replaced"] = staleOwner

	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s WorkloadRequestUseMergePatch enabled: %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				for featureGate, enabled := range tc.featureGates {
					features.SetFeatureGateDuringTest(t, featureGate, enabled)
				}

				reconciling := true
				interceptorFuncs := interceptor.Funcs{
					SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
				}
				if tc.interceptorFuncsGet != nil {
					interceptorFuncs.Get = func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if reconciling {
							return tc.interceptorFuncsGet(ctx, cl, key, obj, opts...)
						}
						return cl.Get(ctx, key, obj, opts...)
					}
				}
				if tc.interceptorFuncsCreate != nil {
					interceptorFuncs.Create = tc.interceptorFuncsCreate
				}
				if tc.interceptorFuncsDelete != nil {
					interceptorFuncs.Delete = tc.interceptorFuncsDelete
				}
				podTemplateUpdates := map[string]int{}
				interceptorFuncs.Update = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*corev1.PodTemplate); ok {
						podTemplateUpdates[obj.GetName()]++
					}
					if tc.interceptorFuncsUpdate != nil {
						return tc.interceptorFuncsUpdate(ctx, cl, obj, opts...)
					}
					return cl.Update(ctx, obj, opts...)
				}

				ctx, _ := utiltesting.ContextWithLog(t)
				builder, ctx := getClientBuilder(ctx)
				builder = builder.WithInterceptorFuncs(interceptorFuncs)
				builder = builder.WithObjects(tc.workload)
				builder = builder.WithStatusSubresource(tc.workload)
				for _, aw := range tc.additionalWorkloads {
					builder = builder.WithObjects(aw)
					builder = builder.WithStatusSubresource(aw)
				}
				builder = builder.WithLists(
					&autoscaling.ProvisioningRequestList{Items: tc.requests},
					&corev1.PodTemplateList{Items: tc.templates},
					&kueue.ProvisioningRequestConfigList{Items: tc.configs},
					&kueue.AdmissionCheckList{Items: tc.checks},
					&kueue.ResourceFlavorList{Items: tc.flavors},
				)

				k8sclient := builder.Build()
				recorder := &utiltesting.EventRecorder{}
				controller, err := NewController(
					k8sclient,
					recorder,
					nil,
				)
				if err != nil {
					t.Fatalf("Setting up the provisioning request controller: %v", err)
				}

				req := reconcile.Request{
					Namespace: TestNamespace,
					Name:      tc.workload.Name,
				}
				_, gotReconcileError := controller.Reconcile(ctx, req)
				reconciling = false
				if diff := cmp.Diff(tc.wantReconcileError, gotReconcileError, cmpopts.EquateErrors()); diff != "" {
					t.Errorf("unexpected reconcile error (-want/+got):\n%s", diff)
				}

				for name, wantWl := range tc.wantWorkloads {
					gotWl := &kueue.Workload{}
					if err := k8sclient.Get(ctx, types.NamespacedName{Namespace: TestNamespace, Name: name}, gotWl); err != nil {
						t.Errorf("unexpected error getting workload %q", name)
					}

					if diff := cmp.Diff(wantWl, gotWl, wlCmpOptions...); diff != "" {
						t.Errorf("unexpected workload %q (-want/+got):\n%s", name, diff)
					}
				}

				for name, wantRequest := range tc.wantRequests {
					gotRequest := &autoscaling.ProvisioningRequest{}
					if err := k8sclient.Get(ctx, types.NamespacedName{Namespace: TestNamespace, Name: name}, gotRequest); client.IgnoreNotFound(err) != nil {
						t.Errorf("unexpected error getting request %q: %s", name, err)
					}

					if diff := cmp.Diff(wantRequest, gotRequest, reqCmpOptions...); diff != "" {
						t.Errorf("unexpected request %q (-want/+got):\n%s", name, diff)
					}
					if diff := cmp.Diff(wantRequest.GetLabels(), gotRequest.GetLabels()); diff != "" {
						t.Errorf("unexpected request labels %q (-want/+got):\n%s", name, diff)
					}
				}

				for name, wantTemplate := range tc.wantTemplates {
					gotTemplate := &corev1.PodTemplate{}
					if err := k8sclient.Get(ctx, types.NamespacedName{Namespace: TestNamespace, Name: name}, gotTemplate); err != nil {
						t.Errorf("unexpected error getting template %q", name)
					}

					cmpOpts := tmplCmpOptions
					if tc.templateCmpOptions != nil {
						cmpOpts = tc.templateCmpOptions
					}
					if diff := cmp.Diff(wantTemplate, gotTemplate, cmpOpts...); diff != "" {
						t.Errorf("unexpected template %q (-want/+got):\n%s", name, diff)
					}
					if diff := cmp.Diff(wantTemplate.GetLabels(), gotTemplate.GetLabels()); diff != "" {
						t.Errorf("unexpected template labels %q (-want/+got):\n%s", name, diff)
					}
				}

				for _, name := range tc.wantRequestsNotFound {
					gotRequest := &autoscaling.ProvisioningRequest{}
					if err := k8sclient.Get(ctx, types.NamespacedName{Namespace: TestNamespace, Name: name}, gotRequest); !apierrors.IsNotFound(err) {
						t.Errorf("request %q should no longer be found", name)
					}
				}

				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents); diff != "" {
					t.Errorf("unexpected events (-want/+got):\n%s", diff)
				}

				if tc.wantPodTemplateOwnershipUpdates != nil {
					wantUpdates := map[string]int{}
					for _, name := range tc.wantPodTemplateOwnershipUpdates {
						wantUpdates[name] = 1
					}
					if diff := cmp.Diff(wantUpdates, podTemplateUpdates, cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("unexpected PodTemplate ownership updates (-want/+got):\n%s", diff)
					}
				}
			})
		}
	}
}

func TestActiveOrLastPRForChecks(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	baseWorkload := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).
				Request(corev1.ResourceCPU, "1").
				Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("q1").PodSets(
			kueue.PodSetAssignment{
				Name: kueue.DefaultPodSetName,
				Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
					corev1.ResourceCPU: "flv1",
				},
				ResourceUsage: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("4"),
				},
				Count: new(int32(4)),
			},
		).
			Obj(), now).
		AdmissionChecks(kueue.AdmissionCheckState{
			Name:  "check",
			State: kueue.CheckStatePending,
		}, kueue.AdmissionCheckState{
			Name:  "not-provisioning",
			State: kueue.CheckStatePending,
		}).
		Obj()

	baseConfig := utiltestingapi.MakeProvisioningRequestConfig("config1").ProvisioningClass("class1").WithParameter("p1", "v1")

	baseRequest := utiltestingapi.MakeProvisioningRequest("wl-check-1", TestNamespace).
		OwnerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl", "").
		PodSet("ppt-wl-check-1-ps1", 4).
		ProvisioningClass("class1").
		WithParameter("p1", "v1").
		Obj()
	pr1Failed := baseRequest.DeepCopy()
	pr1Failed = requestWithCondition(pr1Failed, autoscaling.Failed, metav1.ConditionTrue)
	pr2Created := utiltestingapi.MakeProvisioningRequest("wl-check-2", TestNamespace).
		OwnerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "wl", "").
		PodSet("ppt-wl-check-1-ps1", 4).
		ProvisioningClass("class1").
		WithParameter("p1", "v1").
		Obj()

	baseCheck := utiltestingapi.MakeAdmissionCheck("check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, ConfigKind, "config1").
		Obj()

	cases := map[string]struct {
		requests   []autoscaling.ProvisioningRequest
		wantResult map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest
	}{
		"no provisioning requests": {},
		"two provisioning requests; 1 then 2": {
			requests: []autoscaling.ProvisioningRequest{
				*pr1Failed.DeepCopy(),
				*pr2Created.DeepCopy(),
			},
			wantResult: map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest{
				"check": pr2Created.DeepCopy(),
			},
		},
		"two provisioning requests; 2 then 1": {
			requests: []autoscaling.ProvisioningRequest{
				*pr2Created.DeepCopy(),
				*pr1Failed.DeepCopy(),
			},
			wantResult: map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest{
				"check": pr2Created.DeepCopy(),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			workload := baseWorkload.DeepCopy()
			checks := []kueue.AdmissionCheck{*baseCheck.DeepCopy()}
			checkConfig := map[kueue.AdmissionCheckReference]*kueue.ProvisioningRequestConfig{
				kueue.AdmissionCheckReference(baseCheck.Name): baseConfig.DeepCopy(),
			}

			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)

			builder = builder.WithObjects(workload)
			builder = builder.WithStatusSubresource(workload)

			builder = builder.WithLists(
				&autoscaling.ProvisioningRequestList{Items: tc.requests},
				&kueue.AdmissionCheckList{Items: checks},
			)

			k8sclient := builder.Build()
			recorder := &utiltesting.EventRecorder{}
			controller, err := NewController(k8sclient, recorder, nil)
			if err != nil {
				t.Fatalf("Setting up the provisioning request controller: %v", err)
			}

			gotResult, err := controller.activeOrLastPRForChecks(ctx, workload, checkConfig, tc.requests)
			if err != nil {
				t.Fatalf("activeOrLastPRForChecks() error = %v", err)
			}
			if diff := cmp.Diff(tc.wantResult, gotResult, reqCmpOptions...); diff != "" {
				t.Errorf("unexpected request %q (-want/+got):\n%s", name, diff)
			}
		})
	}
}

func TestIsMissingInCache(t *testing.T) {
	request := utiltestingapi.MakeProvisioningRequest("wl-check1-1", TestNamespace).Obj()
	cases := map[string]struct {
		requests []autoscaling.ProvisioningRequest
		want     bool
	}{
		"the cache has not observed the request yet": {
			want: true,
		},
		"the request is already visible": {
			requests: []autoscaling.ProvisioningRequest{*request.DeepCopy()},
			want:     false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			builder = builder.WithLists(&autoscaling.ProvisioningRequestList{Items: tc.requests})
			controller, err := NewController(builder.Build(), &utiltesting.EventRecorder{}, nil)
			if err != nil {
				t.Fatalf("Setting up the provisioning request controller: %v", err)
			}

			// The helper reads into the object it is given, so pass a copy.
			if got := controller.isMissingInCache(ctx, request.DeepCopy()); got != tc.want {
				t.Errorf("unexpected result: got %t, want %t", got, tc.want)
			}
		})
	}
}

func TestUpdateCheckMessage(t *testing.T) {
	cases := map[string]struct {
		message     string
		newMessage  string
		wantMessage string
		wantChanged bool
	}{
		"sets a message on a check that has none": {
			newMessage:  "provisioned",
			wantMessage: "provisioned",
			wantChanged: true,
		},
		"replaces an existing message": {
			message:     "waiting for capacity",
			newMessage:  "provisioned",
			wantMessage: "provisioned",
			wantChanged: true,
		},
		"clears an existing message when the new one is empty": {
			message:     `Error creating ProvisioningRequest "wl-check1-1": already exists`,
			newMessage:  "",
			wantMessage: "",
			wantChanged: true,
		},
		"reports no change when the message is unchanged": {
			message:     "provisioned",
			newMessage:  "provisioned",
			wantMessage: "provisioned",
			wantChanged: false,
		},
		"reports no change when both messages are empty": {
			wantChanged: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			checkState := kueue.AdmissionCheckState{Name: "check1", Message: tc.message}
			gotChanged := updateCheckMessage(&checkState, tc.newMessage)
			if gotChanged != tc.wantChanged {
				t.Errorf("unexpected changed report: got %t, want %t", gotChanged, tc.wantChanged)
			}
			if diff := cmp.Diff(tc.wantMessage, checkState.Message); diff != "" {
				t.Errorf("unexpected message (-want/+got):\n%s", diff)
			}
		})
	}
}
