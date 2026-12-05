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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/kueue/pkg/util/slices"
)

// placeholderImage is set on every container and init container without an
// image in a PodTemplate built from a PodSet. It is never pulled. The tag
// keeps the API server from defaulting imagePullPolicy to Always.
const placeholderImage = "kueue.x-k8s.io/placeholder-image:placeholder"

// PreparePodSpecForPodTemplate changes the spec of a PodTemplate built from a
// PodSet so that the API server accepts it. It changes spec in place, so pass
// a copy of the PodSet template.
func PreparePodSpecForPodTemplate(spec *corev1.PodSpec) {
	// PodTemplates forbid ephemeral containers, and they request no resources.
	spec.EphemeralContainers = nil
	addPlaceholderVolumes(spec, findDanglingVolumeMounts(spec))
	dropUnbackedVolumeDevices(spec)
	fillEmptyContainerImages(spec)
}

// findDanglingVolumeMounts returns the names of volumes that are mounted by containers but missing from spec.Volumes.
func findDanglingVolumeMounts(spec *corev1.PodSpec) []string {
	volumes := sets.New[string]()
	for _, v := range spec.Volumes {
		volumes.Insert(v.Name)
	}
	var names []string
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, c := range containers {
			for _, m := range c.VolumeMounts {
				if volumes.Has(m.Name) {
					continue
				}
				volumes.Insert(m.Name)
				names = append(names, m.Name)
			}
		}
	}
	return names
}

// addPlaceholderVolumes adds an emptyDir volume for each name. Controllers such as StatefulSet and
// LeaderWorkerSet (volumeClaimTemplates) and JobSet (volumeClaimPolicies) add those volumes only to the
// Pods they create, so the API server rejects a PodTemplate whose volumeMounts have no matching volume.
// The placeholder is optimistic: it does not model the real volume's storage or topology constraints.
// volumeDevices (block-mode claims) are handled by dropUnbackedVolumeDevices instead.
func addPlaceholderVolumes(spec *corev1.PodSpec, names []string) {
	for _, name := range names {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: name, EmptyDir: &corev1.EmptyDirVolumeSource{}})
	}
}

// dropUnbackedVolumeDevices removes every container or init container
// volumeDevice whose volume is not a PersistentVolumeClaim or Ephemeral volume,
// the only sources that the API server accepts for a volumeDevice.
//
// Block-mode StatefulSet or LeaderWorkerSet volumeClaimTemplates are used through
// volumeDevices whose PersistentVolumeClaim volume only the owning controller adds
// to the Pods.
// An emptyDir placeholder cannot back a device, and a PersistentVolumeClaim or
// Ephemeral placeholder would refer to a claim that does not exist and fail the
// VolumeBinding check in the cluster-autoscaler simulation, so the device is
// dropped instead.
//
// Like addPlaceholderVolumes, it only changes templates that the API server
// would otherwise reject, and it is optimistic: the capacity check ignores the
// storage and topology constraints of the dropped devices.
func dropUnbackedVolumeDevices(spec *corev1.PodSpec) {
	blockVolumes := sets.New[string]()
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil || v.Ephemeral != nil {
			blockVolumes.Insert(v.Name)
		}
	}
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range containers {
			containers[i].VolumeDevices = slices.Pick(containers[i].VolumeDevices, func(d *corev1.VolumeDevice) bool {
				return blockVolumes.Has(d.Name)
			})
		}
	}
}

// fillEmptyContainerImages sets a placeholder image on every container and
// init container without an image. The Ray integration mirrors the sidecars
// KubeRay injects into the head Pod (autoscaler, RayJob submitter) without an
// image, so the API server rejects the PodTemplate with "image: Required
// value". The PodTemplate is used only for scheduling simulation, so the image
// is never pulled. The Workload is not changed.
func fillEmptyContainerImages(spec *corev1.PodSpec) {
	for _, cs := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for i := range cs {
			if cs[i].Image == "" {
				cs[i].Image = placeholderImage
			}
		}
	}
}
