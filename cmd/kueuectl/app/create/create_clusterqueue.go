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

package create

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/kubectl/pkg/util/templates"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/scheme"
	kueuev1beta2 "sigs.k8s.io/kueue/client-go/clientset/versioned/typed/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/clientgetter"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/completion"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/dryrun"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
)

const (
	cohort                       = "cohort"
	queuingStrategy              = "queuing-strategy"
	namespaceSelector            = "namespace-selector"
	reclaimWithinCohort          = "reclaim-within-cohort"
	preemptionWithinClusterQueue = "preemption-within-cluster-queue"
	nominalQuota                 = "nominal-quota"
	borrowingLimit               = "borrowing-limit"
	lendingLimit                 = "lending-limit"
)

var (
	cqLong    = templates.LongDesc(`Creates a ClusterQueue with the given name.`)
	cqExample = templates.Examples(`
		# Create a ClusterQueue
  		kueuectl create clusterqueue my-cluster-queue
  
  		# Create a ClusterQueue with cohort, namespace selector and other details
		kueuectl create clusterqueue my-cluster-queue \
		--cohort cohortname \
		--queuing-strategy StrictFIFO \
		--namespace-selector fooX=barX,fooY=barY \
		--reclaim-within-cohort Any \
		--preemption-within-cluster-queue LowerPriority
  
  		# Create a ClusterQueue with nominal quota and one resource flavor named alpha
  		kueuectl create clusterqueue my-cluster-queue --nominal-quota "alpha:cpu=9;memory=36Gi"
  
		# Create a ClusterQueue with multiple resource flavors named alpha and beta
		kueuectl create clusterqueue my-cluster-queue \
		--cohort cohortname \
		--nominal-quota "alpha:cpu=9;memory=36Gi;nvidia.com/gpu=10,beta:cpu=18;memory=72Gi;nvidia.com/gpu=20" \
		--borrowing-limit "alpha:cpu=1;memory=1Gi;nvidia.com/gpu=1,beta:cpu=2;memory=2Gi;nvidia.com/gpu=2" \
		--lending-limit "alpha:cpu=1;memory=1Gi;nvidia.com/gpu=1,beta:cpu=2;memory=2Gi;nvidia.com/gpu=2"
	`)
)

var (
	errMisconfiguredFlavor = errors.New("misconfigured flavor")

	// Checks only the structure; names and quantities are validated later.
	flavorQuotaSpecRegexp = regexp.MustCompile(`^[^\s:;=]+:([^\s:;=]+=[^\s:;=]+;)*[^\s:;=]+=[^\s:;=]+;?$`)

	validQueueingStrategies = []kueue.QueueingStrategy{
		kueue.BestEffortFIFO,
		kueue.StrictFIFO,
	}
	validReclaimWithinCohortPolicies = []kueue.PreemptionPolicy{
		kueue.PreemptionPolicyNever,
		kueue.PreemptionPolicyLowerPriority,
		kueue.PreemptionPolicyAny,
	}
	validPreemptionWithinClusterQueuePolicies = []kueue.PreemptionPolicy{
		kueue.PreemptionPolicyNever,
		kueue.PreemptionPolicyLowerPriority,
		kueue.PreemptionPolicyLowerOrNewerEqualPriority,
	}
)

type ClusterQueueOptions struct {
	PrintFlags *genericclioptions.PrintFlags

	DryRunStrategy               dryrun.Strategy
	Name                         string
	Cohort                       string
	QueueingStrategy             kueue.QueueingStrategy
	NamespaceSelector            metav1.LabelSelector
	ReclaimWithinCohort          kueue.PreemptionPolicy
	PreemptionWithinClusterQueue kueue.PreemptionPolicy
	ResourceGroups               []kueue.ResourceGroup

	UserSpecifiedQueueingStrategy             string
	UserSpecifiedNamespaceSelector            map[string]string
	UserSpecifiedReclaimWithinCohort          string
	UserSpecifiedPreemptionWithinClusterQueue string
	UserSpecifiedNominalQuota                 []string
	UserSpecifiedBorrowingLimit               []string
	UserSpecifiedLendingLimit                 []string

	Client kueuev1beta2.KueueV1beta2Interface

	PrintObj printers.ResourcePrinterFunc

	genericiooptions.IOStreams
}

func NewClusterQueueOptions(streams genericiooptions.IOStreams) *ClusterQueueOptions {
	return &ClusterQueueOptions{
		PrintFlags:                   genericclioptions.NewPrintFlags("created").WithTypeSetter(scheme.Scheme),
		IOStreams:                    streams,
		QueueingStrategy:             kueue.BestEffortFIFO,
		ReclaimWithinCohort:          kueue.PreemptionPolicyNever,
		PreemptionWithinClusterQueue: kueue.PreemptionPolicyNever,
	}
}

func NewClusterQueueCmd(clientGetter clientgetter.ClientGetter, streams genericiooptions.IOStreams) *cobra.Command {
	o := NewClusterQueueOptions(streams)

	cmd := &cobra.Command{
		Use: "clusterqueue NAME " +
			"[--cohort COHORT_NAME] " +
			"[--queuing-strategy QUEUEING_STRATEGY] " +
			"[--namespace-selector KEY=VALUE] " +
			"[--reclaim-within-cohort PREEMPTION_POLICY] " +
			"[--preemption-within-cluster-queue PREEMPTION_POLICY] " +
			"[--nominal-quota RESOURCE_FLAVOR:RESOURCE=VALUE] " +
			"[--borrowing-limit RESOURCE_FLAVOR:RESOURCE=VALUE] " +
			"[--lending-limit RESOURCE_FLAVOR:RESOURCE=VALUE] " +
			"[--dry-run STRATEGY]",
		// To do not add "[flags]" suffix on the end of usage line
		DisableFlagsInUseLine: true,
		Aliases:               []string{"cq"},
		Short:                 "Creates a clusterqueue",
		Long:                  cqLong,
		Example:               cqExample,
		Args:                  cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			err := o.Complete(clientGetter, cmd, args)
			if err != nil {
				return err
			}
			err = o.validate()
			if err != nil {
				return err
			}
			return o.Run(cmd.Context())
		},
	}

	flags.AddPrintFlags(cmd, o.PrintFlags)

	cmd.Flags().StringVar(&o.Cohort, cohort, o.Cohort,
		"The cohort that this ClusterQueue belongs to.")
	cmd.Flags().StringVar(&o.UserSpecifiedQueueingStrategy, queuingStrategy, "",
		"The queueing strategy of the workloads across the queues in this ClusterQueue.")
	cmd.Flags().StringToStringVar(&o.UserSpecifiedNamespaceSelector, namespaceSelector, map[string]string{},
		"Defines which namespaces are allowed to submit workloads to this clusterQueue.")
	cmd.Flags().StringVar(&o.UserSpecifiedReclaimWithinCohort, reclaimWithinCohort, "",
		"Determines whether a pending Workload can preempt Workloads from other ClusterQueues in the cohort that are using more than their nominal quota.")
	cmd.Flags().StringVar(&o.UserSpecifiedPreemptionWithinClusterQueue, preemptionWithinClusterQueue, "",
		"Determines whether a pending Workload that doesn't fit within the nominal quota for its ClusterQueue, can preempt active Workloads in the ClusterQueue.")
	cmd.Flags().StringSliceVar(&o.UserSpecifiedNominalQuota, nominalQuota, []string{},
		"The quantity of this resource that is available for Workloads admitted by this ClusterQueue at a point in time.")
	cmd.Flags().StringSliceVar(&o.UserSpecifiedBorrowingLimit, borrowingLimit, []string{},
		"The maximum amount of quota for the [flavor, resource] combination that this ClusterQueue is allowed to borrow from the unused quota of other ClusterQueues in the same cohort.")
	cmd.Flags().StringSliceVar(&o.UserSpecifiedLendingLimit, lendingLimit, []string{},
		"The maximum amount of unused quota for the [flavor, resource] combination that this ClusterQueue can lend to other ClusterQueues in the same cohort.")

	cobra.CheckErr(cmd.RegisterFlagCompletionFunc(cohort, completion.CohortNameFunc(clientGetter)))
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc(queuingStrategy, cobra.FixedCompletions([]string{string(kueue.BestEffortFIFO), string(kueue.StrictFIFO)}, cobra.ShellCompDirectiveNoFileComp)))
	cobra.CheckErr(
		cmd.RegisterFlagCompletionFunc(
			reclaimWithinCohort,
			cobra.FixedCompletions([]string{string(kueue.PreemptionPolicyNever), string(kueue.PreemptionPolicyLowerPriority), string(kueue.PreemptionPolicyAny)}, cobra.ShellCompDirectiveNoFileComp),
		),
	)
	cobra.CheckErr(
		cmd.RegisterFlagCompletionFunc(
			preemptionWithinClusterQueue,
			cobra.FixedCompletions(
				[]string{
					string(kueue.PreemptionPolicyNever),
					string(kueue.PreemptionPolicyLowerPriority),
					string(kueue.PreemptionPolicyLowerOrNewerEqualPriority),
				},
				cobra.ShellCompDirectiveNoFileComp,
			),
		),
	)

	return cmd
}

// Complete completes all the required options
func (o *ClusterQueueOptions) Complete(clientGetter clientgetter.ClientGetter, cmd *cobra.Command, args []string) error {
	o.Name = args[0]

	if cmd.Flags().Changed(queuingStrategy) {
		o.QueueingStrategy = kueue.QueueingStrategy(o.UserSpecifiedQueueingStrategy)
	}

	if cmd.Flags().Changed(namespaceSelector) {
		o.NamespaceSelector = metav1.LabelSelector{
			MatchLabels: o.UserSpecifiedNamespaceSelector,
		}
	}

	if cmd.Flags().Changed(reclaimWithinCohort) {
		o.ReclaimWithinCohort = kueue.PreemptionPolicy(o.UserSpecifiedReclaimWithinCohort)
	}

	if cmd.Flags().Changed(preemptionWithinClusterQueue) {
		o.PreemptionWithinClusterQueue = kueue.PreemptionPolicy(o.UserSpecifiedPreemptionWithinClusterQueue)
	}

	var err error
	if cmd.Flags().Changed(nominalQuota) || cmd.Flags().Changed(borrowingLimit) || cmd.Flags().Changed(lendingLimit) {
		err = o.parseResourceGroups()
	}
	if err != nil {
		return err
	}

	clientset, err := clientGetter.KueueClientSet()
	if err != nil {
		return err
	}

	o.Client = clientset.KueueV1beta2()

	o.DryRunStrategy, err = dryrun.GetStrategy(cmd)
	if err != nil {
		return err
	}

	err = dryrun.PrintFlagsWithStrategy(o.PrintFlags, o.DryRunStrategy)
	if err != nil {
		return err
	}

	printer, err := o.PrintFlags.ToPrinter()
	if err != nil {
		return err
	}

	o.PrintObj = printer.PrintObj

	return nil
}

// validate checks that the name is set and that the enum flags have allowed values.
func (o *ClusterQueueOptions) validate() error {
	if len(o.Name) == 0 {
		return errors.New("name must be specified")
	}

	if err := validateEnumFlag(queuingStrategy, o.QueueingStrategy, validQueueingStrategies); err != nil {
		return err
	}

	if err := validateEnumFlag(reclaimWithinCohort, o.ReclaimWithinCohort, validReclaimWithinCohortPolicies); err != nil {
		return err
	}

	if err := validateEnumFlag(preemptionWithinClusterQueue, o.PreemptionWithinClusterQueue, validPreemptionWithinClusterQueuePolicies); err != nil {
		return err
	}

	return nil
}

func validateEnumFlag[T ~string](flagName string, value T, allowed []T) error {
	if value == "" || slices.Contains(allowed, value) {
		return nil
	}

	quoted := make([]string, len(allowed))
	for i, v := range allowed {
		quoted[i] = fmt.Sprintf("%q", v)
	}

	var allowedList string
	switch len(quoted) {
	case 0:
		allowedList = ""
	case 1:
		allowedList = quoted[0]
	case 2:
		allowedList = quoted[0] + " or " + quoted[1]
	default:
		allowedList = strings.Join(quoted[:len(quoted)-1], ", ") + ", or " + quoted[len(quoted)-1]
	}

	return fmt.Errorf("invalid %s value (%s). Must be %s", flagName, value, allowedList)
}

// Run create clusterqueue
func (o *ClusterQueueOptions) Run(ctx context.Context) error {
	cq := o.createClusterQueue()
	if o.DryRunStrategy != dryrun.Client {
		var (
			createOptions metav1.CreateOptions
			err           error
		)
		if o.DryRunStrategy == dryrun.Server {
			createOptions.DryRun = []string{metav1.DryRunAll}
		}
		cq, err = o.Client.ClusterQueues().Create(ctx, cq, createOptions)
		if err != nil {
			return err
		}
	}
	return o.PrintObj(cq, o.Out)
}

func (o *ClusterQueueOptions) createClusterQueue() *kueue.ClusterQueue {
	return &kueue.ClusterQueue{
		APIVersion: kueue.SchemeGroupVersion.String(), Kind: "ClusterQueue",
		Name: o.Name,
		Spec: kueue.ClusterQueueSpec{
			CohortName:        kueue.CohortReference(o.Cohort),
			QueueingStrategy:  o.QueueingStrategy,
			NamespaceSelector: &o.NamespaceSelector,
			Preemption: &kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: o.ReclaimWithinCohort,
				WithinClusterQueue:  o.PreemptionWithinClusterQueue,
			},
			ResourceGroups: o.ResourceGroups,
		},
	}
}

func (o *ClusterQueueOptions) parseResourceGroups() error {
	nominalQuotas, err := parseUserSpecifiedResourceQuotas(o.UserSpecifiedNominalQuota, nominalQuota)
	if err != nil {
		return err
	}

	borrowingLimits, err := parseUserSpecifiedResourceQuotas(o.UserSpecifiedBorrowingLimit, borrowingLimit)
	if err != nil {
		return err
	}

	lendingLimits, err := parseUserSpecifiedResourceQuotas(o.UserSpecifiedLendingLimit, lendingLimit)
	if err != nil {
		return err
	}

	resourceGroups, err := mergeResourcesByFlavor(slices.Concat(nominalQuotas, borrowingLimits, lendingLimits))
	if err != nil {
		return err
	}

	resourceGroups, err = mergeFlavorsByCoveredResources(resourceGroups)
	if err != nil {
		return err
	}

	o.ResourceGroups = resourceGroups

	return nil
}

func parseUserSpecifiedResourceQuotas(resources []string, quotaType string) ([]kueue.ResourceGroup, error) {
	var resourceGroups []kueue.ResourceGroup

	for _, r := range resources {
		if !flavorQuotaSpecRegexp.MatchString(r) {
			return resourceGroups, fmt.Errorf("invalid resources specification %q in --%s, expected FLAVOR:RESOURCE=QUANTITY[;RESOURCE=QUANTITY...]", r, quotaType)
		}

		rg, err := toResourceGroup(r, quotaType)
		if err != nil {
			return resourceGroups, err
		}

		resourceGroups = append(resourceGroups, rg)
	}

	return resourceGroups, nil
}

func toResourceGroup(spec, quotaType string) (kueue.ResourceGroup, error) {
	flavorName, userSpecifiedResources := parseKeyValue(spec, ":")
	// The spec regex allows a single trailing ";", which would otherwise
	// produce an empty resource spec after splitting.
	resourceSpecs := strings.Split(strings.TrimSuffix(userSpecifiedResources, ";"), ";")
	flavorQuotas, err := toFlavorQuotas(flavorName, resourceSpecs, quotaType)
	if err != nil {
		return kueue.ResourceGroup{}, err
	}

	return kueue.ResourceGroup{
		CoveredResources: getCoveredResources(resourceSpecs),
		Flavors: []kueue.FlavorQuotas{
			flavorQuotas,
		},
	}, nil
}

func getCoveredResources(resourceSpecs []string) []corev1.ResourceName {
	coveredResources := make([]corev1.ResourceName, 0, len(resourceSpecs))
	for _, spec := range resourceSpecs {
		resourceName, _ := parseKeyValue(spec, "=")
		coveredResources = append(coveredResources, corev1.ResourceName(resourceName))
	}

	return coveredResources
}

func toFlavorQuotas(name string, resourceSpecs []string, quotaType string) (kueue.FlavorQuotas, error) {
	// Same rules as the ResourceFlavorReference CRD.
	if errs := content.IsDNS1123Subdomain(name); len(errs) > 0 {
		return kueue.FlavorQuotas{}, fmt.Errorf("invalid flavor name %q in --%s: %s", name, quotaType, strings.Join(errs, "; "))
	}
	resourceQuotas := make([]kueue.ResourceQuota, 0, len(resourceSpecs))
	seen := sets.New[corev1.ResourceName]()
	for _, spec := range resourceSpecs {
		rq, err := toResourceQuota(spec, quotaType)
		if err != nil {
			return kueue.FlavorQuotas{}, fmt.Errorf("%w %q: %w", errMisconfiguredFlavor, name, err)
		}
		if seen.Has(rq.Name) {
			return kueue.FlavorQuotas{}, fmt.Errorf("%w %q: resource %q is specified more than once in --%s", errMisconfiguredFlavor, name, rq.Name, quotaType)
		}
		seen.Insert(rq.Name)

		resourceQuotas = append(resourceQuotas, rq)
	}

	return kueue.FlavorQuotas{
		Name:      kueue.ResourceFlavorReference(name),
		Resources: resourceQuotas,
	}, nil
}

func toResourceQuota(spec, quotaType string) (kueue.ResourceQuota, error) {
	name, quota := parseKeyValue(spec, "=")
	// Same check as the ClusterQueue webhook.
	if errs := content.IsLabelKey(name); len(errs) > 0 {
		return kueue.ResourceQuota{}, fmt.Errorf("invalid resource name %q in --%s: %s", name, quotaType, strings.Join(errs, "; "))
	}
	rq := kueue.ResourceQuota{
		Name: corev1.ResourceName(name),
	}

	quantity, err := resource.ParseQuantity(quota)
	if err != nil {
		return kueue.ResourceQuota{}, fmt.Errorf("invalid resource quota %q for resource %q in --%s: %w", quota, name, quotaType, err)
	}
	if quantity.Sign() < 0 {
		return kueue.ResourceQuota{}, fmt.Errorf("invalid resource quota %q for resource %q in --%s: %s", quota, name, quotaType, apimachineryvalidation.IsNegativeErrorMsg)
	}

	switch quotaType {
	case nominalQuota:
		rq.NominalQuota = quantity
	case borrowingLimit:
		rq.BorrowingLimit = new(quantity)
	case lendingLimit:
		rq.LendingLimit = new(quantity)
	}

	return rq, nil
}

func parseKeyValue(str, sep string) (string, string) {
	pair := strings.SplitN(str, sep, 2)
	if len(pair) == 1 {
		return pair[0], ""
	}
	return pair[0], pair[1]
}

func mergeResourcesByFlavor(resourceGroups []kueue.ResourceGroup) ([]kueue.ResourceGroup, error) {
	var mergedResources []kueue.ResourceGroup

	indexByFlavor := make(map[kueue.ResourceFlavorReference]int)
	var index int
	for _, rg := range resourceGroups {
		flavorName := rg.Flavors[0].Name
		idx, found := indexByFlavor[flavorName]
		if !found {
			// --nominal-quota entries come first, so a limit entry here has no nominal quota.
			if quotaType := quotaTypeOf(rg.Flavors[0].Resources[0]); quotaType != nominalQuota {
				return mergedResources, fmt.Errorf("%w %q: flavor is set in --%s but has no matching --%s", errMisconfiguredFlavor, flavorName, quotaType, nominalQuota)
			}
			mergedResources = append(mergedResources, rg)
			indexByFlavor[flavorName] = index
			index++
			continue
		}

		var err error
		mergedResources[idx].Flavors[0].Resources, err = mergeResourceQuotas(mergedResources[idx].Flavors[0].Resources, rg.Flavors[0].Resources)
		if err != nil {
			return mergedResources, fmt.Errorf("%w %q: %w", errMisconfiguredFlavor, flavorName, err)
		}
	}

	return mergedResources, nil
}

// mergeResourceQuotas merges rQuotas2, the ResourceQuotas freshly parsed from
// one flag for a flavor, into rQuotas1, the quotas already accumulated for that
// flavor. Flags are concatenated in nominal, borrowing, lending order, so when
// --nominal-quota names the flavor it is always the first list seen.
//
// Every resource in rQuotas1 is kept, whether or not rQuotas2 mentions it,
// because borrowingLimit and lendingLimit are optional per resource. A resource
// that appears only in rQuotas2 is rejected rather than silently dropped, as is
// a resource whose value is given twice by the same flag.
func mergeResourceQuotas(rQuotas1, rQuotas2 []kueue.ResourceQuota) ([]kueue.ResourceQuota, error) {
	mergedResourceQuotas := make([]kueue.ResourceQuota, 0, len(rQuotas1))
	matched := make([]bool, len(rQuotas2))

	for _, rq1 := range rQuotas1 {
		idx := slices.IndexFunc(rQuotas2, func(rq kueue.ResourceQuota) bool { return rq.Name == rq1.Name })
		if idx != -1 {
			matched[idx] = true
			rq2 := rQuotas2[idx]
			// --nominal-quota is always the first list for a flavor, so a matched
			// nominal entry in rQuotas2 is a repeat regardless of its value.
			quotaType := quotaTypeOf(rq2)
			if quotaType == nominalQuota ||
				(quotaType == borrowingLimit && rq1.BorrowingLimit != nil) ||
				(quotaType == lendingLimit && rq1.LendingLimit != nil) {
				return nil, fmt.Errorf("resource %q is specified more than once in --%s", rq1.Name, quotaType)
			}
			if rq1.BorrowingLimit == nil {
				rq1.BorrowingLimit = rq2.BorrowingLimit
			}
			if rq1.LendingLimit == nil {
				rq1.LendingLimit = rq2.LendingLimit
			}
		}
		mergedResourceQuotas = append(mergedResourceQuotas, rq1)
	}

	for idx, rq2 := range rQuotas2 {
		if matched[idx] {
			continue
		}
		quotaType := quotaTypeOf(rq2)
		if quotaType == nominalQuota {
			return nil, fmt.Errorf("flavor is specified more than once in --%s", nominalQuota)
		}
		return nil, fmt.Errorf("resource %q is set in --%s but has no matching --%s", rq2.Name, quotaType, nominalQuota)
	}

	return mergedResourceQuotas, nil
}

// quotaTypeOf returns the flag a freshly parsed ResourceQuota came from.
// toResourceQuota sets exactly one of the three fields, so the set field
// identifies the flag. Only call it on an unmerged ResourceQuota.
func quotaTypeOf(rq kueue.ResourceQuota) string {
	switch {
	case rq.BorrowingLimit != nil:
		return borrowingLimit
	case rq.LendingLimit != nil:
		return lendingLimit
	default:
		return nominalQuota
	}
}

func mergeFlavorsByCoveredResources(resourceGroups []kueue.ResourceGroup) ([]kueue.ResourceGroup, error) {
	var mergedResources []kueue.ResourceGroup

	for _, rg := range resourceGroups {
		resourceGroupResources := sets.New(rg.CoveredResources...)
		// Merged groups are disjoint, so a group equal to rg is the only one sharing resources with it.
		idx := slices.IndexFunc(mergedResources, func(existing kueue.ResourceGroup) bool {
			return resourceGroupResources.HasAny(existing.CoveredResources...)
		})
		if idx == -1 {
			mergedResources = append(mergedResources, rg)
			continue
		}

		existing := mergedResources[idx]
		if !resourceGroupResources.Equal(sets.New(existing.CoveredResources...)) {
			return mergedResources, fmt.Errorf("invalid resource group: flavor %q covers %v but flavor %q covers %v; flavors that share a resource must cover the same resources",
				rg.Flavors[0].Name, rg.CoveredResources, existing.Flavors[0].Name, existing.CoveredResources)
		}

		// The webhook requires resources in coveredResources order.
		for i := range rg.Flavors {
			slices.SortFunc(rg.Flavors[i].Resources, func(a, b kueue.ResourceQuota) int {
				return cmp.Compare(slices.Index(existing.CoveredResources, a.Name), slices.Index(existing.CoveredResources, b.Name))
			})
		}
		mergedResources[idx].Flavors = append(mergedResources[idx].Flavors, rg.Flavors...)
	}

	return mergedResources, nil
}
