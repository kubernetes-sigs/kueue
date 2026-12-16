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
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/kueue/pkg/features"
	utilstrings "sigs.k8s.io/kueue/pkg/util/strings"
)

const (
	hashLength = 5
	// extraHashLength is used when an extra discriminator (such as Job generation
	// for elastic workload slices) is hashed, reducing collision probability across
	// slice revisions while keeping workload names deterministic.
	extraHashLength           = 10
	longMaxWorkloadNameLength = 253
	// shortMaxWorkloadNameLength is set to 63 to comply with Kubernetes label value length constraints.
	// Kubernetes label values must be 63 characters or less per the Kubernetes specification.
	// Since workload names are used as label values, they must respect this limit.
	// See https://github.com/kubernetes-sigs/kueue/issues/9872 and
	// https://github.com/kubernetes-sigs/kueue/issues/10098 for more details.
	shortMaxWorkloadNameLength = 63
)

// maxWorkloadNameLength returns the maximum allowed length for a workload name based on the enabled feature configuration.
func maxWorkloadNameLength() int {
	if features.Enabled(features.ShortWorkloadNames) {
		return shortMaxWorkloadNameLength
	}
	return longMaxWorkloadNameLength
}

// maxPrefixLength calculates the maximum length of the workload name prefix, subtracting the hash length and separator.
func maxPrefixLength(hashLen int) int {
	return maxWorkloadNameLength() - 1 - hashLen
}

func hashLengthForExtra(extra string) int {
	if extra != "" {
		return extraHashLength
	}
	return hashLength
}

func GetWorkloadNameForOwnerWithGVK(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind) string {
	return GenerateWorkloadNameWithExtra(ownerName, ownerUID, ownerGVK, "")
}

func GetWorkloadNameForVariant(parentName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, flavor string) string {
	// delete the existing hash from parentName
	prefix := getWorkloadBaseName(parentName)
	prefixWithFlavor := fmt.Sprintf("%s-variant-%s", prefix, flavor)
	// get unique hash - parentName has already hash that includes Job's GVK so it won't colide in case different kinds of Job have the same name
	return generateWorkloadNameWithHash(prefixWithFlavor, parentName, ownerUID, ownerGVK, flavor, hashLength)
}

func workloadNamePrefix(ownerName string, gvk schema.GroupVersionKind) string {
	return strings.ToLower(gvk.Kind) + "-" + ownerName
}

// GenerateWorkloadNamePrefix returns a prefix shared by ordinary
// Workloads and both workload slice naming formats.
func GenerateWorkloadNamePrefix(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind) string {
	return utilstrings.TruncateNamePrefix(
		workloadNamePrefix(ownerName, ownerGVK),
		maxPrefixLength(max(hashLength, extraHashLength)),
	)
}

func GetWorkloadNameForOwnerWithGVKAndGeneration(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, generation int64) string {
	extra := strconv.FormatInt(generation, 10)
	return GenerateWorkloadNameWithExtra(ownerName, ownerUID, ownerGVK, extra)
}

func GenerateWorkloadNameWithExtra(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, extra string) string {
	prefixedName := workloadNamePrefix(ownerName, ownerGVK)
	return generateWorkloadNameWithHash(prefixedName, ownerName, ownerUID, ownerGVK, extra, hashLengthForExtra(extra))
}

// GenerateLegacyWorkloadNameWithExtra generates a workload name using the legacy
// 5-character hash suffix for compatibility with workload slices created before
// the 10-character slice hash change.
// TODO(#21171): remove once v0.21 is out of support.
func GenerateLegacyWorkloadNameWithExtra(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, extra string) string {
	prefixedName := workloadNamePrefix(ownerName, ownerGVK)
	return generateWorkloadNameWithHash(prefixedName, ownerName, ownerUID, ownerGVK, extra, hashLength)
}

// MatchesWorkloadSliceName reports whether the observed name matches
// the current or legacy naming scheme for the given workload slice.
func MatchesWorkloadSliceName(
	observed string,
	owner metav1.Object,
	gvk schema.GroupVersionKind,
	extra string,
) bool {
	name, uid := owner.GetName(), owner.GetUID()
	prefix := workloadNamePrefix(name, gvk)

	matches := func(hashLen int) bool {
		return observed == generateWorkloadNameWithHash(
			prefix, name, uid, gvk, extra, hashLen)
	}

	// TODO(#21171): Revisit legacy name support once v0.21 is out of support,
	// all supported versions generate 10-character hashes, and outstanding legacy
	// slices no longer require synchronization.
	return (extra != "" && matches(extraHashLength)) || matches(hashLength)
}

func generateWorkloadNameWithHash(prefix string, ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, extra string, hashLen int) string {
	return fmt.Sprintf(
		"%s-%s",
		utilstrings.TruncateNamePrefix(prefix, maxPrefixLength(hashLen)),
		getHash(ownerName, ownerUID, ownerGVK, extra)[:hashLen],
	)
}

// getWorkloadBaseName returns the base name of a workload by removing the hash suffix, or the whole
// name when it has no separator to remove.
func getWorkloadBaseName(name string) string {
	// Kueue generates workload names as <prefix>-<hash>; a Workload created directly by a user need
	// not follow that shape.
	if before, _, found := strings.CutLast(name, "-"); found {
		return before
	}
	return name
}

func getHash(ownerName string, ownerUID types.UID, gvk schema.GroupVersionKind, extra string) string {
	h := sha1.New()
	h.Write([]byte(gvk.Kind))
	h.Write([]byte("\n"))
	h.Write([]byte(gvk.Group))
	h.Write([]byte("\n"))
	h.Write([]byte(ownerName))
	h.Write([]byte("\n"))
	h.Write([]byte(ownerUID))
	if extra != "" {
		h.Write([]byte("\n"))
		h.Write([]byte(extra))
	}
	return hex.EncodeToString(h.Sum(nil))
}
