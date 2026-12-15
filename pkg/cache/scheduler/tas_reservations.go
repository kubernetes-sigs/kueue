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
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

// tasReservation identifies the bound Pods of a Workload that holds usage in
// the TAS flavor caches or that is releasing it, and the hostnames accounting
// for their usage. Hostnames are omitted from releasing reservations.
type tasReservation struct {
	ref workload.Reference
	// aliases are the other references that list the reservation.
	aliases []workload.Reference
	owners  tasReservationOwnerIndex
	// A nil set means the PodSet has no hostname-level assignment.
	hostnamesByPodSet map[kueue.PodSetReference]sets.Set[string]
}

func (r tasReservation) covers(pod *tasPodUsageValue) bool {
	return r.owners.covers(pod) && !r.assignedElsewhere(pod)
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

// add lists the reservation of wi in place of the one that its reference had.
// The owners, aliases, and hostname assignments of wi are read here, so add
// must be called again when wi is updated.
func (r tasReservations) add(wi *workload.Info) {
	if wi == nil || wi.Obj == nil {
		return
	}
	ref := workload.Key(wi.Obj)
	r.remove(ref)
	r.list(tasReservation{
		ref:               ref,
		aliases:           workload.Aliases(wi.Obj),
		owners:            newTASReservationOwnerIndex(wi.Obj),
		hostnamesByPodSet: reservationHostnames(wi.TotalRequests),
	})
}

// get returns the reservation of the Workload with the reference, if listed.
func (r tasReservations) get(ref workload.Reference) (tasReservation, bool) {
	i := slices.IndexFunc(r[ref], func(listed tasReservation) bool { return listed.ref == ref })
	if i < 0 {
		return tasReservation{}, false
	}
	return r[ref][i], true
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
	for _, ref := range pod.workloadRefs {
		if ref == "" {
			continue
		}
		for _, reservation := range r[ref] {
			if reservation.covers(pod) {
				return true
			}
		}
	}
	return false
}
