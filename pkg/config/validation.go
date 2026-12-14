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

package config

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	apimachineryvalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	apimachineryutilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	controllerconsts "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	podworkload "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	stringsutils "sigs.k8s.io/kueue/pkg/util/strings"
	"sigs.k8s.io/kueue/pkg/util/tlsconfig"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
)

const (
	maxCustomLabels               = 20
	maxTrackedCustomLabelValues   = 16
	maxTrackedWlCustomLabelValues = 12
)

var (
	integrationsPath                      = field.NewPath("integrations")
	integrationsFrameworksPath            = integrationsPath.Child("frameworks")
	integrationsExternalFrameworkPath     = integrationsPath.Child("externalFrameworks")
	integrationsAnnotationKeysToCopyPath  = integrationsPath.Child("annotationKeysToCopy")
	managedJobsNamespaceSelectorPath      = field.NewPath("managedJobsNamespaceSelector")
	waitForPodsReadyPath                  = field.NewPath("waitForPodsReady")
	requeuingStrategyPath                 = waitForPodsReadyPath.Child("requeuingStrategy")
	multiKueuePath                        = field.NewPath("multiKueue")
	clusterProfileAccessProvidersPath     = multiKueuePath.Child("clusterProfile").Child("accessProviders")
	clusterProfileCredentialProvidersPath = multiKueuePath.Child("clusterProfile").Child("credentialsProviders")
	fsPreemptionStrategiesPath            = field.NewPath("fairSharing", "preemptionStrategies")
	afsResourceWeightsPath                = field.NewPath("admissionFairSharing", "resourceWeights")
	afsPath                               = field.NewPath("admissionFairSharing")
	internalCertManagementPath            = field.NewPath("internalCertManagement")
	resourceTransformationPath            = field.NewPath("resources", "transformations")
	dynamicResourceAllocationPath         = field.NewPath("resources", "deviceClassMappings")
	excludeDeviceClassNamesPath           = field.NewPath("resources", "excludeDeviceClassNames")
	objectRetentionPoliciesPath           = field.NewPath("objectRetentionPolicies")
	objectRetentionPoliciesWorkloadsPath  = objectRetentionPoliciesPath.Child("workloads")
	tlsPath                               = field.NewPath("tls")
	featureGatesPath                      = field.NewPath("featureGates")
	visibilityServerBindAddressPath       = field.NewPath("visibilityServer", "bindAddress")
	visibilityServerBindPortPath          = field.NewPath("visibilityServer", "bindPort")
	customLabelsPath                      = field.NewPath("metrics", "customLabels")
	resourceQuotaCheckStrategyPath        = field.NewPath("resources", "quotaCheckStrategy")
	clientConnectionQPSPath               = field.NewPath("clientConnection", "qps")
	clientConnectionBurstPath             = field.NewPath("clientConnection", "burst")
	inadmissibleWorkloadRequeuerPath      = field.NewPath("inadmissibleWorkloadRequeuer")
	// Values in this map should never exceed metrics.MaxCustomLabelsForSourceKind.
	maxCustomLabelsPerSourceKind = map[configapi.SourceKind]int{
		configapi.SourceKindWorkload:     min(2, metrics.MaxCustomLabelsForSourceKind),
		configapi.SourceKindLocalQueue:   metrics.MaxCustomLabelsForSourceKind,
		configapi.SourceKindClusterQueue: metrics.MaxCustomLabelsForSourceKind,
		configapi.SourceKindCohort:       metrics.MaxCustomLabelsForSourceKind,
	}
)

// Validate checks the configuration for invalid values.
func Validate(c *configapi.Configuration, scheme *runtime.Scheme, integrationManager *jobframework.IntegrationManager) field.ErrorList {
	var allErrs field.ErrorList
	allErrs = append(allErrs, validateWaitForPodsReady(c)...)
	allErrs = append(allErrs, validateIntegrations(c, scheme, integrationManager)...)
	allErrs = append(allErrs, validateMultiKueue(c, integrationManager)...)
	allErrs = append(allErrs, validateFairSharing(c)...)
	allErrs = append(allErrs, validateAdmissionFairSharing(c)...)
	allErrs = append(allErrs, validateClientConnection(c)...)
	allErrs = append(allErrs, validateInternalCertManagement(c)...)
	allErrs = append(allErrs, validateResourceTransformations(c)...)
	allErrs = append(allErrs, validateDeviceClassMappings(c)...)
	allErrs = append(allErrs, validateExcludeDeviceClassNames(c)...)
	allErrs = append(allErrs, validateManagedJobsNamespaceSelector(c)...)
	allErrs = append(allErrs, validateObjectRetentionPolicies(c)...)
	allErrs = append(allErrs, validateTLS(c)...)
	allErrs = append(allErrs, validateVisibilityServer(c)...)
	allErrs = append(allErrs, validateCustomLabels(c)...)
	allErrs = append(allErrs, validateMetrics(c.Metrics)...)
	allErrs = append(allErrs, validateQuotaCheckStrategy(c)...)
	allErrs = append(allErrs, validateInadmissibleWorkloadRequeuer(c)...)
	return allErrs
}

func validateInadmissibleWorkloadRequeuer(c *configapi.Configuration) field.ErrorList {
	if !features.Enabled(features.ConfigurableInadmissibleWorkloadRequeuer) ||
		c.InadmissibleWorkloadRequeuer == nil || c.InadmissibleWorkloadRequeuer.BatchPeriod == nil {
		return nil
	}
	batchPeriodPath := inadmissibleWorkloadRequeuerPath.Child("batchPeriod")
	batchPeriod := c.InadmissibleWorkloadRequeuer.BatchPeriod
	switch {
	case batchPeriod.Duration <= 0:
		return field.ErrorList{field.Invalid(batchPeriodPath, batchPeriod, "must be greater than 0")}
	case batchPeriod.Duration > 10*time.Minute:
		return field.ErrorList{field.Invalid(batchPeriodPath, batchPeriod, "must not exceed 10m")}
	}
	return nil
}

func validateQuotaCheckStrategy(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	if !features.Enabled(features.QuotaCheckStrategy) {
		return allErrs
	}
	if c.Resources != nil && c.Resources.QuotaCheckStrategy != nil {
		strategy := *c.Resources.QuotaCheckStrategy
		if len(c.Resources.ExcludeResourcePrefixes) > 0 && strategy == configapi.QuotaCheckIgnoreUndeclared {
			allErrs = append(allErrs, field.Invalid(
				resourceQuotaCheckStrategyPath,
				strategy,
				"excludeResourcePrefixes is not allowed when quotaCheckStrategy is IgnoreUndeclared",
			))
		}
		if strategy != configapi.QuotaCheckIgnoreUndeclared && strategy != configapi.QuotaCheckBlockUndeclared {
			allErrs = append(allErrs, field.NotSupported(
				resourceQuotaCheckStrategyPath,
				strategy,
				[]configapi.QuotaCheckStrategy{
					configapi.QuotaCheckIgnoreUndeclared,
					configapi.QuotaCheckBlockUndeclared,
				},
			))
		}
	}
	return allErrs
}

func validateInternalCertManagement(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	if c.InternalCertManagement == nil || !ptr.Deref(c.InternalCertManagement.Enable, false) {
		return allErrs
	}
	if svcName := c.InternalCertManagement.WebhookServiceName; svcName != nil {
		if errs := apimachineryutilvalidation.IsDNS1035Label(*svcName); len(errs) != 0 {
			allErrs = append(allErrs, field.Invalid(internalCertManagementPath.Child("webhookServiceName"), svcName, strings.Join(errs, ",")))
		}
	}
	if secName := c.InternalCertManagement.WebhookSecretName; secName != nil {
		if errs := apimachineryutilvalidation.IsDNS1123Subdomain(*secName); len(errs) != 0 {
			allErrs = append(allErrs, field.Invalid(internalCertManagementPath.Child("webhookSecretName"), secName, strings.Join(errs, ",")))
		}
	}
	return allErrs
}

func validateMultiKueue(c *configapi.Configuration, integrationManager *jobframework.IntegrationManager) field.ErrorList {
	var allErrs field.ErrorList
	if c.MultiKueue != nil {
		if c.MultiKueue.GCInterval != nil && c.MultiKueue.GCInterval.Duration < 0 {
			allErrs = append(allErrs, field.Invalid(multiKueuePath.Child("gcInterval"),
				c.MultiKueue.GCInterval.Duration, apimachineryvalidation.IsNegativeErrorMsg))
		}
		if c.MultiKueue.WorkerLostTimeout != nil && c.MultiKueue.WorkerLostTimeout.Duration < 0 {
			allErrs = append(allErrs, field.Invalid(multiKueuePath.Child("workerLostTimeout"),
				c.MultiKueue.WorkerLostTimeout.Duration, apimachineryvalidation.IsNegativeErrorMsg))
		}
		if c.MultiKueue.Origin != nil {
			if errs := content.IsLabelValue(*c.MultiKueue.Origin); len(errs) != 0 {
				allErrs = append(allErrs, field.Invalid(multiKueuePath.Child("origin"), *c.MultiKueue.Origin, strings.Join(errs, ",")))
			}
		}

		if len(c.MultiKueue.ExternalFrameworks) > 0 {
			path := multiKueuePath.Child("externalFrameworks")
			enabledIntegrations := sets.New[string]()
			if c.Integrations != nil {
				enabledIntegrations = sets.New(c.Integrations.Frameworks...)
			}

			builtInAdapters, err := integrationManager.GetMultiKueueAdapters(enabledIntegrations)
			if err != nil {
				allErrs = append(allErrs, field.InternalError(path, err))
			}
			builtInGVKs := sets.New[string]()
			for gvk := range builtInAdapters {
				builtInGVKs.Insert(gvk)
			}

			seenGVKs := sets.New[string]()
			for i, f := range c.MultiKueue.ExternalFrameworks {
				fldPath := path.Index(i).Child("name")
				parsedGVK, _ := schema.ParseKindArg(f.Name)
				if parsedGVK == nil {
					allErrs = append(allErrs, field.Invalid(fldPath, f.Name, "must be in 'kind.version.group' format"))
					continue
				}
				gvk := parsedGVK.String()
				if seenGVKs.Has(gvk) {
					allErrs = append(allErrs, field.Duplicate(fldPath, f.Name))
				} else {
					seenGVKs.Insert(gvk)
				}
				if builtInGVKs.Has(gvk) {
					allErrs = append(allErrs, field.Invalid(fldPath, f.Name, "conflicts with a built-in MultiKueue adapter"))
				}
			}
		}

		if cp := c.MultiKueue.ClusterProfile; cp != nil {
			credentialsProviders := cp.CredentialsProviders
			if len(cp.AccessProviders) > 0 && len(credentialsProviders) > 0 {
				allErrs = append(allErrs, field.Forbidden(clusterProfileCredentialProvidersPath, "must not be specified when accessProviders is specified"))
			}
			if len(cp.AccessProviders) > 0 {
				allErrs = append(allErrs, validateClusterProfileAccessProviders(cp.AccessProviders, clusterProfileAccessProvidersPath)...)
			} else {
				allErrs = append(allErrs, validateClusterProfileAccessProviders(credentialsProviders, clusterProfileCredentialProvidersPath)...)
			}
		}

		if idc := c.MultiKueue.IncrementalDispatcherConfig; idc != nil {
			idcPath := multiKueuePath.Child("incrementalDispatcherConfig")
			if ptr.Deref(c.MultiKueue.DispatcherName, "") != configapi.MultiKueueDispatcherModeIncremental {
				allErrs = append(allErrs, field.Invalid(idcPath, idc,
					"incrementalDispatcherConfig is only valid when dispatcherName is set to the incremental dispatcher"))
			}
			if idc.StepSize != nil && *idc.StepSize < 1 {
				allErrs = append(allErrs, field.Invalid(idcPath.Child("stepSize"), *idc.StepSize,
					"must be greater than or equal to 1"))
			}
		}
	}
	return allErrs
}

func validateClusterProfileAccessProviders(providers []configapi.ClusterProfileAccessProvider, providersPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	execConfigPath := providersPath.Child("execConfig")
	for _, provider := range providers {
		if len(provider.Name) == 0 {
			allErrs = append(allErrs, field.Required(providersPath.Child("name"), "must be specified"))
		}

		// The following execConfig validations almost stolen from
		// https://github.com/kubernetes/client-go/blob/45e0decafa9b847c983f55c84b4f6ce5617f8f69/tools/clientcmd/validation.go#L308-L335
		if len(provider.ExecConfig.Command) == 0 {
			allErrs = append(allErrs, field.Required(execConfigPath.Child("command"), "must be specified"))
		}
		if len(provider.ExecConfig.APIVersion) == 0 {
			allErrs = append(allErrs, field.Required(execConfigPath.Child("apiVersion"), "must be specified"))
		}
		for _, v := range provider.ExecConfig.Env {
			if len(v.Name) == 0 {
				allErrs = append(allErrs, field.Required(execConfigPath.Child("env").Child("name"), "must be specified"))
			}
		}
		switch provider.ExecConfig.InteractiveMode {
		case "":
			allErrs = append(allErrs, field.Required(execConfigPath.Child("interactiveMode"), "must be specified"))
		case clientcmdapi.NeverExecInteractiveMode, clientcmdapi.IfAvailableExecInteractiveMode, clientcmdapi.AlwaysExecInteractiveMode:
			// These are valid
		default:
			allErrs = append(allErrs, field.NotSupported(
				execConfigPath.Child("interactiveMode"),
				provider.ExecConfig.InteractiveMode,
				[]clientcmdapi.ExecInteractiveMode{clientcmdapi.NeverExecInteractiveMode, clientcmdapi.IfAvailableExecInteractiveMode, clientcmdapi.AlwaysExecInteractiveMode},
			))
		}
	}
	return allErrs
}

func validateWaitForPodsReady(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	if features.Enabled(features.WaitForPodsReadyUnscheduledTimeout) && features.Enabled(features.DisableWaitForPodsReady) {
		allErrs = append(allErrs, field.Forbidden(featureGatesPath.Key(string(features.WaitForPodsReadyUnscheduledTimeout)),
			"cannot be enabled together with DisableWaitForPodsReady"))
	}
	if features.Enabled(features.WorkloadLevelWaitForPodsReady) && features.Enabled(features.DisableWaitForPodsReady) {
		allErrs = append(allErrs, field.Forbidden(featureGatesPath.Key(string(features.WorkloadLevelWaitForPodsReady)),
			"cannot be enabled together with DisableWaitForPodsReady"))
	}
	if c.WaitForPodsReady != nil && c.WaitForPodsReady.UnscheduledTimeout != nil && !features.Enabled(features.WaitForPodsReadyUnscheduledTimeout) {
		allErrs = append(allErrs, field.Forbidden(waitForPodsReadyPath.Child("unscheduledTimeout"),
			"requires the WaitForPodsReadyUnscheduledTimeout feature gate"))
	}
	if !waitforpodsready.Enabled(c.WaitForPodsReady) {
		return allErrs
	}
	if c.WaitForPodsReady.Timeout.Duration == 0 {
		allErrs = append(allErrs, field.Required(waitForPodsReadyPath.Child("timeout"), "must be specified"))
	}
	if c.WaitForPodsReady.Timeout.Duration < 0 {
		allErrs = append(allErrs, field.Invalid(waitForPodsReadyPath.Child("timeout"),
			c.WaitForPodsReady.Timeout, apimachineryvalidation.IsNegativeErrorMsg))
	}
	if c.WaitForPodsReady.RecoveryTimeout != nil && c.WaitForPodsReady.RecoveryTimeout.Duration < 0 {
		allErrs = append(allErrs, field.Invalid(waitForPodsReadyPath.Child("recoveryTimeout"),
			c.WaitForPodsReady.RecoveryTimeout, apimachineryvalidation.IsNegativeErrorMsg))
	}
	if ut := c.WaitForPodsReady.UnscheduledTimeout; ut != nil {
		switch {
		case ut.Duration < 0:
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyPath.Child("unscheduledTimeout"),
				ut, apimachineryvalidation.IsNegativeErrorMsg))
		case ut.Duration > c.WaitForPodsReady.Timeout.Duration:
			allErrs = append(allErrs, field.Invalid(waitForPodsReadyPath.Child("unscheduledTimeout"),
				ut, "must not exceed waitForPodsReady.timeout"))
		}
	}
	if c.WaitForPodsReady.MaxTimeoutOnWorkload != nil && c.WaitForPodsReady.MaxTimeoutOnWorkload.Duration <= 0 {
		allErrs = append(allErrs, field.Invalid(waitForPodsReadyPath.Child("maxTimeoutOnWorkload"),
			c.WaitForPodsReady.MaxTimeoutOnWorkload, "must be greater than 0"))
	}
	if strategy := c.WaitForPodsReady.RequeuingStrategy; strategy != nil {
		if strategy.Timestamp != nil &&
			*strategy.Timestamp != configapi.CreationTimestamp && *strategy.Timestamp != configapi.EvictionTimestamp {
			allErrs = append(allErrs, field.NotSupported(requeuingStrategyPath.Child("timestamp"),
				strategy.Timestamp, []configapi.RequeuingTimestamp{configapi.CreationTimestamp, configapi.EvictionTimestamp}))
		}
		if strategy.BackoffLimitCount != nil && *strategy.BackoffLimitCount < 0 {
			allErrs = append(allErrs, field.Invalid(requeuingStrategyPath.Child("backoffLimitCount"),
				*strategy.BackoffLimitCount, apimachineryvalidation.IsNegativeErrorMsg))
		}
		if strategy.BackoffBaseSeconds != nil && *strategy.BackoffBaseSeconds < 0 {
			allErrs = append(allErrs, field.Invalid(requeuingStrategyPath.Child("backoffBaseSeconds"),
				*strategy.BackoffBaseSeconds, apimachineryvalidation.IsNegativeErrorMsg))
		}
		if ptr.Deref(strategy.BackoffMaxSeconds, 0) < 0 {
			allErrs = append(allErrs, field.Invalid(requeuingStrategyPath.Child("backoffMaxSeconds"),
				*strategy.BackoffMaxSeconds, apimachineryvalidation.IsNegativeErrorMsg))
		}
	}
	return allErrs
}

func validateIntegrations(c *configapi.Configuration, scheme *runtime.Scheme, integrationManager *jobframework.IntegrationManager) field.ErrorList {
	var allErrs field.ErrorList
	if c.Integrations == nil {
		return field.ErrorList{field.Required(integrationsPath, "cannot be empty")}
	}
	if c.Integrations.Frameworks == nil {
		return field.ErrorList{field.Required(integrationsFrameworksPath, "cannot be empty")}
	}

	managedFrameworks := sets.New[string]()
	availableBuiltInFrameworks := integrationManager.GetIntegrationsList()
	for idx, framework := range c.Integrations.Frameworks {
		if cb, found := integrationManager.GetIntegration(framework); !found {
			allErrs = append(allErrs, field.NotSupported(integrationsFrameworksPath.Index(idx), framework, availableBuiltInFrameworks))
		} else if gvk, err := apiutil.GVKForObject(cb.JobType, scheme); err == nil {
			if managedFrameworks.Has(gvk.String()) {
				allErrs = append(allErrs, field.Duplicate(integrationsFrameworksPath.Index(idx), framework))
			} else {
				managedFrameworks = managedFrameworks.Insert(gvk.String())
			}
		}
	}
	for idx, framework := range c.Integrations.ExternalFrameworks {
		gvk, _ := schema.ParseKindArg(framework)
		switch {
		case gvk == nil:
			allErrs = append(allErrs, field.Invalid(integrationsExternalFrameworkPath.Index(idx), framework, "must be format, 'Kind.version.group.com'"))
		case managedFrameworks.Has(gvk.String()):
			allErrs = append(allErrs, field.Duplicate(integrationsExternalFrameworkPath.Index(idx), framework))
		default:
			managedFrameworks = managedFrameworks.Insert(gvk.String())
		}
	}

	allErrs = append(allErrs, validateAnnotationKeysToCopy(c)...)
	allErrs = append(allErrs, validatePodIntegrationOptions(c)...)
	return allErrs
}

// validateAnnotationKeysToCopy runs with the AnnotationKeysToCopy gate off too,
// so a configuration stays valid when the gate is turned back on.
func validateAnnotationKeysToCopy(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	for idx, key := range c.Integrations.AnnotationKeysToCopy {
		fldPath := integrationsAnnotationKeysToCopyPath.Index(idx)
		allErrs = append(allErrs, validateLabelKey(fldPath, key)...)
		if jobframework.IsReservedAnnotationKey(key) {
			allErrs = append(allErrs, field.Invalid(fldPath, key,
				fmt.Sprintf("keys in the %s domain and its subdomains are reserved", controllerconsts.ReservedAnnotationDomain)))
		}
	}
	return allErrs
}

func validateNamespaceSelectorForPodIntegration(c *configapi.Configuration, namespaceSelector *metav1.LabelSelector, namespaceSelectorPath *field.Path, allErrs field.ErrorList) field.ErrorList {
	allErrs = append(allErrs, validation.ValidateLabelSelector(namespaceSelector, validation.LabelSelectorValidationOptions{}, namespaceSelectorPath)...)
	selector, err := metav1.LabelSelectorAsSelector(namespaceSelector)
	if err != nil {
		return allErrs
	}
	prohibitedNamespaces := []labels.Set{{corev1.LabelMetadataName: metav1.NamespaceSystem}}
	if c.Namespace != nil && *c.Namespace != "" {
		prohibitedNamespaces = append(prohibitedNamespaces, labels.Set{corev1.LabelMetadataName: *c.Namespace})
	}
	for _, pn := range prohibitedNamespaces {
		if selector.Matches(pn) {
			allErrs = append(allErrs, field.Invalid(namespaceSelectorPath, namespaceSelector,
				fmt.Sprintf("should not match the %q namespace", pn[corev1.LabelMetadataName])))
		}
	}
	return allErrs
}

func validatePodIntegrationOptions(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList

	if !slices.Contains(c.Integrations.Frameworks, podworkload.FrameworkName) {
		return allErrs
	}

	if c.ManagedJobsNamespaceSelector != nil {
		allErrs = validateNamespaceSelectorForPodIntegration(c, c.ManagedJobsNamespaceSelector, managedJobsNamespaceSelectorPath, allErrs)
	} else {
		allErrs = append(allErrs, field.Required(managedJobsNamespaceSelectorPath, "cannot be empty when pod integration is enabled"))
	}

	return allErrs
}

var (
	validStrategySets = [][]configapi.PreemptionStrategy{
		{
			configapi.LessThanOrEqualToFinalShare,
		},
		{
			configapi.LessThanInitialShare,
		},
		{
			configapi.LessThanOrEqualToFinalShare,
			configapi.LessThanInitialShare,
		},
	}

	validStrategySetsStr = func() []string {
		var ss []string
		for _, s := range validStrategySets {
			ss = append(ss, stringsutils.Join(s, ","))
		}
		return ss
	}()
)

func validateFairSharing(c *configapi.Configuration) field.ErrorList {
	fs := c.FairSharing
	if fs == nil {
		return nil
	}
	var allErrs field.ErrorList
	if len(fs.PreemptionStrategies) == 0 {
		allErrs = append(allErrs, field.Required(fsPreemptionStrategiesPath, "must be specified"))
	} else {
		validStrategy := false
		for _, s := range validStrategySets {
			if slices.Equal(s, fs.PreemptionStrategies) {
				validStrategy = true
				break
			}
		}
		if !validStrategy {
			allErrs = append(allErrs, field.NotSupported(fsPreemptionStrategiesPath, fs.PreemptionStrategies, validStrategySetsStr))
		}
	}
	return allErrs
}

func validateAdmissionFairSharing(c *configapi.Configuration) field.ErrorList {
	afs := c.AdmissionFairSharing
	if afs == nil {
		return nil
	}
	var allErrs field.ErrorList

	if afs.UsageHalfLifeTime.Duration < 0 {
		allErrs = append(allErrs, field.Invalid(afsPath.Child("usageHalfLifeTime"),
			afs.UsageHalfLifeTime, apimachineryvalidation.IsNegativeErrorMsg))
	}
	if afs.UsageSamplingInterval.Duration <= 0 {
		allErrs = append(allErrs, field.Invalid(afsPath.Child("usageSamplingInterval"),
			afs.UsageSamplingInterval, "must be greater than 0"))
	}
	for resName, weight := range afs.ResourceWeights {
		if weight < 0 {
			allErrs = append(allErrs, field.Invalid(afsResourceWeightsPath.Key(string(resName)),
				weight, apimachineryvalidation.IsNegativeErrorMsg))
		}
	}
	return allErrs
}

func validateClientConnection(c *configapi.Configuration) field.ErrorList {
	cc := c.ClientConnection
	if cc == nil || cc.QPS == nil {
		return nil
	}
	// A negative QPS turns client-side rate limiting off, and Burst is unused.
	// Otherwise the manager's token bucket refuses every request when Burst is
	// not positive, and stops refilling when QPS is 0.
	if *cc.QPS < 0 {
		return nil
	}
	var allErrs field.ErrorList
	if *cc.QPS == 0 {
		allErrs = append(allErrs, field.Invalid(clientConnectionQPSPath, *cc.QPS, "must be greater than 0, or negative to disable client-side rate limiting"))
	}
	if cc.Burst != nil && *cc.Burst <= 0 {
		allErrs = append(allErrs, field.Invalid(clientConnectionBurstPath, *cc.Burst, "must be greater than 0 when client-side rate limiting is enabled"))
	}
	return allErrs
}

// reservedResourceNameError mirrors the Workload webhook's error for a pods key.
func reservedResourceNameError(path *field.Path) *field.Error {
	return field.Invalid(path, corev1.ResourcePods, "the key is reserved for internal kueue use")
}

func validateResourceTransformations(c *configapi.Configuration) field.ErrorList {
	res := c.Resources
	if res == nil {
		return nil
	}
	var allErrs field.ErrorList
	type transformationKey struct {
		input  corev1.ResourceName
		flavor string
	}
	seenKeys := make(sets.Set[transformationKey])
	scopedOutputInputs := make(map[corev1.ResourceName]corev1.ResourceName)
	globalOutputs := make(sets.Set[corev1.ResourceName])
	globalReplacedInputs := make(sets.Set[corev1.ResourceName])
	inputs := make(sets.Set[corev1.ResourceName])
	for _, transform := range res.Transformations {
		inputs.Insert(transform.Input)
		if transform.Flavor != "" {
			continue
		}
		globalOutputs.Insert(slices.Collect(maps.Keys(transform.Outputs))...)
		if ptr.Deref(transform.Strategy, configapi.Retain) == configapi.Replace {
			globalReplacedInputs.Insert(transform.Input)
		}
	}
	refuseReserved := features.Enabled(features.ReservedResourceNameValidation)
	for idx, transform := range res.Transformations {
		strategy := ptr.Deref(transform.Strategy, "")
		if strategy != configapi.Retain && strategy != configapi.Replace {
			allErrs = append(allErrs, field.NotSupported(resourceTransformationPath.Index(idx).Child("strategy"),
				transform.Strategy, []configapi.ResourceTransformationStrategy{configapi.Retain, configapi.Replace}))
		}
		key := transformationKey{input: transform.Input, flavor: transform.Flavor}
		if seenKeys.Has(key) {
			allErrs = append(allErrs, field.Duplicate(resourceTransformationPath.Index(idx).Child("input"), transform.Input))
		} else {
			seenKeys.Insert(key)
		}
		if transform.Flavor != "" {
			path := resourceTransformationPath.Index(idx)
			for _, msg := range apimachineryutilvalidation.IsDNS1123Subdomain(transform.Flavor) {
				allErrs = append(allErrs, field.Invalid(path.Child("flavor"), transform.Flavor, msg))
			}
			if strategy != configapi.Retain || transform.MultiplyBy != "" {
				allErrs = append(allErrs, field.Invalid(path, transform, "flavor-scoped transformations require Retain and do not support multiplyBy"))
			}
			excluded := slices.ContainsFunc(res.ExcludeResourcePrefixes, func(prefix string) bool {
				return strings.HasPrefix(string(transform.Input), prefix)
			})
			if !strings.Contains(string(transform.Input), "/") || excluded || globalReplacedInputs.Has(transform.Input) || globalOutputs.Has(transform.Input) {
				allErrs = append(allErrs, field.Invalid(path.Child("input"), transform.Input, "must be an extended resource retained by global transformations"))
			}
			if len(transform.Outputs) == 0 {
				allErrs = append(allErrs, field.Required(path.Child("outputs"), "a flavor-scoped transformation must generate credits"))
			}
			for output, factor := range transform.Outputs {
				outPath := path.Child("outputs").Key(string(output))
				value, exact := factor.AsInt64()
				if !exact || value <= 0 {
					allErrs = append(allErrs, field.Invalid(outPath, factor.String(), "must be a positive whole number"))
				}
				if output == corev1.ResourceCPU || output == corev1.ResourcePods || inputs.Has(output) || globalOutputs.Has(output) {
					allErrs = append(allErrs, field.Invalid(outPath, output, "must be a separate credit resource not generated by a global transformation"))
				}
				if input, found := scopedOutputInputs[output]; found && input != transform.Input {
					allErrs = append(allErrs, field.Invalid(outPath, output, "a scoped credit resource can be generated from only one input resource"))
				}
				scopedOutputInputs[output] = transform.Input
			}
		}
		// pods is reserved for the request Kueue synthesizes from the PodSet
		// count, so a transformation must not name it in any position. Gated
		// because the refusal exits the manager on a file that used to load.
		if refuseReserved {
			if transform.Input == corev1.ResourcePods {
				allErrs = append(allErrs, reservedResourceNameError(resourceTransformationPath.Index(idx).Child("input")))
			}
			if _, ok := transform.Outputs[corev1.ResourcePods]; ok {
				allErrs = append(allErrs, reservedResourceNameError(resourceTransformationPath.Index(idx).Child("outputs").Key(string(corev1.ResourcePods))))
			}
			if transform.MultiplyBy == corev1.ResourcePods {
				allErrs = append(allErrs, reservedResourceNameError(resourceTransformationPath.Index(idx).Child("multiplyBy")))
			}
		}
	}
	return allErrs
}

func validateExcludeDeviceClassNames(c *configapi.Configuration) field.ErrorList {
	if c.Resources == nil || len(c.Resources.ExcludeDeviceClassNames) == 0 {
		return nil
	}
	if !features.Enabled(features.KueueDRAExcludeDeviceClasses) {
		return field.ErrorList{field.Forbidden(excludeDeviceClassNamesPath, "requires the KueueDRAExcludeDeviceClasses feature gate")}
	}

	names := c.Resources.ExcludeDeviceClassNames
	var allErrs field.ErrorList
	if len(names) > 16 {
		allErrs = append(allErrs, field.TooMany(excludeDeviceClassNamesPath, len(names), 16))
	}

	mappedTo := make(map[corev1.ResourceName]corev1.ResourceName)
	for _, mapping := range c.Resources.DeviceClassMappings {
		for _, deviceClass := range mapping.DeviceClassNames {
			if _, exists := mappedTo[deviceClass]; !exists {
				mappedTo[deviceClass] = mapping.Name
			}
		}
	}

	seen := make(sets.Set[corev1.ResourceName])
	for idx, deviceClass := range names {
		dcPath := excludeDeviceClassNamesPath.Index(idx)
		allErrs = append(allErrs, validateDeviceClassName(deviceClass, dcPath)...)
		if seen.Has(deviceClass) {
			allErrs = append(allErrs, field.Duplicate(dcPath, deviceClass))
		} else {
			seen.Insert(deviceClass)
		}
		if resourceName, mapped := mappedTo[deviceClass]; mapped {
			allErrs = append(allErrs, field.Invalid(dcPath, deviceClass,
				fmt.Sprintf("device class is also mapped to resource %s in deviceClassMappings", resourceName)))
		}
	}
	return allErrs
}

// validateDeviceClassName checks a DeviceClass name listed in
// deviceClassMappings or excludeDeviceClassNames.
func validateDeviceClassName(deviceClass corev1.ResourceName, path *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if errs := content.IsLabelKey(string(deviceClass)); len(errs) > 0 {
		allErrs = append(allErrs, field.Invalid(path, deviceClass, strings.Join(errs, "; ")))
	}
	if len(string(deviceClass)) > 253 {
		allErrs = append(allErrs, field.Invalid(path, deviceClass, "must not exceed 253 characters"))
	}
	return allErrs
}

type deviceClassMappingKind string

const (
	deviceCountMapping deviceClassMappingKind = "device-count"
	counterMapping     deviceClassMappingKind = "counter"
	capacityMapping    deviceClassMappingKind = "capacity"
)

// deviceClassMappingInfo records how a DeviceClass is charged by the mappings that name it.
type deviceClassMappingInfo struct {
	resourceName corev1.ResourceName
	kind         deviceClassMappingKind
	sourceNames  sets.Set[string]
}

func validateDeviceClassMappings(c *configapi.Configuration) field.ErrorList {
	if c.Resources == nil || len(c.Resources.DeviceClassMappings) == 0 {
		return nil
	}

	mappings := c.Resources.DeviceClassMappings
	var allErrs field.ErrorList

	if len(mappings) > 16 {
		allErrs = append(allErrs, field.TooMany(dynamicResourceAllocationPath, len(mappings), 16))
	}

	seenResourceNames := sets.New[corev1.ResourceName]()
	byDeviceClass := make(map[corev1.ResourceName]*deviceClassMappingInfo)

	for idx, mapping := range mappings {
		mappingPath := dynamicResourceAllocationPath.Index(idx)
		mappingErrs := validateDeviceClassMappingFields(mapping, mappingPath)
		if seenResourceNames.Has(mapping.Name) {
			mappingErrs = append(mappingErrs, field.Duplicate(mappingPath.Child("name"), mapping.Name))
		} else {
			seenResourceNames.Insert(mapping.Name)
		}
		current, sourceErrs := validateDeviceClassMappingSources(mapping, mappingPath.Child("sources"))
		mappingErrs = append(mappingErrs, sourceErrs...)
		allErrs = append(allErrs, mappingErrs...)
		if len(mappingErrs) > 0 {
			continue
		}

		for dcIdx, deviceClass := range mapping.DeviceClassNames {
			dcPath := mappingPath.Child("deviceClassNames").Index(dcIdx)
			if existing, found := byDeviceClass[deviceClass]; found {
				if err := mergeDeviceClassMapping(existing, current, deviceClass, dcPath); err != nil {
					allErrs = append(allErrs, err)
				}
				continue
			}
			// Each DeviceClass accumulates source names independently.
			entry := current
			entry.sourceNames = current.sourceNames.Clone()
			byDeviceClass[deviceClass] = &entry
		}
	}

	return allErrs
}

// validateDeviceClassMappingFields validates a mapping's resource name and DeviceClass names.
func validateDeviceClassMappingFields(mapping configapi.DeviceClassMapping, mappingPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	if errs := content.IsLabelKey(string(mapping.Name)); len(errs) > 0 {
		allErrs = append(allErrs, field.Invalid(mappingPath.Child("name"), mapping.Name, strings.Join(errs, "; ")))
	}

	if len(string(mapping.Name)) > 253 {
		allErrs = append(allErrs, field.Invalid(mappingPath.Child("name"), mapping.Name, "must not exceed 253 characters"))
	}

	// pods is reserved for the request Kueue synthesizes from the PodSet count.
	// The mapper is only built with DRA on, so until then the name is dormant
	// and refusing it would fail an upgrade over an entry that does nothing.
	if features.Enabled(features.ReservedResourceNameValidation) && features.Enabled(features.KueueDRAIntegration) && mapping.Name == corev1.ResourcePods {
		allErrs = append(allErrs, reservedResourceNameError(mappingPath.Child("name")))
	}

	if len(mapping.DeviceClassNames) == 0 {
		allErrs = append(allErrs, field.Required(mappingPath.Child("deviceClassNames"),
			"at least one device class name is required"))
	}

	if len(mapping.DeviceClassNames) > 8 {
		allErrs = append(allErrs, field.TooMany(mappingPath.Child("deviceClassNames"), len(mapping.DeviceClassNames), 8))
	}

	seenDeviceClassNames := sets.New[corev1.ResourceName]()
	for dcIdx, deviceClass := range mapping.DeviceClassNames {
		dcPath := mappingPath.Child("deviceClassNames").Index(dcIdx)
		allErrs = append(allErrs, validateDeviceClassName(deviceClass, dcPath)...)
		if seenDeviceClassNames.Has(deviceClass) {
			allErrs = append(allErrs, field.Duplicate(dcPath, deviceClass))
		} else {
			seenDeviceClassNames.Insert(deviceClass)
		}
	}

	return allErrs
}

// validateDeviceClassMappingSources validates a mapping's sources and returns its kind and source names.
func validateDeviceClassMappingSources(mapping configapi.DeviceClassMapping, sourcesPath *field.Path) (deviceClassMappingInfo, field.ErrorList) {
	info := deviceClassMappingInfo{
		resourceName: mapping.Name,
		kind:         deviceCountMapping,
		sourceNames:  sets.New[string](),
	}
	if len(mapping.Sources) == 0 {
		return info, nil
	}

	var allErrs field.ErrorList
	celCache := dracel.NewCache(len(mapping.Sources), dracel.Features{})
	counterCount := 0
	hasCapacity := false
	// A device that two sources with the same driver and name both match is charged twice.
	seenSources := sets.New[string]()
	for sIdx, source := range mapping.Sources {
		sourcePath := sourcesPath.Index(sIdx)
		if source.Counter == nil && source.Capacity == nil {
			allErrs = append(allErrs, field.Required(sourcePath, "exactly one source type must be set per entry"))
			continue
		}
		if source.Counter != nil && source.Capacity != nil {
			allErrs = append(allErrs, field.Invalid(sourcePath, "counter+capacity", "exactly one source type must be set per entry"))
			continue
		}
		if source.Counter != nil {
			counterCount++
			if !features.Enabled(features.KueueDRAIntegrationPartitionableDevices) {
				allErrs = append(allErrs, field.Invalid(sourcePath.Child("counter"), true,
					"counter sources require KueueDRAIntegrationPartitionableDevices to be enabled"))
				continue
			}
			counterPath := sourcePath.Child("counter")
			if source.Counter.Name == "" {
				allErrs = append(allErrs, field.Required(counterPath.Child("name"), ""))
			} else if errs := apimachineryutilvalidation.IsDNS1123Label(source.Counter.Name); len(errs) != 0 {
				allErrs = append(allErrs, field.Invalid(counterPath.Child("name"), source.Counter.Name, strings.Join(errs, ",")))
			}
			allErrs = append(allErrs, validateDeviceClassSource(source.Counter.Driver, &source.Counter.DeviceSelector, counterPath, celCache)...)
			if key := source.Counter.Driver + "/" + source.Counter.Name; seenSources.Has(key) {
				allErrs = append(allErrs, field.Duplicate(counterPath, key))
			} else {
				seenSources.Insert(key)
			}
			info.sourceNames.Insert(source.Counter.Name)
		}
		if source.Capacity != nil {
			hasCapacity = true
			if !features.Enabled(features.KueueDRAIntegrationConsumableCapacity) {
				allErrs = append(allErrs, field.Invalid(sourcePath.Child("capacity"), true,
					"capacity sources require KueueDRAIntegrationConsumableCapacity to be enabled"))
				continue
			}
			capacityPath := sourcePath.Child("capacity")
			allErrs = append(allErrs, validateQualifiedName(source.Capacity.Name, capacityPath.Child("name"))...)
			allErrs = append(allErrs, validateDeviceClassSource(source.Capacity.Driver, &source.Capacity.DeviceSelector, capacityPath, celCache)...)
			if key := source.Capacity.Driver + "/" + string(source.Capacity.Name); seenSources.Has(key) {
				allErrs = append(allErrs, field.Duplicate(capacityPath, key))
			} else {
				seenSources.Insert(key)
			}
			info.sourceNames.Insert(string(source.Capacity.Name))
		}
	}
	switch {
	case counterCount > 0 && hasCapacity:
		allErrs = append(allErrs, field.Invalid(sourcesPath, len(mapping.Sources),
			"cannot mix counter and capacity sources in the same mapping"))
	case counterCount > 0:
		info.kind = counterMapping
	case hasCapacity:
		info.kind = capacityMapping
	}
	return info, allErrs
}

// mergeDeviceClassMapping adds current to the mappings already recorded for a DeviceClass.
// Only mappings of the same source kind with disjoint source names can share a DeviceClass.
func mergeDeviceClassMapping(existing *deviceClassMappingInfo, current deviceClassMappingInfo, deviceClass corev1.ResourceName, path *field.Path) *field.Error {
	if current.kind == deviceCountMapping || current.kind != existing.kind {
		return field.Invalid(path, deviceClass, fmt.Sprintf("device class already mapped to resource %s", existing.resourceName))
	}
	if shared := existing.sourceNames.Intersection(current.sourceNames); shared.Len() > 0 {
		return field.Invalid(path, deviceClass,
			fmt.Sprintf("device class already has a %s source for %s %q", current.kind, current.kind, sets.List(shared)[0]))
	}
	existing.sourceNames.Insert(current.sourceNames.UnsortedList()...)
	return nil
}

func validateManagedJobsNamespaceSelector(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList

	// The namespace selector must exempt every prohibitedNamespace
	prohibitedNamespaces := []labels.Set{{corev1.LabelMetadataName: metav1.NamespaceSystem}}
	if c.Namespace != nil && *c.Namespace != "" {
		prohibitedNamespaces = append(prohibitedNamespaces, labels.Set{corev1.LabelMetadataName: *c.Namespace})
	}

	allErrs = append(allErrs, validation.ValidateLabelSelector(c.ManagedJobsNamespaceSelector, validation.LabelSelectorValidationOptions{}, managedJobsNamespaceSelectorPath)...)
	selector, err := metav1.LabelSelectorAsSelector(c.ManagedJobsNamespaceSelector)
	if err != nil {
		return allErrs
	}

	for _, pn := range prohibitedNamespaces {
		if selector.Matches(pn) {
			allErrs = append(allErrs, field.Invalid(managedJobsNamespaceSelectorPath, c.ManagedJobsNamespaceSelector,
				fmt.Sprintf("should not match the %q namespace", pn[corev1.LabelMetadataName])))
		}
	}

	return allErrs
}

func LoadAndValidateFeatureGates(featureGateCLI string, featureGateMap map[string]bool) field.ErrorList {
	var allErrs field.ErrorList
	if featureGateCLI != "" && featureGateMap != nil {
		allErrs = append(allErrs, field.Invalid(featureGatesPath, featureGateMap, "feature gates for CLI and configuration cannot both specified"))
		return allErrs
	}

	if featureGateCLI != "" {
		if err := utilfeature.DefaultMutableFeatureGate.Set(featureGateCLI); err != nil {
			return field.ErrorList{field.Invalid(featureGatesPath, featureGateCLI, err.Error())}
		}
	} else {
		if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(featureGateMap); err != nil {
			return field.ErrorList{field.Invalid(featureGatesPath, featureGateMap, err.Error())}
		}
	}

	return allErrs
}

func validateObjectRetentionPolicies(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	rr := c.ObjectRetentionPolicies
	if rr == nil || rr.Workloads == nil {
		return allErrs
	}
	if rr.Workloads.AfterFinished != nil && rr.Workloads.AfterFinished.Duration < 0 {
		allErrs = append(allErrs, field.Invalid(objectRetentionPoliciesWorkloadsPath.Child("afterFinished"),
			c.ObjectRetentionPolicies.Workloads.AfterFinished, apimachineryvalidation.IsNegativeErrorMsg))
	}
	if rr.Workloads.AfterDeactivatedByKueue != nil && rr.Workloads.AfterDeactivatedByKueue.Duration < 0 {
		allErrs = append(allErrs, field.Invalid(objectRetentionPoliciesWorkloadsPath.Child("afterDeactivatedByKueue"),
			c.ObjectRetentionPolicies.Workloads.AfterDeactivatedByKueue.Duration.String(), apimachineryvalidation.IsNegativeErrorMsg))
	}
	return allErrs
}

func validateTLS(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	if c.TLS == nil {
		return allErrs
	}

	// Validate unparsed values first, then parse.
	// This provides clearer error messages for invalid input.
	_, err := tlsconfig.ParseTLSOptions(c.TLS)
	if err != nil {
		allErrs = append(allErrs, field.Invalid(tlsPath.Root(), c.TLS, err.Error()))
		return allErrs
	}

	// TLS 1.3 cipher suites are not configurable in Go's crypto/tls package.
	// When TLS 1.3 is set as the minimum version, cipher suites must not be specified.
	if c.TLS.MinVersion == "VersionTLS13" && len(c.TLS.CipherSuites) > 0 {
		allErrs = append(allErrs, field.Invalid(tlsPath.Child("cipherSuites"),
			c.TLS.CipherSuites, "may not be specified when `minVersion` is 'VersionTLS13'"))
	}
	return allErrs
}

func validateVisibilityServer(c *configapi.Configuration) field.ErrorList {
	var allErrs field.ErrorList
	if c.VisibilityServer == nil {
		return allErrs
	}
	if c.VisibilityServer.BindAddress != nil {
		if net.ParseIP(*c.VisibilityServer.BindAddress) == nil {
			allErrs = append(allErrs, field.Invalid(visibilityServerBindAddressPath, *c.VisibilityServer.BindAddress, "must be a valid IP address"))
		}
	}
	if c.VisibilityServer.BindPort != nil {
		port := *c.VisibilityServer.BindPort
		if port < 1 || port > 65535 {
			allErrs = append(allErrs, field.Invalid(visibilityServerBindPortPath, port, "must be a valid port number (1-65535)"))
		}
	}
	return allErrs
}

var customLabelNameRegexp = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)

func validateCustomLabels(c *configapi.Configuration) field.ErrorList {
	if len(c.Metrics.CustomLabels) == 0 {
		return nil
	}
	var allErrs field.ErrorList
	seenNames := sets.New[string]()
	countPerSourceKind := make(map[configapi.SourceKind]int)
	if len(c.Metrics.CustomLabels) > maxCustomLabels {
		allErrs = append(allErrs, field.TooMany(customLabelsPath, len(c.Metrics.CustomLabels), maxCustomLabels))
	}
	for i, entry := range c.Metrics.CustomLabels {
		fldPath := customLabelsPath.Index(i)

		if !customLabelNameRegexp.MatchString(entry.Name) {
			allErrs = append(allErrs, field.Invalid(fldPath.Child("name"), entry.Name,
				"must match ^[a-zA-Z][a-zA-Z0-9_]*$"))
		}
		if seenNames.Has(entry.Name) {
			allErrs = append(allErrs, field.Duplicate(fldPath.Child("name"), entry.Name))
		} else {
			seenNames.Insert(entry.Name)
		}
		if entry.SourceLabelKey != "" && entry.SourceAnnotationKey != "" {
			allErrs = append(allErrs, field.Invalid(fldPath, entry,
				"sourceLabelKey and sourceAnnotationKey are mutually exclusive"))
		}
		switch {
		case entry.SourceLabelKey != "":
			allErrs = append(allErrs, validateLabelKey(fldPath.Child("sourceLabelKey"), entry.SourceLabelKey)...)
		case entry.SourceAnnotationKey != "":
			allErrs = append(allErrs, validateLabelKey(fldPath.Child("sourceAnnotationKey"), entry.SourceAnnotationKey)...)
		default:
			allErrs = append(allErrs, validateLabelKey(fldPath.Child("name"), entry.Name)...)
		}

		sourceKind := ptr.Deref(entry.SourceKind, configapi.DefaultCustomMetricLabelSourceKind)
		countPerSourceKind[sourceKind]++
		if sourceKind == configapi.SourceKindWorkload {
			if len(entry.TrackedValues) == 0 {
				allErrs = append(allErrs, field.Invalid(fldPath.Child("trackedValues"), entry.TrackedValues,
					"must not be empty when sourceKind is 'Workload'"))
			}
			if len(entry.TrackedValues) > maxTrackedWlCustomLabelValues {
				allErrs = append(allErrs, field.Invalid(fldPath.Child("trackedValues"), entry.TrackedValues,
					fmt.Sprintf("must not be greater than %d when sourceKind is 'Workload'", maxTrackedWlCustomLabelValues)))
			}
		} else if len(entry.TrackedValues) > maxTrackedCustomLabelValues {
			allErrs = append(allErrs, field.TooMany(fldPath.Child("trackedValues"), len(entry.TrackedValues), maxTrackedCustomLabelValues))
		}
		if sets.New(entry.TrackedValues...).Len() < len(entry.TrackedValues) {
			allErrs = append(allErrs, field.Invalid(fldPath.Child("trackedValues"), entry.TrackedValues, "must not contain duplicates"))
		}
	}

	for _, kind := range slices.Sorted(maps.Keys(countPerSourceKind)) {
		labelLimit, kindSupported := maxCustomLabelsPerSourceKind[kind]
		if !kindSupported {
			allErrs = append(allErrs, field.Invalid(
				customLabelsPath,
				c.Metrics.CustomLabels,
				fmt.Sprintf("unknown source kind: %s", kind),
			))
		} else if count := countPerSourceKind[kind]; count > labelLimit {
			allErrs = append(allErrs, field.Invalid(
				customLabelsPath,
				c.Metrics.CustomLabels,
				fmt.Sprintf("too many custom labels for source kind %s: found %d, expected <= %d", kind, count, labelLimit),
			))
		}
	}

	return allErrs
}

func validateLabelKey(fldPath *field.Path, value string) field.ErrorList {
	if errs := content.IsLabelKey(value); len(errs) > 0 {
		return field.ErrorList{field.Invalid(fldPath, value, strings.Join(errs, "; "))}
	}
	return nil
}

func validateDeviceClassSource(driver string, selector *resourcev1.DeviceSelector, path *field.Path, celCache *dracel.Cache) field.ErrorList {
	var allErrs field.ErrorList
	if driver == "" {
		allErrs = append(allErrs, field.Required(path.Child("driver"), ""))
	} else if len(driver) > resourcev1.DriverNameMaxLength {
		allErrs = append(allErrs, field.Invalid(path.Child("driver"), driver, fmt.Sprintf("must not exceed %d characters", resourcev1.DriverNameMaxLength)))
	} else if errs := apimachineryutilvalidation.IsDNS1123Subdomain(driver); len(errs) != 0 {
		allErrs = append(allErrs, field.Invalid(path.Child("driver"), driver, strings.Join(errs, ",")))
	}
	selectorPath := path.Child("deviceSelector", "cel", "expression")
	if selector.CEL == nil || selector.CEL.Expression == "" {
		allErrs = append(allErrs, field.Required(selectorPath, ""))
	} else {
		result := celCache.GetOrCompile(selector.CEL.Expression)
		if result.Error != nil {
			allErrs = append(allErrs, field.Invalid(selectorPath, selector.CEL.Expression,
				fmt.Sprintf("CEL compilation failed: %v", result.Error)))
		}
	}
	return allErrs
}

// validateQualifiedName is copied from:
// https://github.com/kubernetes/kubernetes/blob/f5ab85e7c9d716e8bc5cf467ba931d8e8123764f/pkg/apis/resource/validation/validation.go#L1342-L1373
func validateQualifiedName(name resourcev1.QualifiedName, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	parts := strings.Split(string(name), "/")
	// Note: unlike validateLabelKey above, this cannot simply delegate to an
	// upstream apimachinery helper — QualifiedName has different validation
	// rules than a label key, and upstream's own equivalent helper has this
	// same multi-slash gap (see TODO below).
	switch len(parts) {
	case 1:
		allErrs = append(allErrs, validateCIdentifier(parts[0], fldPath)...)
	case 2:
		if len(parts[0]) == 0 {
			allErrs = append(allErrs, field.Invalid(fldPath, "", "the domain must not be empty"))
		} else {
			allErrs = append(allErrs, validateDriverName(parts[0], fldPath)...)
		}
		if len(parts[1]) == 0 {
			allErrs = append(allErrs, field.Invalid(fldPath, "", "the name must not be empty"))
		} else {
			allErrs = append(allErrs, validateCIdentifier(parts[1], fldPath)...)
		}
		// TODO: The corresponding declarative validation utility
		// `resourcesQualifiedName` in
		// `staging/src/k8s.io/apimachinery/pkg/api/validate/strfmt.go` has the
		// same gap and should be fixed upstream; not addressed here.
	default:
		allErrs = append(allErrs, field.Invalid(fldPath, string(name), "a qualified name must consist of at most one '/'"))
	}

	return allErrs
}

func validateDriverName(name string, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if len(name) > resourcev1.DeviceMaxDomainLength {
		allErrs = append(allErrs, field.TooLong(fldPath, "" /*unused*/, resourcev1.DeviceMaxDomainLength))
	}
	for _, msg := range apimachineryutilvalidation.IsDNS1123Subdomain(strings.ToLower(name)) {
		allErrs = append(allErrs, field.Invalid(fldPath, name, msg))
	}
	return allErrs
}

// validateCIdentifier is copied from
// https://github.com/kubernetes/kubernetes/blob/f5ab85e7c9d716e8bc5cf467ba931d8e8123764f/pkg/apis/resource/validation/validation.go#L1386-L1395
func validateCIdentifier(id string, fldPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if len(id) > resourcev1.DeviceMaxIDLength {
		allErrs = append(allErrs, field.TooLong(fldPath, "" /*unused*/, resourcev1.DeviceMaxIDLength))
	}
	for _, msg := range content.IsCIdentifier(id) {
		allErrs = append(allErrs, field.Invalid(fldPath, id, msg))
	}
	return allErrs
}

func validateMetrics(metrics configapi.ControllerMetrics) field.ErrorList {
	modePath := field.NewPath("metrics", "accessControlMode")
	if !features.Enabled(features.MetricsAccessControl) {
		if metrics.AccessControlMode != nil {
			return field.ErrorList{field.Forbidden(modePath, "requires the MetricsAccessControl feature gate")}
		}
		return nil
	}
	mode := ptr.Deref(metrics.AccessControlMode, configapi.MetricsAccessControlModeDelegated)
	if mode != configapi.MetricsAccessControlModeDelegated && mode != configapi.MetricsAccessControlModeNone {
		return field.ErrorList{field.NotSupported(modePath, mode, []configapi.MetricsAccessControlMode{
			configapi.MetricsAccessControlModeDelegated, configapi.MetricsAccessControlModeNone,
		})}
	}
	if mode != configapi.MetricsAccessControlModeNone || metrics.BindAddress == "0" {
		return nil
	}
	var allErrs field.ErrorList
	address, err := netip.ParseAddrPort(metrics.BindAddress)
	if err != nil || !address.Addr().Unmap().IsLoopback() || address.Port() == 0 {
		allErrs = append(allErrs, field.Invalid(field.NewPath("metrics", "bindAddress"), metrics.BindAddress,
			"accessControlMode None requires a literal loopback IP and numeric port in the range 1–65535 (for example 127.0.0.1:8443 or [::1]:8443); use Delegated for other addresses"))
	}
	return allErrs
}
