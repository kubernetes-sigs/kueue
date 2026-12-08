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

package admissioncheck

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
)

func TestPreparePodSpecForPodTemplate(t *testing.T) {
	pvc := corev1.Volume{
		Name:                  "data",
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
	}
	ephemeral := corev1.Volume{
		Name:      "scratch",
		Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{}},
	}
	stateEmptyDir := corev1.Volume{Name: "state", EmptyDir: &corev1.EmptyDirVolumeSource{}}
	cacheEmptyDir := corev1.Volume{Name: "cache", EmptyDir: &corev1.EmptyDirVolumeSource{}}
	scratchEmptyDir := corev1.Volume{Name: "scratch", EmptyDir: &corev1.EmptyDirVolumeSource{}}
	dataMount := corev1.VolumeMount{Name: "data", MountPath: "/data"}
	stateMount := corev1.VolumeMount{Name: "state", MountPath: "/state"}
	cacheMount := corev1.VolumeMount{Name: "cache", MountPath: "/cache"}
	dataDevice := corev1.VolumeDevice{Name: "data", DevicePath: "/dev/data"}
	scratchDevice := corev1.VolumeDevice{Name: "scratch", DevicePath: "/dev/scratch"}
	stateDevice := corev1.VolumeDevice{Name: "state", DevicePath: "/dev/state"}

	cases := map[string]struct {
		spec corev1.PodSpec
		want corev1.PodSpec
	}{
		"a spec that the API server accepts is not changed": {
			spec: corev1.PodSpec{
				Volumes:        []corev1.Volume{pvc, ephemeral},
				InitContainers: []corev1.Container{{Name: "init", Image: "init:1", VolumeDevices: []corev1.VolumeDevice{scratchDevice}}},
				Containers: []corev1.Container{
					{Name: "a", Image: "a:1", VolumeMounts: []corev1.VolumeMount{dataMount}},
					{Name: "b", Image: "b:1", VolumeDevices: []corev1.VolumeDevice{dataDevice, scratchDevice}},
				},
			},
			want: corev1.PodSpec{
				Volumes:        []corev1.Volume{pvc, ephemeral},
				InitContainers: []corev1.Container{{Name: "init", Image: "init:1", VolumeDevices: []corev1.VolumeDevice{scratchDevice}}},
				Containers: []corev1.Container{
					{Name: "a", Image: "a:1", VolumeMounts: []corev1.VolumeMount{dataMount}},
					{Name: "b", Image: "b:1", VolumeDevices: []corev1.VolumeDevice{dataDevice, scratchDevice}},
				},
			},
		},
		"ephemeral containers are dropped": {
			spec: corev1.PodSpec{
				Containers:          []corev1.Container{{Name: "c", Image: "image"}},
				EphemeralContainers: []corev1.EphemeralContainer{{Name: "debugger", Image: "busybox"}},
			},
			want: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "c", Image: "image"}},
			},
		},
		"a mount used only by an init container gets a placeholder volume": {
			spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init", Image: "image", VolumeMounts: []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}}},
				Containers:     []corev1.Container{{Name: "c", Image: "image"}},
			},
			want: corev1.PodSpec{
				Volumes:        []corev1.Volume{scratchEmptyDir},
				InitContainers: []corev1.Container{{Name: "init", Image: "image", VolumeMounts: []corev1.VolumeMount{{Name: "scratch", MountPath: "/scratch"}}}},
				Containers:     []corev1.Container{{Name: "c", Image: "image"}},
			},
		},
		"mounts without a volume in init and regular containers get one placeholder volume each": {
			spec: corev1.PodSpec{
				Volumes:        []corev1.Volume{pvc},
				InitContainers: []corev1.Container{{Name: "init", Image: "image", VolumeMounts: []corev1.VolumeMount{stateMount}}},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeMounts: []corev1.VolumeMount{dataMount, stateMount, cacheMount}},
					{Name: "c2", Image: "image", VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/cache", SubPath: "c2"}}},
				},
			},
			want: corev1.PodSpec{
				Volumes:        []corev1.Volume{pvc, stateEmptyDir, cacheEmptyDir},
				InitContainers: []corev1.Container{{Name: "init", Image: "image", VolumeMounts: []corev1.VolumeMount{stateMount}}},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeMounts: []corev1.VolumeMount{dataMount, stateMount, cacheMount}},
					{Name: "c2", Image: "image", VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/cache", SubPath: "c2"}}},
				},
			},
		},
		"devices without a volume are dropped from init and regular containers": {
			spec: corev1.PodSpec{
				Volumes:        []corev1.Volume{pvc},
				InitContainers: []corev1.Container{{Name: "init", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice}}},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice, dataDevice}},
					{Name: "c2", Image: "image", VolumeDevices: []corev1.VolumeDevice{scratchDevice}},
				},
			},
			want: corev1.PodSpec{
				Volumes:        []corev1.Volume{pvc},
				InitContainers: []corev1.Container{{Name: "init", Image: "image"}},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeDevices: []corev1.VolumeDevice{dataDevice}},
					{Name: "c2", Image: "image"},
				},
			},
		},
		// A StatefulSet volumeClaimTemplate replaces a pod template volume with the same name, so the Workload can keep an emptyDir for a device.
		"a device whose volume is an emptyDir is dropped": {
			spec: corev1.PodSpec{
				Volumes:    []corev1.Volume{stateEmptyDir},
				Containers: []corev1.Container{{Name: "c", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice}}},
			},
			want: corev1.PodSpec{
				Volumes:    []corev1.Volume{stateEmptyDir},
				Containers: []corev1.Container{{Name: "c", Image: "image"}},
			},
		},
		"a device of a volume that another container mounts is dropped after the placeholder volume is added": {
			spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeMounts: []corev1.VolumeMount{stateMount}},
					{Name: "c2", Image: "image", VolumeDevices: []corev1.VolumeDevice{stateDevice}},
				},
			},
			want: corev1.PodSpec{
				Volumes: []corev1.Volume{stateEmptyDir},
				Containers: []corev1.Container{
					{Name: "c1", Image: "image", VolumeMounts: []corev1.VolumeMount{stateMount}},
					{Name: "c2", Image: "image"},
				},
			},
		},
		"containers and init containers without an image get the placeholder image": {
			spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init"}},
				Containers: []corev1.Container{
					{Name: "ray-head", Image: "ray:2.9.0"},
					{Name: "autoscaler"},
					{Name: "ray-job-submitter"},
				},
			},
			want: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init", Image: placeholderImage}},
				Containers: []corev1.Container{
					{Name: "ray-head", Image: "ray:2.9.0"},
					{Name: "autoscaler", Image: placeholderImage},
					{Name: "ray-job-submitter", Image: placeholderImage},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tc.spec.DeepCopy()
			PreparePodSpecForPodTemplate(got)
			if diff := cmp.Diff(&tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected pod spec (-want,+got):\n%s", diff)
			}
		})
	}
}
