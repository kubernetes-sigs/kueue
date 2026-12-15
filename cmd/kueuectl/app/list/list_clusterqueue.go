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

	"github.com/spf13/cobra"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/kubectl/pkg/util/templates"
	"k8s.io/utils/clock"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/client-go/clientset/versioned/scheme"
	kueuev1beta2 "sigs.k8s.io/kueue/client-go/clientset/versioned/typed/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/clientgetter"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/completion"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
)

var (
	cqLong = listLongDesc(`
		Lists all ClusterQueues, potentially limiting output to those
		that are active/inactive, belong to a cohort, and matching the label selector.
	`)
	cqExample = templates.Examples(`
		# List ClusterQueue
		kueuectl list clusterqueue

		# List ClusterQueue with cohort
		kueuectl list clusterqueue --cohort my-cohort
	`)
)

type ClusterQueueOptions struct {
	Clock clock.Clock
	// PrintFlags holds options necessary for obtaining a printer
	PrintFlags *genericclioptions.PrintFlags

	Limit         int64
	LabelSelector string
	FieldSelector string
	CohortFilter  string

	// Kueuectl flags
	// Active is an optional flag to filter true/false (active/inactive) cluster queues
	// Active means the cluster queue has kueue.ClusterQueueActive condition with status=metav1.ConditionTrue
	Active []bool

	Client kueuev1beta2.KueueV1beta2Interface

	genericiooptions.IOStreams
}

func NewClusterQueueOptions(streams genericiooptions.IOStreams, clock clock.Clock) *ClusterQueueOptions {
	return &ClusterQueueOptions{
		PrintFlags: genericclioptions.NewPrintFlags("").WithTypeSetter(scheme.Scheme),
		IOStreams:  streams,
		Clock:      clock,
	}
}

func NewClusterQueueCmd(clientGetter clientgetter.ClientGetter, streams genericiooptions.IOStreams, clock clock.Clock) *cobra.Command {
	o := NewClusterQueueOptions(streams, clock)

	cmd := &cobra.Command{
		Use:                   "clusterqueue [--cohort COHORT_NAME] [--selector key1=value1] [--field-selector key1=value1] [--active=true|false]",
		DisableFlagsInUseLine: true,
		Aliases:               []string{"cq"},
		Short:                 "List ClusterQueues",
		Long:                  cqLong,
		Example:               cqExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			err := o.Complete(clientGetter)
			if err != nil {
				return err
			}
			err = o.Validate()
			if err != nil {
				return err
			}
			return o.Run(cmd.Context())
		},
	}

	flags.AddPrintFlags(cmd, o.PrintFlags)

	addFieldSelectorFlagVar(cmd, &o.FieldSelector)
	addLabelSelectorFlagVar(cmd, &o.LabelSelector)
	addCohortFilterFlagVar(cmd, &o.CohortFilter)
	addActiveFilterFlagVar(cmd, &o.Active)

	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("cohort", completion.CohortNameFunc(clientGetter)))

	return cmd
}

// Complete initializes the list request limit and client.
func (o *ClusterQueueOptions) Complete(clientGetter clientgetter.ClientGetter) error {
	var err error

	o.Limit, err = listlimit.ListRequestLimit()
	if err != nil {
		return err
	}

	clientset, err := clientGetter.KueueClientSet()
	if err != nil {
		return err
	}

	o.Client = clientset.KueueV1beta2()

	return nil
}

func (o *ClusterQueueOptions) ToPrinter(headers bool) (printers.ResourcePrinterFunc, error) {
	if !o.PrintFlags.OutputFlagSpecified() {
		printer := newClusterQueueTablePrinter().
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

func (o *ClusterQueueOptions) Validate() error {
	if len(o.Active) > 1 {
		return errMultipleActiveFlags
	}
	return nil
}

// Run prints the cluster queues.
func (o *ClusterQueueOptions) Run(ctx context.Context) error {
	var totalCount int

	opts := metav1.ListOptions{
		LabelSelector: o.LabelSelector,
		FieldSelector: o.FieldSelector,
		Limit:         o.Limit,
	}

	tabWriter := printers.GetNewTabWriter(o.Out)
	pager := newPagedListPrinter(o.PrintFlags.OutputFlagSpecified())

	for {
		headers := totalCount == 0

		list, err := o.Client.ClusterQueues().List(ctx, opts)
		if err != nil {
			return err
		}

		o.filterList(list)

		totalCount += len(list.Items)

		printer, err := o.ToPrinter(headers)
		if err != nil {
			return err
		}

		if err := pager.printPage(list, list.Continue == "", printer, tabWriter); err != nil {
			return err
		}

		if list.Continue != "" {
			opts.Continue = list.Continue
			continue
		}

		if totalCount == 0 {
			fmt.Fprintln(o.ErrOut, "No resources found")
			return nil
		}

		if err := tabWriter.Flush(); err != nil {
			return err
		}

		return nil
	}
}

func (o *ClusterQueueOptions) filterList(cql *kueue.ClusterQueueList) {
	if len(o.CohortFilter) == 0 && len(o.Active) == 0 {
		return
	}

	filtered := make([]kueue.ClusterQueue, 0, len(cql.Items))
	for _, cq := range cql.Items {
		if len(o.CohortFilter) > 0 && cq.Spec.CohortName != kueue.CohortReference(o.CohortFilter) {
			continue
		}
		if len(o.Active) > 0 && isActiveStatus(&cq) != o.Active[0] {
			continue
		}
		filtered = append(filtered, cq)
	}
	cql.Items = filtered
}

func isActiveStatus(cq *kueue.ClusterQueue) bool {
	return apimeta.IsStatusConditionTrue(cq.Status.Conditions, kueue.ClusterQueueActive)
}
