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

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/duration"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/utils/clock"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	visibility "sigs.k8s.io/kueue/apis/visibility/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

const crdTypeMaxLength = 40

type listWorkloadResources struct {
	localQueues               map[string]*kueue.LocalQueue
	pendingWorkloads          map[workload.Reference]*visibility.PendingWorkload
	pendingWorkloadsSummaries map[kueue.ClusterQueueReference]*visibility.PendingWorkloadsSummary
	apiResourceLists          map[string]*metav1.APIResourceList
	// warnedForbiddenVisibility is listing-scoped so a Forbidden warning is
	// printed only once across pages.
	warnedForbiddenVisibility bool
}

func newListWorkloadResources() *listWorkloadResources {
	return &listWorkloadResources{
		localQueues:               make(map[string]*kueue.LocalQueue),
		pendingWorkloads:          make(map[workload.Reference]*visibility.PendingWorkload),
		pendingWorkloadsSummaries: make(map[kueue.ClusterQueueReference]*visibility.PendingWorkloadsSummary),
		apiResourceLists:          make(map[string]*metav1.APIResourceList),
	}
}

type listWorkloadPrinter struct {
	clock        clock.Clock
	printOptions printers.PrintOptions
	resources    *listWorkloadResources
}

var _ printers.ResourcePrinter = (*listWorkloadPrinter)(nil)

func (p *listWorkloadPrinter) PrintObj(obj runtime.Object, out io.Writer) error {
	printer := printers.NewTablePrinter(p.printOptions)

	list, ok := obj.(*kueue.WorkloadList)
	if !ok {
		return errors.New("invalid object type")
	}

	table := &metav1.Table{
		ColumnDefinitions: []metav1.TableColumnDefinition{
			{Name: "Name", Type: "string", Format: "name"},
			{Name: "Job Type", Type: "string"},
			{Name: "Job Name", Type: "string"},
			{Name: "LocalQueue", Type: "string"},
			{Name: "ClusterQueue", Type: "string"},
			{Name: "Status", Type: "string"},
			{Name: "Position in Queue", Type: "string"},
			{Name: "Exec Time", Type: "string"},
			{Name: "Age", Type: "string"},
		},
		Rows: p.printWorkloadList(list),
	}

	return printer.PrintObj(table, out)
}

func (p *listWorkloadPrinter) WithNamespace(f bool) *listWorkloadPrinter {
	p.printOptions.WithNamespace = f
	return p
}

func (p *listWorkloadPrinter) WithHeaders(f bool) *listWorkloadPrinter {
	p.printOptions.NoHeaders = !f
	return p
}

func (p *listWorkloadPrinter) WithResources(r *listWorkloadResources) *listWorkloadPrinter {
	if r == nil {
		r = newListWorkloadResources()
	}
	p.resources = r
	return p
}

func (p *listWorkloadPrinter) WithClock(c clock.Clock) *listWorkloadPrinter {
	p.clock = c
	return p
}

func newWorkloadTablePrinter() *listWorkloadPrinter {
	return &listWorkloadPrinter{
		clock:     clock.RealClock{},
		resources: newListWorkloadResources(),
	}
}

func (p *listWorkloadPrinter) printWorkloadList(list *kueue.WorkloadList) []metav1.TableRow {
	rows := make([]metav1.TableRow, len(list.Items))
	for index := range list.Items {
		rows[index] = p.printWorkload(&list.Items[index])
	}
	return rows
}

func (p *listWorkloadPrinter) printWorkload(wl *kueue.Workload) metav1.TableRow {
	row := metav1.TableRow{
		Object: runtime.RawExtension{Object: wl},
	}

	clusterQueueName := string(clusterQueueNameForWorkload(wl, p.resources.localQueues))

	var positionInQueue string
	if pendingWorkload, ok := p.resources.pendingWorkloads[workload.Key(wl)]; ok {
		positionInQueue = fmt.Sprintf("%d", pendingWorkload.PositionInLocalQueue)
	}

	var execTime string
	if admittedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted); admittedCond != nil &&
		admittedCond.Status == metav1.ConditionTrue {
		finishedTime := p.clock.Now()

		if finishedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished); finishedCond != nil &&
			finishedCond.Status == metav1.ConditionTrue {
			finishedTime = finishedCond.LastTransitionTime.Time
		}

		execTime = duration.HumanDuration(finishedTime.Sub(admittedCond.LastTransitionTime.Time))
	}

	row.Cells = []any{
		wl.Name,
		strings.Join(p.crdTypes(wl), ", "),
		strings.Join(p.crdNames(wl), ", "),
		wl.Spec.QueueName,
		clusterQueueName,
		strings.ToUpper(workload.Status(wl)),
		positionInQueue,
		execTime,
		duration.HumanDuration(p.clock.Since(wl.CreationTimestamp.Time)),
	}

	return row
}

func (p *listWorkloadPrinter) crdTypes(wl *kueue.Workload) []string {
	crdTypes := sets.New[string]()

	for _, ref := range wl.OwnerReferences {
		var apiResource *metav1.APIResource

		if resourceList := p.resources.apiResourceLists[ref.APIVersion]; resourceList != nil {
			for _, r := range resourceList.APIResources {
				if r.Kind == ref.Kind && len(r.SingularName) > 0 {
					apiResource = &r
					break
				}
			}
		}

		if apiResource != nil {
			// Discovery leaves APIResource.Group empty except for subresources,
			// so take the group from the owner's apiVersion.
			crdTypes.Insert(p.apiResourceType(apiResource, schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).Group))
		}
	}

	return sets.List(crdTypes)
}

func (p *listWorkloadPrinter) crdNames(wl *kueue.Workload) []string {
	crdNames := sets.New[string]()

	for _, ref := range wl.OwnerReferences {
		crdNames.Insert(ref.Name)
	}

	return sets.List(crdNames)
}

func (p *listWorkloadPrinter) apiResourceType(resource *metav1.APIResource, resourceGroup string) string {
	crdTypeParts := make([]string, 0, 2)

	if len(resource.SingularName) > 0 {
		crdTypeParts = append(crdTypeParts, resource.SingularName)
	}

	if len(resourceGroup) > 0 {
		crdTypeParts = append(crdTypeParts, resourceGroup)
	}

	crdType := strings.Join(crdTypeParts, ".")
	if len(crdType) > crdTypeMaxLength {
		crdType = fmt.Sprintf("%s...", crdType[:crdTypeMaxLength])
	}

	return crdType
}
