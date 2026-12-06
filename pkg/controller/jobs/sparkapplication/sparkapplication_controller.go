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

package sparkapplication

import (
	"context"
	"fmt"
	"maps"
	"slices"

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/equality"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

var (
	gvk = sparkv1beta2.GroupVersion.WithKind("SparkApplication")
)

const (
	FrameworkName      = "sparkoperator.k8s.io/sparkapplication"
	driverPodSetName   = "driver"
	executorPodSetName = "executor"

	// minSparkVersionForPodTemplates is the first Spark version supporting pod templates.
	minSparkVersionForPodTemplates = "3.0.0"
)

// The driver and executor PodSets are always present, in this order.
const (
	driverPodSetIndex   = 0
	executorPodSetIndex = 1
	podSetsCount        = 2
)

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:          SetupIndexes,
		NewJob:                NewJob,
		NewReconciler:         NewReconciler,
		SetupWebhook:          SetupWebhook,
		JobType:               &sparkv1beta2.SparkApplication{},
		AddToScheme:           sparkv1beta2.AddToScheme,
		CanSupportIntegration: CanSupportIntegration,
	})
}

// +kubebuilder:rbac:groups=sparkoperator.k8s.io,resources=sparkapplications,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=sparkoperator.k8s.io,resources=sparkapplications/finalizers,verbs=get;update

func NewJob() jobframework.GenericJob {
	return &SparkApplication{}
}

var NewReconciler = jobframework.NewGenericReconcilerFactory(NewJob,
	func(b *builder.Builder, _ client.Client) *builder.Builder {
		// PodsReady is taken from the executor pods, as the Spark Operator does not report
		// every executor in the SparkApplication status.
		return b.Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(executorPodToSparkApplication),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: executorPodChanged}))
	},
)

func executorPodToSparkApplication(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	appName := labels[sparkcommon.LabelSparkAppName]
	if labels[sparkcommon.LabelSparkRole] != sparkcommon.SparkRoleExecutor || appName == "" {
		return nil
	}
	return []reconcile.Request{{Namespace: obj.GetNamespace(), Name: appName}}
}

// executorPodChanged reports whether an executor pod changed what is counted from it: its phase,
// its readiness, or whether it is being deleted.
func executorPodChanged(e event.UpdateEvent) bool {
	oldPod, isOldPod := e.ObjectOld.(*corev1.Pod)
	newPod, isNewPod := e.ObjectNew.(*corev1.Pod)
	if !isOldPod || !isNewPod {
		return true
	}
	return oldPod.Status.Phase != newPod.Status.Phase ||
		podReady(oldPod) != podReady(newPod) ||
		(oldPod.DeletionTimestamp == nil) != (newPod.DeletionTimestamp == nil)
}

type SparkApplication sparkv1beta2.SparkApplication

var _ jobframework.GenericJob = (*SparkApplication)(nil)
var _ jobframework.JobWithCustomEquivalenceOptions = (*SparkApplication)(nil)

// CustomEquivalenceOptions preserves compatible running reservations across the
// change from role-only to template-aware init-container accounting.
// TODO(https://github.com/kubernetes-sigs/kueue/issues/20014): Revisit compatibility
// after two minor releases containing the fix, accounting for supported upgrade paths.
func (j *SparkApplication) CustomEquivalenceOptions(_ context.Context, _ client.Client, wl *kueue.Workload) []equality.ComparePodSetsOption {
	if !workload.HasQuotaReservation(wl) {
		return nil
	}
	// Stopped applications no longer need their previous reservation preserved.
	if j.IsSuspended() && !j.IsActive() {
		return nil
	}
	// The compatibility path expects one driver and one executor PodSet.
	if len(wl.Spec.PodSets) != podSetsCount {
		return nil
	}
	// A Workload built before template init containers were counted stores only
	// the role-level init containers for both driver and executor.
	roles := [...]*sparkv1beta2.SparkPodSpec{&j.Spec.Driver.SparkPodSpec, &j.Spec.Executor.SparkPodSpec}
	for i, role := range roles {
		stored := wl.Spec.PodSets[i].Template.Spec.InitContainers
		if !apiequality.Semantic.DeepEqual(stored, appendInitContainers(nil, role.InitContainers)) {
			return nil
		}
	}
	return []equality.ComparePodSetsOption{equality.WithIgnoreInitContainers()}
}

func (j *SparkApplication) Object() client.Object {
	return (*sparkv1beta2.SparkApplication)(j)
}

func (j *SparkApplication) IsSuspended() bool {
	return ptr.Deref(j.Spec.Suspend, false)
}

func (j *SparkApplication) IsActive() bool {
	return j.Status.AppState.State == sparkv1beta2.ApplicationStateRunning
}

func (j *SparkApplication) Suspend() {
	j.Spec.Suspend = new(true)
}

func (j *SparkApplication) GVK() schema.GroupVersionKind {
	return gvk
}

func (j *SparkApplication) PodLabelSelector() string {
	return fmt.Sprintf("%s=%s", sparkcommon.LabelSparkAppName, j.Name)
}

func (j *SparkApplication) PodSets(ctx context.Context, _ client.Client) ([]kueue.PodSet, error) {
	podSets := make([]kueue.PodSet, podSetsCount)

	setTopologyRequestToPodSetIfEnabled := func(podSet *kueue.PodSet, podTemplateSpec *corev1.PodTemplateSpec) error {
		if features.Enabled(features.TopologyAwareScheduling) {
			topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(
				&podTemplateSpec.ObjectMeta).Build()
			if err != nil {
				return err
			}
			podSet.TopologyRequest = topologyRequest
		}
		return nil
	}

	// driver
	driverPodTemplateSpec, err := j.buildDriverPodTemplateSpec()
	if err != nil {
		return nil, err
	}
	podSets[driverPodSetIndex] = kueue.PodSet{
		Name:     driverPodSetName,
		Template: *driverPodTemplateSpec,
		Count:    1,
	}

	if err := setTopologyRequestToPodSetIfEnabled(
		&podSets[driverPodSetIndex], driverPodTemplateSpec,
	); err != nil {
		return nil, err
	}

	// executors
	executorPodTemplateSpec, err := j.buildExecutorPodTemplateSpec()
	if err != nil {
		return nil, err
	}
	podSets[executorPodSetIndex] = kueue.PodSet{
		Name:     executorPodSetName,
		Template: *executorPodTemplateSpec,
		Count:    j.numInitialExecutors(),
	}

	if err := setTopologyRequestToPodSetIfEnabled(
		&podSets[executorPodSetIndex], executorPodTemplateSpec,
	); err != nil {
		return nil, err
	}

	return podSets, nil
}

func (j *SparkApplication) RunWithPodSetsInfo(ctx context.Context, _ client.Client, podSetsInfo []podset.PodSetInfo) error {
	if len(podSetsInfo) != podSetsCount {
		return podset.BadPodSetsInfoLenError(podSetsCount, len(podSetsInfo))
	}

	j.Spec.Suspend = new(false)

	origGlobalNodeSelector := maps.Clone(j.Spec.NodeSelector)

	mutatePodSetInfoFor := func(role string) error {
		var podSetInfo podset.PodSetInfo
		var nodeSelector map[string]string
		var sparkPodSpec *sparkv1beta2.SparkPodSpec

		switch role {
		case sparkcommon.SparkRoleDriver:
			podSetInfo = podSetsInfo[driverPodSetIndex]
			if j.Spec.Driver.Template == nil {
				j.Spec.Driver.Template = emptyDriverPodTemplateSpec.DeepCopy()
			}
			// spec.NodeSelector and spec.driver.nodeSelector is mutually exclusive
			nodeSelector = j.Spec.Driver.NodeSelector
			if origGlobalNodeSelector != nil {
				nodeSelector = maps.Clone(origGlobalNodeSelector)
			}
			sparkPodSpec = &j.Spec.Driver.SparkPodSpec
		case sparkcommon.SparkRoleExecutor:
			podSetInfo = podSetsInfo[executorPodSetIndex]
			sparkPodSpec = &j.Spec.Executor.SparkPodSpec
			if j.Spec.Executor.Template == nil {
				j.Spec.Executor.Template = emptyExecutorPodTemplateSpec.DeepCopy()
			}
			// spec.NodeSelector and spec.executor.nodeSelector is mutually exclusive
			nodeSelector = j.Spec.Executor.NodeSelector
			if origGlobalNodeSelector != nil {
				nodeSelector = maps.Clone(origGlobalNodeSelector)
			}
		default:
			return fmt.Errorf("unknown Spark role: %s", role)
		}

		sparkPodSetInfo := &podset.PodSetInfo{
			Annotations:     sparkPodSpec.Annotations,
			Labels:          sparkPodSpec.Labels,
			NodeSelector:    nodeSelector,
			Tolerations:     sparkPodSpec.Tolerations,
			SchedulingGates: sparkPodSpec.Template.Spec.SchedulingGates,
		}
		if err := sparkPodSetInfo.Merge(podSetInfo); err != nil {
			return err
		}
		sparkPodSpec.Annotations = sparkPodSetInfo.Annotations
		sparkPodSpec.Labels = sparkPodSetInfo.Labels
		sparkPodSpec.NodeSelector = sparkPodSetInfo.NodeSelector
		sparkPodSpec.Tolerations = sparkPodSetInfo.Tolerations
		sparkPodSpec.Template.Spec.SchedulingGates = sparkPodSetInfo.SchedulingGates
		return nil
	}

	if err := mutatePodSetInfoFor(sparkcommon.SparkRoleDriver); err != nil {
		return err
	}
	if err := mutatePodSetInfoFor(sparkcommon.SparkRoleExecutor); err != nil {
		return err
	}

	if origGlobalNodeSelector != nil {
		j.Spec.NodeSelector = nil
	}

	return nil
}

func (j *SparkApplication) RestorePodSetsInfo(ctx context.Context, podSetsInfo []podset.PodSetInfo) bool {
	if len(podSetsInfo) != podSetsCount {
		ctrl.LoggerFrom(ctx).V(1).Info(
			"Skipping pod set info restore because the pod set count does not match the admitted workload",
			"expectedCount", podSetsCount,
			"gotCount", len(podSetsInfo),
		)
		return false
	}

	hadGlobalNodeSelector := j.Spec.NodeSelector != nil

	restorePodSetsInfoFrom := func(role string) bool {
		var podSetInfo podset.PodSetInfo
		var sparkPodSpec *sparkv1beta2.SparkPodSpec
		var emptyPodTemplate *corev1.PodTemplateSpec
		var changed bool

		switch role {
		case sparkcommon.SparkRoleDriver:
			podSetInfo = podSetsInfo[driverPodSetIndex]
			sparkPodSpec = &j.Spec.Driver.SparkPodSpec
			emptyPodTemplate = emptyDriverPodTemplateSpec
		case sparkcommon.SparkRoleExecutor:
			podSetInfo = podSetsInfo[executorPodSetIndex]
			sparkPodSpec = &j.Spec.Executor.SparkPodSpec
			emptyPodTemplate = emptyExecutorPodTemplateSpec
		default:
			return false
		}

		if !maps.Equal(sparkPodSpec.Annotations, podSetInfo.Annotations) {
			sparkPodSpec.Annotations = maps.Clone(podSetInfo.Annotations)
			changed = true
		}
		if !maps.Equal(sparkPodSpec.Labels, podSetInfo.Labels) {
			sparkPodSpec.Labels = maps.Clone(podSetInfo.Labels)
			changed = true
		}
		if !maps.Equal(sparkPodSpec.NodeSelector, podSetInfo.NodeSelector) {
			sparkPodSpec.NodeSelector = maps.Clone(podSetInfo.NodeSelector)
			changed = true
		}
		// Toleration.TolerationSeconds is a pointer, so compare values, not addresses.
		if !apiequality.Semantic.DeepEqual(sparkPodSpec.Tolerations, podSetInfo.Tolerations) {
			sparkPodSpec.Tolerations = slices.Clone(podSetInfo.Tolerations)
			changed = true
		}
		if sparkPodSpec.Template == nil {
			sparkPodSpec.Template = emptyPodTemplate.DeepCopy()
		}
		if !slices.Equal(sparkPodSpec.Template.Spec.SchedulingGates, podSetInfo.SchedulingGates) {
			sparkPodSpec.Template.Spec.SchedulingGates = slices.Clone(podSetInfo.SchedulingGates)
			changed = true
		}

		if role == sparkcommon.SparkRoleExecutor {
			// An unset spec.executor.instances is counted as 0 executors, while the
			// CRD requires the field to be at least 1 when set. Restore 0 as unset,
			// otherwise the API server rejects the patch that suspends the job.
			if podSetInfo.Count == 0 {
				j.Spec.Executor.Instances = nil
			} else {
				j.Spec.Executor.Instances = new(podSetInfo.Count)
			}
		}

		return changed
	}

	driverChanged := restorePodSetsInfoFrom(sparkcommon.SparkRoleDriver)
	executorChanged := restorePodSetsInfoFrom(sparkcommon.SparkRoleExecutor)

	// Defensive: RunWithPodSetsInfo clears spec.nodeSelector, so this only
	// fires if the object was never admitted or was re-populated externally.
	if hadGlobalNodeSelector && j.Spec.NodeSelector != nil {
		j.Spec.NodeSelector = nil
		driverChanged = true
	}

	return driverChanged || executorChanged
}

func (j *SparkApplication) Finished(ctx context.Context) (message string, success, finished bool) {
	// SUBMISSION_FAILED is not terminal: depending on the restartPolicy, the
	// operator resubmits the application, and it moves the application to
	// FAILED once no retries are left.
	return j.Status.AppState.ErrorMessage,
		j.Status.AppState.State == sparkv1beta2.ApplicationStateCompleted,
		j.Status.AppState.State == sparkv1beta2.ApplicationStateCompleted ||
			j.Status.AppState.State == sparkv1beta2.ApplicationStateFailed
}

func (j *SparkApplication) PodsReady(ctx context.Context, c client.Client, _ ...jobframework.PodsReadyOption) bool {
	// Driver must be running.
	if j.Status.AppState.State != sparkv1beta2.ApplicationStateRunning {
		return false
	}
	// And enough executors must be ready: running and ready, and not being deleted.
	// AppState.State alone goes to Running as soon as the driver starts even if
	// executors are stuck (e.g. unschedulable), which would let the
	// waitForPodsReady timeout never fire on heterogeneous resource shortages.
	expected := int(ptr.Deref(j.Spec.Executor.Instances, 0))
	// When dynamic allocation is enabled, the actual number of executors can
	// fluctuate between minExecutors and maxExecutors. Use minExecutors as the
	// expected count since it's the guaranteed minimum. If minExecutors is
	// unset, use Spec.Executor.Instances as default.
	if j.Spec.DynamicAllocation != nil && j.Spec.DynamicAllocation.Enabled {
		expected = int(ptr.Deref(j.Spec.DynamicAllocation.MinExecutors, int32(expected)))
	}
	if expected == 0 {
		return true
	}
	ready, err := j.readyExecutors(ctx, c)
	if err != nil {
		ctrl.LoggerFrom(ctx).V(2).Info("Cannot count the ready executors", "error", err)
		return false
	}
	return ready >= expected
}

// readyExecutors counts the executor pods of the current submission that are running and ready,
// and not being deleted. It reads the pods rather than status.executorState, which the Spark
// Operator stops updating for executors whose ID passes its tracking limit, and whose COMPLETED
// entries are executors the application no longer has.
func (j *SparkApplication) readyExecutors(ctx context.Context, c client.Client) (int, error) {
	pods, err := j.listExecutorPods(ctx, c)
	if err != nil {
		return 0, err
	}
	var ready int
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil && podReady(pod) {
			ready++
		}
	}
	return ready, nil
}

func podReady(pod *corev1.Pod) bool {
	return utilpod.HasCondition(pod, &corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
}

// listExecutorPods lists the executor pods of the current submission.
func (j *SparkApplication) listExecutorPods(ctx context.Context, c client.Client) (*corev1.PodList, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(j.Namespace), client.MatchingLabels{
		sparkcommon.LabelSparkAppName: j.Name,
		sparkcommon.LabelSparkRole:    sparkcommon.SparkRoleExecutor,
		sparkcommon.LabelSubmissionID: j.Status.SubmissionID,
	}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	return &pods, nil
}

func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return jobframework.SetupWorkloadOwnerIndex(ctx, indexer, gvk)
}

func GetWorkloadNameForSparkApplication(sparkAppName string, sparkAppUID types.UID) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(sparkAppName, sparkAppUID, gvk)
}

func CanSupportIntegration(opts ...jobframework.Option) (bool, error) {
	if !features.Enabled(features.SparkApplicationIntegration) {
		return false, fmt.Errorf("%s integration is alpha feature. please enable %s featuregate", FrameworkName, features.SparkApplicationIntegration)
	}
	return true, nil
}

func fromObject(o runtime.Object) *SparkApplication {
	return (*SparkApplication)(o.(*sparkv1beta2.SparkApplication))
}
