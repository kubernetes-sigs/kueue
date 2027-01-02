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

package list

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/kubectl/pkg/util/templates"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	clientset "sigs.k8s.io/kueue/client-go/clientset/versioned"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/scheme"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/clientgetter"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/completion"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/workload"
)

var (
	wlLong    = listLongDesc(`Lists Workloads that match the provided criteria.`)
	wlExample = templates.Examples(`
		# List Workload 
  		kueuectl list kueueworkload
	`)
)

const (
	workloadStatusAll = iota
	workloadStatusPending
	workloadStatusQuotaReserved
	workloadStatusAdmitted
	workloadStatusFinished
)

type WorkloadOptions struct {
	Clock      clock.Clock
	PrintFlags *genericclioptions.PrintFlags

	Limit              int64
	AllNamespaces      bool
	Namespace          string
	FieldSelector      string
	LabelSelector      string
	ClusterQueueFilter string
	LocalQueueFilter   string
	StatusesFilter     sets.Set[int]
	forGVK             schema.GroupVersionKind
	forName            string
	forObjects         []*unstructured.Unstructured

	UserSpecifiedForObject string

	ClientSet clientset.Interface

	genericiooptions.IOStreams
}

func NewWorkloadOptions(streams genericiooptions.IOStreams, clock clock.Clock) *WorkloadOptions {
	return &WorkloadOptions{
		PrintFlags: genericclioptions.NewPrintFlags("").WithTypeSetter(scheme.Scheme),
		IOStreams:  streams,
		Clock:      clock,
	}
}

func NewWorkloadCmd(clientGetter clientgetter.ClientGetter, streams genericiooptions.IOStreams, clock clock.Clock) *cobra.Command {
	o := NewWorkloadOptions(streams, clock)

	cmd := &cobra.Command{
		Use: "workload [--clusterqueue CLUSTER_QUEUE_NAME] [--localqueue LOCAL_QUEUE_NAME] [--status STATUS] [--selector key1=value1] [--field-selector key1=value1] [--all-namespaces] [--for TYPE[.API-GROUP]/NAME]",
		// To do not add "[flags]" suffix on the end of usage line
		DisableFlagsInUseLine: true,
		Aliases:               []string{"kwl", "kueueworkload", "kueueworkloads"},
		Short:                 "List Workload",
		Long:                  wlLong,
		Example:               wlExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			err := o.Complete(clientGetter, cmd)
			if err != nil {
				return err
			}
			if len(o.UserSpecifiedForObject) > 0 && len(o.forObjects) == 0 {
				return nil
			}
			return o.Run(cmd.Context())
		},
	}

	flags.AddPrintFlags(cmd, o.PrintFlags)

	flags.AddAllNamespacesFlagVar(cmd, &o.AllNamespaces)
	addFieldSelectorFlagVar(cmd, &o.FieldSelector)
	addLabelSelectorFlagVar(cmd, &o.LabelSelector)
	addClusterQueueFilterFlagVar(cmd, &o.ClusterQueueFilter)
	addLocalQueueFilterFlagVar(cmd, &o.LocalQueueFilter)
	addForObjectFlagVar(cmd, &o.UserSpecifiedForObject)

	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("clusterqueue", completion.ClusterQueueNameFunc(clientGetter, nil)))
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("localqueue", completion.LocalQueueNameFunc(clientGetter, nil)))

	cmd.Flags().StringArray("status", nil, `Filter workloads by status. Must be "all", "pending", "quotareserved", "admitted" or "finished"`)
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("status", cobra.FixedCompletions([]string{"all", "pending", "quotareserved", "admitted", "finished"}, cobra.ShellCompDirectiveNoFileComp)))

	return cmd
}

func getWorkloadStatuses(cmd *cobra.Command) (sets.Set[int], error) {
	statusesFlags, err := cmd.Flags().GetStringArray("status")
	if err != nil {
		return nil, err
	}

	statuses := sets.New[int]()

	for _, status := range statusesFlags {
		switch strings.ToLower(status) {
		case "all":
			statuses.Insert(workloadStatusAll)
		case "pending":
			statuses.Insert(workloadStatusPending)
		case "quotareserved":
			statuses.Insert(workloadStatusQuotaReserved)
		case "admitted":
			statuses.Insert(workloadStatusAdmitted)
		case "finished":
			statuses.Insert(workloadStatusFinished)
		default:
			return nil, fmt.Errorf(`invalid status value (%v). Must be "all", "pending", "quotareserved", "admitted" or "finished"`, status)
		}
	}

	return statuses, nil
}

// Complete completes all the required options
func (o *WorkloadOptions) Complete(clientGetter clientgetter.ClientGetter, cmd *cobra.Command) error {
	var err error

	o.Limit, err = listlimit.ListRequestLimit()
	if err != nil {
		return err
	}

	o.Namespace, _, err = clientGetter.ToRawKubeConfigLoader().Namespace()
	if err != nil {
		return err
	}

	o.StatusesFilter, err = getWorkloadStatuses(cmd)
	if err != nil {
		return err
	}

	o.ClientSet, err = clientGetter.KueueClientSet()
	if err != nil {
		return err
	}

	if o.UserSpecifiedForObject != "" {
		mapper, err := clientGetter.ToRESTMapper()
		if err != nil {
			return err
		}
		var found bool
		o.forGVK, o.forName, found, err = decodeResourceTypeName(mapper, o.UserSpecifiedForObject)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("invalid value '%s' used in --for flag; value must be in the format TYPE[.API-GROUP]/NAME", o.UserSpecifiedForObject)
		}

		r := clientGetter.NewResourceBuilder().
			Unstructured().
			NamespaceParam(o.Namespace).
			DefaultNamespace().
			AllNamespaces(o.AllNamespaces).
			FieldSelectorParam(fmt.Sprintf("metadata.name=%s", o.forName)).
			ResourceTypeOrNameArgs(true, fullyQualifiedKind(o.forGVK)).
			ContinueOnError().
			Latest().
			Flatten().
			Do()
		if err := r.Err(); err != nil {
			return err
		}
		infos, err := r.Infos()
		if err != nil {
			return err
		}

		if len(infos) == 0 {
			if !o.AllNamespaces {
				fmt.Fprintf(o.ErrOut, "No resources found in %s namespace.\n", o.Namespace)
			} else {
				fmt.Fprintln(o.ErrOut, "No resources found")
			}
			return nil
		}

		forObjects, err := unstructuredInfos(infos)
		if err != nil {
			return err
		}
		o.forObjects = forObjects
	}

	return nil
}

func (o *WorkloadOptions) ToPrinter(r *listWorkloadResources, headers bool) (printers.ResourcePrinterFunc, error) {
	if !o.PrintFlags.OutputFlagSpecified() {
		printer := newWorkloadTablePrinter().
			WithResources(r).
			WithNamespace(o.AllNamespaces).
			WithHeaders(headers).
			WithClock(o.Clock)
		return printer.PrintObj, nil
	}
	printer, err := o.PrintFlags.ToPrinter()
	if err != nil {
		return nil, err
	}
	return printer.PrintObj, nil
}

// Run performs the list operation.
func (o *WorkloadOptions) Run(ctx context.Context) error {
	namespace := o.Namespace
	if o.AllNamespaces {
		namespace = ""
	}

	if len(o.forObjects) == 0 {
		return o.listAndPrint(ctx, namespace, o.LabelSelector, nil, nil)
	}

	// With --for, Workloads are first searched by the job-uid label. Owners
	// with no labeled Workload are listed again with the user's selector
	// alone and matched by owner reference, because Workloads that lack the
	// label can only be found that way.
	ownerUIDs := o.forOwnerUIDs()
	jobUIDLabelSelector := joinSelectors(o.LabelSelector, jobUIDSelector(ownerUIDs))

	firstPage, err := o.nextWorkloadPage(ctx, namespace, jobUIDLabelSelector, "")
	if err != nil {
		return err
	}

	matchedUIDs := sets.New[types.UID]()
	labeledPages := make([]*kueue.WorkloadList, 0, 1)
	err = o.forEachWorkloadPage(ctx, namespace, jobUIDLabelSelector, firstPage, func(list *kueue.WorkloadList) error {
		recordMatchedOwnerUIDs(list, ownerUIDs, matchedUIDs)
		labeledPages = append(labeledPages, list)
		return nil
	})
	if err != nil {
		return err
	}

	missingUIDs := ownerUIDs.Difference(matchedUIDs)
	if missingUIDs.Len() == 0 {
		return o.printCollectedWorkloadPages(ctx, labeledPages, nil)
	}
	if matchedUIDs.Len() == 0 {
		return o.listAndPrint(ctx, namespace, o.LabelSelector, ownerUIDs, nil)
	}
	return o.printLabeledThenFallback(ctx, namespace, labeledPages, missingUIDs)
}

func recordMatchedOwnerUIDs(list *kueue.WorkloadList, ownerUIDs, matchedUIDs sets.Set[types.UID]) {
	for i := range list.Items {
		uid, ok := list.Items[i].Labels[constants.JobUIDLabel]
		if !ok {
			continue
		}
		if ownerUIDs.Has(types.UID(uid)) {
			matchedUIDs.Insert(types.UID(uid))
		}
	}
}

func (o *WorkloadOptions) forOwnerUIDs() sets.Set[types.UID] {
	uids := sets.New[types.UID]()
	for _, obj := range o.forObjects {
		uids.Insert(obj.GetUID())
	}
	return uids
}

func jobUIDSelector(uids sets.Set[types.UID]) string {
	values := sets.List(uids)
	if len(values) == 1 {
		return fmt.Sprintf("%s=%s", constants.JobUIDLabel, values[0])
	}
	parts := make([]string, len(values))
	for i, uid := range values {
		parts[i] = string(uid)
	}
	return fmt.Sprintf("%s in (%s)", constants.JobUIDLabel, strings.Join(parts, ","))
}

// listAndPrint lists the Workloads that match labelSelector and prints them.
// When ownerUIDs is set, only Workloads owned by one of those UIDs are kept.
// When firstPage is set, it is used as the first page instead of listing it again.
func (o *WorkloadOptions) listAndPrint(ctx context.Context, namespace, labelSelector string, ownerUIDs sets.Set[types.UID], firstPage *kueue.WorkloadList) error {
	state := newWorkloadPrintState(o)
	err := o.forEachWorkloadPage(ctx, namespace, labelSelector, firstPage, func(list *kueue.WorkloadList) error {
		return o.printFilteredWorkloadPage(ctx, list, ownerUIDs, list.Continue == "", state)
	})
	if err != nil {
		return err
	}
	return o.finishWorkloadPrint(state)
}

func (o *WorkloadOptions) printCollectedWorkloadPages(ctx context.Context, pages []*kueue.WorkloadList, ownerUIDs sets.Set[types.UID]) error {
	state := newWorkloadPrintState(o)
	for i, page := range pages {
		if err := o.printFilteredWorkloadPage(ctx, page, ownerUIDs, i == len(pages)-1, state); err != nil {
			return err
		}
	}
	return o.finishWorkloadPrint(state)
}

// printLabeledThenFallback prints Workloads found by the job-uid label, then
// owner-referenced Workloads for the remaining owner UIDs.
func (o *WorkloadOptions) printLabeledThenFallback(ctx context.Context, namespace string, labeledPages []*kueue.WorkloadList, missingUIDs sets.Set[types.UID]) error {
	state := newWorkloadPrintState(o)
	for _, page := range labeledPages {
		if err := o.printFilteredWorkloadPage(ctx, page, nil, false, state); err != nil {
			return err
		}
	}
	err := o.forEachWorkloadPage(ctx, namespace, o.LabelSelector, nil, func(list *kueue.WorkloadList) error {
		return o.printFilteredWorkloadPage(ctx, list, missingUIDs, list.Continue == "", state)
	})
	if err != nil {
		return err
	}
	return o.finishWorkloadPrint(state)
}

type workloadPrintState struct {
	tabWriter  io.Writer
	pager      *pagedListPrinter
	resources  *listWorkloadResources
	totalCount int
	seen       sets.Set[string]
	flush      func() error
}

func newWorkloadPrintState(o *WorkloadOptions) *workloadPrintState {
	tabWriter := printers.GetNewTabWriter(o.Out)
	return &workloadPrintState{
		tabWriter: tabWriter,
		pager:     newPagedListPrinter(o.PrintFlags.OutputFlagSpecified()),
		resources: newListWorkloadResources(),
		seen:      sets.New[string](),
		flush:     tabWriter.Flush,
	}
}

func (o *WorkloadOptions) printFilteredWorkloadPage(ctx context.Context, list *kueue.WorkloadList, ownerUIDs sets.Set[types.UID], lastPage bool, state *workloadPrintState) error {
	// Apply the filters that do not need LocalQueues first, so LocalQueues
	// are only fetched for Workloads that can still be listed.
	o.filterList(list, ownerUIDs)
	o.dropSeenWorkloads(list, state.seen)
	printed, err := o.printWorkloadPage(ctx, list, state.totalCount == 0, lastPage, state.pager, state.tabWriter, state.resources)
	if err != nil {
		return err
	}
	o.rememberPrintedWorkloads(list, state.seen)
	state.totalCount += printed
	return nil
}

func (o *WorkloadOptions) dropSeenWorkloads(list *kueue.WorkloadList, seen sets.Set[string]) {
	if len(list.Items) == 0 {
		return
	}
	filteredItems := make([]kueue.Workload, 0, len(list.Items))
	for _, wl := range list.Items {
		if seen.Has(workloadKey(&wl)) {
			continue
		}
		filteredItems = append(filteredItems, wl)
	}
	list.Items = filteredItems
}

func (o *WorkloadOptions) rememberPrintedWorkloads(list *kueue.WorkloadList, seen sets.Set[string]) {
	for i := range list.Items {
		seen.Insert(workloadKey(&list.Items[i]))
	}
}

func workloadKey(wl *kueue.Workload) string {
	return wl.Namespace + "/" + wl.Name
}

func (o *WorkloadOptions) finishWorkloadPrint(state *workloadPrintState) error {
	if state.totalCount == 0 {
		if !o.AllNamespaces {
			fmt.Fprintf(o.ErrOut, "No resources found in %s namespace.\n", o.Namespace)
		} else {
			fmt.Fprintln(o.ErrOut, "No resources found")
		}
		return nil
	}
	return state.flush()
}

// forEachWorkloadPage lists the Workloads that match labelSelector page by
// page and calls handle with each page, in order. When firstPage is set, it is
// used as the first page instead of listing it again.
func (o *WorkloadOptions) forEachWorkloadPage(ctx context.Context, namespace, labelSelector string, firstPage *kueue.WorkloadList, handle func(*kueue.WorkloadList) error) error {
	page := firstPage
	if page == nil {
		var err error
		if page, err = o.nextWorkloadPage(ctx, namespace, labelSelector, ""); err != nil {
			return err
		}
	}
	for {
		// Read the token before handle, which may change the page.
		continueToken := page.Continue
		if err := handle(page); err != nil {
			return err
		}
		if continueToken == "" {
			return nil
		}
		var err error
		if page, err = o.nextWorkloadPage(ctx, namespace, labelSelector, continueToken); err != nil {
			return err
		}
	}
}

// nextWorkloadPage lists Workloads from continueToken, skipping empty pages
// until a page has items or there are no more pages.
func (o *WorkloadOptions) nextWorkloadPage(ctx context.Context, namespace, labelSelector, continueToken string) (*kueue.WorkloadList, error) {
	opts := metav1.ListOptions{
		LabelSelector: labelSelector,
		FieldSelector: o.FieldSelector,
		Limit:         o.Limit,
		Continue:      continueToken,
	}
	for {
		page, err := o.ClientSet.KueueV1beta2().Workloads(namespace).List(ctx, opts)
		if err != nil || len(page.Items) > 0 || page.Continue == "" {
			return page, err
		}
		opts.Continue = page.Continue
	}
}

// printWorkloadPage prints one page of Workloads and returns how many it
// printed. It first drops the Workloads outside the ClusterQueue filter and fetches
// what the table needs. resources is shared across pages to avoid repeated API reads.
func (o *WorkloadOptions) printWorkloadPage(ctx context.Context, list *kueue.WorkloadList, headers, lastPage bool, pager *pagedListPrinter, w io.Writer, resources *listWorkloadResources) (int, error) {
	if err := o.localQueues(ctx, list, resources); err != nil {
		return 0, err
	}

	o.filterListByClusterQueue(list, resources.localQueues)

	if err := o.pendingWorkloads(ctx, list, resources); err != nil {
		return 0, err
	}

	if err := o.apiResources(list, resources); err != nil {
		return 0, err
	}

	printer, err := o.ToPrinter(resources, headers)
	if err != nil {
		return 0, err
	}

	if err := pager.printPage(list, lastPage, printer, w); err != nil {
		return 0, err
	}
	return len(list.Items), nil
}

func (o *WorkloadOptions) filterList(list *kueue.WorkloadList, ownerUIDs sets.Set[types.UID]) {
	if len(list.Items) == 0 {
		return
	}
	filteredItems := make([]kueue.Workload, 0, len(list.Items))
	for _, wl := range list.Items {
		if o.filterByLocalQueue(&wl) && o.filterByStatuses(&wl) &&
			o.filterByOwnerReference(&wl, ownerUIDs) {
			filteredItems = append(filteredItems, wl)
		}
	}
	list.Items = filteredItems
}

func (o *WorkloadOptions) filterListByClusterQueue(list *kueue.WorkloadList, localQueues map[string]*kueue.LocalQueue) {
	if len(o.ClusterQueueFilter) == 0 || len(list.Items) == 0 {
		return
	}
	filteredItems := make([]kueue.Workload, 0, len(list.Items))
	for _, wl := range list.Items {
		if o.filterByClusterQueue(&wl, localQueues) {
			filteredItems = append(filteredItems, wl)
		}
	}
	list.Items = filteredItems
}

func (o *WorkloadOptions) filterByLocalQueue(wl *kueue.Workload) bool {
	return len(o.LocalQueueFilter) == 0 || string(wl.Spec.QueueName) == o.LocalQueueFilter
}

func (o *WorkloadOptions) filterByClusterQueue(wl *kueue.Workload, localQueues map[string]*kueue.LocalQueue) bool {
	return len(o.ClusterQueueFilter) == 0 ||
		clusterQueueNameForWorkload(wl, localQueues) == kueue.ClusterQueueReference(o.ClusterQueueFilter)
}

func (o *WorkloadOptions) filterByStatuses(wl *kueue.Workload) bool {
	if o.StatusesFilter.Len() == 0 || o.StatusesFilter.Has(workloadStatusAll) {
		return true
	}

	status := workload.Status(wl)

	if o.StatusesFilter.Has(workloadStatusPending) && status == workload.StatusPending {
		return true
	}

	if o.StatusesFilter.Has(workloadStatusAdmitted) && status == workload.StatusAdmitted {
		return true
	}

	if o.StatusesFilter.Has(workloadStatusQuotaReserved) && status == workload.StatusQuotaReserved {
		return true
	}

	if o.StatusesFilter.Has(workloadStatusFinished) && status == workload.StatusFinished {
		return true
	}

	return false
}

func (o *WorkloadOptions) filterByOwnerReference(wl *kueue.Workload, ownerUIDs sets.Set[types.UID]) bool {
	if ownerUIDs.Len() == 0 {
		return true
	}

	for _, ow := range wl.OwnerReferences {
		if ownerUIDs.Has(ow.UID) {
			return true
		}
	}

	return false
}

func (o *WorkloadOptions) localQueues(ctx context.Context, list *kueue.WorkloadList, resources *listWorkloadResources) error {
	for _, wl := range list.Items {
		// It is not necessary to get a LocalQueue when admission has the ClusterQueue name.
		if wl.Status.Admission != nil && len(wl.Status.Admission.ClusterQueue) > 0 {
			continue
		}
		// A Workload without a queue name has no LocalQueue, and Get rejects an empty name.
		if len(wl.Spec.QueueName) == 0 {
			continue
		}
		if _, ok := resources.localQueues[localQueueKeyForWorkload(&wl)]; !ok {
			lq, err := o.ClientSet.KueueV1beta2().LocalQueues(wl.Namespace).Get(ctx, string(wl.Spec.QueueName), metav1.GetOptions{})
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			if err != nil {
				lq = nil
			}
			resources.localQueues[localQueueKeyForWorkload(&wl)] = lq
		}
	}
	return nil
}

func (o *WorkloadOptions) pendingWorkloads(ctx context.Context, list *kueue.WorkloadList, resources *listWorkloadResources) error {
	for _, wl := range list.Items {
		if !workloadPending(&wl) {
			continue
		}
		clusterQueueName := clusterQueueNameForWorkload(&wl, resources.localQueues)
		if len(clusterQueueName) == 0 {
			continue
		}
		pendingWorkloadsSummary, ok := resources.pendingWorkloadsSummaries[clusterQueueName]
		if !ok {
			var err error
			pendingWorkloadsSummary, err = o.ClientSet.VisibilityV1beta2().ClusterQueues().
				GetPendingWorkloadsSummary(ctx, string(clusterQueueName), metav1.GetOptions{})
			// Users without ClusterQueue visibility access still get the list, just with empty positions.
			if err != nil {
				if apierrors.IsForbidden(err) {
					if !resources.warnedForbiddenVisibility {
						fmt.Fprintln(o.ErrOut, "Warning: no access to clusterqueues/pendingworkloads; POSITION IN QUEUE is empty")
						resources.warnedForbiddenVisibility = true
					}
				} else if !apierrors.IsNotFound(err) {
					return err
				}
				pendingWorkloadsSummary = nil
			}
			resources.pendingWorkloadsSummaries[clusterQueueName] = pendingWorkloadsSummary
		}
		if pendingWorkloadsSummary == nil {
			continue
		}
		for i := range pendingWorkloadsSummary.Items {
			pendingWorkload := &pendingWorkloadsSummary.Items[i]
			if pendingWorkload.Name == wl.Name && pendingWorkload.Namespace == wl.Namespace {
				resources.pendingWorkloads[workload.Key(&wl)] = pendingWorkload
			}
		}
	}

	return nil
}

func (o *WorkloadOptions) apiResources(list *kueue.WorkloadList, resources *listWorkloadResources) error {
	for _, wl := range list.Items {
		for _, ref := range wl.OwnerReferences {
			if _, ok := resources.apiResourceLists[ref.APIVersion]; !ok {
				rl, err := o.ClientSet.Discovery().ServerResourcesForGroupVersion(ref.APIVersion)
				if client.IgnoreNotFound(err) != nil {
					return err
				}
				if err != nil {
					rl = nil
				}
				resources.apiResourceLists[ref.APIVersion] = rl
			}
		}
	}
	return nil
}

func workloadPending(wl *kueue.Workload) bool {
	return workload.Status(wl) == workload.StatusPending
}

func localQueueKeyForWorkload(wl *kueue.Workload) string {
	return fmt.Sprintf("%s/%s", wl.Namespace, wl.Spec.QueueName)
}

// clusterQueueNameForWorkload returns the ClusterQueue the workload belongs to.
// Pending workloads have no admission yet, so the name is resolved through
// their LocalQueue in that case.
func clusterQueueNameForWorkload(wl *kueue.Workload, localQueues map[string]*kueue.LocalQueue) kueue.ClusterQueueReference {
	if wl.Status.Admission != nil && len(wl.Status.Admission.ClusterQueue) > 0 {
		return wl.Status.Admission.ClusterQueue
	}
	if lq := localQueues[localQueueKeyForWorkload(wl)]; lq != nil {
		return lq.Spec.ClusterQueue
	}
	return ""
}
