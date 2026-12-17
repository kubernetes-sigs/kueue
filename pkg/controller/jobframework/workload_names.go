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

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/kueue/pkg/features"
	utilstrings "sigs.k8s.io/kueue/pkg/util/strings"
)

const (
	hashLength                = 5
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
func maxPrefixLength() int {
	return maxWorkloadNameLength() - 1 - hashLength
}

func GetWorkloadNameForOwnerWithGVK(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind) string {
	return GenerateWorkloadNameWithExtra(ownerName, ownerUID, ownerGVK, "")
}

// GetWorkloadNameForVariant returns the name of a Variant Workload. variantName is the
// name of the Variant, which is the flavor name when explicitVariants is not set.
func GetWorkloadNameForVariant(parentName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, variantName string) string {
	// delete the existing hash from parentName
	prefix := getWorkloadBaseName(parentName)
	prefixWithVariant := fmt.Sprintf("%s-variant-%s", prefix, variantName)
	// get unique hash - parentName has already hash that includes Job's GVK so it won't colide in case different kinds of Job have the same name
	return generateWorkloadNameWithHash(prefixWithVariant, parentName, ownerUID, ownerGVK, variantName)
}

func GenerateWorkloadNamePrefix(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind) string {
	return utilstrings.TruncateNamePrefix(strings.ToLower(ownerGVK.Kind)+"-"+ownerName, maxPrefixLength())
}

func GetWorkloadNameForOwnerWithGVKAndGeneration(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, generation int64) string {
	extra := strconv.FormatInt(generation, 10)
	return GenerateWorkloadNameWithExtra(ownerName, ownerUID, ownerGVK, extra)
}

func GenerateWorkloadNameWithExtra(ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, extra string) string {
	prefixedName := GenerateWorkloadNamePrefix(ownerName, ownerUID, ownerGVK)
	return generateWorkloadNameWithHash(prefixedName, ownerName, ownerUID, ownerGVK, extra)
}

func generateWorkloadNameWithHash(prefix string, ownerName string, ownerUID types.UID, ownerGVK schema.GroupVersionKind, extra string) string {
	return fmt.Sprintf(
		"%s-%s",
		utilstrings.TruncateNamePrefix(prefix, maxPrefixLength()),
		getHash(ownerName, ownerUID, ownerGVK, extra)[:hashLength],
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
