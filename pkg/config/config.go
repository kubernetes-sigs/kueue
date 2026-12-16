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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	inventoryv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/tlsconfig"
)

// ErrWebhookTLSParse is returned when TLS options for the webhook server cannot be parsed.
var ErrWebhookTLSParse = errors.New("unable to parse TLS options for webhook server")

var (
	objectKeySecret         = new(corev1.Secret)
	objectKeyClusterProfile = new(inventoryv1alpha2.ClusterProfile)
)

// fromFile provides an alternative to the deprecated ctrl.ConfigFile().AtPath(path).OfKind(&cfg)
func fromFile(path string, scheme *runtime.Scheme, cfg *configapi.Configuration) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	codecs := serializer.NewCodecFactory(scheme, serializer.EnableStrict)

	// Regardless of if the bytes are of any external version,
	// it will be read successfully and converted into the internal version
	return runtime.DecodeInto(codecs.UniversalDecoder(), content, cfg)
}

// addTo provides an alternative to the deprecated o.AndFrom(&cfg)
func addTo(o *ctrl.Options, cfg *configapi.Configuration) {
	addLeaderElectionTo(o, cfg)
	addCacheByObjectTo(o, cfg)

	if o.Metrics.BindAddress == "" && cfg.Metrics.BindAddress != "" {
		o.Metrics.BindAddress = cfg.Metrics.BindAddress
	}

	if o.PprofBindAddress == "" && cfg.PprofBindAddress != "" {
		o.PprofBindAddress = cfg.PprofBindAddress
	}

	if o.HealthProbeBindAddress == "" && cfg.Health.HealthProbeBindAddress != "" {
		o.HealthProbeBindAddress = cfg.Health.HealthProbeBindAddress
	}

	if o.ReadinessEndpointName == "" && cfg.Health.ReadinessEndpointName != "" {
		o.ReadinessEndpointName = cfg.Health.ReadinessEndpointName
	}

	if o.LivenessEndpointName == "" && cfg.Health.LivenessEndpointName != "" {
		o.LivenessEndpointName = cfg.Health.LivenessEndpointName
	}

	if cfg.Controller != nil {
		if o.Controller.CacheSyncTimeout == 0 && cfg.Controller.CacheSyncTimeout != nil {
			o.Controller.CacheSyncTimeout = *cfg.Controller.CacheSyncTimeout
		}

		if len(o.Controller.GroupKindConcurrency) == 0 && len(cfg.Controller.GroupKindConcurrency) > 0 {
			o.Controller.GroupKindConcurrency = cfg.Controller.GroupKindConcurrency
		}
	}
}

func addCacheByObjectTo(o *ctrl.Options, cfg *configapi.Configuration) {
	if cfg.Namespace == nil {
		// Invalid source; noop. This should not be reached
		// due to prior defaulting/validation.
		return
	}

	// Strip managedFields from all cached objects to reduce memory usage.
	// ManagedFields are server-side apply tracking metadata that no kueue
	// controller reads at runtime, and they can account for 30-50% of
	// cached object size.
	o.Cache.DefaultTransform = ctrlcache.TransformStripManagedFields()

	if o.Cache.ByObject == nil {
		o.Cache.ByObject = make(map[ctrlclient.Object]ctrlcache.ByObject)
	}

	o.Cache.ByObject[objectKeySecret] = ctrlcache.ByObject{
		Namespaces: map[string]ctrlcache.Config{
			*cfg.Namespace: {},
		},
	}
}

func addLeaderElectionTo(o *ctrl.Options, cfg *configapi.Configuration) {
	if cfg.LeaderElection == nil {
		// The source does not have any configuration; noop
		return
	}

	if !o.LeaderElection && cfg.LeaderElection.LeaderElect != nil {
		o.LeaderElection = *cfg.LeaderElection.LeaderElect
	}

	if o.LeaderElectionResourceLock == "" && cfg.LeaderElection.ResourceLock != "" {
		o.LeaderElectionResourceLock = cfg.LeaderElection.ResourceLock
	}

	if o.LeaderElectionNamespace == "" && cfg.LeaderElection.ResourceNamespace != "" {
		o.LeaderElectionNamespace = cfg.LeaderElection.ResourceNamespace
	}

	if o.LeaderElectionID == "" && cfg.LeaderElection.ResourceName != "" {
		o.LeaderElectionID = cfg.LeaderElection.ResourceName
	}

	if o.LeaseDuration == nil && !equality.Semantic.DeepEqual(cfg.LeaderElection.LeaseDuration, metav1.Duration{}) {
		o.LeaseDuration = &cfg.LeaderElection.LeaseDuration.Duration
	}

	if o.RenewDeadline == nil && !equality.Semantic.DeepEqual(cfg.LeaderElection.RenewDeadline, metav1.Duration{}) {
		o.RenewDeadline = &cfg.LeaderElection.RenewDeadline.Duration
	}

	if o.RetryPeriod == nil && !equality.Semantic.DeepEqual(cfg.LeaderElection.RetryPeriod, metav1.Duration{}) {
		o.RetryPeriod = &cfg.LeaderElection.RetryPeriod.Duration
	}

	if o.LeaderElection {
		// When the manager is terminated, the leader manager voluntarily steps down
		// from the leader role as soon as possible.
		o.LeaderElectionReleaseOnCancel = true
	}
}

// SetLeaderElectionConfig gives the leader election lease client its own copy of
// kubeConfig with a dedicated client-side rate limiter. Callers invoke it only when
// leader election is enabled.
//
// The manager kubeConfig carries a single RateLimiter shared by every controller
// client (see cmd/kueue/main.go) and controller-runtime falls back to
// rest.CopyConfig(kubeConfig) for the lease client, which copies that limiter. The
// lease renewals then compete for tokens with every reconcile, so a burst of
// requests under a low clientConnection.qps can delay a renewal past renewDeadline
// and make the manager exit with "leader election lost".
//
// The lease client keeps the configured clientConnection.qps and burst, but in a
// bucket of its own that no controller can drain. The leader election loop is paced
// by leaderElection.retryPeriod and issues at most one get and one update per
// period per replica, so the bucket only matters while the API server is unhealthy.
// A negative clientConnection.qps disables client-side throttling for the lease
// client as well, matching the manager client.
func SetLeaderElectionConfig(o *ctrl.Options, kubeConfig *rest.Config, cfg *configapi.Configuration) {
	leaderConfig := rest.CopyConfig(kubeConfig)
	// Drop the shared limiter so that the REST client builds one from QPS and Burst.
	leaderConfig.RateLimiter = nil
	leaderConfig.QPS = -1
	if cfg.ClientConnection != nil && cfg.ClientConnection.QPS != nil && *cfg.ClientConnection.QPS >= 0 {
		leaderConfig.QPS = *cfg.ClientConnection.QPS
		leaderConfig.Burst = int(ptr.Deref(cfg.ClientConnection.Burst, 0))
	}
	o.LeaderElectionConfig = leaderConfig
}

// AddWebhookSettingsTo is used to add settings to the webhook
// This is separated to a exported function as we need to call this function after the feature gates are parsed.
func AddWebhookSettingsTo(o *ctrl.Options, cfg *configapi.Configuration) error {
	if o.WebhookServer == nil && cfg.Webhook.Port != nil {
		wo := webhook.Options{}
		if cfg.Webhook.Port != nil {
			wo.Port = *cfg.Webhook.Port
		}
		if cfg.Webhook.Host != "" {
			wo.Host = cfg.Webhook.Host
		}

		if cfg.Webhook.CertDir != "" {
			wo.CertDir = cfg.Webhook.CertDir
		}

		// Apply TLS configuration if provided
		if features.Enabled(features.TLSOptions) {
			if cfg.TLS != nil {
				tlsOpts, err := tlsconfig.ParseTLSOptions(cfg.TLS)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrWebhookTLSParse, err)
				}
				builtOpts := tlsconfig.BuildTLSOptions(tlsOpts)
				wo.TLSOpts = append(wo.TLSOpts, builtOpts...)
			}
		}
		o.WebhookServer = webhook.NewServer(wo)
	}
	return nil
}

func Encode(scheme *runtime.Scheme, cfg *configapi.Configuration) (string, error) {
	codecs := serializer.NewCodecFactory(scheme)
	const mediaType = runtime.ContentTypeYAML
	info, ok := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), mediaType)
	if !ok {
		return "", fmt.Errorf("unable to locate encoder -- %q is not a supported media type", mediaType)
	}

	encoder := codecs.EncoderForVersion(info.Serializer, configapi.SchemeGroupVersion)
	buf := new(bytes.Buffer)
	if err := encoder.Encode(cfg, buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Load returns a set of controller options and configuration from the given file, if the config file path is empty
// it used the default configapi values.
func Load(scheme *runtime.Scheme, configFile string) (ctrl.Options, configapi.Configuration, error) {
	var err error
	options := ctrl.Options{
		Scheme: scheme,
	}

	cfg := configapi.Configuration{}
	if configFile == "" {
		scheme.Default(&cfg)
	} else {
		err := fromFile(configFile, scheme, &cfg)
		if err != nil {
			return options, cfg, err
		}
	}
	addTo(&options, &cfg)
	return options, cfg, err
}

// Grants get on ConfigMaps so the scheduling simulator can read the configured
// KubeSchedulerConfiguration ConfigMap (see Configuration.KubeScheduler.ConfigMap) at startup.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get

// Grants get on the ClusterProfile CRD object, which the function below reads at startup to
// decide whether MultiKueue's ClusterProfile support can be enabled. Without it the read
// returns Forbidden instead of NotFound and the manager exits.
// +kubebuilder:rbac:groups="apiextensions.k8s.io",resources=customresourcedefinitions,resourceNames=clusterprofiles.multicluster.x-k8s.io,verbs=get

// ClusterProfileCRDPresent creates the CRD client from kubeConfig and delegates
// to clusterProfileCRDPresentWithClient. Keeping this wrapper preserves the
// original API while enabling dependency injection via the WithClient function.
// It reports whether the ClusterProfile CRD is installed so the caller can avoid
// registering a ClusterProfile watch with no backing cache entry. The downstream
// cache configuration is decoupled into ConfigureClusterProfileCache.
func ClusterProfileCRDPresent(ctx context.Context, kubeConfig *rest.Config) (bool, error) {
	crdClient, err := apiextensionsclient.NewForConfig(kubeConfig)
	if err != nil {
		return false, fmt.Errorf("failed creating the CRD client: %w", err)
	}
	return clusterProfileCRDPresentWithClient(ctx, crdClient)
}

func clusterProfileCRDPresentWithClient(ctx context.Context, crdClient apiextensionsclient.Interface) (bool, error) {
	crd, err := crdClient.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, "clusterprofiles.multicluster.x-k8s.io", metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed loading the ClusterProfile CRD: %w", err)
	}
	if servedVersions := servedCRDVersions(crd); !slices.Contains(servedVersions, inventoryv1alpha2.GroupVersion.Version) {
		return false, fmt.Errorf("the ClusterProfile CRD does not serve %s, which Kueue requires; served versions: %v", inventoryv1alpha2.GroupVersion, servedVersions)
	}
	return true, nil
}

// ConfigureClusterProfileCache registers the ClusterProfile cache entry on the
// manager options. It must only be called when the ClusterProfile CRD is present
// (see ClusterProfileCRDPresent) and runs before NewManager, so it mutates the
// cache options rather than using the manager's RESTMapper.
func ConfigureClusterProfileCache(options *ctrl.Options, cfg configapi.Configuration) {
	if options.Cache.ByObject == nil {
		options.Cache.ByObject = make(map[ctrlclient.Object]ctrlcache.ByObject)
	}
	options.Cache.ByObject[objectKeyClusterProfile] = ctrlcache.ByObject{
		Namespaces: map[string]ctrlcache.Config{
			*cfg.Namespace: {},
		},
	}
}

func servedCRDVersions(crd *apiextensionsv1.CustomResourceDefinition) []string {
	var versions []string
	for _, v := range crd.Spec.Versions {
		if v.Served {
			versions = append(versions, v.Name)
		}
	}
	return versions
}
