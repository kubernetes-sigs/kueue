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
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/klog/v2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
)

func isProvisioned(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.Provisioned)
}

func isAccepted(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.Accepted)
}

func isFailed(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.Failed)
}

func isBookingExpired(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.BookingExpired)
}

func isCapacityRevoked(pr *autoscaling.ProvisioningRequest) bool {
	return apimeta.IsStatusConditionTrue(pr.Status.Conditions, autoscaling.CapacityRevoked)
}

// hasLiveBooking reports whether the autoscaler still honours the request's
// booking: it is Provisioned and not Failed, BookingExpired or CapacityRevoked.
// Only such a request can have pods bound to it that are still waiting for
// the capacity it triggered.
func hasLiveBooking(pr *autoscaling.ProvisioningRequest) bool {
	return isProvisioned(pr) && !isFailed(pr) && !isBookingExpired(pr) && !isCapacityRevoked(pr)
}

func ProvisioningRequestName(workloadName string, checkName kueue.AdmissionCheckReference, attempt int32) string {
	// Limit the prefix first so the attempt stays a stable, matchable suffix.
	return fmt.Sprintf("%s%d", getProvisioningRequestNamePrefix(workloadName, checkName), attempt)
}

func getProvisioningRequestNamePrefix(workloadName string, checkName kueue.AdmissionCheckReference) string {
	fullName := fmt.Sprintf("%s-%s-", workloadName, checkName)
	return limitObjectNameWithReservedSuffix(fullName, provisioningRequestAttemptMaxDigits)
}

func getProvisioningRequestPodTemplateName(prName string, podsetName kueue.PodSetReference) string {
	fullName := fmt.Sprintf("%s-%s-%s", podTemplatesPrefix, prName, podsetName)
	return limitObjectName(fullName)
}

func matchesWorkloadAndCheck(pr *autoscaling.ProvisioningRequest, workloadName string, checkName kueue.AdmissionCheckReference) bool {
	attemptRegex := getAttemptRegex(workloadName, checkName)
	matches := attemptRegex.FindStringSubmatch(pr.Name)
	return len(matches) > 0
}

func getAttempt(log logr.Logger, pr *autoscaling.ProvisioningRequest, workloadName string, checkName kueue.AdmissionCheckReference) int32 {
	attemptRegex := getAttemptRegex(workloadName, checkName)
	matches := attemptRegex.FindStringSubmatch(pr.Name)
	if len(matches) > 0 {
		number, err := strconv.Atoi(matches[1])
		if err != nil {
			log.V(1).Info("Failed to parse the attempt number of the ProvisioningRequest, assuming the first attempt", "provisioningRequest", klog.KObj(pr), "error", err)
			return 1
		}
		return int32(number)
	}
	log.V(1).Info("ProvisioningRequest has no attempt suffix, assuming the first attempt", "provisioningRequest", klog.KObj(pr))
	return 1
}

// provisioningFailureAttemptAnnotation records the retry-budget ordinal when
// policy-only layout replacement advances the request's numeric name suffix.
const provisioningFailureAttemptAnnotation = "kueue.x-k8s.io/provisioning-request-failure-attempt"

// provisioningFailureAttempt is independent of the name sequence used for
// ordering requests. Existing requests without the annotation retain the
// original name-based retry behavior.
func provisioningFailureAttempt(log logr.Logger, pr *autoscaling.ProvisioningRequest, workloadName string, checkName kueue.AdmissionCheckReference) int32 {
	nameAttempt := getAttempt(log, pr, workloadName, checkName)
	if value, found := pr.Annotations[provisioningFailureAttemptAnnotation]; found {
		attempt, err := strconv.ParseInt(value, 10, 32)
		if err == nil && attempt > 0 && attempt <= int64(nameAttempt) {
			return int32(attempt)
		}
		log.V(1).Info("Invalid ProvisioningRequest failure attempt annotation, using name attempt", "provisioningRequest", klog.KObj(pr), "value", value)
	}
	return nameAttempt
}

func getAttemptRegex(workloadName string, checkName kueue.AdmissionCheckReference) *regexp.Regexp {
	prefix := getProvisioningRequestNamePrefix(workloadName, checkName)
	escapedPrefix := regexp.QuoteMeta(prefix)
	return regexp.MustCompile("^" + escapedPrefix + "([0-9]+)$")
}

func parametersKueueToProvisioning(in map[string]kueue.Parameter) map[string]autoscaling.Parameter {
	if in == nil {
		return nil
	}

	out := make(map[string]autoscaling.Parameter, len(in))
	for k, v := range in {
		out[k] = autoscaling.Parameter(v)
	}
	return out
}

// provReqSyncedWithConfig checks if the provisioning request has the same provisioningClassName as the provisioning request config
// and contains all the parameters from the config
func provReqSyncedWithConfig(req *autoscaling.ProvisioningRequest, prc *kueue.ProvisioningRequestConfig) bool {
	if req.Spec.ProvisioningClassName != prc.Spec.ProvisioningClassName {
		return false
	}
	for k, vCfg := range prc.Spec.Parameters {
		if vReq, found := req.Spec.Parameters[k]; !found || string(vReq) != string(vCfg) {
			return false
		}
	}
	return true
}

// passProvReqParams extracts from Workload's annotations ones that should be passed to ProvisioningRequest
func passProvReqParams(wl *kueue.Workload, req *autoscaling.ProvisioningRequest) {
	if req.Spec.Parameters == nil {
		req.Spec.Parameters = make(map[string]autoscaling.Parameter, 0)
	}
	for annotation, val := range admissioncheck.FilterProvReqAnnotations(wl.Annotations) {
		paramName := strings.TrimPrefix(annotation, constants.ProvReqAnnotationPrefix)
		req.Spec.Parameters[paramName] = autoscaling.Parameter(val)
	}
}
