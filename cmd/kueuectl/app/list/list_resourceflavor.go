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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/kubectl/pkg/util/templates"
	"k8s.io/utils/clock"

	"sigs.k8s.io/kueue/client-go/clientset/versioned/scheme"
	kueuev1beta2 "sigs.k8s.io/kueue/client-go/clientset/versioned/typed/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/clientgetter"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
)

var (
	rfLong = listLongDesc(`
		Lists ResourceFlavors that match the given criteria.
	`)
	rfExample = templates.Examples(`
		# List ResourceFlavor
		kueuectl list resourceflavor
	`)
)

type ResourceFlavorOptions struct {
	Clock      clock.Clock
	PrintFlags *genericclioptions.PrintFlags

	Limit         int64
	FieldSelector string
	LabelSelector string

	Client kueuev1beta2.KueueV1beta2Interface

	genericiooptions.IOStreams
}

func NewResourceFlavorOptions(streams genericiooptions.IOStreams, clock clock.Clock) *ResourceFlavorOptions {
	return &ResourceFlavorOptions{
		PrintFlags: genericclioptions.NewPrintFlags("").WithTypeSetter(scheme.Scheme),
		IOStreams:  streams,
		Clock:      clock,
	}
}

func NewResourceFlavorCmd(clientGetter clientgetter.ClientGetter, streams genericiooptions.IOStreams, clock clock.Clock) *cobra.Command {
	o := NewResourceFlavorOptions(streams, clock)

	cmd := &cobra.Command{
		Use:                   "resourceflavor [--selector KEY=VALUE] [--field-selector FIELD_NAME=VALUE]",
		DisableFlagsInUseLine: true,
		Aliases:               []string{"rf"},
		Short:                 "List ResourceFlavor",
		Long:                  rfLong,
		Example:               rfExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			err := o.Complete(clientGetter)
			if err != nil {
				return err
			}
			return o.Run(cmd.Context())
		},
	}

	flags.AddPrintFlags(cmd, o.PrintFlags)

	addFieldSelectorFlagVar(cmd, &o.FieldSelector)
	addLabelSelectorFlagVar(cmd, &o.LabelSelector)

	return cmd
}

// Complete completes all the required options
func (o *ResourceFlavorOptions) Complete(clientGetter clientgetter.ClientGetter) error {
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

func (o *ResourceFlavorOptions) ToPrinter(headers bool) (printers.ResourcePrinterFunc, error) {
	if !o.PrintFlags.OutputFlagSpecified() {
		printer := newResourceFlavorTablePrinter().WithHeaders(headers).WithClock(o.Clock)
		return printer.PrintObj, nil
	}

	printer, err := o.PrintFlags.ToPrinter()
	if err != nil {
		return nil, err
	}

	return printer.PrintObj, nil
}

// Run performs the list operation.
func (o *ResourceFlavorOptions) Run(ctx context.Context) error {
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

		list, err := o.Client.ResourceFlavors().List(ctx, opts)
		if err != nil {
			return err
		}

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
