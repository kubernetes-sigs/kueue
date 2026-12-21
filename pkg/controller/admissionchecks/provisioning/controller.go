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

package provisioning

import (
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/api"
	equalityutil "sigs.k8s.io/kueue/pkg/util/equality"
	utilresource "sigs.k8s.io/kueue/pkg/util/resource"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utilstrings "sigs.k8s.io/kueue/pkg/util/strings"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	objNameHashLength = 5
	// 253 is the maximal length for a CRD name. We need to subtract one for '-', and the hash length.
	objNameMaxPrefixLength = 252 - objNameHashLength
	// attempt is int32; reserve enough digits so prefix+attempt stays within 253.
	provisioningRequestAttemptMaxDigits = 10
	podTemplatesPrefix                  = "ppt"
)

var (
	errInconsistentPodSetAssignments = errors.New("inconsistent podSet assignments")
	errUnknownPodTemplate            = errors.New("no podSet is named after the PodTemplate")
)

var (
	realClock = clock.RealClock{}
)

type provisioningConfigHelper = admissioncheck.ConfigHelper[*kueue.ProvisioningRequestConfig, kueue.ProvisioningRequestConfig]

func newProvisioningConfigHelper(c client.Client) (*provisioningConfigHelper, error) {
	return admissioncheck.NewConfigHelper[*kueue.ProvisioningRequestConfig](c)
}

type Controller struct {
	client      client.Client
	record      events.EventRecorder
	helper      *provisioningConfigHelper
	clock       clock.Clock
	roleTracker *roletracker.RoleTracker
}

type workloadInfo struct {
	checkStates []kueue.AdmissionCheckState
}

var _ reconcile.Reconciler = (*Controller)(nil)

// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups="",resources=podtemplates,verbs=get;list;watch;create;delete;update
// +kubebuilder:rbac:groups=autoscaling.x-k8s.io,resources=provisioningrequests,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling.x-k8s.io,resources=provisioningrequests/status,verbs=get
// +kubebuilder:rbac:groups=autoscaling.x-k8s.io,resources=provisioningrequests/finalizers,verbs=get;update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=admissionchecks,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=provisioningrequestconfigs,verbs=get;list;watch

func NewController(client client.Client, record events.EventRecorder, roleTracker *roletracker.RoleTracker) (*Controller, error) {
	helper, err := newProvisioningConfigHelper(client)
	if err != nil {
		return nil, err
	}
	return &Controller{
		client:      client,
		record:      record,
		helper:      helper,
		clock:       realClock,
		roleTracker: roleTracker,
	}, nil
}

// Reconcile performs a full reconciliation for the object referred to by the Request.
// The Controller will requeue the Request to be processed again if an error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.
func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	wl := &kueue.Workload{}

	err := c.client.Get(ctx, req.NamespacedName, wl)
	if err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile Workload")

	isFinished := workload.IsFinished(wl)
	isEvicted := workload.IsEvicted(wl)
	if !workload.HasQuotaReservation(wl) && !isFinished && !isEvicted {
		return reconcile.Result{}, nil
	}

	provReqs := &autoscaling.ProvisioningRequestList{}
	if err := c.client.List(ctx, provReqs, client.InNamespace(wl.Namespace), client.MatchingFields{RequestsOwnedByWorkloadKey: wl.Name}); client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}

	if isFinished || (isEvicted && features.Enabled(features.CleanupProvisioningRequestsOnEviction)) {
		err = c.deleteUnusedProvisioningRequests(ctx, provReqs.Items, determineProvisioningRequestsToKeep(wl, provReqs.Items))
		if err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, nil
	}
	if isEvicted {
		return reconcile.Result{}, nil
	}

	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsParent(wl) {
		// The Variants own the ProvisioningRequests, the Parent only mirrors the admission checks of the admitted Variant.
		// The cleanup above still runs for Parents, in case one owned requests from before it became a Parent.
		return reconcile.Result{}, nil
	}

	// get the lists of relevant checks
	relevantChecks, err := admissioncheck.FilterForController(ctx, c.client, wl.Status.AdmissionChecks, kueue.ProvisioningRequestControllerName)
	if err != nil {
		return reconcile.Result{}, err
	}

	checkConfig := make(map[kueue.AdmissionCheckReference]*kueue.ProvisioningRequestConfig, len(relevantChecks))
	for _, checkName := range relevantChecks {
		prc, err := c.helper.ConfigForAdmissionCheck(ctx, checkName)
		if client.IgnoreNotFound(err) != nil {
			return reconcile.Result{}, err
		}
		checkConfig[checkName] = prc
	}

	activeOrLastPRForChecks, err := c.activeOrLastPRForChecks(ctx, wl, checkConfig, provReqs.Items)
	if err != nil {
		return reconcile.Result{}, err
	}

	wlInfo := workloadInfo{
		checkStates: make([]kueue.AdmissionCheckState, 0),
	}
	err = c.syncCheckStates(ctx, wl, &wlInfo, checkConfig, activeOrLastPRForChecks)
	if err != nil {
		return reconcile.Result{}, err
	}

	err = c.deleteUnusedProvisioningRequests(ctx, provReqs.Items, requestNames(activeOrLastPRForChecks))
	if err != nil {
		return reconcile.Result{}, err
	}

	err = c.syncOwnedProvisionRequest(ctx, wl, &wlInfo, checkConfig, activeOrLastPRForChecks)
	if err != nil {
		// this can also delete unneeded checks
		return reconcile.Result{}, fmt.Errorf("syncing owned ProvisioningRequests: %w", err)
	}

	return reconcile.Result{}, nil
}

// activeOrLastPRForChecks returns, for each check, the owned request with the
// highest attempt that the check still uses. The other owned requests are deleted.
func (c *Controller) activeOrLastPRForChecks(
	ctx context.Context,
	wl *kueue.Workload,
	checkConfig map[kueue.AdmissionCheckReference]*kueue.ProvisioningRequestConfig,
	ownedPRs []autoscaling.ProvisioningRequest,
) (map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest, error) {
	activeOrLastPRForChecks := make(map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest)
	log := ctrl.LoggerFrom(ctx)
	for checkName, prc := range checkConfig {
		// The Ready or Rejected check of an admitted workload keeps its latest
		// request even when the config is missing or no longer matches it.
		keepLatest := isSettledCheckOfAdmittedWorkload(wl, checkName)
		if prc == nil && !keepLatest {
			continue
		}
		var reqNeeded bool
		if !keepLatest {
			var err error
			if reqNeeded, err = c.reqIsNeeded(ctx, wl, prc); err != nil {
				return nil, err
			}
		}
		for i := range ownedPRs {
			req := &ownedPRs[i]
			// PRs relevant for the admission check
			if slices.ContainsFunc(req.OwnerReferences, func(owner metav1.OwnerReference) bool {
				return owner.UID == wl.UID
			}) && matchesWorkloadAndCheck(req, wl.Name, checkName) {
				if keepLatest || (reqNeeded && provReqSyncedWithConfig(wl, req, prc)) {
					currPr, exists := activeOrLastPRForChecks[checkName]
					if !exists || getAttempt(log, currPr, wl.Name, checkName) < getAttempt(log, req, wl.Name, checkName) {
						activeOrLastPRForChecks[checkName] = req
					}
				}
			}
		}
	}
	return activeOrLastPRForChecks, nil
}

// isSettledCheckOfAdmittedWorkload reports whether checkName is Ready or Rejected
// on an admitted wl. Such a workload runs on the capacity the check provisioned, so
// the check keeps its request when its config is missing or changed. The check
// still follows that request: revoked capacity moves a Ready check to Rejected,
// and a Rejected check stays Rejected until the workload is evicted.
func isSettledCheckOfAdmittedWorkload(wl *kueue.Workload, checkName kueue.AdmissionCheckReference) bool {
	ac := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, checkName)
	return ac != nil && (ac.State == kueue.CheckStateReady || ac.State == kueue.CheckStateRejected) && workload.IsAdmitted(wl)
}

// deleteUnusedProvisioningRequests deletes every owned request whose name is not in keep.
func (c *Controller) deleteUnusedProvisioningRequests(
	ctx context.Context,
	ownedPRs []autoscaling.ProvisioningRequest,
	keep sets.Set[string],
) error {
	log := ctrl.LoggerFrom(ctx)
	for i := range ownedPRs {
		req := &ownedPRs[i]
		if keep.Has(req.Name) {
			continue
		}
		if err := c.client.Delete(ctx, req, client.Preconditions{UID: &req.UID}); client.IgnoreNotFound(err) != nil {
			log.Error(err, "Failed to delete ProvisioningRequest", "provisioningRequest", klog.KObj(req))
			return fmt.Errorf("deleting ProvisioningRequest %s: %w", klog.KObj(req), err)
		}
	}
	return nil
}

func requestNames(prs map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest) sets.Set[string] {
	names := sets.New[string]()
	for _, pr := range prs {
		names.Insert(pr.Name)
	}
	return names
}

// requestNamesForLiveRequests returns the names of the requests whose booking
// the autoscaler still honours (see hasLiveBooking).
func requestNamesForLiveRequests(prs []autoscaling.ProvisioningRequest) sets.Set[string] {
	live := sets.New[string]()
	for i := range prs {
		if hasLiveBooking(&prs[i]) {
			live.Insert(prs[i].Name)
		}
	}
	return live
}

// determineProvisioningRequestsToKeep returns the names of the requests of a
// finished or evicted workload that must survive cleanup. Only a replaced,
// admitted, elastic slice keeps any: pods ungated by it stay bound to its
// requests (see refreshPodAdmission in the elastic job ungater) and the
// autoscaler only schedules them onto capacity booked by those requests, so a
// request stays alive while its booking is still honoured and nodes it already
// triggered can come up and be used. The autoscaler ends the booking on its
// own and the resulting status update brings the workload back through
// Reconcile to delete it.
//
// Only an admitted slice has pods bound to its requests. A slice replaced
// before admission (quota reserved, another check still pending) is not the
// base the next slice's increment is computed from, so keeping its request
// would book that capacity twice.
func determineProvisioningRequestsToKeep(wl *kueue.Workload, prs []autoscaling.ProvisioningRequest) sets.Set[string] {
	if !workloadslicing.IsReplaced(wl.Status) || !workload.IsAdmitted(wl) || !workloadslicing.IsEnabledForProvisioningRequests(wl) {
		return nil
	}
	return requestNamesForLiveRequests(prs)
}

func (c *Controller) syncOwnedProvisionRequest(
	ctx context.Context,
	wl *kueue.Workload,
	wlInfo *workloadInfo,
	checkConfig map[kueue.AdmissionCheckReference]*kueue.ProvisioningRequestConfig,
	activeOrLastPRForChecks map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest,
) error {
	log := ctrl.LoggerFrom(ctx)
	for checkName, prc := range checkConfig {
		if prc == nil {
			// the check is not active
			continue
		}
		reqNeeded, err := c.reqIsNeeded(ctx, wl, prc)
		if err != nil {
			return err
		}
		if !reqNeeded {
			continue
		}
		ac := admissioncheck.FindAdmissionCheck(wlInfo.checkStates, checkName)
		req := activeOrLastPRForChecks[checkName]
		if attempt, create := nextProvisioningRequestAttempt(log, wl, checkName, ac, req); create {
			requestName := ProvisioningRequestName(wl.Name, checkName, attempt)
			log.V(4).Info("Creating ProvisioningRequest", "provisioningRequest", klog.KRef(wl.Namespace, requestName), "attempt", attempt)
			podSets, err := c.ensurePodTemplates(ctx, wl, ac, prc, requestName)
			if err != nil {
				return err
			}
			req, err = c.createProvisioningRequest(ctx, wl, ac, prc, requestName, podSets)
			if err != nil {
				return err
			}
			// The cache may not have the new PodTemplates yet, so transfer ownership
			// using the created objects directly.
			for _, ps := range podSets {
				if err := c.transferPodTemplateOwnership(ctx, wl, req, ps.template); err != nil {
					return err
				}
			}
			continue
		}
		if req != nil {
			if err := c.syncProvisionRequestsPodTemplates(ctx, wl, req); err != nil {
				return err
			}
		}
	}
	return nil
}

func nextProvisioningRequestAttempt(
	log logr.Logger,
	wl *kueue.Workload,
	checkName kueue.AdmissionCheckReference,
	ac *kueue.AdmissionCheckState,
	req *autoscaling.ProvisioningRequest,
) (int32, bool) {
	if ac != nil && ac.State != kueue.CheckStatePending {
		// Skip creating new ProvReqs for non-Pending checks (Ready done; Retry/Rejected wait for eviction).
		log.V(3).Info("Skip creating ProvReq for admission check which is not Pending", "admissionCheck", klog.KRef("", string(checkName)), "state", ac.State)
		return 0, false
	}
	if req == nil {
		attempt := int32(1)
		if ac != nil {
			// When cleanup deleted the previous ProvisioningRequest, the Workload
			// admission check keeps the retry count needed to name the next attempt.
			attempt = ptr.Deref(ac.RetryCount, 0) + 1
		}
		return attempt, true
	}
	// if the workload is Admitted we don't want to retry on BookingExpired
	if (isFailed(req) || (isBookingExpired(req) && !workload.IsAdmitted(wl))) &&
		ac != nil {
		return getAttempt(log, req, wl.Name, checkName) + 1, true
	}
	return 0, false
}

type provReqPodSet struct {
	template *corev1.PodTemplate
	count    int32
}

func (c *Controller) ensurePodTemplates(
	ctx context.Context,
	wl *kueue.Workload,
	ac *kueue.AdmissionCheckState,
	prc *kueue.ProvisioningRequestConfig,
	requestName string,
) ([]provReqPodSet, error) {
	mergedPodSets, err := c.mergePodSets(ctx, wl, &prc.Spec)
	if err != nil {
		msg := fmt.Sprintf("Error merging PodSets: %v", err)
		return nil, c.handleError(ctx, wl, ac, nil, msg, err)
	}

	podSets := make([]provReqPodSet, 0, len(mergedPodSets))
	for _, mergedPodSet := range mergedPodSets {
		ptName := getProvisioningRequestPodTemplateName(requestName, mergedPodSet.Name)
		pt, err := c.ensurePodTemplate(ctx, wl, ac, ptName, mergedPodSet)
		if err != nil {
			return nil, err
		}
		podSets = append(podSets, provReqPodSet{
			template: pt,
			count:    mergedPodSet.Count,
		})
	}
	return podSets, nil
}

func (c *Controller) createProvisioningRequest(
	ctx context.Context,
	wl *kueue.Workload,
	ac *kueue.AdmissionCheckState,
	prc *kueue.ProvisioningRequestConfig,
	requestName string,
	podSets []provReqPodSet,
) (*autoscaling.ProvisioningRequest, error) {
	req := &autoscaling.ProvisioningRequest{
		Name:      requestName,
		Namespace: wl.Namespace,
		Labels: map[string]string{
			constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue,
		},
		Spec: autoscaling.ProvisioningRequestSpec{
			ProvisioningClassName: prc.Spec.ProvisioningClassName,
			Parameters:            provReqParameters(wl, prc),
			PodSets:               make([]autoscaling.PodSet, 0, len(podSets)),
		},
	}

	for _, ps := range podSets {
		req.Spec.PodSets = append(req.Spec.PodSets, autoscaling.PodSet{
			PodTemplateRef: autoscaling.Reference{
				Name: ps.template.Name,
			},
			Count: ps.count,
		})
	}

	if err := ctrl.SetControllerReference(wl, req, c.client.Scheme()); err != nil {
		return nil, err
	}

	if err := c.client.Create(ctx, req); err != nil {
		msg := fmt.Sprintf("Error creating ProvisioningRequest %q: %v", requestName, err)
		return nil, c.handleError(ctx, wl, ac, req, msg, err)
	}
	c.record.Eventf(wl, nil, corev1.EventTypeNormal, "ProvisioningRequestCreated", "Created", "Created ProvisioningRequest: %q", req.Name)
	return req, nil
}

func (c *Controller) ensurePodTemplate(
	ctx context.Context,
	wl *kueue.Workload,
	ac *kueue.AdmissionCheckState,
	ptName string,
	mergedPodSet MergedPodSet,
) (*corev1.PodTemplate, error) {
	log := ctrl.LoggerFrom(ctx)
	desired, err := c.buildPodTemplate(ctx, wl, ptName, mergedPodSet.PodSet, mergedPodSet.PodSetAssignment)
	if err != nil {
		msg := fmt.Sprintf("Error building PodTemplate %q: %v", ptName, err)
		return nil, c.handleError(ctx, wl, ac, nil, msg, err)
	}

	existing := &corev1.PodTemplate{}
	err = c.client.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if client.IgnoreNotFound(err) != nil {
		msg := fmt.Sprintf("Error getting PodTemplate %q: %v", ptName, err)
		return nil, c.handleError(ctx, wl, ac, nil, msg, err)
	}
	switch {
	case apierrors.IsNotFound(err):
		if err := c.client.Create(ctx, desired); err != nil {
			msg := fmt.Sprintf("Error creating PodTemplate %q: %v", ptName, err)
			return nil, c.handleError(ctx, wl, ac, desired, msg, err)
		}
		log.V(3).Info("Created PodTemplate", "podTemplate", klog.KObj(desired))
		return desired, nil
	case podTemplateMatches(existing, desired, wl):
		// Spec matches (including scheduling fields) and no foreign controller owns it.
		log.V(5).Info("PodTemplate already up to date, skipping update", "podTemplate", klog.KObj(desired))
		return existing, nil
	default:
		// Divergent PodTemplate at the deterministic name. Replace it with
		// Kueue-derived contents so the ProvisioningRequest never adopts
		// foreign/stale specs. Do not Retry the admission check: leftover
		// templates from a prior admission (e.g. after preemption onto another
		// flavor) share this name, and Retry would block re-admission. A
		// recreate that races the still-finalizing Delete returns the error;
		// controller-runtime reconciles again with backoff.
		if features.Enabled(features.EnforceProvisioningPodTemplateContents) {
			if err := c.client.Delete(ctx, existing); client.IgnoreNotFound(err) != nil {
				msg := fmt.Sprintf("Error deleting divergent PodTemplate %q: %v", ptName, err)
				return nil, c.handleError(ctx, wl, ac, existing, msg, err)
			}
			if err := c.client.Create(ctx, desired); err != nil {
				msg := fmt.Sprintf("Error recreating PodTemplate %q: %v", ptName, err)
				return nil, c.handleError(ctx, wl, ac, desired, msg, err)
			}
			log.V(3).Info("Replaced divergent PodTemplate", "podTemplate", klog.KObj(desired))
			return desired, nil
		}
		log.V(3).Info("PodTemplate differs but EnforceProvisioningPodTemplateContents is disabled; reusing existing", "podTemplate", klog.KObj(existing))
		return existing, nil
	}
}

func podTemplateMatches(existing, desired *corev1.PodTemplate, wl *kueue.Workload) bool {
	return equalityutil.ComparePodTemplate(&existing.Template.Spec, &desired.Template.Spec) &&
		equality.Semantic.DeepEqual(existing.Template.Spec.NodeSelector, desired.Template.Spec.NodeSelector) &&
		equality.Semantic.DeepEqual(existing.Template.Spec.Affinity, desired.Template.Spec.Affinity) &&
		(metav1.GetControllerOf(existing) == nil || metav1.IsControlledBy(existing, wl))
}

func (c *Controller) handleError(ctx context.Context, wl *kueue.Workload, ac *kueue.AdmissionCheckState, obj client.Object, msg string, err error) error {
	if apierrors.IsAlreadyExists(err) && c.isMissingInCache(ctx, obj) {
		// The object exists on the API server but not yet in the cache, so an earlier reconcile
		// created it and this one raced it. The message set below would outlive the state it
		// describes: it stays on the admission check until another update replaces it, and every
		// event built from that check appends it, up to the one reporting why a Workload was
		// deactivated. Report nothing and leave the error to the caller.
		ctrl.LoggerFrom(ctx).V(3).Info("Object already exists but is not in the cache yet, not recording the error", "reason", msg)
		return err
	}
	c.record.Eventf(wl, nil, corev1.EventTypeWarning, "FailedCreate", "FailedCreate", api.TruncateEventMessage(msg))
	patchErr := workloadpatching.PatchStatus(ctx, c.client, wl, kueue.ProvisioningRequestControllerName, func(wl *kueue.Workload) (bool, error) {
		ac.Message = api.TruncateConditionMessage(msg)
		ac.LastTransitionTime = metav1.NewTime(c.clock.Now())
		return workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, *ac, c.clock), nil
	})
	return errors.Join(err, patchErr)
}

// isMissingInCache reports whether the object is absent from the cache. Paired with an
// AlreadyExists from the API server it means the cache has not observed an object an earlier
// reconcile created. Anything the cache can already see is left to the caller to report, since
// there is no evidence that retrying resolves it. The object doubles as the target of the Get.
func (c *Controller) isMissingInCache(ctx context.Context, obj client.Object) bool {
	return apierrors.IsNotFound(c.client.Get(ctx, client.ObjectKeyFromObject(obj), obj))
}

// buildPodTemplate derives a PodTemplate from the Workload PodSet and admission assignment.
func (c *Controller) buildPodTemplate(ctx context.Context, wl *kueue.Workload, name string, ps *kueue.PodSet, psa *kueue.PodSetAssignment) (*corev1.PodTemplate, error) {
	newPt := &corev1.PodTemplate{
		Name:      name,
		Namespace: wl.Namespace,
		Labels: map[string]string{
			constants.ManagedByKueueLabelKey: constants.ManagedByKueueLabelValue,
		},
		// Deep-copy: podset.Merge mutates in place and ps.Template aliases wl.Spec.PodSets.
		Template: *ps.Template.DeepCopy(),
	}
	// PodTemplates forbid ephemeral containers, and they request no resources.
	newPt.Template.Spec.EphemeralContainers = nil
	sanitizeProvisioningRequestPodTemplate(&newPt.Template, wl)
	addPlaceholderVolumes(&newPt.Template.Spec, findDanglingVolumeMounts(&newPt.Template.Spec))
	dropUnbackedVolumeDevices(&newPt.Template.Spec)
	fillEmptyContainerImages(&newPt.Template.Spec)

	// set the controller reference to workload so that the template is not left orphaned
	// if the ProvisioningRequest creation fails. The ownership is later transferred to the
	// ProvisioningRequest.
	if err := ctrl.SetControllerReference(wl, newPt, c.client.Scheme()); err != nil {
		return nil, err
	}

	// apply the admission node selectors to the Template
	if err := applyPodSetAssignment(ctx, c.client, &newPt.Template, ps, psa); err != nil {
		return nil, err
	}

	// copy limits to requests if needed
	workload.UseLimitsAsMissingRequestsInPod(&newPt.Template.Spec)

	return newPt, nil
}

// findDanglingVolumeMounts returns the names of volumes that are mounted by containers but missing from spec.Volumes.
func findDanglingVolumeMounts(spec *corev1.PodSpec) []string {
	volumes := sets.New[string]()
	for _, v := range spec.Volumes {
		volumes.Insert(v.Name)
	}
	var names []string
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for _, c := range containers {
			for _, m := range c.VolumeMounts {
				if volumes.Has(m.Name) {
					continue
				}
				volumes.Insert(m.Name)
				names = append(names, m.Name)
			}
		}
	}
	return names
}

// addPlaceholderVolumes adds an emptyDir volume for each name. Controllers such as StatefulSet and
// LeaderWorkerSet (volumeClaimTemplates) and JobSet (volumeClaimPolicies) add those volumes only to the
// Pods they create, so the API server rejects a PodTemplate whose volumeMounts have no matching volume.
// The placeholder is optimistic: it does not model the real volume's storage or topology constraints.
// volumeDevices (block-mode claims) are handled by dropUnbackedVolumeDevices instead.
func addPlaceholderVolumes(spec *corev1.PodSpec, names []string) {
	for _, name := range names {
		spec.Volumes = append(spec.Volumes, corev1.Volume{Name: name, EmptyDir: &corev1.EmptyDirVolumeSource{}})
	}
}

// dropUnbackedVolumeDevices removes volumeDevices whose volume is not a PersistentVolumeClaim
// or Ephemeral volume, because the API server rejects them. StatefulSet and LeaderWorkerSet add
// block-mode volumeClaimTemplate volumes only to the Pods they create, and a placeholder claim
// would fail VolumeBinding in the cluster-autoscaler simulation.
// Like addPlaceholderVolumes, this is optimistic: it ignores the storage and topology
// constraints of the dropped devices.
func dropUnbackedVolumeDevices(spec *corev1.PodSpec) {
	blockVolumes := sets.New[string]()
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil || v.Ephemeral != nil {
			blockVolumes.Insert(v.Name)
		}
	}
	for _, containers := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range containers {
			containers[i].VolumeDevices = utilslices.Pick(containers[i].VolumeDevices, func(d *corev1.VolumeDevice) bool {
				return blockVolumes.Has(d.Name)
			})
		}
	}
}

// fillEmptyContainerImages sets a placeholder image on every container and
// init container without an image. The Ray integration mirrors the sidecars
// KubeRay injects into the head Pod (autoscaler, RayJob submitter) without an
// image, so the API server rejects the PodTemplate with "image: Required
// value". The PodTemplate is used only for scheduling simulation, so the image
// is never pulled. The Workload is not changed.
func fillEmptyContainerImages(spec *corev1.PodSpec) {
	for _, cs := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for i := range cs {
			if cs[i].Image == "" {
				cs[i].Image = placeholderImage
			}
		}
	}
}

// setAdmissionCheckRetry sets the admission check to Retry using the
// ProvisioningRequestConfig retry strategy (backoff + requeue state).
func setAdmissionCheckRetry(ac *kueue.AdmissionCheckState, prc *kueue.ProvisioningRequestConfig, clk clock.Clock) {
	ac.State = kueue.CheckStateRetry
	workload.UpdateAdmissionCheckRequeueState(ac,
		*prc.Spec.RetryStrategy.BackoffBaseSeconds,
		*prc.Spec.RetryStrategy.BackoffMaxSeconds,
		clk)
}

// sanitizeProvisioningRequestPodTemplate prepares an elastic Workload PodSet
// template for use as a ProvisioningRequest capacity simulation when elastic
// ProvisioningRequest support is enabled:
//   - drops stale Workload / WorkloadSlice / ProvisioningRequest annotations
//   - clears scheduling gates
//
// Cluster Autoscaler ignores gated pods for scale-up. Leaving the elastic gate
// on the PodTemplate can keep a PRQ Accepted indefinitely without Provisioned.
// Both changes stay behind the feature gates so non-elastic requests keep the
// PodSet template unchanged.
func sanitizeProvisioningRequestPodTemplate(template *corev1.PodTemplateSpec, wl *kueue.Workload) {
	if !workloadslicing.IsEnabledForProvisioningRequests(wl) {
		return
	}
	clearStaleAdmissionAnnotations(template)
	template.Spec.SchedulingGates = nil
}

// clearStaleAdmissionAnnotations removes metadata copied from an earlier
// admission. A ProvisioningRequest PodTemplate describes the capacity to
// provision; it must not consume a previous request or identify as a pod from
// a previous WorkloadSlice.
func clearStaleAdmissionAnnotations(template *corev1.PodTemplateSpec) {
	for _, key := range []string{
		autoscaling.ProvisioningRequestPodAnnotationKey,
		autoscaling.ProvisioningClassPodAnnotationKey,
		kueue.WorkloadAnnotation,
		kueue.WorkloadSliceNameAnnotation,
	} {
		delete(template.Annotations, key)
	}
}

func (c *Controller) syncProvisionRequestsPodTemplates(ctx context.Context, wl *kueue.Workload, request *autoscaling.ProvisioningRequest) error {
	for i := range request.Spec.PodSets {
		reqPS := &request.Spec.PodSets[i]

		pt := &corev1.PodTemplate{}
		ptKey := types.NamespacedName{
			Namespace: request.Namespace,
			Name:      reqPS.PodTemplateRef.Name,
		}
		err := c.client.Get(ctx, ptKey, pt)
		if client.IgnoreNotFound(err) != nil {
			return err
		}

		if err == nil {
			if err := c.transferPodTemplateOwnership(ctx, wl, request, pt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Controller) transferPodTemplateOwnership(ctx context.Context, wl *kueue.Workload, request *autoscaling.ProvisioningRequest, pt *corev1.PodTemplate) error {
	var shouldUpdate bool

	// transfer the ownership of the template to the ProvisioningRequest
	if metav1.IsControlledBy(pt, wl) {
		if err := controllerutil.RemoveControllerReference(wl, pt, c.client.Scheme()); err != nil {
			return err
		}
		shouldUpdate = true
	}

	if !metav1.IsControlledBy(pt, request) {
		if err := controllerutil.SetControllerReference(request, pt, c.client.Scheme()); err != nil {
			return err
		}
		shouldUpdate = true
	}

	if shouldUpdate {
		if err := c.client.Update(ctx, pt); err != nil {
			return err
		}
	}
	return nil
}

// reqIsNeeded reports whether wl needs a ProvisioningRequest for prc: some
// PodSet with a positive admitted count uses a managed resource, and, for an
// elastic slice, that count is not already covered by the latest admitted
// predecessor (elastic slices only request the increment).
func (c *Controller) reqIsNeeded(ctx context.Context, wl *kueue.Workload, prc *kueue.ProvisioningRequestConfig) (bool, error) {
	needed, err := hasManagedResources(wl, prc)
	if err != nil || !needed {
		return needed, err
	}
	previousCounts, err := c.previousSlicePodSetCounts(ctx, wl)
	if err != nil {
		return false, err
	}
	requested, err := requestedPodSets(ctx, wl, &prc.Spec, previousCounts)
	return len(requested) > 0, err
}

func hasManagedResources(wl *kueue.Workload, prc *kueue.ProvisioningRequestConfig) (bool, error) {
	psAssignments := utilslices.ToRefMap(wl.Status.Admission.PodSetAssignments, func(psa *kueue.PodSetAssignment) kueue.PodSetReference {
		return psa.Name
	})
	managedResources := sets.New(prc.Spec.ManagedResources...)
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]

		psa, err := managedPodSetAssignment(ps, psAssignments, managedResources)
		if err != nil {
			return false, err
		}
		if psa == nil {
			continue
		}

		if ptr.Deref(psa.Count, ps.Count) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func requiredPodSets(
	podSets []kueue.PodSet,
	psAssignments map[kueue.PodSetReference]*kueue.PodSetAssignment,
	resources []corev1.ResourceName,
) ([]kueue.PodSetReference, error) {
	resourcesSet := sets.New(resources...)
	users := make([]kueue.PodSetReference, 0, len(podSets))
	for i := range podSets {
		ps := &podSets[i]

		psa, err := managedPodSetAssignment(ps, psAssignments, resourcesSet)
		if err != nil {
			return nil, err
		}
		if psa == nil {
			continue
		}

		users = append(users, ps.Name)
	}
	return users, nil
}

func managedPodSetAssignment(
	ps *kueue.PodSet,
	psAssignments map[kueue.PodSetReference]*kueue.PodSetAssignment,
	managedResources sets.Set[corev1.ResourceName],
) (*kueue.PodSetAssignment, error) {
	if ps.Count <= 0 {
		return nil, nil
	}
	psa, found := psAssignments[ps.Name]
	var resourceUsage corev1.ResourceList
	if found {
		resourceUsage = psa.ResourceUsage
	}
	if managedResources.Len() > 0 &&
		!podUses(&ps.Template.Spec, resourceUsage, managedResources) {
		return nil, nil
	}
	if !found {
		return nil, fmt.Errorf("%w: missing assignment for PodSet %q", errInconsistentPodSetAssignments, ps.Name)
	}
	return psa, nil
}

// podUses reports whether the pod, or any of its containers or init
// containers, requests or limits a resource in resourceSet.
// It also matches resources with a non-zero quantity in resourceUsage, the
// PodSet's admitted usage, such as DRA logical resources.
func podUses(
	pod *corev1.PodSpec,
	resourceUsage corev1.ResourceList,
	resourceSet sets.Set[corev1.ResourceName],
) bool {
	if pod.Resources != nil && resourceRequirementsUseAny(pod.Resources, resourceSet) {
		return true
	}
	for name, quantity := range resourceUsage {
		if resourceSet.Has(name) && !quantity.IsZero() {
			return true
		}
	}
	for i := range pod.InitContainers {
		if resourceRequirementsUseAny(&pod.InitContainers[i].Resources, resourceSet) {
			return true
		}
	}
	for i := range pod.Containers {
		if resourceRequirementsUseAny(&pod.Containers[i].Resources, resourceSet) {
			return true
		}
	}
	return false
}

func resourceRequirementsUseAny(requirements *corev1.ResourceRequirements, resourceSet sets.Set[corev1.ResourceName]) bool {
	for r := range requirements.Requests {
		if resourceSet.Has(r) {
			return true
		}
	}
	for r := range requirements.Limits {
		if resourceSet.Has(r) {
			return true
		}
	}
	return false
}

// updateCheckMessage sets the message of the check, reporting whether it changed. An empty message
// is applied as well. Otherwise a message describing a previous state of the ProvisioningRequest
// would not only be misleading in the Workload status, it would also be appended to the events
// built from the check.
func updateCheckMessage(checkState *kueue.AdmissionCheckState, message string) bool {
	if checkState.Message == message {
		return false
	}
	checkState.Message = message
	return true
}

func updateCheckState(checkState *kueue.AdmissionCheckState, state kueue.CheckState) bool {
	if checkState.State == state {
		return false
	}
	checkState.State = state
	return true
}

func (wlInfo *workloadInfo) update(wl *kueue.Workload, c clock.Clock) {
	for _, check := range wl.Status.AdmissionChecks {
		workloadpatching.SetAdmissionCheckState(&wlInfo.checkStates, check, c)
	}
}

func (c *Controller) syncCheckStates(
	ctx context.Context, wl *kueue.Workload,
	wlInfo *workloadInfo,
	checkConfig map[kueue.AdmissionCheckReference]*kueue.ProvisioningRequestConfig,
	activeOrLastPRForChecks map[kueue.AdmissionCheckReference]*autoscaling.ProvisioningRequest,
) error {
	wlInfo.update(wl, c.clock)
	checksMap := utilslices.ToRefMap(wl.Status.AdmissionChecks, func(c *kueue.AdmissionCheckState) kueue.AdmissionCheckReference { return c.Name })
	recorderMessages := make([]string, 0, len(checkConfig))
	updated := false
	err := workloadpatching.PatchStatus(ctx, c.client, wl, kueue.ProvisioningRequestControllerName, func(wlPatch *kueue.Workload) (bool, error) {
		// Inside PatchStatus (Apply), we use BaseSSAWorkload() to create the patch.
		// This patch does not include wl.Status.AdmissionChecks, which leads to errors
		// in subsequent steps due to the missing field.
		// We should deep-copy the admission checks into wlPatch.
		// NOTE: Once WorkloadRequestUseMergePatch reaches GA, this deep copy can be removed.
		wlPatch.Status.AdmissionChecks = copyAdmissionChecks(wl.Status.AdmissionChecks)

		for check, prc := range checkConfig {
			checkState := *checksMap[check]
			checkUpdated, err := c.syncCheckState(ctx, wl, &checkState, prc, activeOrLastPRForChecks[check])
			if err != nil {
				return false, err
			}
			if !checkUpdated {
				// Returning would drop what the other checks stage in this patch.
				continue
			}
			updated = true

			existingCondition := admissioncheck.FindAdmissionCheck(wlPatch.Status.AdmissionChecks, checkState.Name)
			if message, changed := stateChangeMessage(existingCondition, &checkState); changed {
				recorderMessages = append(recorderMessages, message)
			}
			workloadpatching.SetAdmissionCheckState(&wlPatch.Status.AdmissionChecks, checkState, c.clock)
		}
		return updated, nil
	})
	if err != nil {
		return err
	}
	if updated {
		for i := range recorderMessages {
			c.record.Eventf(wl, nil, corev1.EventTypeNormal, "UpdatedAdmissionCheck", "UpdatedAdmissionCheck", api.TruncateEventMessage(recorderMessages[i]))
		}
	}
	wlInfo.update(wl, c.clock)
	return nil
}

func copyAdmissionChecks(checks []kueue.AdmissionCheckState) []kueue.AdmissionCheckState {
	copied := make([]kueue.AdmissionCheckState, len(checks))
	for i := range checks {
		copied[i] = *checks[i].DeepCopy()
	}
	return copied
}

// syncCheckState updates checkState for one admission check, reporting whether it changed.
// A check that needs a ProvisioningRequest which does not exist yet is left unchanged,
// unless the workload is already admitted.
func (c *Controller) syncCheckState(
	ctx context.Context, wl *kueue.Workload,
	checkState *kueue.AdmissionCheckState, prc *kueue.ProvisioningRequestConfig, pr *autoscaling.ProvisioningRequest,
) (bool, error) {
	// The request kept for the check of an admitted workload still reports
	// revoked capacity when its config is missing or no longer needs a request.
	keptForAdmitted := isSettledCheckOfAdmittedWorkload(wl, checkState.Name)
	if keptForAdmitted && pr != nil && isCapacityRevoked(pr) {
		return rejectRevokedCheck(wl, checkState, pr), nil
	}
	if prc == nil {
		if keptForAdmitted {
			return false, nil
		}
		// the check is not active
		updated := updateCheckState(checkState, kueue.CheckStatePending)
		return updateCheckMessage(checkState, CheckInactiveMessage) || updated, nil
	}

	reqNeeded, err := c.reqIsNeeded(ctx, wl, prc)
	if err != nil {
		return false, err
	}
	if !reqNeeded {
		if !updateCheckState(checkState, kueue.CheckStateReady) {
			return false, nil
		}
		checkState.Message = NoRequestNeeded
		checkState.PodSetUpdates = nil
		return true, nil
	}

	log := ctrl.LoggerFrom(ctx)
	if pr == nil {
		// Kueue adds a new check to admitted workloads too. Their pods already
		// run, and a failed request would evict them.
		if checkState.State == kueue.CheckStatePending && workload.IsAdmitted(wl) {
			checkState.State = kueue.CheckStateReady
			checkState.Message = AdmittedBeforeCheckMessage
			checkState.PodSetUpdates = nil
			return true, nil
		}
		log.V(4).Info("Skipping admission check without a ProvisioningRequest", "admissionCheck", klog.KRef("", string(checkState.Name)))
		return false, nil
	}
	return c.syncCheckStateFromPR(ctx, wl, checkState, prc, pr)
}

// syncCheckStateFromPR maps the conditions of the ProvisioningRequest to checkState,
// reporting whether it changed.
func (c *Controller) syncCheckStateFromPR(
	ctx context.Context, wl *kueue.Workload,
	checkState *kueue.AdmissionCheckState, prc *kueue.ProvisioningRequestConfig, pr *autoscaling.ProvisioningRequest,
) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(4).Info("Synchronizing admission check state based on provisioning request",
		"admissionCheck", klog.KRef("", string(checkState.Name)),
		"provisioningRequest", klog.KObj(pr),
		"failed", isFailed(pr),
		"provisioned", isProvisioned(pr),
		"accepted", isAccepted(pr),
		"bookingExpired", isBookingExpired(pr),
		"capacityRevoked", isCapacityRevoked(pr))
	switch {
	case isFailed(pr):
		return c.retryOrReject(log, wl, checkState, prc, pr, autoscaling.Failed, "Retrying after failure"), nil
	case isCapacityRevoked(pr):
		return rejectRevokedCheck(wl, checkState, pr), nil
	case isBookingExpired(pr):
		if workload.IsAdmitted(wl) {
			return false, nil
		}
		return c.retryOrReject(log, wl, checkState, prc, pr, autoscaling.BookingExpired, "Retrying after booking expired"), nil
	case isProvisioned(pr):
		if !updateCheckState(checkState, kueue.CheckStateReady) {
			return false, nil
		}
		psUpdates, err := c.podSetUpdates(ctx, wl, pr, prc)
		if err != nil {
			return false, err
		}
		// add the pod podSetUpdates
		checkState.PodSetUpdates = psUpdates
		// propagate the message from the provisioning request status into the workload
		// to change to the "successfully provisioned" message after provisioning
		updateCheckMessage(checkState, conditionMessage(pr, autoscaling.Provisioned))
		return true, nil
	case isAccepted(pr):
		provisionedCond := apimeta.FindStatusCondition(pr.Status.Conditions, autoscaling.Provisioned)
		if provisionedCond == nil {
			return false, nil
		}
		// propagate the ETA update from the provisioning request into the workload
		updated := updateCheckMessage(checkState, provisionedCond.Message)
		return updateCheckState(checkState, kueue.CheckStatePending) || updated, nil
	default:
		// Nothing to report until the autoscaler sets a condition, and whatever the
		// previous state left behind, notably a handleError message, no longer holds.
		updated := updateCheckMessage(checkState, "")
		return updateCheckState(checkState, kueue.CheckStatePending) || updated, nil
	}
}

// rejectRevokedCheck rejects checkState of an active, unfinished wl whose request
// reports revoked capacity, reporting whether it changed.
func rejectRevokedCheck(wl *kueue.Workload, checkState *kueue.AdmissionCheckState, pr *autoscaling.ProvisioningRequest) bool {
	if !workload.IsActive(wl) || workload.IsFinished(wl) {
		return false
	}
	// We mark the admission check as rejected to trigger workload deactivation.
	// This is needed to prevent replacement pods being stuck in the pending phase indefinitely
	// as the nodes are already deleted by Cluster Autoscaler.
	updated := updateCheckState(checkState, kueue.CheckStateRejected)
	return updateCheckMessage(checkState, conditionMessage(pr, autoscaling.CapacityRevoked)) || updated
}

// retryOrReject handles a ProvisioningRequest that ended with condType: the check is retried
// while the attempt is within the backoff limit, and rejected after that.
func (c *Controller) retryOrReject(
	log logr.Logger, wl *kueue.Workload,
	checkState *kueue.AdmissionCheckState, prc *kueue.ProvisioningRequestConfig, pr *autoscaling.ProvisioningRequest,
	condType, retryMessagePrefix string,
) bool {
	message := conditionMessage(pr, condType)
	attempt := getAttempt(log, pr, wl.Name, checkState.Name)
	if attempt > *prc.Spec.RetryStrategy.BackoffLimitCount {
		checkState.State = kueue.CheckStateRejected
		checkState.Message = message
		return true
	}

	updated := updateCheckMessage(checkState, fmt.Sprintf("%s: %s", retryMessagePrefix, message))
	if attempt > ptr.Deref(checkState.RetryCount, 0) {
		// We don't want to Retry on old ProvisioningRequests
		setAdmissionCheckRetry(checkState, prc, c.clock)
		return true
	}
	return updated
}

// stateChangeMessage describes the change from the existing check state to the new one,
// reporting false when the state did not change.
func stateChangeMessage(existing, checkState *kueue.AdmissionCheckState) (string, bool) {
	if existing == nil || existing.State == checkState.State {
		return "", false
	}
	message := fmt.Sprintf("Admission check %s updated state from %s to %s", checkState.Name, existing.State, checkState.State)
	if checkState.Message != "" {
		message += fmt.Sprintf(" with message: %s", checkState.Message)
	}
	return message, true
}

// conditionMessage returns the message of condType, or an empty string when that condition is absent.
func conditionMessage(pr *autoscaling.ProvisioningRequest, condType string) string {
	if cond := apimeta.FindStatusCondition(pr.Status.Conditions, condType); cond != nil {
		return cond.Message
	}
	return ""
}

// podSetUpdates returns an update for each PodSet that a PodTemplate of pr is
// named after, and for the PodSets merged into it when merging them again gives
// the count in pr and the PodTemplate pr was created with.
func (c *Controller) podSetUpdates(ctx context.Context, wl *kueue.Workload, pr *autoscaling.ProvisioningRequest, prc *kueue.ProvisioningRequestConfig) ([]kueue.PodSetUpdate, error) {
	log := ctrl.LoggerFrom(ctx)
	var mergedPodSets []MergedPodSet
	if prc.Spec.PodSetMergePolicy != nil {
		previousCounts, sameBaseline, err := c.requestBaseline(ctx, wl)
		if err != nil {
			return nil, err
		}
		if sameBaseline {
			// pr does not record which PodSets were merged into each PodTemplate, so merge the PodSets again.
			if mergedPodSets, err = mergePodSets(ctx, c.client, wl, &prc.Spec, previousCounts); err != nil {
				// Returning a permanent error, such as a flavor that now conflicts with a PodSet, would keep the check pending for good.
				if !podset.IsPermanent(err) {
					return nil, err
				}
				log.Error(err, "Failed to merge PodSets again, updating only the PodSets the PodTemplates are named after",
					"provisioningRequest", klog.KObj(pr))
			}
		}
	}
	groups := utilslices.ToMap(mergedPodSets, func(i int) (kueue.PodSetReference, *MergedPodSet) {
		return mergedPodSets[i].Name, &mergedPodSets[i]
	})
	podSets := wl.Spec.PodSets
	refMap := utilslices.ToMap(podSets, func(i int) (string, kueue.PodSetReference) {
		return getProvisioningRequestPodTemplateName(pr.Name, podSets[i].Name), podSets[i].Name
	})
	covered := sets.New[kueue.PodSetReference]()
	for _, ps := range pr.Spec.PodSets {
		name, ok := refMap[ps.PodTemplateRef.Name]
		if !ok {
			// The Workload's PodSets can change after pr is created, while no quota is reserved.
			return nil, fmt.Errorf("%w: %q", errUnknownPodTemplate, ps.PodTemplateRef.Name)
		}
		covered.Insert(name)
		// After podSetMergePolicy or a flavor changes, a group can hold PodSets that pr
		// counted under another PodTemplate, which usually changes the count of the group.
		group, found := groups[name]
		if !found || len(group.Names) < 2 || group.Count != ps.Count {
			continue
		}
		// A flavor can also change its node labels and keep the group and its count.
		sameTemplate, err := c.podTemplateUnchanged(ctx, wl, ps.PodTemplateRef.Name, group)
		if err != nil {
			return nil, err
		}
		if sameTemplate {
			covered.Insert(group.Names...)
		}
	}

	podSetUpdate := kueue.PodSetUpdate{
		Annotations: map[string]string{
			autoscaling.ProvisioningRequestPodAnnotationKey: pr.Name,
			autoscaling.ProvisioningClassPodAnnotationKey:   pr.Spec.ProvisioningClassName,
		},
	}
	if psUpdate := prc.Spec.PodSetUpdates; psUpdate != nil {
		podSetUpdate.NodeSelector = make(map[string]string, len(psUpdate.NodeSelector))
		for _, nodeSelector := range psUpdate.NodeSelector {
			value, ok := pr.Status.ProvisioningClassDetails[nodeSelector.ValueFromProvisioningClassDetail]
			if !ok {
				log.V(1).Info("Skipping node selector because its detail is missing from the ProvisioningClassDetails",
					"provisioningRequest", klog.KObj(pr), "detail", nodeSelector.ValueFromProvisioningClassDetail)
				continue
			}
			podSetUpdate.NodeSelector[nodeSelector.Key] = string(value)
		}
	}
	var updates []kueue.PodSetUpdate
	for i := range podSets {
		if covered.Has(podSets[i].Name) {
			update := *podSetUpdate.DeepCopy()
			update.Name = podSets[i].Name
			updates = append(updates, update)
		}
	}
	return updates, nil
}

// podTemplateUnchanged reports whether the stored PodTemplate templateName is still
// the one group gets, so the nodes provisioned for it suit every PodSet of group.
func (c *Controller) podTemplateUnchanged(ctx context.Context, wl *kueue.Workload, templateName string, group *MergedPodSet) (bool, error) {
	stored := &corev1.PodTemplate{}
	if err := c.client.Get(ctx, types.NamespacedName{Namespace: wl.Namespace, Name: templateName}, stored); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	desired, err := c.buildPodTemplate(ctx, wl, templateName, group.PodSet, group.PodSetAssignment)
	if err != nil {
		return false, err
	}
	if !equalityutil.CompareProvisioningPodTemplates(stored, desired) {
		ctrl.LoggerFrom(ctx).V(3).Info("PodTemplate changed since the request was created, updating only the PodSet it is named after",
			"podTemplate", klog.KObj(stored))
		return false, nil
	}
	return true, nil
}

type acHandler struct {
	client client.Client
}

var _ handler.EventHandler = (*acHandler)(nil)

func (a *acHandler) Create(ctx context.Context, event event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	ac, isAc := event.Object.(*kueue.AdmissionCheck)
	if !isAc {
		return
	}

	if ac.Spec.ControllerName == kueue.ProvisioningRequestControllerName {
		err := a.reconcileWorkloadsUsing(ctx, ac.Name, q)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to queue Workloads for AdmissionCheck create event", "admissionCheck", klog.KObj(ac))
		}
	}
}

func (a *acHandler) Update(ctx context.Context, event event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldAc, isOldAc := event.ObjectOld.(*kueue.AdmissionCheck)
	newAc, isNewAc := event.ObjectNew.(*kueue.AdmissionCheck)
	if !isNewAc || !isOldAc {
		return
	}

	if oldAc.Spec.ControllerName == kueue.ProvisioningRequestControllerName || newAc.Spec.ControllerName == kueue.ProvisioningRequestControllerName {
		err := a.reconcileWorkloadsUsing(ctx, oldAc.Name, q)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to queue Workloads for AdmissionCheck update event", "admissionCheck", klog.KObj(oldAc))
		}
	}
}

func (a *acHandler) Delete(ctx context.Context, event event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	ac, isAc := event.Object.(*kueue.AdmissionCheck)
	if !isAc {
		return
	}

	if ac.Spec.ControllerName == kueue.ProvisioningRequestControllerName {
		err := a.reconcileWorkloadsUsing(ctx, ac.Name, q)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to queue Workloads for AdmissionCheck delete event", "admissionCheck", klog.KObj(ac))
		}
	}
}

func (a *acHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// nothing to do for now
}

func (a *acHandler) reconcileWorkloadsUsing(ctx context.Context, check string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	wls := &kueue.WorkloadList{}
	if err := a.client.List(ctx, wls, client.MatchingFields{WorkloadsWithAdmissionCheckKey: check}); client.IgnoreNotFound(err) != nil {
		return err
	}

	for i := range wls.Items {
		wl := &wls.Items[i]
		req := reconcile.Request{
			Name:      wl.Name,
			Namespace: wl.Namespace,
		}
		q.Add(req)
	}

	return nil
}

type prcHandler struct {
	client            client.Client
	acHandlerOverride func(ctx context.Context, config string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error
}

var _ handler.EventHandler = (*prcHandler)(nil)

func (p *prcHandler) Create(ctx context.Context, event event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	prc, isPRC := event.Object.(*kueue.ProvisioningRequestConfig)
	if !isPRC {
		return
	}
	err := p.reconcileWorkloadsUsing(ctx, prc.Name, q)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue Workloads for ProvisioningRequestConfig create event", "provisioningRequestConfig", klog.KObj(prc))
	}
}

func (p *prcHandler) Update(ctx context.Context, event event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldPRC, isOldPRC := event.ObjectOld.(*kueue.ProvisioningRequestConfig)
	newPRC, isNewPRC := event.ObjectNew.(*kueue.ProvisioningRequestConfig)
	if !isNewPRC || !isOldPRC {
		return
	}

	if oldPRC.Spec.ProvisioningClassName != newPRC.Spec.ProvisioningClassName || !maps.Equal(oldPRC.Spec.Parameters, newPRC.Spec.Parameters) ||
		!utilslices.CmpNoOrder(oldPRC.Spec.ManagedResources, newPRC.Spec.ManagedResources) {
		err := p.reconcileWorkloadsUsing(ctx, oldPRC.Name, q)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to queue Workloads for ProvisioningRequestConfig update event", "provisioningRequestConfig", klog.KObj(oldPRC))
		}
	}
}

func (p *prcHandler) Delete(ctx context.Context, event event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	prc, isPRC := event.Object.(*kueue.ProvisioningRequestConfig)
	if !isPRC {
		return
	}
	err := p.reconcileWorkloadsUsing(ctx, prc.Name, q)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue Workloads for ProvisioningRequestConfig delete event", "provisioningRequestConfig", klog.KObj(prc))
	}
}

func (p *prcHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// nothing to do for now
}

func (p *prcHandler) reconcileWorkloadsUsing(ctx context.Context, config string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	acs := &kueue.AdmissionCheckList{}
	if err := p.client.List(ctx, acs, client.MatchingFields{AdmissionCheckUsingConfigKey: config}); client.IgnoreNotFound(err) != nil {
		return err
	}
	users := utilslices.Map(acs.Items, func(ac *kueue.AdmissionCheck) string { return ac.Name })
	for _, user := range users {
		if p.acHandlerOverride != nil {
			if err := p.acHandlerOverride(ctx, user, q); err != nil {
				return err
			}
		} else {
			req := reconcile.Request{
				Name: user,
			}
			q.Add(req)
		}
	}
	return nil
}

func (c *Controller) SetupWithManager(mgr ctrl.Manager) error {
	ach := &acHandler{
		client: c.client,
	}
	prch := &prcHandler{
		client:            c.client,
		acHandlerOverride: ach.reconcileWorkloadsUsing,
	}
	err := ctrl.NewControllerManagedBy(mgr).
		Named("provisioning_workload").
		For(&kueue.Workload{}).
		Owns(&autoscaling.ProvisioningRequest{}).
		Watches(&kueue.AdmissionCheck{}, ach).
		Watches(&kueue.ProvisioningRequestConfig{}, prch).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(c.roleTracker, "provisioning-workload-reconciler"),
		}).
		Complete(c)
	if err != nil {
		return err
	}

	prcACh := &prcHandler{
		client: c.client,
	}
	acReconciler := &acReconciler{
		client: c.client,
		helper: c.helper,
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("provisioning_admissioncheck").
		For(&kueue.AdmissionCheck{}).
		Watches(&kueue.ProvisioningRequestConfig{}, prcACh).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(c.roleTracker, "provisioning-admissioncheck-reconciler"),
		}).
		Complete(acReconciler)
}

func limitObjectName(fullName string) string {
	return limitObjectNameWithReservedSuffix(fullName, 0)
}

func limitObjectNameWithReservedSuffix(fullName string, reservedSuffixLen int) string {
	maxPrefixLen := objNameMaxPrefixLength - reservedSuffixLen
	if len(fullName) <= maxPrefixLen {
		return fullName
	}
	h := sha1.New()
	h.Write([]byte(fullName))
	hashBytes := hex.EncodeToString(h.Sum(nil))
	return fmt.Sprintf("%s-%s", utilstrings.TruncateNamePrefix(fullName, maxPrefixLen), hashBytes[:objNameHashLength])
}

type MergedPodSet struct {
	Name             kueue.PodSetReference
	PodSet           *kueue.PodSet
	PodSetAssignment *kueue.PodSetAssignment
	Count            int32
	// Names are the Workload PodSets this MergedPodSet covers, Name first.
	Names []kueue.PodSetReference
}

// previousSlicePodSetCounts returns the admitted baseline an elastic slice's
// ProvisioningRequest must subtract from its own counts, or nil when elastic
// ProvisioningRequest support does not apply to wl.
func (c *Controller) previousSlicePodSetCounts(ctx context.Context, wl *kueue.Workload) (workload.PodSetsCounts, error) {
	if !workloadslicing.IsEnabledForProvisioningRequests(wl) {
		return nil, nil
	}
	return workloadslicing.PreviousAdmittedPodSetCounts(ctx, c.client, wl)
}

// requestBaseline returns the counts that wl's request was created against, read in
// the same lookup that checks they come from the slice wl replaces. It returns false
// when that slice is no longer the latest admitted one, such as after it is deleted,
// since merging again could then add PodSets that the request does not cover.
func (c *Controller) requestBaseline(ctx context.Context, wl *kueue.Workload) (workload.PodSetsCounts, bool, error) {
	replaced := workloadslicing.ReplacementForKey(wl)
	if replaced == nil || !workloadslicing.IsEnabledForProvisioningRequests(wl) {
		counts, err := c.previousSlicePodSetCounts(ctx, wl)
		if err != nil {
			return nil, false, err
		}
		return counts, true, nil
	}
	baseline, err := workloadslicing.PreviousAdmittedSlice(ctx, c.client, wl)
	if err != nil || baseline == nil || workload.Key(baseline) != *replaced {
		return nil, false, err
	}
	return workload.ExtractGrantedPodSetCountsAfterReclaim(baseline), true, nil
}

func (c *Controller) mergePodSets(
	ctx context.Context,
	wl *kueue.Workload,
	prcSpec *kueue.ProvisioningRequestConfigSpec,
) ([]MergedPodSet, error) {
	previousCounts, err := c.previousSlicePodSetCounts(ctx, wl)
	if err != nil {
		return nil, err
	}
	return mergePodSets(ctx, c.client, wl, prcSpec, previousCounts)
}

func mergePodSets(
	ctx context.Context,
	cl client.Client,
	wl *kueue.Workload,
	prcSpec *kueue.ProvisioningRequestConfigSpec,
	previousCounts workload.PodSetsCounts,
) ([]MergedPodSet, error) {
	requested, err := requestedPodSets(ctx, wl, prcSpec, previousCounts)
	if err != nil {
		return nil, err
	}
	mergePolicy := prcSpec.PodSetMergePolicy
	if mergePolicy == nil {
		return requested, nil
	}

	mergedPodSets := make([]MergedPodSet, 0, len(requested))
	// effectiveTemplates[i] is the effective template of mergedPodSets[i].
	effectiveTemplates := make([]*corev1.PodTemplateSpec, 0, len(requested))
	for _, candidate := range requested {
		template, err := effectivePodTemplate(ctx, cl, candidate.PodSet, candidate.PodSetAssignment)
		if err != nil {
			return nil, err
		}

		if i := findMergeTarget(effectiveTemplates, template, mergePolicy); i >= 0 {
			mergedPodSets[i].Count += candidate.Count
			mergedPodSets[i].Names = append(mergedPodSets[i].Names, candidate.Name)
			continue
		}
		mergedPodSets = append(mergedPodSets, candidate)
		effectiveTemplates = append(effectiveTemplates, template)
	}

	return mergedPodSets, nil
}

// findMergeTarget returns the index of the first of templates that template can
// merge with, or -1 if there is none.
func findMergeTarget(templates []*corev1.PodTemplateSpec, template *corev1.PodTemplateSpec, mergePolicy *kueue.ProvisioningRequestConfigPodSetMergePolicy) int {
	return slices.IndexFunc(templates, func(other *corev1.PodTemplateSpec) bool {
		return canMergePodSets(other, template, mergePolicy)
	})
}

// requestedPodSets returns the PodSets that the ProvisioningRequest must cover,
// each with the number of pods to request, before any merging.
func requestedPodSets(
	ctx context.Context,
	wl *kueue.Workload,
	prcSpec *kueue.ProvisioningRequestConfigSpec,
	previousCounts workload.PodSetsCounts,
) ([]MergedPodSet, error) {
	log := ctrl.LoggerFrom(ctx)
	psaMap := utilslices.ToRefMap(wl.Status.Admission.PodSetAssignments, func(p *kueue.PodSetAssignment) kueue.PodSetReference { return p.Name })
	podSetMap := utilslices.ToRefMap(wl.Spec.PodSets, func(ps *kueue.PodSet) kueue.PodSetReference { return ps.Name })

	expectedPodSets, err := requiredPodSets(wl.Spec.PodSets, psaMap, prcSpec.ManagedResources)
	if err != nil {
		return nil, err
	}

	requested := []MergedPodSet{}
	for _, psName := range expectedPodSets {
		ps, psa := podSetMap[psName], psaMap[psName]

		count := ptr.Deref(psa.Count, ps.Count)
		if count <= 0 {
			log.V(4).Info("Skipping non-positive PodSet", "podSet", psName, "count", count)
			continue
		}
		// Elastic scale-up: only request the increment beyond the latest
		// previously admitted slice. Existing pods keep consuming their previous
		// immutable PRQ; only newly ungated pods consume this request.
		if workloadslicing.IsEnabledForProvisioningRequests(wl) {
			if prev, ok := previousCounts[psName]; ok {
				count -= prev
				if count <= 0 {
					continue
				}
			}
		}

		requested = append(requested, MergedPodSet{
			Name:             psName,
			Names:            []kueue.PodSetReference{psName},
			PodSet:           ps,
			PodSetAssignment: psa,
			Count:            count,
		})
	}

	return requested, nil
}

// applyPodSetAssignment applies the node labels and tolerations of the flavors
// assigned to the PodSet to template.
func applyPodSetAssignment(ctx context.Context, cl client.Client, template *corev1.PodTemplateSpec, ps *kueue.PodSet, psa *kueue.PodSetAssignment) error {
	psi, err := podset.FromAssignment(ctx, cl, psa, ps)
	if err != nil {
		return err
	}
	return podset.Merge(ctrl.LoggerFrom(ctx), &template.ObjectMeta, &template.Spec, psi)
}

// effectivePodTemplate returns the PodSet template with its assigned flavors
// applied, in a form that can be compared with the template of another PodSet.
func effectivePodTemplate(ctx context.Context, cl client.Client, ps *kueue.PodSet, psa *kueue.PodSetAssignment) (*corev1.PodTemplateSpec, error) {
	template := ps.Template.DeepCopy()
	if err := applyPodSetAssignment(ctx, cl, template, ps, psa); err != nil {
		return nil, err
	}
	// The flavors of an assignment are kept in a map, so tolerations coming from
	// several flavors have no stable order.
	slices.SortFunc(template.Spec.Tolerations, func(a, b corev1.Toleration) int {
		return cmp.Or(
			cmp.Compare(a.Key, b.Key),
			cmp.Compare(a.Operator, b.Operator),
			cmp.Compare(a.Value, b.Value),
			cmp.Compare(a.Effect, b.Effect),
		)
	})
	return template, nil
}

func canMergePodSets(template1, template2 *corev1.PodTemplateSpec, mergePolicy *kueue.ProvisioningRequestConfigPodSetMergePolicy) bool {
	switch *mergePolicy {
	case kueue.IdenticalPodTemplates:
		return equality.Semantic.DeepEqual(template1, template2)
	case kueue.IdenticalWorkloadSchedulingRequirements:
		return arePodTemplatesSimilar(template1, template2)
	default:
		return false
	}
}

func arePodTemplatesSimilar(template1, template2 *corev1.PodTemplateSpec) bool {
	return areContainersEqual(template1.Spec.Containers, template2.Spec.Containers) &&
		areContainersEqual(template1.Spec.InitContainers, template2.Spec.InitContainers) &&
		equality.Semantic.DeepEqual(template1.Spec.Resources, template2.Spec.Resources) &&
		equality.Semantic.DeepEqual(template1.Spec.Overhead, template2.Spec.Overhead) &&
		equality.Semantic.DeepEqual(template1.Spec.NodeSelector, template2.Spec.NodeSelector) &&
		equality.Semantic.DeepEqual(template1.Spec.Tolerations, template2.Spec.Tolerations) &&
		equality.Semantic.DeepEqual(template1.Spec.Affinity, template2.Spec.Affinity) &&
		equality.Semantic.DeepEqual(template1.Spec.ResourceClaims, template2.Spec.ResourceClaims) &&
		haveSidecarsAtSamePositions(template1.Spec.InitContainers, template2.Spec.InitContainers)
}

// haveSidecarsAtSamePositions is needed because a sidecar's requests add to those
// of the init containers after it and of the app containers.
func haveSidecarsAtSamePositions(initContainers1, initContainers2 []corev1.Container) bool {
	return slices.EqualFunc(initContainers1, initContainers2, func(c1, c2 corev1.Container) bool {
		return podutil.IsRestartableInitContainer(&c1) == podutil.IsRestartableInitContainer(&c2)
	})
}

// areContainersEqual reports whether the containers at each position have the same requests,
// both as written and with missing requests taken from the limits, as the Pods get them.
func areContainersEqual(ps1Containers []corev1.Container, ps2Containers []corev1.Container) bool {
	if len(ps1Containers) != len(ps2Containers) {
		return false
	}
	for i := range ps1Containers {
		res1, res2 := &ps1Containers[i].Resources, &ps2Containers[i].Resources
		if !equality.Semantic.DeepEqual(res1.Requests, res2.Requests) ||
			!equality.Semantic.DeepEqual(utilresource.MergeResourceListKeepFirst(res1.Requests, res1.Limits), utilresource.MergeResourceListKeepFirst(res2.Requests, res2.Limits)) {
			return false
		}
	}
	return true
}
