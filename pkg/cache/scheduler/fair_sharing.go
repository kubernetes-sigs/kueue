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

package scheduler

import (
	"cmp"
	"math"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utilmath "sigs.k8s.io/kueue/pkg/util/math"
)

const (
	defaultWeight = 1.0
)

// dominantResourceShareNode is a node in the Cohort tree on which we
// can compute its dominantResourceShare.
type dominantResourceShareNode interface {
	// see FairSharing.Weight in the API.
	fairWeight() float64
	hierarchicalResourceNode
}

// DRS contains the DominantResourceShare for some
// node, with convenence methods for precise comparison.
type DRS struct {
	fairWeight       float64
	unweightedRatio  float64
	dominantResource corev1.ResourceName
	// borrowing tracks whether the node's current usage
	// exceeds its quota for any resource.
	borrowing bool
	// borrowedFRs records which FlavorResources the node is
	// currently borrowing on.
	borrowedFRs []resources.FlavorResource
}

// NegativeDRS is used as a starting point for comparisons.
func NegativeDRS() DRS {
	return DRS{unweightedRatio: -1, dominantResource: "", fairWeight: defaultWeight}
}

// IsZero returns whether the DRS unweighted ratio is 0, which is also the
// case for a node borrowing only what its Cohort has nothing lendable for.
func (d DRS) IsZero() bool {
	return d.unweightedRatio == 0
}

// IsBorrowing returns whether the node's current usage exceeds
// its quota for any resource.
func (d DRS) IsBorrowing() bool {
	return d.borrowing
}

// IsBorrowingOn reports whether the node borrows on any
// FlavorResource present in requestedFRs.
func (d DRS) IsBorrowingOn(requestedFRs resources.FlavorResourceQuantities) bool {
	for _, fr := range d.borrowedFRs {
		if requestedFRs[fr].CmpInt64(0) > 0 {
			return true
		}
	}
	return false
}

// IsBorrowingOnAny reports whether the node borrows on any
// FlavorResource present in frs.
func (d DRS) IsBorrowingOnAny(frs sets.Set[resources.FlavorResource]) bool {
	return slices.ContainsFunc(d.borrowedFRs, frs.Has)
}

func (d DRS) isWeightZero() bool {
	return d.fairWeight == 0
}

func (d DRS) PreciseWeightedShare() float64 {
	if d.ZeroWeightBorrows() {
		return math.Inf(1)
	}
	if d.IsZero() {
		return 0.0
	}
	share := d.unweightedRatio / d.fairWeight
	// A weight around 1e308, or one past the float64 range and so +Inf,
	// divides a positive ratio down to zero, which is the share of a node
	// within its quota.
	if share == 0 && d.unweightedRatio > 0 {
		return math.SmallestNonzeroFloat64
	}
	return share
}

// PreciseWeightedShareSerialized returns the DRS value
// as a string, marshallable into JSON. Specifically, it handles
// DRS being +Infinity, which is not a valid numeric value in JSON.
func (d DRS) PreciseWeightedShareSerialized() string {
	drs := d.PreciseWeightedShare()
	return strconv.FormatFloat(drs, 'f', -1, 64)
}

// CompareDRS compares two DRS values. A lower value
// indicates that the ClusterQueue/Cohort with this
// value should be preferred for scheduling, while
// a higher value preferred for preemption.
func CompareDRS(a, b DRS) int {
	switch {
	case a.ZeroWeightBorrows() && b.ZeroWeightBorrows():
		return cmp.Compare(a.unweightedRatio, b.unweightedRatio)
	case a.ZeroWeightBorrows():
		return 1
	case b.ZeroWeightBorrows():
		return -1
	default:
		return cmp.Compare(a.PreciseWeightedShare(), b.PreciseWeightedShare())
	}
}

// roundedWeightedShare returns a value ranging from 0 to math.MaxInt64,
// representing the maximum of the ratios of usage above nominal quota
// to the lendable resources in the cohort, among all the resources
// provided by the ClusterQueue, and divided by the weight.  The function
// also returns the resource name that yielded this value.  When the
// FairSharing weight is 0, and the ClusterQueue or Cohort is borrowing,
// or the share is above the int64 range, we return math.MaxInt64.
func (d DRS) roundedWeightedShare() (int64, corev1.ResourceName) {
	var weightedShare int64
	if d.ZeroWeightBorrows() {
		weightedShare = math.MaxInt64
	} else {
		weightedShare = utilmath.SaturatingCeil(d.PreciseWeightedShare())
	}
	return weightedShare, d.dominantResource
}

// ZeroWeightBorrows returns whether a ClusterQueue/Cohort with a zero
// weight borrows, which makes its PreciseWeightedShare +Inf.
func (d DRS) ZeroWeightBorrows() bool {
	return d.isWeightZero() && d.IsBorrowing()
}

// dominantResourceShare returns the DRS of node. It records the largest ratio,
// among resources, of the amount borrowed above the node's subtree quota to
// what its parent Cohort can lend, together with the node's fair weight. A node
// without a parent never borrows.
func dominantResourceShare(node dominantResourceShareNode) DRS {
	drs := DRS{fairWeight: node.fairWeight(), unweightedRatio: 0, dominantResource: "", borrowing: false}
	if !node.HasParent() {
		return drs
	}

	rn := node.getResourceNode()
	var borrowedFRs []resources.FlavorResource
	borrowing := make(map[corev1.ResourceName]resources.Amount, len(rn.Usage))
	// Iterating Usage rather than SubtreeQuota also covers usage that outlives
	// its quota, e.g. when a flavor is removed from a ClusterQueue while its
	// Workloads keep running. A missing quota counts as 0, as in
	// ClusterQueueSnapshot.BorrowingWith, so all of that usage is borrowed.
	for fr, usage := range rn.Usage {
		if amountBorrowed := usage.Sub(rn.SubtreeQuota[fr]); amountBorrowed.CmpInt64(0) > 0 {
			borrowing[fr.Resource] = borrowing[fr.Resource].Add(amountBorrowed)
			borrowedFRs = append(borrowedFRs, fr)
		}
	}
	if len(borrowing) == 0 {
		return drs
	}
	drs.borrowing = true
	drs.borrowedFRs = borrowedFRs

	// Maintained by updateCohortLendable alongside SubtreeQuota. The parent is
	// always a Cohort, because of the early return above.
	lendable := node.parentHRN().getResourceNode().Lendable
	for rName, b := range borrowing {
		if lr := lendable[rName]; lr.CmpInt64(0) > 0 {
			ratio := b.PerThousandOf(lr)
			// Use alphabetical order to get a deterministic resource name.
			if ratio > drs.unweightedRatio || (ratio == drs.unweightedRatio && rName < drs.dominantResource) {
				drs.unweightedRatio = ratio
				drs.dominantResource = rName
			}
		}
	}
	return drs
}

// computeLendable derives lendable capacity from the Cohort tree. Callers in the
// scheduling path read resourceNode.Lendable instead, which updateCohortLendable
// keeps in step with SubtreeQuota.
func computeLendable(node hierarchicalResourceNode) map[corev1.ResourceName]resources.Amount {
	// walk to root
	root := node
	for root.HasParent() {
		root = root.parentHRN()
	}

	lendable := make(map[corev1.ResourceName]resources.Amount, len(root.getResourceNode().SubtreeQuota))
	// The root's SubtreeQuota contains all FlavorResources,
	// as we accumulate even 0s in accumulateFromChild.
	for fr := range root.getResourceNode().SubtreeQuota {
		lendable[fr.Resource] = lendable[fr.Resource].Add(potentialAvailable(node, fr))
	}
	return lendable
}

// parseFairWeight parses FairSharing.Weight if it exists,
// or otherwise returns the default value of 1.
func parseFairWeight(fs *kueue.FairSharing) float64 {
	if fs == nil || fs.Weight == nil {
		return defaultWeight
	}

	// We make a deep copy to avoid any data race, as this is a
	// mutating method. Even though parseFairWeight is only called
	// when we're holding the cache's write lock, we race with the
	// informer cache. See
	// https://github.com/kubernetes/apimachinery/blob/da5b06e2fb6698d6db8866899150ec2c1b4518d9/pkg/api/resource/quantity.go#L538-L539
	weightDeepCopy := fs.Weight.DeepCopy()
	return weightDeepCopy.AsFloat64Slow()
}

// resolveFairSharing preserves the global default while the alpha gate is off.
func resolveFairSharing(globalDefault bool, override *bool) bool {
	if features.Enabled(features.RootCohortFairSharing) && override != nil {
		return *override
	}
	return globalDefault
}

// FairSharingEnabled resolves the effective policy from this scheduling snapshot.
// Snapshots exclude cyclic Cohorts before constructing their hierarchy.
func (c *ClusterQueueSnapshot) FairSharingEnabled(globalDefault bool) bool {
	if !c.HasParent() {
		return globalDefault
	}
	return resolveFairSharing(globalDefault, c.Parent().Root().FairSharingOverride)
}

func (c *clusterQueue) fairSharingEnabled(globalDefault bool) bool {
	if !c.HasParent() {
		return globalDefault
	}
	return c.Parent().fairSharingEnabled(globalDefault)
}
