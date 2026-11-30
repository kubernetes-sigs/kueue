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
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/kubectl/pkg/util/templates"

	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
)

var (
	listRequestLimitDescription = fmt.Sprintf(
		"%s sets how many objects kueuectl fetches from the Kubernetes API per request. "+
			"It does not limit the output: all matching objects are listed. "+
			"The default is %d; 0 fetches all objects in a single request.",
		listlimit.KueuectlListRequestLimitEnvName,
		listlimit.DefaultListRequestLimit,
	)

	errMultipleActiveFlags = errors.New("only one active flag can be provided")

	// errAmbiguousForObject is returned when --for TYPE/NAME with --all-namespaces
	// matches more than one object.
	errAmbiguousForObject = errors.New("multiple resources match --for; use --namespace instead of --all-namespaces")
)

// checkUniqueForObject returns errAmbiguousForObject when allNamespaces is set and
// infos has more than one match for --for TYPE/NAME.
func checkUniqueForObject(infos []*resource.Info, allNamespaces bool) error {
	if allNamespaces && len(infos) > 1 {
		namespaces := make([]string, 0, len(infos))
		for _, info := range infos {
			namespaces = append(namespaces, info.Namespace)
		}
		return fmt.Errorf("%w: found in namespaces %s", errAmbiguousForObject, strings.Join(namespaces, ", "))
	}
	return nil
}

func listLongDesc(s string) string {
	return templates.LongDesc(s) + "\n\n" + listRequestLimitDescription
}

func addFieldSelectorFlagVar(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVar(p, "field-selector", "",
		"Selector (field query) to filter on, supports '=', '==', and '!='.(e.g. --field-selector key1=value1,key2=value2). The server only supports a limited number of field queries per type.")
}

func addLabelSelectorFlagVar(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVarP(p, "selector", "l", "",
		"Selector (label query) to filter on, supports '=', '==', and '!='.(e.g. -l key1=value1,key2=value2). Matching objects must satisfy all of the specified label constraints.")
}

func addCohortFilterFlagVar(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVar(p, "cohort", "",
		"Filter by cohort name which is associated with the cluster queue.")
}

func addClusterQueueFilterFlagVar(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVarP(p, "clusterqueue", "c", "",
		"Filter by cluster queue name which is associated with the resource.")
}

func addLocalQueueFilterFlagVar(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVarP(p, "localqueue", "q", "",
		"Filter by local queue name which is associated with the resource.")
}

func addActiveFilterFlagVar(cmd *cobra.Command, p *[]bool) {
	cmd.Flags().BoolSliceVar(p, "active", make([]bool, 0),
		"Filter by active status. Valid values: 'true' and 'false'.")
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("active", cobra.FixedCompletions([]string{"true", "false"}, cobra.ShellCompDirectiveNoFileComp)))
}

func addForObjectFlagVar(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVar(p, "for", "",
		"Filter only those pertaining to the specified resource.")
}

// decodeResourceTypeName handles type/name resource formats and returns a resource tuple
// (empty or not), whether it successfully found one, and an error.
// Returns found=false when either the resource type or name is empty.
// Adapted from https://github.com/kubernetes/kubernetes/blob/8565e375251450a291f0af3c6195c7a5bf890292/staging/src/k8s.io/kubectl/pkg/cmd/events/events.go#L380
func decodeResourceTypeName(mapper apimeta.RESTMapper, s string) (gvk schema.GroupVersionKind, name string, found bool, err error) {
	seg := strings.Split(s, "/")
	if len(seg) != 2 {
		if len(seg) > 2 {
			err = errors.New("arguments in resource/name form may not have more than one slash")
		}
		return
	}
	if len(seg[0]) == 0 || len(seg[1]) == 0 {
		return
	}
	resource := seg[0]

	fullySpecifiedGVR, groupResource := schema.ParseResourceArg(strings.ToLower(resource))
	gvr := schema.GroupVersionResource{}
	if fullySpecifiedGVR != nil {
		gvr, _ = mapper.ResourceFor(*fullySpecifiedGVR)
	}
	if gvr.Empty() {
		gvr, err = mapper.ResourceFor(groupResource.WithVersion(""))
		if err != nil {
			return
		}
	}

	gvk, err = mapper.KindFor(gvr)
	if err != nil {
		return
	}
	name = seg[1]
	found = true

	return
}

// fullyQualifiedKind returns gvk in the KIND.VERSION.GROUP format accepted by
// the resource builder. A bare kind is ambiguous when several API groups serve
// it, in which case the builder may pick a group other than the requested one.
func fullyQualifiedKind(gvk schema.GroupVersionKind) string {
	return fmt.Sprintf("%s.%s.%s", gvk.Kind, gvk.Version, gvk.Group)
}

// pagedListPrinter prints the pages of a paginated list. Table output is
// printed page by page. When an output format such as -o yaml or -o json is
// set, the pages are merged and printed once as the last page arrives, so that
// the output is a single valid document, as with kubectl.
type pagedListPrinter struct {
	merge  bool
	merged runtime.Object
	items  []runtime.Object
}

func newPagedListPrinter(merge bool) *pagedListPrinter {
	return &pagedListPrinter{merge: merge}
}

func (p *pagedListPrinter) printPage(page runtime.Object, lastPage bool, printer printers.ResourcePrinterFunc, w io.Writer) error {
	if !p.merge {
		return printer(page, w)
	}
	if p.merged == nil {
		if !lastPage {
			items, err := apimeta.ExtractList(page)
			if err != nil {
				return err
			}
			p.merged = page
			p.items = items
			return nil
		}
		p.merged = page
	} else {
		if err := apimeta.EachListItem(page, func(obj runtime.Object) error {
			p.items = append(p.items, obj)
			return nil
		}); err != nil {
			return err
		}
		if !lastPage {
			return nil
		}
		if err := apimeta.SetList(p.merged, p.items); err != nil {
			return err
		}
	}
	// The pagination metadata of the first page is meaningless for the merged list.
	listMeta, err := apimeta.ListAccessor(p.merged)
	if err != nil {
		return err
	}
	listMeta.SetContinue("")
	listMeta.SetRemainingItemCount(nil)
	return printer(p.merged, w)
}
