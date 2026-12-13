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
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	cfg "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/api"
	"sigs.k8s.io/kueue/pkg/util/dqo"
	"sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	stringsutils "sigs.k8s.io/kueue/pkg/util/strings"
	"sigs.k8s.io/kueue/pkg/workload"
)

var (
	errQueueAlreadyExists = errors.New("queue already exists")
)

// clusterQueue is the internal implementation of kueue.clusterQueue that
// holds admitted workloads.
type clusterQueue struct {
	Name kueue.ClusterQueueReference
	// Labels are only populated when the ConfigurablePreemptions feature gate is enabled.
	Labels map[string]string
	// AssignmentPlanner configures which assignment planner
	// the ClusterQueue's Workloads prefer to use.
	// Defaults to KueueNative when the annotation is not set.
	AssignmentPlanner kueue.AssignmentPlannerName
	ResourceGroups    []resourcegroups.ResourceGroup
	Workloads         map[workload.Reference]*workload.Info
	WorkloadsNotReady sets.Set[workload.Reference]
	// sliceTracker holds the workload slices covered by another slice of their chain, which are
	// not in Workloads.
	sliceTracker      workloadSliceTracker
	NamespaceSelector labels.Selector
	Preemption        kueue.ClusterQueuePreemption
	// PreemptionConfigName is the name of the PreemptionConfig referenced by the ClusterQueue.
	// Only present when the ConfigurablePreemptions feature gate is enabled.
	PreemptionConfigName *string
	FairWeight           float64
	FlavorFungibility    kueue.FlavorFungibility
	// Aggregates AdmissionChecks from both .spec.AdmissionChecks and .spec.AdmissionCheckStrategy
	// Sets hold ResourceFlavors to which an AdmissionCheck should apply.
	AdmissionChecks workload.AdmissionChecks
	Status          metrics.ClusterQueueStatus
	// AllocatableResourceGeneration will be increased when some admitted workloads are
	// deleted, or the resource groups are changed.
	AllocatableResourceGeneration int64

	AdmittedUsage resources.FlavorResourceQuantities
	// localQueues by (namespace/name).
	localQueues                        map[queue.LocalQueueReference]*LocalQueue
	podsReadyTracking                  bool
	missingFlavors                     []kueue.ResourceFlavorReference
	missingAdmissionChecks             []kueue.AdmissionCheckReference
	inactiveAdmissionChecks            []kueue.AdmissionCheckReference
	multiKueueAdmissionChecks          []kueue.AdmissionCheckReference
	provisioningAdmissionChecks        []kueue.AdmissionCheckReference
	capacityBufferAdmissionChecks      []kueue.AdmissionCheckReference
	perFlavorMultiKueueAdmissionChecks []kueue.AdmissionCheckReference
	tasFlavors                         map[kueue.ResourceFlavorReference]kueue.TopologyReference
	admittedWorkloadsCount             int
	isStopped                          bool
	workloadInfoOptions                []workload.InfoOption
	resourceFormatter                  *resources.ResourceFormatter

	resourceNode resourceNode
	hierarchy.ClusterQueue[*cohort]

	tasCache *tasCache

	// isTASSynced determines if the TAS cached is synced, ie: initialized,
	// and all TAS Workloads are accounted in the cache. The distintion between
	// initialized and synced is introduced to make sure all pre-existing
	// TAS Workloads are accounted again when TAS cache becomes initialized.
	isTASSynced bool

	AdmissionScope *kueue.AdmissionScope

	ConcurrentAdmissionPolicy *kueue.ConcurrentAdmissionPolicy

	DynamicQuotaOrchestrator kueuealpha.DynamicQuotaOrchestratorReference

	roleTracker *roletracker.RoleTracker

	// allows access to values extracted from K8s labels/annotations, used as custom Prometheus metric labels
	customLabels *metrics.CustomLabels

	// reportedLabelVals is the ClusterQueue custom-label set last applied to
	// ancestor admittedLabelCounts. CQStore can change GetCustomLabelValues
	// before the cache write lock sees the update, so relabel handling and
	// incremental counts compare against this snapshot.
	reportedLabelVals []string

	// admittedWorkloadLabelCounts counts admitted Workloads by Workload custom-label
	// values, read from the Workload object on each add and remove.
	admittedWorkloadLabelCounts *metrics.LabelValsTracker

	lqMetrics *metrics.LocalQueueMetricsConfig

	// lqAdmittedActiveResync serializes the rebuilds of the LocalQueue admitted
	// active workloads series. The resyncs that rebuild them hold only the cache
	// read lock, so two rebuilds could otherwise interleave their clears and adds
	// and count some workloads twice. A LocalQueue is always rebuilt through its
	// ClusterQueue, so one mutex per ClusterQueue is enough.
	lqAdmittedActiveResync sync.Mutex

	// admittedActiveResync does the same for the ClusterQueue series.
	admittedActiveResync sync.Mutex
}

func (c *clusterQueue) GetName() kueue.ClusterQueueReference {
	return c.Name
}

func (c *clusterQueue) GetCustomLabelValues() []string {
	return c.customLabels.CQGet(c.Name)
}

// appliedCustomLabelValues returns the custom-label snapshot last applied to
// ancestor admittedLabelCounts. CQStore can update GetCustomLabelValues before
// the cache write lock sees the change, so workload accounting uses this snapshot.
func (c *clusterQueue) appliedCustomLabelValues() []string {
	if c.reportedLabelVals != nil {
		return c.reportedLabelVals
	}
	return c.GetCustomLabelValues()
}

// applyCustomLabelValues records newVals as reported. A relabel also forgets
// the Workload label values that no admitted Workload has.
func (c *clusterQueue) applyCustomLabelValues(newVals []string) {
	if !slices.Equal(c.reportedLabelVals, newVals) {
		c.admittedWorkloadLabelCounts.DropZeros()
	}
	c.reportedLabelVals = slices.Clone(newVals)
}

// admittedLabelVals yields each Cohort subtree series of c, with cqVals as its
// ClusterQueue values, and the admitted Workloads behind it. Without Workload
// labels, c has one series holding all its admitted Workloads.
func (c *clusterQueue) admittedLabelVals(cqVals []string) iter.Seq2[metrics.CQWorkloadVals, int] {
	return func(yield func(metrics.CQWorkloadVals, int) bool) {
		if !c.customLabels.KindConfigured(cfg.SourceKindWorkload) {
			yield(metrics.NewCQWorkloadVals(cqVals, metrics.EmptyValsSet()), c.admittedWorkloadsCount)
			return
		}
		for wlVals, count := range c.admittedWorkloadLabelCounts.Iter() {
			if !yield(metrics.NewCQWorkloadVals(cqVals, wlVals), count) {
				return
			}
		}
	}
}

// parentAndRootCohort returns the names of the CQ's parent cohort and root cohort.
// If the CQ has no parent or the parent cohort has a cycle, both are returned as empty.
func (c *clusterQueue) parentAndRootCohort() (parent, root kueue.CohortReference) {
	if !c.HasParent() || hierarchy.HasCycle(c.Parent()) {
		return
	}
	return c.Parent().GetName(), c.Parent().getRootUnsafe().Name
}

// implement flatResourceNode/hierarchicalResourceNode interfaces

func (c *clusterQueue) getResourceNode() resourceNode {
	return c.resourceNode
}

func (c *clusterQueue) parentHRN() hierarchicalResourceNode {
	return c.Parent()
}

func (c *clusterQueue) Active() bool {
	return c.Status == active
}

var defaultPreemption = kueue.ClusterQueuePreemption{
	ReclaimWithinCohort: kueue.PreemptionPolicyNever,
	WithinClusterQueue:  kueue.PreemptionPolicyNever,
}

var defaultFlavorFungibility = kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.TryNextFlavor}

func (c *clusterQueue) updateClusterQueue(
	log logr.Logger,
	in *kueue.ClusterQueue,
	resourceFlavors map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor,
	admissionChecks map[kueue.AdmissionCheckReference]AdmissionCheck,
	oldParent *cohort,
) error {
	nsSelector, err := metav1.LabelSelectorAsSelector(in.Spec.NamespaceSelector)
	if err != nil {
		return err
	}
	c.NamespaceSelector = nsSelector

	if c.updateQuotasAndResourceGroups(resourcegroups.EffectiveResourceGroups(in)) || oldParent != c.Parent() {
		if oldParent != nil && oldParent != c.Parent() {
			updateCohortTreeResourcesIfNoCycle(oldParent)
		}
		if c.HasParent() && !hierarchy.HasCycle(c.Parent()) {
			// clusterQueue will be updated as part of tree update.
			if err := updateCohortTreeResources(c.Parent()); err != nil {
				return err
			}
		} else {
			// since ClusterQueue has no parent (or parent cohort hierarchy has a cycle), it won't be updated
			// as part of tree update.
			updateClusterQueueResourceNode(c)
		}
	}

	if targetPlanner := determinePlanner(in); targetPlanner != c.AssignmentPlanner {
		c.AssignmentPlanner = targetPlanner
		if log := log.V(3); log.Enabled() {
			log.Info("Assignment Planner set/updated", "planner", targetPlanner)
		}
	}

	if features.Enabled(features.ConfigurablePreemptions) {
		c.Labels = maps.Clone(in.Labels)
		c.PreemptionConfigName = getPreemptionConfigName(in)
	}
	c.isStopped = ptr.Deref(in.Spec.StopPolicy, kueue.None) != kueue.None

	c.AdmissionChecks = admissioncheck.NewAdmissionChecks(in)
	if in.Spec.Preemption != nil {
		c.Preemption = *in.Spec.Preemption
	} else {
		c.Preemption = defaultPreemption
	}

	c.UpdateWithFlavors(log, resourceFlavors)
	c.updateWithAdmissionChecks(log, admissionChecks)

	if in.Spec.FlavorFungibility != nil {
		c.FlavorFungibility = *in.Spec.FlavorFungibility
		if c.FlavorFungibility.WhenCanBorrow == "" {
			c.FlavorFungibility.WhenCanBorrow = defaultFlavorFungibility.WhenCanBorrow
		}
		if c.FlavorFungibility.WhenCanPreempt == "" {
			c.FlavorFungibility.WhenCanPreempt = defaultFlavorFungibility.WhenCanPreempt
		}
	} else {
		c.FlavorFungibility = defaultFlavorFungibility
	}

	c.FairWeight = parseFairWeight(in.Spec.FairSharing)
	c.AdmissionScope = in.Spec.AdmissionScope
	if features.Enabled(features.ConcurrentAdmission) {
		c.ConcurrentAdmissionPolicy = in.Spec.ConcurrentAdmissionPolicy
	}
	c.DynamicQuotaOrchestrator = dqo.EffectiveOrchestrator(in.Status.EffectiveQuotas, in.Status.Conditions)
	return nil
}

func determinePlanner(in *kueue.ClusterQueue) (planner kueue.AssignmentPlannerName) {
	planner = kueue.KueueNative
	if !features.Enabled(features.SchedulerLibraryDeepIntegration) {
		return
	}
	if configuredPlanner, isConfigured := in.Annotations[kueue.PreferredAssignmentPlannerAnnotation]; isConfigured {
		planner = kueue.AssignmentPlannerName(configuredPlanner)
	}
	return
}

func getPreemptionConfigName(in *kueue.ClusterQueue) *string {
	if in.Annotations == nil {
		return nil
	}
	if val, ok := in.Annotations[kueuealpha.PreemptionConfigNameAnnotation]; ok {
		return new(val)
	}
	return nil
}

func (c *clusterQueue) ConcurrentAdmissionEnabled() bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false
	}
	return c.ConcurrentAdmissionPolicy != nil
}

func createdResourceGroups(kueueRgs []kueue.ResourceGroup) []resourcegroups.ResourceGroup {
	rgs := make([]resourcegroups.ResourceGroup, len(kueueRgs))
	for i, kueueRg := range kueueRgs {
		rgs[i] = resourcegroups.ResourceGroup{
			CoveredResources: sets.New(kueueRg.CoveredResources...),
			Flavors:          make([]kueue.ResourceFlavorReference, 0, len(kueueRg.Flavors)),
		}
		for _, fIn := range kueueRg.Flavors {
			rgs[i].Flavors = append(rgs[i].Flavors, fIn.Name)
		}
	}
	return rgs
}

// updateQuotasAndResourceGroups updates Quotas and ResourceGroups.
// It returns true if any changes were made.
func (c *clusterQueue) updateQuotasAndResourceGroups(in []kueue.ResourceGroup) bool {
	oldRG := c.ResourceGroups
	oldQuotas := c.resourceNode.Quotas
	c.ResourceGroups = createdResourceGroups(in)
	c.resourceNode.Quotas = createResourceQuotas(in)

	// Start at 1, for backwards compatibility.
	// Use maps.EqualFunc with ResourceQuota.Equal for the Quotas map: it holds
	// resources.Amount values whose unexported fields cause k8s
	// equality.Semantic.DeepEqual (a forked reflect-based DeepEqual) to panic.
	return c.AllocatableResourceGeneration == 0 ||
		!equality.Semantic.DeepEqual(oldRG, c.ResourceGroups) ||
		!maps.EqualFunc(oldQuotas, c.resourceNode.Quotas, ResourceQuota.Equal)
}

func (c *clusterQueue) updateQueueStatus(log logr.Logger) {
	c.ensureTASIsSynced(log)
	status := active
	if c.isStopped ||
		len(c.missingFlavors) > 0 ||
		len(c.missingAdmissionChecks) > 0 ||
		len(c.inactiveAdmissionChecks) > 0 ||
		c.isTASViolated() ||
		// one multikueue admission check is allowed
		len(c.multiKueueAdmissionChecks) > 1 ||
		len(c.perFlavorMultiKueueAdmissionChecks) > 0 ||
		// provisioning requests should not be used on manager cluster with multikueue
		(len(c.multiKueueAdmissionChecks) > 0 && len(c.provisioningAdmissionChecks) > 0) ||
		(c.HasParent() && hierarchy.HasCycle(c.Parent())) {
		status = pending
	}
	if c.Status == terminating {
		status = terminating
	}
	if status != c.Status {
		log.V(3).Info("Updating status in cache", "clusterQueue", klog.KRef("", string(c.Name)), "status", status, "previousStatus", c.Status)
		c.Status = status
		metrics.ReportClusterQueueStatus(c.Name, c.Status, c.GetCustomLabelValues(), c.roleTracker)
	}
}

// ensureTASIsSynced makes sure all TAS workloads are accounted (TAS cache is synced),
// if TAS cache is initialized.
func (c *clusterQueue) ensureTASIsSynced(log logr.Logger) {
	if !features.Enabled(features.TopologyAwareScheduling) {
		return
	}
	if len(c.tasFlavors) == 0 {
		c.isTASSynced = false
		return
	}
	if !c.isTASInitialized() {
		c.isTASSynced = false
		return
	}
	if c.isTASSynced {
		return
	}
	log.V(3).Info("Syncing TAS usage for initialized TAS cache", "clusterQueue", klog.KRef("", string(c.Name)), "workloads", len(c.Workloads))
	for _, w := range c.Workloads {
		wi := workload.NewInfo(log, w.Obj, append(slices.Clone(c.workloadInfoOptions), workload.WithEffectivePodSpecs(w.EffectivePodSpecs))...)
		c.addOrUpdateWorkload(log, wi)
	}
	c.isTASSynced = true
}

// isTASInitialized determines if the TAS cache for a specific flavor is initiatilzed, ie.
// the ResourceFlavor and the referenced Topology exist.
func (c *clusterQueue) isTASInitialized() bool {
	for tasFlavor := range c.tasFlavors {
		if c.tasCache.Get(tasFlavor) == nil {
			return false
		}
	}
	return true
}

func (c *clusterQueue) inactiveReason() (string, string) {
	switch c.Status {
	case terminating:
		return kueue.ClusterQueueActiveReasonTerminating, "Can't admit new workloads; clusterQueue is terminating"
	case pending:
		reasons := make([]string, 0, 3)
		messages := make([]string, 0, 3)
		if c.isStopped {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonStopped)
			messages = append(messages, "is stopped")
		}
		if len(c.missingFlavors) > 0 {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonFlavorNotFound)
			messages = append(messages, fmt.Sprintf("references missing ResourceFlavor(s): %v", stringsutils.Join(c.missingFlavors, ",")))
		}
		if len(c.missingAdmissionChecks) > 0 {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonAdmissionCheckNotFound)
			messages = append(messages, fmt.Sprintf("references missing AdmissionCheck(s): %v", stringsutils.Join(c.missingAdmissionChecks, ",")))
		}
		if len(c.inactiveAdmissionChecks) > 0 {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonAdmissionCheckInactive)
			messages = append(messages, fmt.Sprintf("references inactive AdmissionCheck(s): %v", stringsutils.Join(c.inactiveAdmissionChecks, ",")))
		}

		if len(c.multiKueueAdmissionChecks) > 1 {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonMultipleMultiKueueAdmissionChecks)
			messages = append(messages, fmt.Sprintf("Cannot use multiple MultiKueue AdmissionChecks on the same ClusterQueue, found: %v", stringsutils.Join(c.multiKueueAdmissionChecks, ",")))
		}

		if len(c.perFlavorMultiKueueAdmissionChecks) > 0 {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonMultiKueueAdmissionCheckAppliedPerFlavor)
			messages = append(messages, fmt.Sprintf("Cannot specify MultiKueue AdmissionCheck per flavor, found: %s", stringsutils.Join(c.perFlavorMultiKueueAdmissionChecks, ",")))
		}

		if len(c.multiKueueAdmissionChecks) > 0 && len(c.provisioningAdmissionChecks) > 0 {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonMultiKueueWithProvisioningRequest)
			messages = append(messages, fmt.Sprintf("Cannot use both MultiKueue and ProvisioningRequest AdmissionChecks together, found: %s, %s",
				stringsutils.Join(c.multiKueueAdmissionChecks, ","), stringsutils.Join(c.provisioningAdmissionChecks, ",")))
		}

		if features.Enabled(features.TopologyAwareScheduling) && len(c.tasFlavors) > 0 {
			for _, tasFlavor := range slices.Sorted(maps.Keys(c.tasFlavors)) {
				if c.tasCache.Get(tasFlavor) == nil {
					reasons = append(reasons, kueue.ClusterQueueActiveReasonTopologyNotFound)
					messages = append(messages, fmt.Sprintf("there is no Topology %q for TAS flavor %q", c.tasFlavors[tasFlavor], tasFlavor))
				}
			}
		}

		if c.HasParent() && hierarchy.HasCycle(c.Parent()) {
			reasons = append(reasons, kueue.ClusterQueueActiveReasonCohortCycleDetected)
			messages = append(messages, fmt.Sprintf("Cohort %q has a cycle in hierarchy", c.Parent().GetName()))
		}

		if len(reasons) == 0 {
			return kueue.ClusterQueueActiveReasonUnknown, "Can't admit new workloads."
		}

		return reasons[0], api.TruncateConditionMessage(fmt.Sprintf("Can't admit new workloads: %v.", strings.Join(messages, ", ")))
	}
	return kueue.ClusterQueueActiveReasonReady, "Can admit new workloads"
}

func (c *clusterQueue) isTASViolated() bool {
	if !features.Enabled(features.TopologyAwareScheduling) || len(c.tasFlavors) == 0 {
		return false
	}
	// Skip TAS cache validation when MultiKueue is enabled; topology runs on worker clusters.
	if c.hasMultiKueueAdmissionCheck() {
		return false
	}
	if !c.isTASInitialized() {
		return true
	}
	return false
}

// UpdateWithFlavors updates a ClusterQueue based on the passed ResourceFlavors set.
// Exported only for testing.
func (c *clusterQueue) UpdateWithFlavors(log logr.Logger, flavors map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor) {
	c.updateFlavorMetadata(log, flavors)
	c.updateQueueStatus(log)
}

func (c *clusterQueue) updateFlavorMetadata(log logr.Logger, flavors map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor) {
	oldTASFlavors := c.tasFlavors
	c.missingFlavors = nil
	c.tasFlavors = nil
	for i := range c.ResourceGroups {
		rg := &c.ResourceGroups[i]
		for _, fName := range rg.Flavors {
			if flv, exist := flavors[fName]; exist {
				if flv.Spec.TopologyName != nil {
					// A TAS flavor which was not tracked before may come with a freshly created,
					// empty TAS flavor cache (e.g., the ResourceFlavor was deleted and re-created),
					// so force a resync to account the usage of admitted workloads again.
					if _, tracked := oldTASFlavors[fName]; !tracked {
						log.V(3).Info("TAS flavor was not previously tracked, marking TAS cache as not synced", "resourceFlavor", klog.KRef("", string(fName)))
						c.isTASSynced = false
					}
					if c.tasFlavors == nil {
						c.tasFlavors = make(map[kueue.ResourceFlavorReference]kueue.TopologyReference, 1)
					}
					c.tasFlavors[fName] = *flv.Spec.TopologyName
				}
			} else {
				c.missingFlavors = append(c.missingFlavors, fName)
			}
		}
	}
}

// updateWithAdmissionChecks updates a ClusterQueue based on the passed AdmissionChecks set.
func (c *clusterQueue) updateWithAdmissionChecks(log logr.Logger, checks map[kueue.AdmissionCheckReference]AdmissionCheck) {
	multiKueueAdmissionChecks := sets.New[kueue.AdmissionCheckReference]()
	provisioningAdmissionChecks := sets.New[kueue.AdmissionCheckReference]()
	capacityBufferAdmissionChecks := sets.New[kueue.AdmissionCheckReference]()
	var missing []kueue.AdmissionCheckReference
	var inactive []kueue.AdmissionCheckReference
	var perFlavorMultiKueueChecks []kueue.AdmissionCheckReference
	for acName, flavors := range c.AdmissionChecks {
		if ac, found := checks[acName]; !found {
			missing = append(missing, acName)
		} else {
			if !ac.Active {
				inactive = append(inactive, acName)
			}
			if ac.Controller == kueue.ProvisioningRequestControllerName {
				provisioningAdmissionChecks.Insert(acName)
			}
			// CapacityBuffer checks delay the TAS assignment like ProvisioningRequest
			// checks. They have a separate list because the rule that MultiKueue and
			// ProvisioningRequest are not used together reads
			// provisioningAdmissionChecks, and that rule does not apply to CapacityBuffer.
			if features.Enabled(features.CapacityBufferACC) && ac.Controller == kueuealpha.CapacityBufferControllerName {
				capacityBufferAdmissionChecks.Insert(acName)
			}
			if ac.Controller == kueue.MultiKueueControllerName {
				// MultiKueue Admission Checks has extra constraints:
				// - cannot use multiple MultiKueue AdmissionChecks on the same ClusterQueue
				// - cannot use specify MultiKueue AdmissionCheck per flavor
				multiKueueAdmissionChecks.Insert(acName)
				if !flavors.Equal(resourcegroups.AllFlavors(c.ResourceGroups)) {
					perFlavorMultiKueueChecks = append(perFlavorMultiKueueChecks, acName)
				}
			}
		}
	}

	// sort the lists since c.AdmissionChecks is a map
	slices.Sort(missing)
	slices.Sort(inactive)
	slices.Sort(perFlavorMultiKueueChecks)
	multiKueueChecks := sets.List(multiKueueAdmissionChecks)
	provisioningChecks := sets.List(provisioningAdmissionChecks)
	capacityBufferChecks := sets.List(capacityBufferAdmissionChecks)

	update := false
	if !slices.Equal(c.missingAdmissionChecks, missing) {
		c.missingAdmissionChecks = missing
		update = true
	}

	if !slices.Equal(c.inactiveAdmissionChecks, inactive) {
		c.inactiveAdmissionChecks = inactive
		update = true
	}

	if !slices.Equal(c.multiKueueAdmissionChecks, multiKueueChecks) {
		c.multiKueueAdmissionChecks = multiKueueChecks
		update = true
	}

	if !slices.Equal(c.provisioningAdmissionChecks, provisioningChecks) {
		c.provisioningAdmissionChecks = provisioningChecks
		update = true
	}

	if !slices.Equal(c.capacityBufferAdmissionChecks, capacityBufferChecks) {
		c.capacityBufferAdmissionChecks = capacityBufferChecks
		update = true
	}

	if !slices.Equal(c.perFlavorMultiKueueAdmissionChecks, perFlavorMultiKueueChecks) {
		c.perFlavorMultiKueueAdmissionChecks = perFlavorMultiKueueChecks
		update = true
	}

	if update {
		c.updateQueueStatus(log)
	}
}

func (c *clusterQueue) addOrUpdateWorkload(log logr.Logger, wi *workload.Info) {
	w := wi.Obj
	k := workload.Key(w)
	var (
		chain   sliceChainKey
		isSlice bool
	)
	if features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		c.sliceTracker.forget(k)
		chain, isSlice = sliceChainOf(wi)
	}
	if _, exist := c.Workloads[k]; exist {
		c.deleteWorkload(log, k)
	}
	if isSlice && c.coveredByChargedSlice(chain, wi) {
		c.sliceTracker.cover(k, wi)
		return
	}
	c.Workloads[k] = wi
	if features.Enabled(features.CustomMetricLabels) {
		c.customLabels.Store(cfg.SourceKindWorkload, string(k), w.Labels, w.Annotations)
	}
	c.updateWorkloadUsage(log, wi, add)
	if c.podsReadyTracking && !workload.IsPodsReady(w) {
		c.WorkloadsNotReady.Insert(k)
	}
	c.reportActiveWorkloads()
	if isSlice {
		c.sliceTracker.charge(chain, k)
		c.unchargeSlicesCoveredBy(log, chain, wi)
	}
}

// coveredByChargedSlice reports whether a charged slice of chain covers wi.
func (c *clusterQueue) coveredByChargedSlice(chain sliceChainKey, wi *workload.Info) bool {
	for k := range c.sliceTracker.charged[chain] {
		if covers(c.Workloads[k], wi) {
			return true
		}
	}
	return false
}

// unchargeSlicesCoveredBy stops charging the slices of chain that wi covers.
func (c *clusterQueue) unchargeSlicesCoveredBy(log logr.Logger, chain sliceChainKey, wi *workload.Info) {
	for k := range c.sliceTracker.charged[chain] {
		if old := c.Workloads[k]; covers(wi, old) {
			c.deleteWorkload(log, k)
			c.sliceTracker.cover(k, old)
		}
	}
}

// untrackChargedSlice stops tracking wi as a charged slice of its chain. It returns a func to call
// once wi has left Workloads, which charges again the slices of the chain that no other one covers.
func (c *clusterQueue) untrackChargedSlice(log logr.Logger, k workload.Reference, wi *workload.Info) (chargeUncovered func()) {
	chain, isSlice := sliceChainOf(wi)
	if !isSlice {
		return func() {}
	}
	c.sliceTracker.uncharge(chain, k)
	return func() {
		for _, old := range c.sliceTracker.coveredSlicesOf(chain) {
			c.addOrUpdateWorkload(log, old)
		}
	}
}

func (c *clusterQueue) forgetWorkload(log logr.Logger, wlKey workload.Reference) {
	c.deleteWorkload(log, wlKey)
}

func (c *clusterQueue) deleteWorkload(log logr.Logger, wlKey workload.Reference) {
	sliceTracking := features.Enabled(features.ElasticJobsViaWorkloadSlices)
	if sliceTracking {
		c.sliceTracker.forget(wlKey)
	}
	wi, exist := c.Workloads[wlKey]
	if !exist {
		return
	}
	if sliceTracking {
		defer c.untrackChargedSlice(log, wlKey, wi)()
	}
	c.updateWorkloadUsage(log, wi, subtract)
	if c.podsReadyTracking {
		c.WorkloadsNotReady.Delete(wlKey)
	}
	// we only increase the AllocatableResourceGeneration cause the add of workload won't make more
	// workloads fit in ClusterQueue.
	c.AllocatableResourceGeneration++

	delete(c.Workloads, wlKey)
	if features.Enabled(features.CustomMetricLabels) {
		c.customLabels.Delete(cfg.SourceKindWorkload, string(wlKey))
	}
	c.reportActiveWorkloads()
}

func (c *clusterQueue) reportActiveWorkloads() {
	if !c.customLabels.KindConfigured(cfg.SourceKindWorkload) {
		// With Workload labels, updateWorkloadUsage reports the series of each admitted Workload.
		c.reportCohortSubtreeAdmittedActiveWorkloads(metrics.NewCQWorkloadVals(c.appliedCustomLabelValues(), metrics.EmptyValsSet()))
	}
	metrics.ReportReservingActiveWorkloads(c.Name, len(c.Workloads), c.GetCustomLabelValues(), c.roleTracker)
}

func (c *clusterQueue) reportCohortSubtreeAdmittedActiveWorkloads(vals metrics.CQWorkloadVals) {
	labelVals := c.customLabels.CQWorkloadLabelValues(vals)
	for ancestor := range c.Parent().PathSelfToRoot() {
		metrics.ReportCohortSubtreeAdmittedActiveWorkloads(ancestor.Name, ancestor.admittedCountForLabels(vals), labelVals, c.roleTracker)
	}
}

// resyncCohortSubtreeAdmittedActiveWorkloads re-reports the Workload series of
// c and drops those at 0 that no other ClusterQueue in the subtree still holds.
// Without Workload labels, reportActiveWorkloads does it.
func (c *clusterQueue) resyncCohortSubtreeAdmittedActiveWorkloads() {
	if !c.customLabels.KindConfigured(cfg.SourceKindWorkload) {
		return
	}
	cqVals := c.appliedCustomLabelValues()
	resynced := maps.Collect(c.admittedLabelVals(cqVals))
	// Dropped first, so the subtree walk below sees only the series others hold.
	// Safe under the cache read lock that resyncs hold, as the tracker has its own lock.
	c.admittedWorkloadLabelCounts.DropZeros()
	for ancestor := range c.Parent().PathSelfToRoot() {
		var stillReported sets.Set[metrics.CQWorkloadVals]
		for vals := range resynced {
			labelVals := c.customLabels.CQWorkloadLabelValues(vals)
			count := ancestor.admittedCountForLabels(vals)
			if count == 0 {
				// The subtree walk would not end in a Cohort cycle.
				if stillReported == nil && !hierarchy.HasCycle(ancestor) {
					stillReported = ancestor.subtreeSeriesWithCQLabels(cqVals)
				}
				if !stillReported.Has(vals) {
					metrics.DeleteCohortSubtreeAdmittedActiveWorkloads(ancestor.Name, labelVals, c.roleTracker)
					continue
				}
			}
			metrics.ReportCohortSubtreeAdmittedActiveWorkloads(ancestor.Name, count, labelVals, c.roleTracker)
		}
	}
}

// podsReadyDelta returns the PodsReadyActiveWorkloads gauge delta for an
// admitted workload transition. Additions of non-ready workloads report 0 so
// the PodsReady series is materialized alongside AdmittedActiveWorkloads.
func podsReadyDelta(wl *kueue.Workload, incr int) (int, bool) {
	if workload.IsPodsReady(wl) {
		return incr, true
	}
	if incr > 0 {
		return 0, true
	}
	return 0, false
}

func (c *clusterQueue) reportAdmittedActiveWorkloads(wlRef workload.Reference, wl *kueue.Workload, incr int) {
	cqLabels := c.getLabelValuesFor(wlRef)
	metrics.ReportAdmittedActiveWorkloads(c.Name, incr, cqLabels, c.roleTracker)
	if podsReadyIncr, report := podsReadyDelta(wl, incr); report {
		metrics.ReportPodsReadyActiveWorkloads(c.Name, podsReadyIncr, cqLabels, c.roleTracker)
	}
	c.reportLocalQueueAdmittedActiveWorkloads(wlRef, wl, incr)
}

func (c *clusterQueue) reportLocalQueueAdmittedActiveWorkloads(wlRef workload.Reference, wl *kueue.Workload, incr int) {
	qKey := queue.KeyFromWorkload(wl)
	if lq, ok := c.localQueues[qKey]; ok && lq.shouldExposeMetrics(c.lqMetrics) {
		lqRef := metrics.LocalQueueReference{Name: wl.Spec.QueueName, Namespace: wl.Namespace}
		lqLabels := c.getLQLabelValuesFor(wlRef, string(qKey))
		metrics.ReportLocalQueueAdmittedActiveWorkloads(lqRef, incr, lqLabels, c.roleTracker)
		if podsReadyIncr, report := podsReadyDelta(wl, incr); report {
			metrics.ReportLocalQueuePodsReadyActiveWorkloads(lqRef, podsReadyIncr, lqLabels, c.roleTracker)
		}
	}
}

// resyncAdmittedActiveWorkloads rebuilds only the ClusterQueue admitted and
// pods-ready active series; the LocalQueue series are rebuilt by
// resyncLocalQueueAdmittedActiveWorkloads.
// It clears the series under the cache read lock, so a workload removal cannot
// land between the clear and the adds.
func (c *clusterQueue) resyncAdmittedActiveWorkloads() {
	c.admittedActiveResync.Lock()
	defer c.admittedActiveResync.Unlock()
	metrics.ClearClusterQueueAdmittedActiveWorkloadsSeries(c.Name)
	metrics.ClearClusterQueuePodsReadyActiveWorkloadsSeries(c.Name)
	for wlRef, wl := range c.Workloads {
		if workload.IsActive(wl.Obj) && workload.IsAdmitted(wl.Obj) {
			cqLabels := c.getLabelValuesFor(wlRef)
			metrics.ReportAdmittedActiveWorkloads(c.Name, 1, cqLabels, c.roleTracker)
			if podsReadyIncr, report := podsReadyDelta(wl.Obj, 1); report {
				metrics.ReportPodsReadyActiveWorkloads(c.Name, podsReadyIncr, cqLabels, c.roleTracker)
			}
		}
	}
}

// resyncLocalQueueAdmittedActiveWorkloads rebuilds the admitted and pods-ready
// active series of the LocalQueues in lqKeys in one pass over the workloads.
// The rebuild adds one per workload, so it clears the series first: they can
// still hold values, for example after a ClusterQueue custom label change.
func (c *clusterQueue) resyncLocalQueueAdmittedActiveWorkloads(lqKeys sets.Set[queue.LocalQueueReference]) {
	if !c.lqMetrics.IsEnabled() {
		return
	}
	c.lqAdmittedActiveResync.Lock()
	defer c.lqAdmittedActiveResync.Unlock()
	for lqKey := range lqKeys {
		namespace, lqName := queue.MustParseLocalQueueReference(lqKey)
		lqRef := metrics.LocalQueueReference{Name: lqName, Namespace: namespace}
		metrics.ClearLocalQueueAdmittedActiveWorkloadsSeries(lqRef)
		metrics.ClearLocalQueuePodsReadyActiveWorkloadsSeries(lqRef)
	}
	for wlRef, wl := range c.Workloads {
		if lqKeys.Has(queue.KeyFromWorkload(wl.Obj)) && workload.IsActive(wl.Obj) && workload.IsAdmitted(wl.Obj) {
			c.reportLocalQueueAdmittedActiveWorkloads(wlRef, wl.Obj, 1)
		}
	}
}

func (c *clusterQueue) reportResourceMetrics(fairSharingEnabled bool) {
	var cohort kueue.CohortReference
	if c.HasParent() {
		cohort = c.Parent().GetName()
	}
	cqName := string(c.Name)
	clVals := c.GetCustomLabelValues()
	for fr, quota := range c.resourceNode.Quotas {
		fName, rName := string(fr.Flavor), string(fr.Resource)
		nominal := quota.Nominal.AsApproximateFloat64(fr.Resource)
		var borrowing, lending float64
		if quota.BorrowingLimit == nil {
			borrowing = math.Inf(1)
		} else {
			borrowing = quota.BorrowingLimit.AsApproximateFloat64(fr.Resource)
		}
		if quota.LendingLimit == nil {
			lending = math.Inf(1)
		} else {
			lending = quota.LendingLimit.AsApproximateFloat64(fr.Resource)
		}
		metrics.ReportClusterQueueQuotas(cohort, cqName, fName, rName, nominal, borrowing, lending, clVals, c.roleTracker)
		metrics.ReportClusterQueueResourceReservations(cohort, cqName, fName, rName, c.resourceNode.Usage[fr].AsApproximateFloat64(fr.Resource), clVals, c.roleTracker)
		metrics.ReportClusterQueueResourceUsage(cohort, cqName, fName, rName, c.AdmittedUsage[fr].AsApproximateFloat64(fr.Resource), clVals, c.roleTracker)
	}
	if fairSharingEnabled {
		c.reportWeightedShare(cohort)
	}
}

func (c *clusterQueue) reportWeightedShare(cohort kueue.CohortReference) {
	if c.HasParent() && hierarchy.HasCycle(c.Parent()) {
		return
	}
	drs := dominantResourceShare(c)
	weightedShare := drs.PreciseWeightedShare()
	if drs.ZeroWeightBorrows() {
		weightedShare = math.NaN()
	}
	metrics.ReportClusterQueueWeightedShare(c.Name, cohort, weightedShare, c.GetCustomLabelValues(), c.roleTracker)
}

// updateWorkloadUsage updates the usage of the ClusterQueue for the workload
// and the number of admitted workloads for local queues.
func (c *clusterQueue) updateWorkloadUsage(log logr.Logger, wi *workload.Info, op usageOp) {
	admitted := workload.IsAdmitted(wi.Obj)
	frUsage := wi.ResourceUsage().Assigned
	if c.HasParent() && hierarchy.HasCycle(c.Parent()) {
		// Keep the ClusterQueue's usage current while the invalid hierarchy is
		// present. Ancestor usage is rebuilt from ClusterQueues once the cycle is resolved.
		// addUsage/removeUsage are recursive through parentHRN() and would infinite-loop
		// on a cyclic cohort hierarchy.
		updateFlavorUsage(frUsage, c.resourceNode.Usage, op)
	} else {
		for fr, q := range frUsage {
			if op == add {
				addUsage(c, fr, q)
			}
			if op == subtract {
				removeUsage(c, fr, q)
			}
		}
	}
	c.updateWorkloadTASUsage(log, wi, op)
	if admitted {
		updateFlavorUsage(frUsage, c.AdmittedUsage, op)

		incr := op.asSignedOne()
		wlVals := c.customLabels.MakeValsSet(cfg.SourceKindWorkload, wi.Obj.Labels, wi.Obj.Annotations)
		vals := metrics.NewCQWorkloadVals(c.appliedCustomLabelValues(), wlVals)
		c.Parent().updateAdmittedWorkloadsCount(incr, vals)
		c.admittedWorkloadsCount += incr
		if c.customLabels.KindConfigured(cfg.SourceKindWorkload) {
			c.admittedWorkloadLabelCounts.Add(wlVals, incr)
			c.reportCohortSubtreeAdmittedActiveWorkloads(vals)
		}

		wlRef := workload.Key(wi.Obj)
		c.reportAdmittedActiveWorkloads(wlRef, wi.Obj, incr)
	}
	qKey := queue.KeyFromWorkload(wi.Obj)
	if lq, ok := c.localQueues[qKey]; ok {
		lq.updateWorkloadUsage(admitted, frUsage, op)
		if lq.shouldExposeMetrics(c.lqMetrics) {
			lq.reportActiveWorkloads(c.roleTracker)
		}
	}
}

func (c *clusterQueue) getLabelValuesFor(wlRef workload.Reference) []string {
	return c.customLabels.GetFor(map[cfg.SourceKind]string{
		cfg.SourceKindWorkload:     string(wlRef),
		cfg.SourceKindClusterQueue: string(c.Name),
	})
}

func (c *clusterQueue) getLQLabelValuesFor(wlRef workload.Reference, lqKey string) []string {
	return c.customLabels.GetFor(map[cfg.SourceKind]string{
		cfg.SourceKindWorkload:   string(wlRef),
		cfg.SourceKindLocalQueue: lqKey,
	})
}

func (c *clusterQueue) updateWorkloadTASUsage(log logr.Logger, wi *workload.Info, op usageOp) {
	if !features.Enabled(features.TopologyAwareScheduling) || !wi.IsUsingTAS() {
		return
	}
	key := workload.Key(wi.Obj)
	log = log.WithValues("workload", klog.KObj(wi.Obj))
	for tasFlavor, tasUsage := range wi.TASUsage() {
		tasFlvCache := c.tasCache.Get(tasFlavor)
		switch {
		case tasFlvCache == nil:
			log.V(3).Info("TAS flavor used by workload not found in cache", "resourceFlavor", klog.KRef("", string(tasFlavor)))
		case op == add:
			tasFlvCache.addUsage(log, key, tasUsage)
		case op == subtract:
			tasFlvCache.removeUsage(log, key)
		}
	}
}

func updateFlavorUsage(newUsage resources.FlavorResourceQuantities, oldUsage resources.FlavorResourceQuantities, op usageOp) {
	for fr, q := range newUsage {
		if op == add {
			oldUsage[fr] = oldUsage[fr].Add(q)
		} else {
			oldUsage[fr] = oldUsage[fr].Sub(q)
		}
	}
}

func (c *clusterQueue) addLocalQueue(q *kueue.LocalQueue) error {
	qKey := queueKey(q)
	if _, ok := c.localQueues[qKey]; ok {
		return errQueueAlreadyExists
	}
	// We need to count the workloads, because they could have been added before
	// receiving the queue add event.
	qImpl := &LocalQueue{
		key:                qKey,
		reservingWorkloads: 0,
		reservedUsage:      make(resources.FlavorResourceQuantities),
		customLabels:       c.customLabels,
		labels:             q.GetLabels(),
		resourceFormatter:  c.resourceFormatter,
	}
	if features.Enabled(features.CustomMetricLabels) {
		c.customLabels.LQStore(qKey, q.Labels, q.Annotations)
	}
	qImpl.resetFlavorsAndResources(c.resourceNode.Usage, c.AdmittedUsage)
	c.localQueues[qKey] = qImpl
	exposeLQMetrics := c.lqMetrics.ShouldExposeLocalQueueMetrics(q.GetLabels())
	for wlRef, wl := range c.Workloads {
		if workloadBelongsToLocalQueue(wl.Obj, q) {
			admitted := workload.IsAdmitted(wl.Obj)
			qImpl.updateWorkloadUsage(admitted, wl.ResourceUsage().Assigned, add)
			if admitted && exposeLQMetrics {
				c.reportLocalQueueAdmittedActiveWorkloads(wlRef, wl.Obj, 1)
			}
		}
	}
	if exposeLQMetrics {
		qImpl.reportActiveWorkloads(c.roleTracker)
	}
	return nil
}

func (c *clusterQueue) deleteLocalQueue(q *kueue.LocalQueue) {
	qKey := queueKey(q)
	if c.lqMetrics.IsEnabled() {
		namespace, lqName := queue.MustParseLocalQueueReference(qKey)
		metrics.ClearLocalQueueCacheMetrics(metrics.LocalQueueReference{
			Name:      lqName,
			Namespace: namespace,
		})
	}
	delete(c.localQueues, qKey)
}

func (c *clusterQueue) flavorInUse(flavor kueue.ResourceFlavorReference) bool {
	for _, rg := range c.ResourceGroups {
		if slices.Contains(rg.Flavors, flavor) {
			return true
		}
	}
	return false
}

func resetUsage(lqUsage resources.FlavorResourceQuantities, cqUsage resources.FlavorResourceQuantities) resources.FlavorResourceQuantities {
	usedFlavorResources := make(resources.FlavorResourceQuantities, len(cqUsage))
	for fr := range cqUsage {
		usedFlavorResources[fr] = lqUsage[fr]
	}
	return usedFlavorResources
}

func workloadBelongsToLocalQueue(wl *kueue.Workload, q *kueue.LocalQueue) bool {
	return wl.Namespace == q.Namespace && string(wl.Spec.QueueName) == q.Name
}

// Implements dominantResourceShareNode interface.

func (c *clusterQueue) fairWeight() float64 {
	return c.FairWeight
}

func (c *clusterQueue) isTASOnly() bool {
	for _, rg := range c.ResourceGroups {
		for _, fName := range rg.Flavors {
			if _, found := c.tasFlavors[fName]; !found {
				return false
			}
		}
	}
	return true
}

// flavorsWithProvReqAdmissionCheck returns the flavors covered by an
// AdmissionCheck that provisions capacity before admission. TAS delays the
// topology assignment on these flavors until the checks are Ready, because the
// provisioned nodes do not exist when the quota is reserved.
// TODO(#19398): generalize which AdmissionChecks delay the topology assignment,
// instead of listing their controllers here, so that external AdmissionChecks
// can delay it too.
func (c *clusterQueue) flavorsWithProvReqAdmissionCheck() sets.Set[kueue.ResourceFlavorReference] {
	flvs := sets.New[kueue.ResourceFlavorReference]()
	for _, ac := range c.provisioningAdmissionChecks {
		flvs.Insert(c.AdmissionChecks[ac].UnsortedList()...)
	}
	if features.Enabled(features.CapacityBufferACC) && features.Enabled(features.TopologyAwareScheduling) {
		for _, ac := range c.capacityBufferAdmissionChecks {
			flvs.Insert(c.AdmissionChecks[ac].UnsortedList()...)
		}
	}
	return flvs
}

func (c *clusterQueue) hasMultiKueueAdmissionCheck() bool {
	return len(c.multiKueueAdmissionChecks) > 0
}
