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

package deployment

import (
	"context"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ctrlconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	"sigs.k8s.io/kueue/pkg/features"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

// +kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;list;watch;patch

var _ jobframework.JobReconcilerInterface = (*Reconciler)(nil)

// ReasonUnpausedByTemplateDrift is used for the event emitted when a
// Kueue-paused Deployment is unpaused because its pod template changed.
const ReasonUnpausedByTemplateDrift = "UnpausedByTemplateDrift"

type Reconciler struct {
	client   client.Client
	recorder events.EventRecorder
}

func NewReconciler(_ context.Context, client client.Client, _ client.FieldIndexer, recorder events.EventRecorder, _ ...jobframework.Option) (jobframework.JobReconcilerInterface, error) {
	return &Reconciler{
		client:   client,
		recorder: recorder,
	}, nil
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	if !features.Enabled(features.DeploymentParentSuspension) {
		return ctrl.Result{}, nil
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile Deployment for template drift")

	deploy := &appsv1.Deployment{}
	if err := r.client.Get(ctx, req.NamespacedName, deploy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if deploy.Annotations[ctrlconstants.PausedByKueueAnnotation] != "true" {
		return ctrl.Result{}, nil
	}

	drifted, err := r.templateDrifted(ctx, deploy)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !drifted {
		return ctrl.Result{}, nil
	}

	if err := clientutil.Patch(ctx, r.client, deploy, func() (bool, error) {
		delete(deploy.Annotations, ctrlconstants.PausedByKueueAnnotation)
		deploy.Spec.Paused = false
		return true, nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.recorder.Eventf(deploy, nil, corev1.EventTypeNormal, ReasonUnpausedByTemplateDrift, ReasonUnpausedByTemplateDrift,
		"Kueue unpaused the Deployment because its pod template changed")
	return ctrl.Result{}, nil
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if !features.Enabled(features.DeploymentParentSuspension) {
		// Don't register a cluster-wide Deployment watch for a
		// default-off alpha feature; the Reconcile check also guards
		// against the gate being disabled after setup.
		return nil
	}
	ctrl.Log.V(3).Info("Setting up Deployment reconciler for template drift detection")
	return ctrl.NewControllerManagedBy(mgr).
		For(&appsv1.Deployment{}).
		WithEventFilter(r).
		Complete(r)
}

// templateDrifted returns true when the Deployment's pod template differs from
// the latest ReplicaSet's template, indicating the user edited the template
// while the Deployment was Kueue-paused.
//
// The index used here is registered by the pod integration's SetupIndexes;
// this integration implicitly enables pod, so it is always available. It
// cannot live in this package — that would create an import cycle with the
// pod package.
func (r *Reconciler) templateDrifted(ctx context.Context, deploy *appsv1.Deployment) (bool, error) {
	var rsList appsv1.ReplicaSetList
	if err := r.client.List(ctx, &rsList,
		client.InNamespace(deploy.Namespace),
		client.MatchingFields{deploymentconstants.ReplicaSetControllerUIDIndexKey: string(deploy.UID)},
	); err != nil {
		return false, err
	}

	var latestRS *appsv1.ReplicaSet
	var latestRevision int64
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		rev := parseRevision(rs)
		if latestRS == nil || rev > latestRevision {
			latestRS = rs
			latestRevision = rev
		}
	}

	if latestRS == nil {
		return false, nil
	}

	return !equalIgnoreHash(deploy.Spec.Template, latestRS.Spec.Template), nil
}

// equalIgnoreHash compares two PodTemplateSpecs ignoring the pod-template-hash
// label that the Deployment controller adds to RS templates.
func equalIgnoreHash(template1, template2 corev1.PodTemplateSpec) bool {
	t1 := template1.DeepCopy()
	t2 := template2.DeepCopy()
	delete(t1.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	delete(t2.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return equality.Semantic.DeepEqual(t1, t2)
}

// parseRevision returns the ReplicaSet's rollout revision. The Deployment
// controller always stamps the annotation, so a ReplicaSet without it (or
// with a malformed value) sorts as the oldest.
func parseRevision(rs *appsv1.ReplicaSet) int64 {
	v, _ := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
	return v
}

var _ predicate.Predicate = (*Reconciler)(nil)

func (r *Reconciler) Generic(event.GenericEvent) bool {
	return false
}

func (r *Reconciler) Create(e event.CreateEvent) bool {
	return hasPausedByKueueAnnotation(e.Object)
}

func (r *Reconciler) Update(e event.UpdateEvent) bool {
	return hasPausedByKueueAnnotation(e.ObjectNew) || hasPausedByKueueAnnotation(e.ObjectOld)
}

func (r *Reconciler) Delete(event.DeleteEvent) bool {
	return false
}

func hasPausedByKueueAnnotation(obj client.Object) bool {
	deploy, ok := obj.(*appsv1.Deployment)
	if !ok {
		return false
	}
	return deploy.Annotations[ctrlconstants.PausedByKueueAnnotation] == "true"
}
