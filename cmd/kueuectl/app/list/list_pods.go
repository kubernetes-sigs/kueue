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
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/cli-runtime/pkg/resource"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	kubectlget "k8s.io/kubectl/pkg/cmd/get"
	"k8s.io/kubectl/pkg/util/templates"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/kueue/cmd/kueuectl/app/clientgetter"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/flags"
	"sigs.k8s.io/kueue/cmd/kueuectl/app/listlimit"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
)

var (
	podLong = listLongDesc(`
		Lists all pods that match the given criteria: should be part 
		of the specified Job kind, belonging to the specified namespace, 
		matching the label selector or the field selector.

		The --for=pod/pod-name option allows to find pods from the same 
		pod group as the specified pod, including that pod itself. 
	`)
	podExample = templates.Examples(`
		# List Pods for the Job
  		kueuectl list pods --for job/job-name

  		# List Pods for the Pod group
  		kueuectl list pods --for pod/pod-name
	`)
)

type PodOptions struct {
	PrintFlags *genericclioptions.PrintFlags

	Limit                  int64
	AllNamespaces          bool
	ServerPrint            bool
	Namespace              string
	LabelSelector          string
	FieldSelector          string
	UserSpecifiedForObject string
	ForName                string
	ForGVK                 schema.GroupVersionKind
	ForTargets             []podForTarget
	IntegrationManager     *jobframework.IntegrationManager

	Clientset k8s.Interface

	genericiooptions.IOStreams
}

func NewPodOptions(streams genericiooptions.IOStreams) *PodOptions {
	return &PodOptions{
		PrintFlags:         genericclioptions.NewPrintFlags("").WithTypeSetter(scheme.Scheme),
		IntegrationManager: jobs.NewIntegrationManager(),
		IOStreams:          streams,
	}
}

func NewPodCmd(clientGetter clientgetter.ClientGetter, streams genericiooptions.IOStreams) *cobra.Command {
	o := NewPodOptions(streams)

	cmd := &cobra.Command{
		Use:                   "pods --for TYPE[.API-GROUP]/NAME",
		DisableFlagsInUseLine: true,
		Aliases:               []string{"po"},
		Short:                 "List Pods belong to a Job Kind",
		Long:                  podLong,
		Example:               podExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			err := o.Complete(clientGetter)
			if err != nil {
				return err
			}
			if len(o.ForTargets) == 0 {
				return nil
			}
			for _, target := range o.ForTargets {
				if !target.PodSelectorSupported {
					return fmt.Errorf("unsupported kind: %s", target.Object.GetKind())
				}
			}
			return o.Run(clientGetter)
		},
	}

	flags.AddPrintFlags(cmd, o.PrintFlags, "wide")

	flags.AddAllNamespacesFlagVar(cmd, &o.AllNamespaces)
	addFieldSelectorFlagVar(cmd, &o.FieldSelector)
	addLabelSelectorFlagVar(cmd, &o.LabelSelector)
	addForObjectFlagVar(cmd, &o.UserSpecifiedForObject)

	_ = cmd.MarkFlagRequired("for")

	return cmd
}

// Complete takes the command arguments and infers any remaining options.
func (o *PodOptions) Complete(clientGetter clientgetter.ClientGetter) error {
	var err error

	o.Limit, err = listlimit.ListRequestLimit()
	if err != nil {
		return err
	}

	outputOption := ptr.Deref(o.PrintFlags.OutputFormat, "")
	if outputOption == "" || outputOption == "wide" {
		o.ServerPrint = true
	}

	o.Namespace, _, err = clientGetter.ToRawKubeConfigLoader().Namespace()
	if err != nil {
		return err
	}

	o.Clientset, err = clientGetter.K8sClientSet()
	if err != nil {
		return err
	}

	mapper, err := clientGetter.ToRESTMapper()
	if err != nil {
		return err
	}
	var found bool
	o.ForGVK, o.ForName, found, err = decodeResourceTypeName(mapper, o.UserSpecifiedForObject)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("invalid value '%s' used in --for flag; value must be in the format TYPE[.API-GROUP]/NAME", o.UserSpecifiedForObject)
	}

	infos, err := o.getForObjectInfos(clientGetter)
	if err != nil {
		return err
	}

	if len(infos) == 0 {
		o.printNoResourcesFound()
		return nil
	}

	objects, err := unstructuredInfos(infos)
	if err != nil {
		return err
	}

	o.ForTargets = make([]podForTarget, 0, len(objects))
	for _, obj := range objects {
		target, err := o.podTargetFor(obj)
		if err != nil {
			return err
		}
		o.ForTargets = append(o.ForTargets, target)
	}

	return nil
}

// podForTarget is one --for match and the pod query derived from it.
type podForTarget struct {
	Object               *unstructured.Unstructured
	PodLabelSelector     string
	PodFieldSelector     string
	PodGroupName         string
	PodSelectorSupported bool
}

func (o *PodOptions) podTargetFor(obj *unstructured.Unstructured) (podForTarget, error) {
	labelSelector, supported, err := o.getPodLabelSelector(obj)
	if err != nil {
		return podForTarget{}, err
	}
	target := podForTarget{
		Object:               obj,
		PodLabelSelector:     labelSelector,
		PodSelectorSupported: supported,
	}
	o.completePodSelectors(&target)
	return target, nil
}

// completePodSelectors adjusts the selectors when --for points to a Pod.
func (o *PodOptions) completePodSelectors(target *podForTarget) {
	if o.ForGVK != corev1.SchemeGroupVersion.WithKind("Pod") {
		return
	}
	target.PodSelectorSupported = true
	target.PodLabelSelector = ""

	// Use PodGroupNameFromMeta, not GetPodGroupName: kueuectl's feature gates are
	// unrelated to those of the cluster that set the group name.
	target.PodGroupName = utilpod.PodGroupNameFromMeta(target.Object.GetAnnotations(), target.Object.GetLabels())
	if target.PodGroupName != "" {
		// Group members may store the name in either the label or the annotation, and the
		// API server can only select on labels. List the pods without a group selector and
		// filter them client-side.
		return
	}

	// A Pod without a group name has no label shared with other members,
	// so a label selector cannot find it. Select it by name instead.
	target.PodFieldSelector = fmt.Sprintf("metadata.namespace=%s,metadata.name=%s", target.Object.GetNamespace(), target.Object.GetName())
}

// getForObjectInfos builds and executes a dynamic client query for a resource specified in --for
func (o *PodOptions) getForObjectInfos(clientGetter clientgetter.ClientGetter) ([]*resource.Info, error) {
	r := clientGetter.NewResourceBuilder().
		Unstructured().
		NamespaceParam(o.Namespace).
		DefaultNamespace().
		AllNamespaces(o.AllNamespaces).
		FieldSelectorParam(fmt.Sprintf("metadata.name=%s", o.ForName)).
		ResourceTypeOrNameArgs(true, fullyQualifiedKind(o.ForGVK)).
		ContinueOnError().
		Latest().
		Flatten().
		Do()

	if r == nil {
		return nil, fmt.Errorf("building client for: %s", o.UserSpecifiedForObject)
	}

	if err := r.Err(); err != nil {
		return nil, err
	}

	infos, err := r.Infos()
	if err != nil {
		return nil, err
	}

	return infos, nil
}

// getPodLabelSelector returns the podLabels used as a standard selector for jobs.
// supported is true when the --for kind can list pods, even if the selector is
// empty because the job has not created its pods yet.
func (o *PodOptions) getPodLabelSelector(obj *unstructured.Unstructured) (string, bool, error) {
	cbs, ok := o.IntegrationManager.GetIntegrationByGVK(o.ForGVK)
	if !ok {
		return "", false, nil
	}

	if cbs.NewJob == nil {
		return "", false, nil
	}
	genericJob := cbs.NewJob()

	jobWithPodLabelSelector, ok := genericJob.(jobframework.JobWithPodLabelSelector)
	if !ok {
		return "", false, nil
	}

	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.UnstructuredContent(), genericJob.Object()); err != nil {
		return "", false, fmt.Errorf("failed to convert unstructured object: %w", err)
	}

	return jobWithPodLabelSelector.PodLabelSelector(), true, nil
}

// joinSelectors joins non-empty selector requirements with commas.
func joinSelectors(selectors ...string) string {
	return strings.Join(slices.DeleteFunc(selectors, func(s string) bool { return s == "" }), ",")
}

type trackingWriterWrapper struct {
	Delegate io.Writer
	Written  int
}

func (t *trackingWriterWrapper) Write(p []byte) (n int, err error) {
	t.Written += len(p)
	return t.Delegate.Write(p)
}

// Run prints the pods for a specific Job
func (o *PodOptions) Run(clientGetter clientgetter.ClientGetter) error {
	trackingWriter := &trackingWriterWrapper{Delegate: o.Out}
	tabWriter := printers.GetNewTabWriter(trackingWriter)

	o.warnPodGroupScan()

	infos, err := o.getPodsInfos(clientGetter)
	if err != nil {
		return err
	}

	printer, err := o.ToPrinter()
	if err != nil {
		return err
	}

	if o.shouldPrintPodList() && len(infos) > 0 {
		podList, err := podListFromInfos(infos)
		if err != nil {
			return err
		}
		if err = printer.PrintObj(podList, tabWriter); err != nil {
			return err
		}
	} else {
		for _, pod := range infos {
			if err = printer.PrintObj(pod.Object, tabWriter); err != nil {
				return err
			}
		}
	}

	if err = tabWriter.Flush(); err != nil {
		return err
	}

	if trackingWriter.Written == 0 {
		o.printNoResourcesFound()
	}

	return nil
}

func (o *PodOptions) warnPodGroupScan() {
	for _, target := range o.ForTargets {
		if target.PodGroupName == "" {
			continue
		}

		scanScope := fmt.Sprintf("namespace %q", target.Object.GetNamespace())

		selectors := make([]string, 0, 2)
		if o.LabelSelector != "" {
			selectors = append(selectors, fmt.Sprintf("label selector %q", o.LabelSelector))
		}
		if o.FieldSelector != "" {
			selectors = append(selectors, fmt.Sprintf("field selector %q", o.FieldSelector))
		}

		scope := fmt.Sprintf("all Pods in %s", scanScope)
		if len(selectors) > 0 {
			scope = fmt.Sprintf("Pods matching %s in %s", strings.Join(selectors, " and "), scanScope)
		}

		message := fmt.Sprintf(
			"Warning: listing %s and filtering them client-side to find the members of Pod group %q, because members may store the group name in a label or an annotation.",
			scope,
			target.PodGroupName,
		)
		if len(selectors) == 0 {
			message += " Use --selector to narrow the list when the group Pods share a label."
		}
		fmt.Fprintln(o.ErrOut, message)
	}
}

func (o *PodOptions) shouldPrintPodList() bool {
	outputFormat := ptr.Deref(o.PrintFlags.OutputFormat, "")
	return outputFormat == "json" || outputFormat == "yaml"
}

func podListFromInfos(infos []*resource.Info) (*unstructured.UnstructuredList, error) {
	podList := &unstructured.UnstructuredList{
		Items: make([]unstructured.Unstructured, len(infos)),
	}
	podList.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))

	for i, info := range infos {
		pod, ok := info.Object.(*unstructured.Unstructured)
		if !ok {
			return nil, fmt.Errorf("unexpected type %T", info.Object)
		}
		podList.Items[i] = *pod
	}

	return podList, nil
}

func (o *PodOptions) ToPrinter() (printers.ResourcePrinterFunc, error) {
	if o.ServerPrint {
		tablePrinter := printers.NewTablePrinter(printers.PrintOptions{
			NoHeaders:     false,
			WithNamespace: o.AllNamespaces,
			WithKind:      false,
			Wide:          ptr.Deref(o.PrintFlags.OutputFormat, "") == "wide",
			ShowLabels:    false,
			ColumnLabels:  nil,
		})

		printer := &kubectlget.TablePrinter{Delegate: tablePrinter}

		return printer.PrintObj, nil
	}

	printer, err := o.PrintFlags.ToPrinter()
	if err != nil {
		return nil, err
	}

	return printer.PrintObj, nil
}

// getPodsInfos gets the pods for every --for match. Each match is queried in
// its own namespace with its own selector, so -A lists pods for every owner
// instead of mixing name-based selectors across namespaces.
func (o *PodOptions) getPodsInfos(clientGetter clientgetter.ClientGetter) ([]*resource.Info, error) {
	var all []*resource.Info
	for _, target := range o.ForTargets {
		infos, err := o.getPodsInfosForTarget(clientGetter, target)
		if err != nil {
			return nil, err
		}
		all = append(all, infos...)
	}
	return all, nil
}

func (o *PodOptions) getPodsInfosForTarget(clientGetter clientgetter.ClientGetter, target podForTarget) ([]*resource.Info, error) {
	if len(target.PodLabelSelector) == 0 && len(target.PodFieldSelector) == 0 && target.PodGroupName == "" {
		return nil, nil
	}

	namespace := target.Object.GetNamespace()
	if namespace == "" {
		namespace = o.Namespace
	}

	r := clientGetter.NewResourceBuilder().Unstructured().
		NamespaceParam(namespace).DefaultNamespace().AllNamespaces(false).
		FieldSelectorParam(joinSelectors(o.FieldSelector, target.PodFieldSelector)).
		LabelSelectorParam(joinSelectors(o.LabelSelector, target.PodLabelSelector)).
		ResourceTypeOrNameArgs(true, "pods").
		ContinueOnError().
		RequestChunksOf(o.Limit).
		Latest().
		Flatten().
		TransformRequests(o.transformRequests).
		Do()

	if err := r.Err(); err != nil {
		return nil, err
	}

	infos, err := r.Infos()
	if err != nil {
		return nil, err
	}

	if target.PodGroupName != "" {
		return filterPodsByGroup(infos, target.PodGroupName)
	}

	return infos, nil
}

// filterPodsByGroup drops the pods that do not belong to the requested group.
//
// With server-side printing each info holds a Table whose rows embed the pod metadata, so
// the rows are filtered in place; otherwise each info holds a single pod.
func filterPodsByGroup(infos []*resource.Info, groupName string) ([]*resource.Info, error) {
	filtered := make([]*resource.Info, 0, len(infos))

	for _, info := range infos {
		obj, ok := info.Object.(*unstructured.Unstructured)
		if !ok {
			return nil, fmt.Errorf("unexpected type %T", info.Object)
		}

		if obj.GetKind() != "Table" {
			if utilpod.PodGroupNameFromMeta(obj.GetAnnotations(), obj.GetLabels()) == groupName {
				filtered = append(filtered, info)
			}
			continue
		}

		if err := filterTableRowsByGroup(obj, groupName); err != nil {
			return nil, err
		}
		filtered = append(filtered, info)
	}

	return filtered, nil
}

func filterTableRowsByGroup(table *unstructured.Unstructured, groupName string) error {
	rows, found, err := unstructured.NestedSlice(table.Object, "rows")
	if err != nil {
		return fmt.Errorf("failed to read table rows: %w", err)
	}
	if !found {
		return nil
	}

	filtered := make([]any, 0, len(rows))
	for _, row := range rows {
		rowMap, ok := row.(map[string]any)
		if !ok {
			return fmt.Errorf("unexpected table row type %T", row)
		}
		annotations, _, err := unstructured.NestedStringMap(rowMap, "object", "metadata", "annotations")
		if err != nil {
			return fmt.Errorf("failed to read table row annotations: %w", err)
		}
		labels, _, err := unstructured.NestedStringMap(rowMap, "object", "metadata", "labels")
		if err != nil {
			return fmt.Errorf("failed to read table row labels: %w", err)
		}
		if utilpod.PodGroupNameFromMeta(annotations, labels) == groupName {
			filtered = append(filtered, row)
		}
	}

	return unstructured.SetNestedSlice(table.Object, filtered, "rows")
}

func (o *PodOptions) transformRequests(req *rest.Request) {
	if !o.ServerPrint {
		return
	}
	req.SetHeader("Accept", strings.Join([]string{
		fmt.Sprintf("application/json;as=Table;v=%s;g=%s", metav1.SchemeGroupVersion.Version, metav1.GroupName),
		"application/json",
	}, ","))
}

// printNoResourcesFound handles output when there is no object found in any namespaces
func (o *PodOptions) printNoResourcesFound() {
	if !o.AllNamespaces {
		fmt.Fprintf(o.ErrOut, "No resources found in %s namespace.\n", o.Namespace)
	} else {
		fmt.Fprintln(o.ErrOut, "No resources found.")
	}
}
