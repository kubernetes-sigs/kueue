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
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

// reservedPodSet tracks the TAS domain assignment for a single PodSet backed
// by one or more compatible TASFlavorCaches.
type reservedPodSet struct {
	flavors sets.Set[kueue.ResourceFlavorReference]
	// hostnames is non-nil when the PodSet's TopologyAssignment has
	// kubernetes.io/hostname as its lowest level.
	hostnames sets.Set[string]
	// domainRequests aliases the PodSet's non-hostname-leaf DomainRequests so
	// domains can be materialized lazily only if the reservation becomes partial.
	domainRequests []workload.TopologyDomainRequests
	// domains records precomputed usage domain IDs for non-hostname-leaf PodSets
	// when partial is true, avoiding per-snapshot DomainID joins.
	domains sets.Set[utiltas.TopologyDomainID]
}

func (ps reservedPodSet) coversPartialPod(pod *tasPodUsageValue, tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot) bool {
	if ps.hostnames != nil {
		hostname := pod.nodeSelectorHostname
		if hostname == "" {
			hostname = pod.node
		}
		return ps.hostnames.Has(hostname)
	}
	if tasSnapshots == nil {
		return true
	}
	for flv := range ps.flavors {
		if tasSnap := tasSnapshots[flv]; tasSnap != nil {
			domainID, ok := tasSnap.usageDomainIDForNode(pod.node)
			if ok && ps.domains.Has(domainID) {
				return true
			}
		}
	}
	return false
}

// multiFlavorTASReservation holds per-PodSet flavor and domain metadata for
// Workloads spanning multiple TAS flavors or currently missing a compatible
// TASFlavorCache for one or more active TAS PodSets. Single-TAS-flavor
// Workloads on the steady-state path keep this pointer nil so hostnamesByPodSet
// keeps the compact single-map layout.
type multiFlavorTASReservation struct {
	podSets        map[kueue.PodSetReference]reservedPodSet
	partial        bool
	hasNonHostname bool
}

func (m *multiFlavorTASReservation) equalPartialCoverage(other *multiFlavorTASReservation) bool {
	mPartial := m != nil && m.partial
	oPartial := other != nil && other.partial
	if !mPartial && !oPartial {
		return true
	}
	if mPartial != oPartial || m.hasNonHostname != other.hasNonHostname {
		return false
	}
	return maps.EqualFunc(m.podSets, other.podSets, func(a, b reservedPodSet) bool {
		return (a.hostnames == nil) == (b.hostnames == nil) &&
			a.hostnames.Equal(b.hostnames) &&
			a.flavors.Equal(b.flavors) &&
			a.domains.Equal(b.domains)
	})
}

func (m *multiFlavorTASReservation) coversPartial(pod *tasPodUsageValue, tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot) bool {
	if len(m.podSets) == 0 {
		return false
	}
	if pod.podSet != "" {
		ps, found := m.podSets[pod.podSet]
		if !found {
			return false
		}
		return ps.coversPartialPod(pod, tasSnapshots)
	}
	for _, ps := range m.podSets {
		if ps.coversPartialPod(pod, tasSnapshots) {
			return true
		}
	}
	return false
}

// tasReservation identifies the bound Pods of a Workload that holds usage in
// the TAS flavor caches or that is releasing it, and the hostnames accounting
// for their usage. PodSet assignments are omitted from releasing reservations.
type tasReservation struct {
	ref workload.Reference
	// aliases are the other references that list the reservation.
	aliases []workload.Reference
	owners  tasReservationOwnerIndex
	// A nil set means the PodSet has no hostname-level assignment.
	hostnamesByPodSet map[kueue.PodSetReference]sets.Set[string]
	// flavor is set for single-TAS-flavor Workloads (when multiFlavor is nil)
	// so deleteFlavorCache can drop them without cloning a map.
	flavor kueue.ResourceFlavorReference
	// multiFlavor is non-nil only when a Workload spans multiple TAS flavors or
	// has at least one active TAS PodSet not backed by a compatible flavor cache.
	multiFlavor *multiFlavorTASReservation
}

func (r tasReservation) hasPartialNonHostname() bool {
	return r.multiFlavor != nil && r.multiFlavor.partial && r.multiFlavor.hasNonHostname
}

func (r tasReservation) coversInSnapshots(pod *tasPodUsageValue, tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot) bool {
	if !r.owners.covers(pod) {
		return false
	}
	if r.multiFlavor == nil || !r.multiFlavor.partial {
		return !r.assignedElsewhere(pod)
	}
	return r.multiFlavor.coversPartial(pod, tasSnapshots)
}

// assignedElsewhere reports whether the assignment excludes the hostname
// recorded by TAS in the Pod's node selector.
func (r tasReservation) assignedElsewhere(pod *tasPodUsageValue) bool {
	hostname := pod.nodeSelectorHostname
	if hostname == "" || len(r.hostnamesByPodSet) == 0 {
		return false
	}
	if hostnames, found := r.hostnamesByPodSet[pod.podSet]; found {
		return hostnames != nil && !hostnames.Has(hostname)
	}
	// Older Pods or slice aliases may not identify the PodSet. Only exclude
	// the hostname if every candidate PodSet has an assignment elsewhere.
	for _, hostnames := range r.hostnamesByPodSet {
		if hostnames == nil || hostnames.Has(hostname) {
			return false
		}
	}
	return true
}

// coversSamePods reports whether the reservation is listed under the same
// references and covers the same Pods as other.
func (r tasReservation) coversSamePods(other tasReservation) bool {
	return r.ref == other.ref &&
		slices.Equal(r.aliases, other.aliases) &&
		r.owners.equal(other.owners) &&
		r.multiFlavor.equalPartialCoverage(other.multiFlavor) &&
		maps.EqualFunc(r.hostnamesByPodSet, other.hostnamesByPodSet, func(a, b sets.Set[string]) bool {
			// A nil set means no hostname assignment, and an empty set excludes every hostname.
			return (a == nil) == (b == nil) && a.Equal(b)
		})
}

func reservationHostnames(podSets []workload.PodSetResources) map[kueue.PodSetReference]sets.Set[string] {
	if len(podSets) == 0 {
		return nil
	}
	byPodSet := make(map[kueue.PodSetReference]sets.Set[string], len(podSets))
	for _, podSet := range podSets {
		byPodSet[podSet.Name] = assignedHostnames(podSet.TopologyRequest)
	}
	return byPodSet
}

func reservationForFlavors(
	podSets []workload.PodSetResources,
	flavorCache map[kueue.ResourceFlavorReference]*TASFlavorCache,
) (map[kueue.PodSetReference]sets.Set[string], kueue.ResourceFlavorReference, *multiFlavorTASReservation) {
	if len(podSets) == 0 {
		return nil, "", nil
	}
	reclaimable := features.Enabled(features.ReclaimablePods)
	var (
		singleFlavor kueue.ResourceFlavorReference
		multiFlavor  bool
		partial      bool
		matchedCount int
	)
	for _, podSet := range podSets {
		if podSet.TopologyRequest == nil || (reclaimable && podSet.Count == 0) {
			continue
		}
		var lastMatched kueue.ResourceFlavorReference
		for _, flv := range podSet.Flavors {
			if flv == lastMatched {
				continue
			}
			tasFlvCache := flavorCache[flv]
			if tasFlvCache == nil || !tasFlvCache.matchesAssignmentLevels(podSet.TopologyRequest.Levels) {
				continue
			}
			lastMatched = flv
			if singleFlavor == "" {
				singleFlavor = flv
			} else if singleFlavor != flv {
				multiFlavor = true
			}
		}
		if lastMatched == "" {
			partial = true
			continue
		}
		matchedCount++
	}
	if matchedCount == 0 {
		return nil, "", nil
	}

	hostnamesByPodSet := make(map[kueue.PodSetReference]sets.Set[string], matchedCount)
	if !multiFlavor && !partial {
		for _, podSet := range podSets {
			if podSet.TopologyRequest == nil || (reclaimable && podSet.Count == 0) {
				continue
			}
			hostnamesByPodSet[podSet.Name] = assignedHostnames(podSet.TopologyRequest)
		}
		return hostnamesByPodSet, singleFlavor, nil
	}

	multi := &multiFlavorTASReservation{
		podSets: make(map[kueue.PodSetReference]reservedPodSet, matchedCount),
		partial: partial,
	}
	for _, podSet := range podSets {
		if podSet.TopologyRequest == nil || (reclaimable && podSet.Count == 0) {
			continue
		}
		flavors := sets.New[kueue.ResourceFlavorReference]()
		for _, flv := range podSet.Flavors {
			if flavors.Has(flv) {
				continue
			}
			if tasFlvCache := flavorCache[flv]; tasFlvCache != nil && tasFlvCache.matchesAssignmentLevels(podSet.TopologyRequest.Levels) {
				flavors.Insert(flv)
			}
		}
		if flavors.Len() == 0 {
			continue
		}
		hostnames := assignedHostnames(podSet.TopologyRequest)
		hostnamesByPodSet[podSet.Name] = hostnames
		entry := reservedPodSet{
			flavors:   flavors,
			hostnames: hostnames,
		}
		if hostnames == nil {
			entry.domainRequests = podSet.TopologyRequest.DomainRequests
		}
		multi.podSets[podSet.Name] = entry
	}
	if multi.partial {
		materializeNonHostnameDomains(multi.podSets)
		multi.hasNonHostname = hasNonHostnamePodSet(multi.podSets)
	}
	return hostnamesByPodSet, "", multi
}

func hasNonHostnamePodSet(podSets map[kueue.PodSetReference]reservedPodSet) bool {
	for _, ps := range podSets {
		if ps.hostnames == nil {
			return true
		}
	}
	return false
}

func materializeNonHostnameDomains(podSets map[kueue.PodSetReference]reservedPodSet) {
	for name, ps := range podSets {
		if ps.hostnames != nil || ps.domains != nil || len(ps.domainRequests) == 0 {
			continue
		}
		ps.domains = assignedDomainIDs(ps.domainRequests)
		podSets[name] = ps
	}
}

func assignedDomainIDs(reqs []workload.TopologyDomainRequests) sets.Set[utiltas.TopologyDomainID] {
	domains := make(sets.Set[utiltas.TopologyDomainID], len(reqs))
	for _, domain := range reqs {
		if domain.Count > 0 && len(domain.Values) > 0 {
			domains.Insert(utiltas.DomainID(domain.Values))
		}
	}
	return domains
}

// assignedHostnames returns the hostnames assigned at least one Pod. A nil
// result means the request does not identify individual hostnames.
func assignedHostnames(req *workload.TopologyRequest) sets.Set[string] {
	if req == nil || len(req.Levels) == 0 || !utiltas.IsLowestLevelHostname(req.Levels) {
		return nil
	}
	hostnames := make(sets.Set[string], len(req.DomainRequests))
	for _, domain := range req.DomainRequests {
		if domain.Count > 0 && len(domain.Values) > 0 {
			hostnames.Insert(domain.Values[len(domain.Values)-1])
		}
	}
	return hostnames
}

// tasReservations lists reservations under the references that the Pods of
// their Workloads can carry. A reservation can be named after a replacement
// slice or a concurrent admission variant, while its Pods still carry the
// original Workload name, so it is also listed under the aliases of its
// Workload.
type tasReservations map[workload.Reference][]tasReservation

func (r tasReservations) list(reservation tasReservation) {
	r[reservation.ref] = append(r[reservation.ref], reservation)
	for _, alias := range reservation.aliases {
		r[alias] = append(r[alias], reservation)
	}
}

// get returns the reservation of the Workload with the reference, if listed.
func (r tasReservations) get(ref workload.Reference) (tasReservation, bool) {
	i := slices.IndexFunc(r[ref], func(listed tasReservation) bool { return listed.ref == ref })
	if i < 0 {
		return tasReservation{}, false
	}
	return r[ref][i], true
}

func (r tasReservations) replace(reservation tasReservation) {
	r.replaceUnder(reservation.ref, reservation)
	for _, alias := range reservation.aliases {
		r.replaceUnder(alias, reservation)
	}
}

func (r tasReservations) replaceUnder(key workload.Reference, reservation tasReservation) {
	listed := r[key]
	if i := slices.IndexFunc(listed, func(existing tasReservation) bool { return existing.ref == reservation.ref }); i >= 0 {
		listed[i] = reservation
	}
}

// remove unlists the reservation of the Workload with the reference, if any.
func (r tasReservations) remove(ref workload.Reference) {
	reservation, found := r.get(ref)
	if !found {
		return
	}
	r.unlist(ref, ref)
	for _, alias := range reservation.aliases {
		r.unlist(alias, ref)
	}
}

// listedUnder returns the references that list the reservation of the
// Workload with the reference, or nil if it is not listed.
func (r tasReservations) listedUnder(ref workload.Reference) []workload.Reference {
	reservation, found := r.get(ref)
	if !found {
		return nil
	}
	return append([]workload.Reference{ref}, reservation.aliases...)
}

// unlist drops the reservation of the Workload with the reference ref from
// the ones listed under key.
func (r tasReservations) unlist(key, ref workload.Reference) {
	listed := slices.DeleteFunc(r[key], func(listed tasReservation) bool { return listed.ref == ref })
	if len(listed) == 0 {
		delete(r, key)
		return
	}
	r[key] = listed
}

// covers reports whether a reservation listed under the Workload reference or
// the slice reference of the Pod covers it.
func (r tasReservations) covers(pod *tasPodUsageValue) bool {
	return r.coversInSnapshots(pod, nil)
}

func (r tasReservations) coversInSnapshots(pod *tasPodUsageValue, tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot) bool {
	for _, ref := range pod.workloadRefs {
		if ref == "" {
			continue
		}
		for _, reservation := range r[ref] {
			if reservation.coversInSnapshots(pod, tasSnapshots) {
				return true
			}
		}
	}
	return false
}
