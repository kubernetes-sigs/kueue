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

package generator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/performance/framework/controllers"
)

const (
	defaultResourceFlavorName = "rf"
	RunningTimeLabel          = "kueue.x-k8s.io/performance-scheduler-running-ms"
	ClassLabel                = "kueue.x-k8s.io/performance-scheduler-class"
	CleanupLabel              = "kueue.x-k8s.io/performance-scheduler-cleanup"
)

type PartialPreemption struct {
	MinRetainedCount int32 `json:"minRetainedCount"`
}

type WorkloadTemplate struct {
	ClassName     string `json:"className"`
	RuntimeMs     uint   `json:"runtimeMs"`
	Priority      int32  `json:"priority"`
	Request       string `json:"request"`
	PodCount      int    `json:"podCount"`      // for TAS or partial preemption: number of pods in workload (default 1)
	TASConstraint string `json:"tasConstraint"` // for TAS: "required", "preferred", "balanced"
	TASLevel      string `json:"tasLevel"`      // for TAS: topology level
	SliceSize     int32  `json:"sliceSize"`     // for TAS: pods per slice in balanced placement
	Devices       int64  `json:"devices"`       // for TAS with DRA: devices each pod claims

	PartialPreemption *PartialPreemption `json:"partialPreemption,omitempty"`
}

// effectivePodCount returns the number of Pods the template generates, which is
// one when podCount is not set. Validation and generation must agree on this,
// otherwise a template that omits podCount is rejected for a count it never has.
func (wlt WorkloadTemplate) effectivePodCount() int {
	if wlt.PodCount == 0 {
		return 1
	}
	return wlt.PodCount
}

type WorkloadsSet struct {
	Count              int                `json:"count"`
	InitialDelayMs     uint               `json:"initialDelayMs"`
	CreationIntervalMs uint               `json:"creationIntervalMs"`
	Workloads          []WorkloadTemplate `json:"workloads"`
}

type QueuesSet struct {
	ClassName            string                    `json:"className"`
	Count                int                       `json:"count"`
	NominalQuota         string                    `json:"nominalQuota"`
	BorrowingLimit       string                    `json:"borrowingLimit"`
	LendingLimit         string                    `json:"lendingLimit"`
	ReclaimWithinCohort  kueue.PreemptionPolicy    `json:"reclaimWithinCohort"`
	BorrowWithinCohort   *kueue.BorrowWithinCohort `json:"borrowWithinCohort"`
	WithinClusterQueue   kueue.PreemptionPolicy    `json:"withinClusterQueue"`
	DeviceNominalQuota   string                    `json:"deviceNominalQuota"`   // for DRA: quota of the generated devices
	DeviceBorrowingLimit string                    `json:"deviceBorrowingLimit"` // for DRA
	LocalQueuesCount     int                       `json:"localQueuesCount"`     // LocalQueues per ClusterQueue, default 1; workloads are spread round-robin
	AdmissionMode        kueue.AdmissionMode       `json:"admissionMode"`        // e.g. UsageBasedAdmissionFairSharing
	WorkloadsSets        []WorkloadsSet            `json:"workloadsSets"`
}

type CohortSet struct {
	ClassName  string      `json:"className"`
	Count      int         `json:"count"`
	QueuesSets []QueuesSet `json:"queuesSets"`
	Children   []CohortSet `json:"children"`
}

// Config represents the full generator configuration with optional TAS features
type Config struct {
	Topology       *TopologyConfig       `json:"topology,omitempty"`
	DRA            *DRAConfig            `json:"dra,omitempty"`
	ResourceFlavor *ResourceFlavorConfig `json:"resourceFlavor,omitempty"`
	Cohorts        []CohortSet           `json:"cohorts,omitempty"`
}

func LoadConfig(configFile string) (*Config, error) {
	yamlFile, err := os.ReadFile(configFile)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	config := &Config{}
	if err := yaml.Unmarshal(yamlFile, config); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	if len(config.Cohorts) == 0 {
		return nil, errors.New("config must contain at least one cohort")
	}

	if err := validateDevices(config); err != nil {
		return nil, err
	}

	// Set default resource flavor if not provided (for scheduler configs without TAS)
	if config.ResourceFlavor == nil {
		config.ResourceFlavor = &ResourceFlavorConfig{
			Name: defaultResourceFlavorName,
		}
	}

	return config, nil
}

func validateDevices(config *Config) error {
	if config.DRA != nil && config.DRA.DevicesPerNode <= 0 {
		return errors.New("dra.devicesPerNode must be positive")
	}
	for _, cohort := range config.Cohorts {
		if err := validateCohortSet(cohort, config.DRA); err != nil {
			return err
		}
	}
	return nil
}

func validateCohortSet(cSet CohortSet, dra *DRAConfig) error {
	for _, qSet := range cSet.QueuesSets {
		if qSet.LocalQueuesCount < 0 {
			return fmt.Errorf("queue class %q: localQueuesCount must not be negative", qSet.ClassName)
		}
		// Reject unknown modes here: Generate creates objects concurrently and would leave some behind.
		switch qSet.AdmissionMode {
		case "", kueue.UsageBasedAdmissionFairSharing, kueue.NoAdmissionFairSharing:
		default:
			return fmt.Errorf("queue class %q: unknown admissionMode %q", qSet.ClassName, qSet.AdmissionMode)
		}
		if err := validateQueueSetDevices(qSet, dra); err != nil {
			return err
		}
		if err := validatePartialPreemption(qSet); err != nil {
			return err
		}
	}
	for _, child := range cSet.Children {
		if err := validateCohortSet(child, dra); err != nil {
			return err
		}
	}
	return nil
}

func validateQueueSetDevices(qSet QueuesSet, dra *DRAConfig) error {
	for _, wlSet := range qSet.WorkloadsSets {
		for _, wlt := range wlSet.Workloads {
			if wlt.Devices == 0 {
				continue
			}
			if wlt.Devices < 0 {
				return fmt.Errorf("workload class %q: devices must not be negative", wlt.ClassName)
			}
			if wlt.TASLevel == "" {
				return fmt.Errorf("workload class %q: devices require tasLevel, since only TAS runs the device check", wlt.ClassName)
			}
			if dra == nil {
				return fmt.Errorf("workload class %q requests devices but the config has no dra section", wlt.ClassName)
			}
			if qSet.DeviceNominalQuota == "" {
				return fmt.Errorf("queue class %q runs workloads that request devices but has no deviceNominalQuota", qSet.ClassName)
			}
		}
	}
	return nil
}

// validatePartialPreemption rejects partial preemption templates the runner
// cannot simulate.
func validatePartialPreemption(qSet QueuesSet) error {
	for _, wlSet := range qSet.WorkloadsSets {
		for _, wlt := range wlSet.Workloads {
			pp := wlt.PartialPreemption
			if pp == nil {
				continue
			}
			if wlt.TASLevel != "" || wlt.TASConstraint != "" || wlt.Devices != 0 {
				return fmt.Errorf("workload class %q: partialPreemption does not support TAS or DRA", wlt.ClassName)
			}
			if pp.MinRetainedCount <= 0 || int(pp.MinRetainedCount) >= wlt.effectivePodCount() {
				return fmt.Errorf("workload class %q: minRetainedCount must be positive and less than podCount (%d)", wlt.ClassName, wlt.effectivePodCount())
			}
		}
	}
	return nil
}

func concurrent[T any](set T, count func(T) int, call func(int) error) error {
	wg := sync.WaitGroup{}
	errCh := make(chan error)
	var errs []error
	done := make(chan struct{})
	go func() {
		for err := range errCh {
			errs = append(errs, err)
		}
		close(done)
	}()
	total := count(set)
	for i := range total {
		wg.Go(func() {
			err := call(i)
			if err != nil {
				errCh <- err
			}
		})
	}
	wg.Wait()
	close(errCh)
	<-done
	return errors.Join(errs...)
}

func waitOrCancel(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func generateWlSet(ctx context.Context, c client.Client, wlSet WorkloadsSet, namespace string, localQueues []kueue.LocalQueueName, wlSetIdx int) error {
	if err := waitOrCancel(ctx, time.Duration(wlSet.InitialDelayMs)*time.Millisecond); err != nil {
		return err
	}
	delay := time.Duration(wlSet.CreationIntervalMs) * time.Millisecond
	log := ctrl.LoggerFrom(ctx).WithName("generate workload group").WithValues("namespace", namespace, "localQueues", len(localQueues), "delay", delay)
	log.Info("Start generation")
	defer log.Info("End generation")

	for si := range wlSet.Count {
		for i, wlt := range wlSet.Workloads {
			if err := waitOrCancel(ctx, delay); err != nil {
				return err
			}

			wlName := fmt.Sprintf("%s-%d-%d-%d", wlt.ClassName, wlSetIdx, si, i)

			podCount := wlt.effectivePodCount()

			// Build workload with optional TAS features
			wlBuilder := utiltestingapi.MakeWorkload(wlName, namespace).
				// Round-robin across LocalQueues; the set index staggers sets so they don't all start on the first one.
				Queue(localQueues[(wlSetIdx+si*len(wlSet.Workloads)+i)%len(localQueues)]).
				Label(RunningTimeLabel, fmt.Sprintf("%d", wlt.RuntimeMs)).
				Label(ClassLabel, wlt.ClassName).
				Priority(wlt.Priority)

			// If TAS topology is requested, build PodSet with topology
			if wlt.TASLevel != "" {
				podSetBuilder := utiltestingapi.MakePodSet("main", podCount).
					Request(corev1.ResourceCPU, wlt.Request)

				// Add topology request based on constraint type
				switch wlt.TASConstraint {
				case "required":
					podSetBuilder = podSetBuilder.RequiredTopologyRequest(wlt.TASLevel)
				case "preferred":
					podSetBuilder = podSetBuilder.PreferredTopologyRequest(wlt.TASLevel)
				case "balanced":
					podSetBuilder = podSetBuilder.SliceRequiredTopologyRequest(wlt.TASLevel)
					if wlt.SliceSize > 0 {
						podSetBuilder = podSetBuilder.SliceSizeTopologyRequest(wlt.SliceSize)
					}
				}
				if wlt.Devices > 0 {
					podSetBuilder = podSetBuilder.ResourceClaimTemplate("gpu", resourceClaimTemplateName(wlt.Devices))
				}

				wlBuilder = wlBuilder.PodSets(*podSetBuilder.Obj())
			} else if pp := wlt.PartialPreemption; pp != nil {
				podSetBuilder := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, podCount).
					Request(corev1.ResourceCPU, wlt.Request).
					PartialPreemptionMinRetainedCount(pp.MinRetainedCount)
				wlBuilder = wlBuilder.PodSets(*podSetBuilder.Obj()).
					Annotation(constants.PartialPreemptionAnnotation, "true")
			} else {
				// Standard mode: simple request without PodSet
				wlBuilder = wlBuilder.Request(corev1.ResourceCPU, wlt.Request)
			}

			wl := wlBuilder.Obj()
			err := c.Create(ctx, wl)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func generateQueue(ctx context.Context, c client.Client, qSet QueuesSet, cohortName kueue.CohortReference, flavorName string, queueSetIdx int, queueIndex int) error {
	log := ctrl.LoggerFrom(ctx).WithName("generate queue").WithValues("idx", queueIndex, "prefix", qSet.ClassName)
	log.Info("Start generation")
	defer log.Info("End generation")
	flavorQuotas := utiltestingapi.MakeFlavorQuotas(flavorName).
		Resource(corev1.ResourceCPU, qSet.NominalQuota, qSet.BorrowingLimit, qSet.LendingLimit)
	if qSet.DeviceNominalQuota != "" {
		flavorQuotas = flavorQuotas.Resource(controllers.DRAResourceName, qSet.DeviceNominalQuota, qSet.DeviceBorrowingLimit)
	}
	cqBuilder := utiltestingapi.MakeClusterQueue(fmt.Sprintf("%s-%d-%d-%s", qSet.ClassName, queueSetIdx, queueIndex, cohortName)).
		Cohort(cohortName).
		ResourceGroup(*flavorQuotas.Obj()).
		Preemption(kueue.ClusterQueuePreemption{
			ReclaimWithinCohort: qSet.ReclaimWithinCohort,
			BorrowWithinCohort:  qSet.BorrowWithinCohort,
			WithinClusterQueue:  qSet.WithinClusterQueue,
		}).
		Label(ClassLabel, qSet.ClassName).
		Label(CleanupLabel, "true")
	if qSet.AdmissionMode != "" {
		cqBuilder = cqBuilder.AdmissionMode(qSet.AdmissionMode)
	}
	cq := cqBuilder.Obj()
	err := c.Create(ctx, cq)
	if err != nil {
		return err
	}

	ns := &corev1.Namespace{}
	ns.Name = cq.Name
	ns.Labels = map[string]string{CleanupLabel: "true"}
	err = c.Create(ctx, ns)
	if err != nil {
		return err
	}

	// A single LocalQueue keeps the ClusterQueue's name so existing configs generate the same objects.
	lqNames := []kueue.LocalQueueName{kueue.LocalQueueName(cq.Name)}
	if qSet.LocalQueuesCount > 1 {
		lqNames = make([]kueue.LocalQueueName, qSet.LocalQueuesCount)
		for i := range lqNames {
			lqNames[i] = kueue.LocalQueueName(fmt.Sprintf("%s-%d", cq.Name, i))
		}
	}
	for _, lqName := range lqNames {
		lq := utiltestingapi.MakeLocalQueue(string(lqName), ns.Name).ClusterQueue(cq.Name).Obj()
		if err := c.Create(ctx, lq); err != nil {
			return err
		}
	}

	devices := sets.New[int64]()
	for _, wlSet := range qSet.WorkloadsSets {
		for _, wlt := range wlSet.Workloads {
			if wlt.Devices > 0 {
				devices.Insert(wlt.Devices)
			}
		}
	}
	for _, count := range sets.List(devices) {
		rct := utiltesting.MakeResourceClaimTemplate(resourceClaimTemplateName(count), ns.Name).
			DeviceRequest("gpu", controllers.DRADeviceClassName, count).
			Obj()
		if err := c.Create(ctx, rct); err != nil {
			return err
		}
	}

	return concurrent(qSet.WorkloadsSets, func(wlSets []WorkloadsSet) int { return len(wlSets) }, func(wlSetIdx int) error {
		return generateWlSet(ctx, c, qSet.WorkloadsSets[wlSetIdx], ns.Name, lqNames, wlSetIdx)
	})
}

func generateQueueSet(ctx context.Context, c client.Client, qSet QueuesSet, cohortName kueue.CohortReference, flavorName string, queueSetIdx int) error {
	log := ctrl.LoggerFrom(ctx).WithName("generate queue set").WithValues("count", qSet.Count, "prefix", qSet.ClassName)
	log.Info("Start generation")
	defer log.Info("End generation")
	return concurrent(qSet, func(qs QueuesSet) int { return qs.Count }, func(idx int) error {
		return generateQueue(ctx, c, qSet, cohortName, flavorName, queueSetIdx, idx)
	})
}

func makeCohortName(cSet CohortSet, cohortIdx int, parentName kueue.CohortReference) kueue.CohortReference {
	name := fmt.Sprintf("%s-%d", cSet.ClassName, cohortIdx)
	if parentName != "" {
		name = fmt.Sprintf("%s-%s", parentName, name)
	}
	return kueue.CohortReference(name)
}

func generateCohort(ctx context.Context, c client.Client, cSet CohortSet, flavorName string, cohortIdx int, parentName kueue.CohortReference) error {
	log := ctrl.LoggerFrom(ctx).WithName("generate cohort").WithValues("idx", cohortIdx, "prefix", cSet.ClassName)
	log.Info("Start generation")
	defer log.Info("End generation")
	cohortName := makeCohortName(cSet, cohortIdx, parentName)
	cohort := utiltestingapi.MakeCohort(cohortName).Parent(parentName).Obj()
	cohort.Labels = map[string]string{CleanupLabel: "true"}
	if err := c.Create(ctx, cohort); err != nil {
		return err
	}

	return concurrent(cSet, func(cs CohortSet) int {
		return len(cs.QueuesSets) + len(cs.Children)
	}, func(idx int) error {
		if idx < len(cSet.QueuesSets) {
			return generateQueueSet(ctx, c, cSet.QueuesSets[idx], cohortName, flavorName, idx)
		}
		childIdx := idx - len(cSet.QueuesSets)
		return generateCohortSet(ctx, c, cSet.Children[childIdx], flavorName, cohortName)
	})
}

func generateCohortSet(ctx context.Context, c client.Client, cSet CohortSet, flavorName string, parentName kueue.CohortReference) error {
	log := ctrl.LoggerFrom(ctx).WithName("generate cohort set").WithValues("count", cSet.Count, "prefix", cSet.ClassName)
	log.Info("Start generation")
	defer log.Info("End generation")
	return concurrent(cSet, func(cs CohortSet) int { return cs.Count }, func(idx int) error {
		return generateCohort(ctx, c, cSet, flavorName, idx, parentName)
	})
}

func Generate(ctx context.Context, c client.Client, config *Config) error {
	log := ctrl.LoggerFrom(ctx).WithName("generate").WithValues("numCohortSets", len(config.Cohorts))
	log.Info("Start generation")
	defer log.Info("End generation")

	if config.Topology != nil {
		// TAS mode
		log.Info("Generating TAS topology infrastructure")
		if err := generateTopologyNodes(ctx, c, *config.Topology); err != nil {
			return fmt.Errorf("generating topology nodes: %w", err)
		}

		if err := generateTopologyResource(ctx, c, *config.Topology); err != nil {
			return fmt.Errorf("generating topology resource: %w", err)
		}
	}

	if config.DRA != nil {
		log.Info("Generating DRA devices")
		if err := generateDRADevices(ctx, c, *config.DRA); err != nil {
			return fmt.Errorf("generating DRA devices: %w", err)
		}
	}

	if err := generateResourceFlavor(ctx, c, *config.ResourceFlavor); err != nil {
		return fmt.Errorf("generating resource flavor: %w", err)
	}

	return concurrent(config.Cohorts, func(cs []CohortSet) int { return len(cs) }, func(idx int) error {
		return generateCohortSet(ctx, c, config.Cohorts[idx], config.ResourceFlavor.Name, "")
	})
}

func Cleanup(ctx context.Context, c client.Client) {
	log := ctrl.LoggerFrom(ctx).WithName("cleanup")
	log.Info("Start cleanup")

	nsList := corev1.NamespaceList{}
	if err := c.List(ctx, &nsList, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Listing namespaces")
	} else {
		for _, ns := range nsList.Items {
			if err := c.Delete(ctx, &ns); err != nil {
				log.Error(err, "Deleting namespace")
			}
		}
	}

	if err := c.DeleteAllOf(ctx, &kueue.LocalQueue{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting local queues")
	}

	if err := c.DeleteAllOf(ctx, &kueue.ClusterQueue{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting cluster queues")
	}
	if err := c.DeleteAllOf(ctx, &kueue.Cohort{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting cohorts")
	}

	if err := c.DeleteAllOf(ctx, &kueue.ResourceFlavor{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting resource flavor")
	}

	// Clean up TAS resources if present
	if err := c.DeleteAllOf(ctx, &kueue.Topology{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting topology")
	}

	if err := c.DeleteAllOf(ctx, &corev1.Node{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting nodes")
	}

	if err := c.DeleteAllOf(ctx, &resourcev1.ResourceSlice{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting ResourceSlices")
	}

	if err := c.DeleteAllOf(ctx, &resourcev1.DeviceClass{}, client.HasLabels{CleanupLabel}); err != nil {
		log.Error(err, "Deleting DeviceClasses")
	}
}

func resourceClaimTemplateName(devices int64) string {
	return fmt.Sprintf("gpu-%d", devices)
}
