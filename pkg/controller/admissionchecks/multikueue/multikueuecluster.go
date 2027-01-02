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

package multikueue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	apiwait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	inventoryv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
	"sigs.k8s.io/cluster-inventory-api/pkg/access"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue/capacityprovider"
	mkindexer "sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue/indexer"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utildqo "sigs.k8s.io/kueue/pkg/util/dqo"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilwait "sigs.k8s.io/kueue/pkg/util/wait"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	eventChBufferSize = 10

	// this set will provide waiting time between 0 to 5m20s
	retryIncrement      = 5 * time.Second
	retryMaxSteps       = 7
	resyncRetryInterval = 5 * time.Second

	// A watch that ends sooner than this after it opened is reopened with a backoff.
	minHealthyWatchDuration = 10 * time.Second

	// Bounds how long establishWatch waits for client.Watch(). The schedule
	// (1m, 2m, 4m, 8m, 10m, ...) catches hung remotes quickly while the cap
	// covers the apiserver cold cache + conversion warmup path documented in
	// kubernetes/kubernetes#136950 (~8 min at 50k Workloads). v1beta2 does
	// not exercise that path today; the cap is a guard. See #11206.
	initialEstablishTimeout = 1 * time.Minute
	maxEstablishTimeout     = 10 * time.Minute
)

var (
	errWatchEstablishTimeout      = errors.New("watch establishment timed out")
	errWatchEstablishInProgress   = errors.New("watch establishment is already in progress")
	errClusterProfileAPINotServed = errors.New("the ClusterProfile API is not served")
	errClusterProfileGateDisabled = errors.New("MultiKueueClusterProfile feature gate is disabled")
	errTokenFileNotAllowed        = errors.New("tokenFile is not allowed")
	errBearerTokenFileNotAllowed  = errors.New("bearerTokenFile is not allowed")
	errUntrustedServerEndpoint    = errors.New("untrusted server endpoint")
	errKubeConfigPathEmpty        = errors.New("kubeconfig path must not be empty")
	errStatusUpdateFailed         = errors.New("failed to update MultiKueueCluster status")

	establishBackoff = utilwait.NewBackoff(initialEstablishTimeout, maxEstablishTimeout, 2, 0)

	// remoteDiscoveryTimeout bounds each discovery request sent to a worker. Discovery requests take
	// no context, so without it a worker that never answers them would hang the connection attempt.
	// It is below initialEstablishTimeout, so that a single stalled request fails the attempt with its own error.
	remoteDiscoveryTimeout = 30 * time.Second
)

// retryAfter returns an exponentially increasing interval between
// 0 and 2^(retryMaxSteps-1) * retryIncrement
func retryAfter(failedAttempts uint) time.Duration {
	if failedAttempts == 0 {
		return 0
	}
	return (1 << (min(failedAttempts, retryMaxSteps) - 1)) * retryIncrement
}

type clientWithWatchBuilder func(ctx context.Context, config *clientConfig, options client.Options) (SelectivelyCachingClient, error)

type clientConfig struct {
	Kubeconfig       []byte
	RestConfig       *rest.Config
	ClientConnection *configapi.ClientConnection
}

func (c *clientConfig) initialRESTConfig() (*rest.Config, error) {
	if c.RestConfig != nil {
		return rest.CopyConfig(c.RestConfig), nil
	}
	restConfig, err := clientcmd.RESTConfigFromKubeConfig(c.Kubeconfig)
	if err != nil {
		return nil, err
	}
	return restConfig, nil
}

func (c *clientConfig) toRESTConfig() (*rest.Config, error) {
	restConfig, err := c.initialRESTConfig()
	if err != nil {
		return nil, err
	}

	if c.ClientConnection != nil && features.Enabled(features.MultiKueueReuseClientConnectionConfigForWorkers) {
		hasQPS := c.ClientConnection.QPS != nil
		hasBurst := c.ClientConnection.Burst != nil
		if hasQPS {
			restConfig.QPS = *c.ClientConnection.QPS
		}
		if hasBurst {
			restConfig.Burst = int(*c.ClientConnection.Burst)
		}
		if hasQPS || hasBurst {
			// The direct client and remote cache are built from this config, so setting
			// the limiter here makes both consume the same per-cluster request budget.
			// It must replace an existing limiter because rest.Config ignores QPS and
			// Burst when RateLimiter is already set.
			restConfig.RateLimiter = nil
			if restConfig.QPS >= 0 {
				qps := restConfig.QPS
				if qps == 0 {
					qps = rest.DefaultQPS
				}
				burst := restConfig.Burst
				if burst == 0 {
					burst = rest.DefaultBurst
				}
				restConfig.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(qps, burst)
			}
		}
	}
	return restConfig, nil
}

// workloadEvent requests the reconciliation of a manager Workload.
type workloadEvent struct {
	workload *kueue.Workload
	// priority is the workqueue priority of the request; nil means the default priority.
	priority *int
	// previousCluster is a worker cluster that still holds remote objects of the workload
	// although the workload neither names nor nominates it; empty means there is none.
	previousCluster string
}

type connectionAttempt struct {
	config *clientConfig
	cancel context.CancelFunc
	done   chan struct{}
	// A superseded attempt can still be cleaning up when its replacement is scheduled.
	superseded bool
	// Only the goroutine running the attempt decides its backoff.
	watchInProgress bool
}

type connectionResult struct {
	config       *clientConfig
	shouldResync bool
	retryAfter   *time.Duration
	err          error
}

type remoteClient struct {
	clusterName    string
	localClient    client.Client
	client         SelectivelyCachingClient
	wlUpdateCh     chan<- event.TypedGenericEvent[workloadEvent]
	watchEndedCh   chan<- event.GenericEvent
	cqUpdateCh     chan<- event.TypedGenericEvent[kueue.ClusterQueueReference]
	watchCancel    func()
	watchers       sync.WaitGroup
	config         *clientConfig
	origin         string
	adapters       map[string]jobframework.MultiKueueAdapter
	dispatcherName string

	// watchEstablishing marks, per watch kind, whether a watch of that kind is being opened, so that
	// a slow open of one kind does not block the others. A watch kind is the adapter's GVK string
	// (e.g. "batch/v1, Kind=Job"), the key of adapters, or "Workload.kueue.x-k8s.io" for the Workload watch.
	watchEstablishing map[string]*atomic.Bool

	// adapterWatchFailingSince maps the watch kind of each adapter watch that cannot be opened to
	// the time of its first failed attempt. An entry is removed when the watch opens, and all entries
	// are removed when the worker configuration changes. Protected by mu.
	adapterWatchFailingSince map[string]time.Time

	connState connectionState

	failedConnAttempts   uint
	retryConnNextAttempt metav1.Time

	// Held during updateConfigAndRefreshWatchers. Without it, one stuck remote
	// would stall every other cluster's reconcile via clustersReconciler.lock.
	// See #11297.
	updateConfigLock sync.Mutex
	// Reconcile can replace an attempt while the worker is blocked in discovery or watch setup.
	attemptMu sync.Mutex
	attempt   *connectionAttempt
	outcome   *connectionResult
	// resyncPending tracks whether a workload resync after reconnect is pending
	// due to a previous list failure. Protected by updateConfigLock.
	resyncPending bool

	clock clock.Clock

	// For unit testing only. There is now need of creating fully functional remote clients in the unit tests
	// and creating valid kubeconfig content is not trivial.
	// The full client creation and usage is validated in the integration and e2e tests.
	builderOverride clientWithWatchBuilder

	mu sync.RWMutex
}

// connectionState holds a remote client's connection status. Its own mutex guards the fields.
type connectionState struct {
	mu                     sync.RWMutex
	connected              bool
	pendingDisconnectSince *time.Time
	// disconnectedSince is when the client last became disconnected: the watch dropping, or the
	// client's creation for one that has never connected. It becomes nil only when a fully
	// established connection (markConnected) clears it, and is preserved across failed reconnect
	// attempts, so the worker-lost grace measures from the first loss, not the latest failed retry.
	disconnectedSince *time.Time
}

func (c *connectionState) isConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

func (c *connectionState) lostSince() *time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.disconnectedSince
}

// markConnected records a fully established connection, clearing the recorded loss time.
func (c *connectionState) markConnected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected = true
	c.disconnectedSince = nil
	c.pendingDisconnectSince = nil
}

// recordPendingDisconnect records when the Workload watch ended without yet marking the worker
// disconnected. A successful replacement watch clears this time; a failed replacement uses it to
// start the worker-lost grace period from the original watch loss.
func (c *connectionState) recordPendingDisconnect(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.connected && c.pendingDisconnectSince == nil {
		c.pendingDisconnectSince = &now
	}
}

func (c *connectionState) clearPendingDisconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pendingDisconnectSince = nil
}

// markDisconnected transitions to disconnected, recording now as the first-drop time only if
// none is recorded yet (so repeated failed reconnects preserve the first loss). It returns
// whether the client was connected, i.e. whether this call is the first drop of the streak.
func (c *connectionState) markDisconnected(now time.Time) (wasConnected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wasConnected = c.connected
	c.connected = false
	if c.disconnectedSince == nil {
		if c.pendingDisconnectSince != nil {
			c.disconnectedSince = c.pendingDisconnectSince
		} else {
			c.disconnectedSince = &now
		}
	}
	c.pendingDisconnectSince = nil
	return wasConnected
}

func newRemoteClient(
	localClient client.Client,
	wlUpdateCh chan<- event.TypedGenericEvent[workloadEvent],
	watchEndedCh chan<- event.GenericEvent,
	cqUpdateCh chan<- event.TypedGenericEvent[kueue.ClusterQueueReference],
	origin, clusterName string,
	adapters map[string]jobframework.MultiKueueAdapter,
) *remoteClient {
	rc := &remoteClient{
		clusterName:    clusterName,
		wlUpdateCh:     wlUpdateCh,
		watchEndedCh:   watchEndedCh,
		cqUpdateCh:     cqUpdateCh,
		localClient:    localClient,
		origin:         origin,
		adapters:       adapters,
		dispatcherName: configapi.MultiKueueDispatcherModeAllAtOnce,
		clock:          clock.RealClock{},
	}
	// Start in the disconnected state, tracking the loss from creation. If the worker is
	// unreachable when the client is created (e.g. the admitting worker is down right after a
	// manager restart, so building the client fails before it is ever marked connected), the
	// worker-lost grace still runs from here and the workload is eventually retried, instead of
	// the grace never starting and the workload requeuing forever.
	rc.connState.markDisconnected(rc.clock.Now())
	return rc
}

func newClientWithWatch(ctx context.Context, config *clientConfig, options client.Options) (SelectivelyCachingClient, error) {
	restConfig, err := config.toRESTConfig()
	if err != nil {
		return nil, err
	}

	mapper, err := newRemoteRESTMapper(restConfig)
	if err != nil {
		return nil, err
	}
	options.Mapper = mapper

	directClient, err := client.NewWithWatch(restConfig, options)
	if err != nil {
		return nil, err
	}

	if !features.Enabled(features.DQOMultiKueueCapacityProvider) {
		return NewNeverCachingClient(directClient), nil
	}

	cachedKinds := sets.New(
		kueue.SchemeGroupVersion.WithKind("ClusterQueue").GroupKind(),
		kueue.SchemeGroupVersion.WithKind("LocalQueue").GroupKind(),
	)

	indexOpts := []CacheIndexOption{
		{
			Object:       &kueue.LocalQueue{},
			Field:        indexer.QueueClusterQueueKey,
			ExtractValue: indexer.IndexQueueClusterQueue,
		},
	}

	return NewSelectivelyCachingClient(ctx, restConfig, mapper, directClient, options.Scheme, cachedKinds, indexOpts)
}

// newRemoteRESTMapper returns the RESTMapper shared by the direct client and the remote cache. Its
// discovery requests time out after remoteDiscoveryTimeout. The timeout is set on a copy of the config
// that only discovery uses, because list and watch requests must stay open.
func newRemoteRESTMapper(restConfig *rest.Config) (apimeta.RESTMapper, error) {
	discoveryConfig := rest.CopyConfig(restConfig)
	discoveryConfig.Timeout = remoteDiscoveryTimeout
	discoveryHTTPClient, err := rest.HTTPClientFor(discoveryConfig)
	if err != nil {
		return nil, fmt.Errorf("creating discovery HTTP client: %w", err)
	}
	mapper, err := apiutil.NewDynamicRESTMapper(discoveryConfig, discoveryHTTPClient)
	if err != nil {
		return nil, fmt.Errorf("creating RESTMapper: %w", err)
	}
	return mapper, nil
}

type workloadKueueWatcher struct{}

var _ jobframework.MultiKueueWatcher = (*workloadKueueWatcher)(nil)

func (*workloadKueueWatcher) GetEmptyList() client.ObjectList {
	return &kueue.WorkloadList{}
}

func (*workloadKueueWatcher) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	wl, isWl := o.(*kueue.Workload)
	if !isWl {
		return nil, errors.New("not a workload")
	}
	return []types.NamespacedName{client.ObjectKeyFromObject(wl)}, nil
}

func (rc *remoteClient) resetFailedConnAttempt() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.failedConnAttempts = 0
	rc.retryConnNextAttempt = metav1.Time{}
}

func (rc *remoteClient) increaseFailedConnAttempt() *time.Duration {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.failedConnAttempts++
	d := retryAfter(rc.failedConnAttempts)
	rc.retryConnNextAttempt = metav1.NewTime(rc.clock.Now().Add(d))
	return &d
}

func (rc *remoteClient) deferConnAttempt(d time.Duration) *time.Duration {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.retryConnNextAttempt = metav1.NewTime(rc.clock.Now().Add(d))
	return &d
}

func (rc *remoteClient) connectionFailureBackoff(watchInProgress bool) *time.Duration {
	if watchInProgress {
		return rc.deferConnAttempt(retryIncrement)
	}
	return rc.increaseFailedConnAttempt()
}

// updateConfigAndRefreshWatchers - will try to recreate the k8s client and restart watching if the new config is different than
// the one currently used, a reconnect was requested, or the client was marked as disconnected.
// Returns whether the watchers were refreshed, a duration to retry after if the error is non-permanent, and any error encountered.
func (rc *remoteClient) updateConfigAndRefreshWatchers(watchCtx context.Context, config *clientConfig) (bool, *time.Duration, error) {
	return rc.refreshWatchers(watchCtx, config, nil)
}

func (rc *remoteClient) refreshWatchers(watchCtx context.Context, config *clientConfig, attempt *connectionAttempt) (bool, *time.Duration, error) {
	configChanged := !equality.Semantic.DeepEqual(config, rc.config)
	connected := rc.connState.isConnected()
	if !configChanged && connected {
		return false, nil, nil
	}

	rc.StopWatchers()
	if attempt != nil && watchCtx.Err() != nil {
		return false, nil, watchCtx.Err()
	}

	if configChanged {
		rc.config = config
		// The failures were on the previous worker configuration. With the same configuration they are
		// kept across reconnects, so that a watch that keeps failing is still reported once it has been
		// failing for workerLostTimeout.
		rc.clearAdapterWatchFailures()
		rc.resetFailedConnAttempt()
	}

	if !connected {
		if untilNextAttempt := rc.getRetryConnNextAttempt().Sub(rc.clock.Now()); untilNextAttempt > 0 {
			return false, &untilNextAttempt, nil
		}
	}

	var watchCancel context.CancelFunc
	if attempt == nil {
		watchCtx, watchCancel = context.WithCancel(watchCtx)
	} else {
		watchCancel = attempt.cancel
	}
	rc.setWatchCancel(watchCancel)

	retryDelay := func(watchInProgress bool) *time.Duration {
		if attempt != nil {
			// Commit the backoff with the outcome: cancellation can still win during cleanup.
			attempt.watchInProgress = watchInProgress
			return nil
		}
		return rc.connectionFailureBackoff(watchInProgress)
	}

	builder := newClientWithWatch
	if rc.builderOverride != nil {
		builder = rc.builderOverride
	}
	remoteClient, err := builder(watchCtx, config, client.Options{Scheme: rc.localClient.Scheme()})
	if err != nil {
		return false, retryDelay(false), err
	}

	rc.setClient(remoteClient)

	// Open the watches before marking the client connected: newWatcher only opens the watch, and
	// startWatcher returns a func that begins consuming it. We invoke those funcs only after
	// markConnected, so no watch goroutine delivers an event while the client still looks disconnected.
	// Without exec credentials, an adapter watch that fails to open here is retried in its goroutine
	// after markConnected.
	var startWatcherCallbacks []func()

	// Nothing reads the opened watches before markConnected, and a watch delivers its first event only
	// to a reader or a Stop call. If the attempt fails, stop them and the remote cache, so that their
	// requests do not stay open until the next attempt.
	var openedWatches []watch.Interface
	attemptSucceeded := false
	defer func() {
		if attemptSucceeded {
			return
		}
		rc.StopWatchers()
		for _, w := range openedWatches {
			w.Stop()
		}
	}()

	workloadKind := kueue.SchemeGroupVersion.WithKind("Workload").GroupKind().String()
	workloadWatch, err := rc.newWatcher(watchCtx, workloadKind, &workloadKueueWatcher{})
	if err != nil {
		return false, retryDelay(errors.Is(err, errWatchEstablishInProgress)), err
	}
	openedWatches = append(openedWatches, workloadWatch)
	startWatcherCallbacks = append(startWatcherCallbacks, rc.startWatcher(watchCtx, workloadKind, &workloadKueueWatcher{}, workloadWatch))

	// add a watch for all the adapters implementing multiKueueWatcher
	for kind, adapter := range rc.adapters {
		watcher, implementsWatcher := adapter.(jobframework.MultiKueueWatcher)
		if !implementsWatcher {
			continue
		}
		adapterWatch, err := rc.newWatcher(watchCtx, kind, watcher)
		if err != nil && rc.usesExecCredentials() {
			// Retrying in the watcher goroutine could wait on a hung exec plugin and block
			// StopWatchers, so fail the connection attempt and retry it from the reconciler.
			if errors.Is(err, errWatchEstablishInProgress) {
				return false, rc.deferConnAttempt(retryIncrement), err
			}
			err = fmt.Errorf("establishing watcher for %s: %w", kind, err)
			return false, rc.increaseFailedConnAttempt(), utillogging.ErrorWithValues(err, "watchKind", kind)
		}
		if err != nil {
			// Not being able to set up an adapter watcher is not ideal, but the
			// Workload watcher is sufficient to keep the worker connected.
			ctrl.LoggerFrom(watchCtx).Error(err, "Unable to establish the watcher", "watchKind", kind)
			rc.markAdapterWatchFailing(kind)
			startWatcherCallbacks = append(startWatcherCallbacks, rc.startWatcher(watchCtx, kind, watcher, nil))
			continue
		}
		rc.clearAdapterWatchFailing(kind)
		openedWatches = append(openedWatches, adapterWatch)
		startWatcherCallbacks = append(startWatcherCallbacks, rc.startWatcher(watchCtx, kind, watcher, adapterWatch))
	}
	if features.Enabled(features.DQOMultiKueueCapacityProvider) {
		if err := rc.startQueueWatchers(watchCtx, rc.establishTimeout()); err != nil {
			return false, retryDelay(false), err
		}
	}

	if attempt != nil {
		// Once cancellation wins, the deferred cleanup owns these watches.
		rc.attemptMu.Lock()
		defer rc.attemptMu.Unlock()
		if err := watchCtx.Err(); err != nil {
			return false, nil, err
		}
	}
	attemptSucceeded = true
	rc.connState.markConnected()
	for _, startWatcher := range startWatcherCallbacks {
		startWatcher()
	}

	rc.resetFailedConnAttempt()
	return true, nil, nil
}

// admissionChecksUsingCluster returns the names of the MultiKueue AdmissionChecks whose
// MultiKueueConfig lists the cluster of this remote client.
func (rc *remoteClient) admissionChecksUsingCluster(ctx context.Context) (sets.Set[kueue.AdmissionCheckReference], error) {
	configs := &kueue.MultiKueueConfigList{}
	if err := rc.localClient.List(ctx, configs, client.MatchingFields{mkindexer.UsingMultiKueueClusters: rc.clusterName}); err != nil {
		return nil, fmt.Errorf("listing MultiKueueConfigs using the cluster: %w", err)
	}
	checks := sets.New[kueue.AdmissionCheckReference]()
	for i := range configs.Items {
		acs, err := admissionChecksUsingConfig(ctx, rc.localClient, configs.Items[i].Name)
		if err != nil {
			return nil, fmt.Errorf("listing AdmissionChecks using MultiKueueConfig %q: %w", configs.Items[i].Name, err)
		}
		for j := range acs {
			checks.Insert(kueue.AdmissionCheckReference(acs[j].Name))
		}
	}
	return checks, nil
}

// hasPendingCheck returns true when the Workload has a Pending admission check from the set.
func hasPendingCheck(wl *kueue.Workload, checks sets.Set[kueue.AdmissionCheckReference]) bool {
	return slices.ContainsFunc(wl.Status.AdmissionChecks, func(state kueue.AdmissionCheckState) bool {
		return state.State == kueue.CheckStatePending && checks.Has(state.Name)
	})
}

func (rc *remoteClient) requeueWorkloadsForCluster(ctx context.Context) *time.Duration {
	log := ctrl.LoggerFrom(ctx)
	var checks sets.Set[kueue.AdmissionCheckReference]
	if rc.dispatcherName == configapi.MultiKueueDispatcherModeAllAtOnce {
		var err error
		checks, err = rc.admissionChecksUsingCluster(ctx)
		if err != nil {
			log.Error(err, "Failed to list the MultiKueue AdmissionChecks using the cluster for resync after reconnect")
			retryAfter := resyncRetryInterval
			return &retryAfter
		}
	}
	wls := &kueue.WorkloadList{}
	if err := rc.localClient.List(ctx, wls); err != nil {
		log.Error(err, "Failed to list manager Workloads for resync after reconnect")
		retryAfter := resyncRetryInterval
		return &retryAfter
	}
	for i := range wls.Items {
		wl := &wls.Items[i]
		// Under AllAtOnce, also resync a Workload with quota reserved and a Pending check using
		// this cluster: it is not nominated on the cluster if the cluster was disconnected at nomination.
		isPendingAllAtOnce := rc.dispatcherName == configapi.MultiKueueDispatcherModeAllAtOnce &&
			workload.HasQuotaReservation(wl) && hasPendingCheck(wl, checks)
		if ptr.Deref(wl.Status.ClusterName, "") != rc.clusterName &&
			!slices.Contains(wl.Status.NominatedClusterNames, rc.clusterName) &&
			!isPendingAllAtOnce {
			continue
		}
		// A finished workload only needs its remote objects removed. The re-established
		// watch replays an ADDED event for every remote object that still exists, which
		// queues the workload, so the resync would only read the worker again for nothing.
		if wl.DeletionTimestamp.IsZero() && workload.IsFinished(wl) {
			continue
		}
		// Low priority, so that requeueing every workload of the worker does not delay
		// other workloads. A real event for the workload still raises its priority.
		rc.queueWorkloadEvent(ctx, client.ObjectKeyFromObject(wl), new(handler.LowPriority))
	}
	return nil
}

// resyncWorkloadsForCluster requeues the worker's Workloads, retrying a failed list until ctx is cancelled.
func (rc *remoteClient) resyncWorkloadsForCluster(ctx context.Context) {
	for {
		retryAfter := rc.requeueWorkloadsForCluster(ctx)
		if retryAfter == nil {
			return
		}
		if !rc.waitOrDone(ctx, *retryAfter) {
			return
		}
	}
}

// cancelOnStopWatcher carries the establishment context's cancel func so it
// runs when Stop is called, satisfying govet's lostcancel check without
// shortening the watch's stream lifetime on the success path.
type cancelOnStopWatcher struct {
	watch.Interface
	cancel context.CancelFunc
}

func (cw *cancelOnStopWatcher) Stop() {
	cw.Interface.Stop()
	cw.cancel()
}

// establishWatch opens a MultiKueue remote watch, bounded by the given
// timeout. On timeout the in-flight Watch is canceled and
// errWatchEstablishTimeout is returned so the caller falls back to the
// standard failedConnAttempts / retryAfter backoff in updateConfigAndRefreshWatchers.
func establishWatch(
	ctx context.Context,
	c client.WithWatch,
	obj client.ObjectList,
	origin string,
	timeout time.Duration,
	establishing *atomic.Bool,
	shouldWatchHonorsCancellation bool,
) (watch.Interface, error) {
	if !establishing.CompareAndSwap(false, true) {
		return nil, errWatchEstablishInProgress
	}
	type result struct {
		w   watch.Interface
		err error
	}
	resultCh := make(chan result, 1)
	establishCtx, cancel := context.WithCancel(ctx)

	go func() {
		w, err := c.Watch(establishCtx, obj,
			client.MatchingLabels{kueue.MultiKueueOriginLabel: origin},
			&client.ListOptions{Raw: &metav1.ListOptions{AllowWatchBookmarks: true}},
		)
		resultCh <- result{w: w, err: err}
	}()

	select {
	case r := <-resultCh:
		establishing.Store(false)
		if r.err != nil {
			cancel()
			return nil, r.err
		}
		return &cancelOnStopWatcher{Interface: r.w, cancel: cancel}, nil
	case <-time.After(timeout):
		cancel()
		cleanup := func() {
			defer establishing.Store(false)
			if r := <-resultCh; r.w != nil {
				r.w.Stop()
			}
		}
		if shouldWatchHonorsCancellation {
			go cleanup()
		} else {
			cleanup()
		}
		return nil, errWatchEstablishTimeout
	}
}

func (rc *remoteClient) newWatcher(ctx context.Context, kind string, w jobframework.MultiKueueWatcher) (watch.Interface, error) {
	return establishWatch(ctx, rc.getClient(), w.GetEmptyList(), rc.origin, rc.establishTimeout(), rc.watchEstablishingFor(kind), !rc.usesExecCredentials())
}

// establishTimeout bounds how long a connection attempt waits for the worker to open a watch or sync a cache.
func (rc *remoteClient) establishTimeout() time.Duration {
	return establishBackoff.WaitTime(int(rc.getFailedConnAttempts()) + 1)
}

// usesExecCredentials reports whether the client gets its credentials from an exec plugin.
// A Watch call can then ignore cancellation, so establishWatch waits for it to return.
func (rc *remoteClient) usesExecCredentials() bool {
	return rc.config.usesExecCredentials()
}

func (config *clientConfig) usesExecCredentials() bool {
	return config != nil && config.RestConfig != nil && config.RestConfig.ExecProvider != nil
}

func (rc *remoteClient) watchEstablishingFor(kind string) *atomic.Bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.watchEstablishing == nil {
		rc.watchEstablishing = make(map[string]*atomic.Bool)
	}
	if establishing, found := rc.watchEstablishing[kind]; found {
		return establishing
	}
	establishing := &atomic.Bool{}
	rc.watchEstablishing[kind] = establishing
	return establishing
}

// startWatcher returns a callback that starts a watcher and keeps it alive until its context is cancelled.
func (rc *remoteClient) startWatcher(ctx context.Context, kind string, w jobframework.MultiKueueWatcher, initialWatcher watch.Interface) func() {
	_, isWorkload := w.(*workloadKueueWatcher)
	loop := &watchLoop{
		rc:         rc,
		kind:       kind,
		w:          w,
		log:        ctrl.LoggerFrom(ctx).WithValues("watchKind", kind),
		isWorkload: isWorkload,
	}
	return func() {
		rc.runWatcher(func() {
			loop.run(ctx, initialWatcher)
		})
	}
}

// watchLoop keeps the watch of one kind open on a worker cluster, reopening it when it ends.
//
// The Workload watch is handled differently from the adapter (job) watches: it alone decides
// whether the worker is connected. MultiKueue learns the state of remote Workloads, and so whether
// they are admitted or lost, only through it. Without it the worker is disconnected, which
// eventually evicts the workloads admitted there. An adapter watch only mirrors the status of the
// remote jobs of its kind, so a worker without exec credentials stays connected while it is down
// and the adapter watch is reopened on its own. A problem with one job kind then cannot evict
// workloads of other kinds; a watch that keeps failing is reported in the Active condition instead.
//
// With exec credentials, the end of any watch disconnects the worker and the reconciler reconnects
// it, because reopening a watch here could wait on a hung exec plugin.
type watchLoop struct {
	rc         *remoteClient
	kind       string
	w          jobframework.MultiKueueWatcher
	log        logr.Logger
	isWorkload bool

	// failedAttempts counts failed opens and watches that ended soon after they opened,
	// for the reopen backoff. A watch that stays open long enough resets it.
	failedAttempts uint
}

// run consumes watcher, then reopens the watch each time it ends, until ctx is cancelled or the
// worker is disconnected. A nil watcher is opened first.
func (l *watchLoop) run(ctx context.Context, watcher watch.Interface) {
	// The context can be cancelled before the first loop check; stop the
	// open watcher so its stream reader is not left blocked.
	defer func() {
		if watcher != nil {
			watcher.Stop()
		}
	}()
	for ctx.Err() == nil {
		if watcher == nil {
			var keepRunning bool
			watcher, keepRunning = l.open(ctx)
			if !keepRunning {
				return
			}
			if watcher == nil {
				continue
			}
		}

		l.log.V(3).Info("Starting watch")
		watchStarted := l.rc.clock.Now()
		l.rc.consumeWatch(ctx, l.log, watcher, l.w)
		watcher.Stop()
		watcher = nil
		if !l.afterWatchEnded(ctx, watchStarted) {
			return
		}
	}
}

// open opens a new watch. It returns false when the loop must stop. A nil watch with true
// means the attempt failed and the backoff before the next attempt has elapsed.
func (l *watchLoop) open(ctx context.Context) (watch.Interface, bool) {
	watcher, err := l.rc.newWatcher(ctx, l.kind, l.w)
	if ctx.Err() != nil {
		// StopWatchers cancelled the open, so the watch did not fail. Its caller
		// reconnects, disconnects or removes the worker.
		if watcher != nil {
			watcher.Stop()
		}
		return nil, false
	}
	if err != nil {
		if l.isWorkload {
			l.disconnectWorker(ctx)
			return nil, false
		}
		if firstFailure := l.rc.markAdapterWatchFailing(l.kind); firstFailure {
			// Let the reconciler start tracking how long the watch has been failing.
			l.rc.queueWatchEndedEvent(ctx)
		}
		l.failedAttempts++
		l.log.Error(err, "Unable to establish the watcher; retrying", "retryAfter", retryAfter(l.failedAttempts))
		return nil, l.rc.waitOrDone(ctx, retryAfter(l.failedAttempts))
	}
	l.afterWatchOpened(ctx)
	return watcher, true
}

func (l *watchLoop) afterWatchOpened(ctx context.Context) {
	if !l.isWorkload {
		if wasFailing := l.rc.clearAdapterWatchFailing(l.kind); wasFailing {
			// Let the reconciler remove the watch from the Active condition.
			l.rc.queueWatchEndedEvent(ctx)
		}
		return
	}
	l.rc.connState.clearPendingDisconnect()
	// The new watch replays only the remote Workloads that still exist, so
	// requeue the worker's Workloads to catch the ones deleted while no watch was open.
	l.rc.resyncWorkloadsForCluster(ctx)
}

// afterWatchEnded handles the end of a watch that started at watchStarted. It returns false
// when the loop must stop.
func (l *watchLoop) afterWatchEnded(ctx context.Context, watchStarted time.Time) bool {
	l.log.V(3).Info("Watch ended", "ctxErr", ctx.Err())
	if ctx.Err() != nil {
		return false
	}
	if l.rc.usesExecCredentials() {
		// Reopening the watch here could wait on a hung exec plugin, keeping the worker
		// connected and blocking StopWatchers. Disconnect and let the reconciler reconnect.
		l.disconnectWorker(ctx)
		return false
	}
	if l.isWorkload {
		l.rc.connState.recordPendingDisconnect(l.rc.clock.Now())
	}
	if l.rc.clock.Since(watchStarted) >= minHealthyWatchDuration {
		l.failedAttempts = 0
		return true
	}
	// Back off a watch that keeps ending right after it opens, instead of reopening it in a tight loop.
	l.failedAttempts++
	l.log.V(2).Info("Watch ended soon after it started; delaying the reopen", "retryAfter", retryAfter(l.failedAttempts))
	return l.rc.waitOrDone(ctx, retryAfter(l.failedAttempts))
}

// disconnectWorker marks the worker disconnected and, on the first loss, queues a reconcile to reconnect it.
func (l *watchLoop) disconnectWorker(ctx context.Context) {
	if wasConnected := l.rc.connState.markDisconnected(l.rc.clock.Now()); wasConnected {
		l.log.V(1).Info("Lost the watch on the worker cluster, queueing a reconcile to reconnect")
		l.rc.queueWatchEndedEvent(ctx)
	}
}

// markAdapterWatchFailing records a failed attempt to open the adapter watch of kind. It returns
// whether this is the first failure since the watch was last open.
func (rc *remoteClient) markAdapterWatchFailing(kind string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, found := rc.adapterWatchFailingSince[kind]; found {
		return false
	}
	if rc.adapterWatchFailingSince == nil {
		rc.adapterWatchFailingSince = make(map[string]time.Time)
	}
	rc.adapterWatchFailingSince[kind] = rc.clock.Now()
	return true
}

// clearAdapterWatchFailing records that the adapter watch of kind is open. It returns whether
// the watch was failing before.
func (rc *remoteClient) clearAdapterWatchFailing(kind string) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if _, found := rc.adapterWatchFailingSince[kind]; !found {
		return false
	}
	delete(rc.adapterWatchFailingSince, kind)
	return true
}

func (rc *remoteClient) clearAdapterWatchFailures() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.adapterWatchFailingSince = nil
}

// adapterWatchFailure is an adapter watch that has not opened since the time in since.
type adapterWatchFailure struct {
	kind  string
	since time.Time
}

// adapterWatchFailuresOlderThan returns, sorted by kind, the adapter watches that have been
// failing for at least threshold. It also returns how long until the next failing watch reaches
// threshold, or nil if no other watch is failing.
func (rc *remoteClient) adapterWatchFailuresOlderThan(threshold time.Duration) ([]adapterWatchFailure, *time.Duration) {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	var failures []adapterWatchFailure
	var untilNext *time.Duration
	for kind, since := range rc.adapterWatchFailingSince {
		remaining := threshold - rc.clock.Since(since)
		if remaining <= 0 {
			failures = append(failures, adapterWatchFailure{kind: kind, since: since})
			continue
		}
		if untilNext == nil || remaining < *untilNext {
			untilNext = &remaining
		}
	}
	slices.SortFunc(failures, func(a, b adapterWatchFailure) int { return strings.Compare(a.kind, b.kind) })
	return failures, untilNext
}

// waitOrDone waits for d on rc.clock. It returns false if ctx is cancelled first.
func (rc *remoteClient) waitOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-rc.clock.After(d):
		return true
	}
}

// consumeWatch dispatches events until the watch ends or ctx is cancelled. Cancelling does
// not close the result channel, so the ctx arm is what lets StopWatchers join this goroutine.
func (rc *remoteClient) consumeWatch(ctx context.Context, log logr.Logger, watcher watch.Interface, w jobframework.MultiKueueWatcher) {
	for {
		select {
		case <-ctx.Done():
			return
		case r, ok := <-watcher.ResultChan():
			if !ok {
				return
			}
			rc.handleWatchEvent(ctx, log, r, w)
		}
	}
}

func (rc *remoteClient) handleWatchEvent(ctx context.Context, log logr.Logger, r watch.Event, w jobframework.MultiKueueWatcher) {
	switch r.Type {
	case watch.Bookmark:
		// Bookmark events are periodic signals from the API server to
		// keep the connection alive. They carry no meaningful payload
		// and can be safely ignored.
		log.V(5).Info("Watch bookmark received")
	case watch.Error:
		switch s := r.Object.(type) {
		case *metav1.Status:
			log.V(3).Info("Watch error", "status", s.Status, "message", s.Message, "reason", s.Reason)
		default:
			log.V(3).Info("Watch error with unexpected type", "type", fmt.Sprintf("%T", s))
		}
	default:
		wlKeys, err := w.WorkloadKeysFor(r.Object)
		if err != nil {
			log.Error(err, "Failed to get Workload keys for a remote object", "jobKind", r.Object.GetObjectKind().GroupVersionKind())
			return
		}
		// A new watch starts with an ADDED event for every existing remote object, so
		// after a reconnect these events replay the whole worker. Enqueue them at low
		// priority, like the reconnect resync, so they do not delay other workloads.
		var priority *int
		if r.Type == watch.Added {
			priority = new(handler.LowPriority)
		}
		for _, wlKey := range wlKeys {
			rc.queueWorkloadEvent(ctx, wlKey, priority)
		}
	}
}

// startQueueWatchers registers the ClusterQueue and LocalQueue event handlers. Registering waits for the
// remote caches to sync, which is bounded by timeout. The handlers use ctx.
func (rc *remoteClient) startQueueWatchers(ctx context.Context, timeout time.Duration) error {
	syncCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := rc.client.AddCacheEventHandler(syncCtx, &kueue.ClusterQueue{}, cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if cq, ok := obj.(*kueue.ClusterQueue); ok {
				rc.queueEventsForCQ(ctx, cq)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			oldCQ, ok1 := oldObj.(*kueue.ClusterQueue)
			newCQ, ok2 := newObj.(*kueue.ClusterQueue)
			if ok1 && ok2 && (!equality.Semantic.DeepEqual(oldCQ.Spec.ResourceGroups, newCQ.Spec.ResourceGroups) ||
				!equality.Semantic.DeepEqual(oldCQ.Status.EffectiveQuotas, newCQ.Status.EffectiveQuotas) ||
				utildqo.IsInactive(oldCQ.Status.Conditions) != utildqo.IsInactive(newCQ.Status.Conditions)) {
				rc.queueEventsForCQ(ctx, newCQ)
			}
		},
		DeleteFunc: func(obj any) {
			if cq, err := deletedObjectState[*kueue.ClusterQueue](obj); err == nil {
				rc.queueEventsForCQ(ctx, cq)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("adding ClusterQueue event handler: %w", err)
	}

	_, err = rc.client.AddCacheEventHandler(syncCtx, &kueue.LocalQueue{}, cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if lq, ok := obj.(*kueue.LocalQueue); ok {
				rc.queueEventsForLQ(ctx, lq)
			}
		},
		UpdateFunc: nil, // LQ -> CQ bindings are immutable.
		DeleteFunc: func(obj any) {
			if lq, err := deletedObjectState[*kueue.LocalQueue](obj); err == nil {
				rc.queueEventsForLQ(ctx, lq)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("adding LocalQueue event handler: %w", err)
	}
	return nil
}

func (rc *remoteClient) queueEventsForCQ(ctx context.Context, remoteCQ *kueue.ClusterQueue) {
	log := ctrl.LoggerFrom(ctx).WithValues("remoteClusterQueue", klog.KRef("", remoteCQ.Name))

	remoteCl := rc.getClient()
	if remoteCl == nil {
		log.V(3).Info("Skipping queueing events for ClusterQueue; remote client is nil (cluster reconnecting or disconnected)")
		return
	}
	lqList := kueue.LocalQueueList{}
	err := remoteCl.List(ctx, &lqList, client.MatchingFields{indexer.QueueClusterQueueKey: remoteCQ.Name})
	if err != nil {
		log.Error(err, "Failed to list remote LocalQueues from cache")
		return
	}

	for i := range lqList.Items {
		rc.queueEventsForLQ(ctx, &lqList.Items[i])
	}
}

func (rc *remoteClient) queueEventsForLQ(ctx context.Context, remoteLQ *kueue.LocalQueue) {
	log := ctrl.LoggerFrom(ctx).WithValues("remoteLocalQueue", klog.KObj(remoteLQ))

	localLQ := &kueue.LocalQueue{}
	err := rc.localClient.Get(ctx, types.NamespacedName{Namespace: remoteLQ.Namespace, Name: remoteLQ.Name}, localLQ)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "Failed to get local LocalQueue")
		}
		return
	}

	rc.cqUpdateCh <- event.TypedGenericEvent[kueue.ClusterQueueReference]{Object: localLQ.Spec.ClusterQueue}
}

func (rc *remoteClient) getFailedConnAttempts() uint {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return rc.failedConnAttempts
}

func (rc *remoteClient) getRetryConnNextAttempt() metav1.Time {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return rc.retryConnNextAttempt
}

// getClient reads rc.client under the read lock so callers never observe a torn
// value while setClient swaps it on a reconnect. See #12557.
func (rc *remoteClient) getClient() SelectivelyCachingClient {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return rc.client
}

// setClient swaps rc.client under the write lock so a concurrent getClient()
// never observes a torn value during a reconnect. See #12557.
func (rc *remoteClient) setClient(c SelectivelyCachingClient) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.client = c
}

// setWatchCancel stores the cancel func of the watch context the next watchers will observe.
// A non-nil value is what marks the client as accepting new watchers, see runWatcher.
func (rc *remoteClient) setWatchCancel(cancel context.CancelFunc) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.watchCancel = cancel
}

// runWatcher starts fn as a tracked watcher goroutine, unless the watchers were already
// stopped. Registering under rc.mu makes it mutually exclusive with StopWatchers, so a
// watcher can never begin after StopWatchers has decided what to wait for.
func (rc *remoteClient) runWatcher(fn func()) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.watchCancel == nil {
		return
	}
	rc.watchers.Go(fn)
}

// StopWatchers cancels the watch context and blocks until every watcher goroutine returned.
func (rc *remoteClient) StopWatchers() {
	rc.mu.Lock()
	if rc.watchCancel != nil {
		rc.watchCancel()
		rc.watchCancel = nil
	}
	rc.mu.Unlock()

	// Not under rc.mu: watcher goroutines take it themselves via getClient.
	rc.watchers.Wait()
}

func (rc *remoteClient) queueWorkloadEvent(ctx context.Context, wlKey types.NamespacedName, priority *int) {
	log := ctrl.LoggerFrom(ctx)
	// Runtime children can retain the first slice's prebuilt-workload marker after
	// their parent is repointed to a replacement slice. Resolve the marker through
	// the slice chain so their events wake the currently admitted Workload.
	active, err := workloadslicing.FindActiveWorkload(ctx, rc.localClient, wlKey, false)
	if err != nil {
		log.Error(err, "Failed to get local Workload", "workload", klog.KRef(wlKey.Namespace, wlKey.Name))
		return
	}
	if active != nil {
		rc.wlUpdateCh <- event.TypedGenericEvent[workloadEvent]{Object: workloadEvent{workload: active, priority: priority}}
		if active.Name == wlKey.Name {
			return
		}
	}
	// The key may also name a replacement slice that is not admitted yet, e.g. when
	// the event comes from its remote Workload. It still has to be reconciled itself,
	// since reconciling the admitted slice does not advance the replacement.
	exact := &kueue.Workload{}
	if err := rc.localClient.Get(ctx, wlKey, exact); err == nil {
		rc.wlUpdateCh <- event.TypedGenericEvent[workloadEvent]{Object: workloadEvent{workload: exact, priority: priority}}
	} else if !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to get local Workload", "workload", klog.KRef(wlKey.Namespace, wlKey.Name))
	}
}

func (rc *remoteClient) queueWatchEndedEvent(ctx context.Context) {
	cluster := &kueue.MultiKueueCluster{}
	if err := rc.localClient.Get(ctx, types.NamespacedName{Name: rc.clusterName}, cluster); err == nil {
		rc.watchEndedCh <- event.GenericEvent{Object: cluster}
	} else {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to get MultiKueueCluster to queue a reconcile after the watch ended")
	}
}

// remoteControllerOf returns the controller reference of remWl in the worker cluster, the adapter
// for the controller kind, and the key of the controller object. The controller reference is nil
// when remWl has no controller, and the adapter is nil when no adapter handles the controller kind.
func (rc *remoteClient) remoteControllerOf(remWl *kueue.Workload) (*metav1.OwnerReference, jobframework.MultiKueueAdapter, types.NamespacedName) {
	controller := metav1.GetControllerOf(remWl)
	if controller == nil {
		return nil, nil, types.NamespacedName{}
	}
	adapter := rc.adapters[schema.FromAPIVersionAndKind(controller.APIVersion, controller.Kind).String()]
	return controller, adapter, types.NamespacedName{Name: controller.Name, Namespace: remWl.Namespace}
}

// runGC - lists all the remote workloads having the same multikueue-origin and remove those who
// no longer have a local correspondent (missing or awaiting deletion). If the remote workload
// is owned by a job, also delete the job.
// A remote workload whose local correspondent neither names nor nominates this cluster is
// handed to the workload reconciler, see queuePreviousClusterCleanup.
func (rc *remoteClient) runGC(ctx context.Context) {
	log := ctrl.LoggerFrom(ctx)

	if !rc.connState.isConnected() {
		log.V(5).Info("Skip disconnected client")
		return
	}

	remoteCl := rc.getClient()
	if remoteCl == nil {
		log.V(3).Info("Skipping garbage collection; remote client is nil (cluster reconnecting or disconnected)")
		return
	}

	wls := &kueue.WorkloadList{}
	err := remoteCl.List(ctx, wls, client.MatchingLabels{kueue.MultiKueueOriginLabel: rc.origin})
	if err != nil {
		log.Error(err, "Failed to list remote Workloads")
		return
	}

	for _, remoteWl := range wls.Items {
		localWl := &kueue.Workload{}
		wlLog := log.WithValues("remoteWorkload", klog.KObj(&remoteWl))
		err := rc.localClient.Get(ctx, client.ObjectKeyFromObject(&remoteWl), localWl)
		if client.IgnoreNotFound(err) != nil {
			wlLog.Error(err, "Failed to get local Workload")
			continue
		}

		if err == nil && localWl.DeletionTimestamp.IsZero() {
			// The local workload exists and isn't being deleted, so the remote workload is still
			// relevant, unless the local workload no longer uses this cluster.
			rc.queuePreviousClusterCleanup(wlLog, localWl)
			continue
		}

		// if the remote wl has a controller(owning Job), delete the job
		if controller, adapter, controllerKey := rc.remoteControllerOf(&remoteWl); controller != nil {
			ownerKey := klog.KRef(remoteWl.Namespace, controller.Name)
			if adapter == nil {
				adapterKey := schema.FromAPIVersionAndKind(controller.APIVersion, controller.Kind).String()
				wlLog.V(1).Info("No MultiKueue adapter found for the remote Workload owner, deleting only the remote Workload", "ownerGVK", adapterKey, "owner", ownerKey)
			} else {
				wlLog.V(5).Info("Deleting remote Workload owner", "owner", ownerKey, "ownerKind", controller.Kind)
				err := jobframework.DeleteRemoteObjectIfOwned(ctx, rc.localClient, remoteCl, adapter, controllerKey, rc.origin)
				if client.IgnoreNotFound(err) != nil {
					wlLog.Error(err, "Failed to delete remote Workload owner", "owner", ownerKey)
				}
			}
		}
		wlLog.V(5).Info("Deleting remote Workload")
		if err := remoteCl.Delete(ctx, &remoteWl); client.IgnoreNotFound(err) != nil {
			wlLog.Error(err, "Failed to delete remote Workload")
		}
	}
}

// queuePreviousClusterCleanup queues localWl for a reconcile that removes its remote objects
// on this cluster, if localWl neither names nor nominates the cluster. A workload evicted
// while admitted on a cluster removed from its MultiKueueConfig is in that state: its
// reconcile no longer reads the cluster, and remembers it only in memory, so the remote
// objects would outlive a restart of the manager.
// The remote objects are not deleted here, because only the workload reconciler knows
// whether it still reads the cluster, and whether another workload of the job shares the
// remote controller object.
func (rc *remoteClient) queuePreviousClusterCleanup(log logr.Logger, localWl *kueue.Workload) {
	if ptr.Deref(localWl.Status.ClusterName, "") == rc.clusterName ||
		slices.Contains(localWl.Status.NominatedClusterNames, rc.clusterName) {
		return
	}
	log.V(5).Info("Queueing the removal of remote objects the local Workload no longer uses")
	// Low priority, as this is background work that must not delay other workloads.
	rc.wlUpdateCh <- event.TypedGenericEvent[workloadEvent]{Object: workloadEvent{
		workload:        localWl,
		priority:        new(handler.LowPriority),
		previousCluster: rc.clusterName,
	}}
}

// clustersReconciler implements the reconciler for all MultiKueueClusters.
// Its main task being to maintain the list of remote clients associated to each MultiKueueCluster.
// defaultKubeConfigPathPrefix is the hardcoded directory under which
// kubeconfig files must reside when the MultiKueueKubeConfigPathValidation feature
// gate is enabled (the default).
const defaultKubeConfigPathPrefix = "/etc/multikueue/kubeconfigs"

type clustersReconciler struct {
	localClient          client.Client
	configNamespace      string
	kubeConfigPathPrefix string
	recorder             events.EventRecorder

	lock sync.RWMutex
	// The list of remote remoteClients, indexed by the cluster name.
	remoteClients map[string]*remoteClient
	wlUpdateCh    chan event.TypedGenericEvent[workloadEvent]
	// Watch changes and completed background connection attempts wake the cluster reconciler.
	watchEndedCh chan event.GenericEvent
	cqUpdateCh   chan event.TypedGenericEvent[kueue.ClusterQueueReference]

	// gcInterval - time waiting between two GC runs.
	gcInterval time.Duration

	// the multikueue-origin value used
	origin         string
	dispatcherName string

	// workerLostTimeout - how long an adapter watch can fail before the Active condition reports it.
	workerLostTimeout time.Duration

	// rootContext - holds the context passed by the controller-runtime on Start.
	// It's used to create child contexts for MultiKueueClusters client watch routines
	// that will gracefully end when the controller-manager stops.
	rootContext context.Context

	// For unit testing only. There is now need of creating fully functional remote clients in the unit tests
	// and creating valid kubeconfig content is not trivial.
	// The full client creation and usage is validated in the integration and e2e tests.
	builderOverride clientWithWatchBuilder

	fsWatcher *KubeConfigFSWatcher

	adapters map[string]jobframework.MultiKueueAdapter

	clusterProfileAccessProvider clusterProfileAccessProvider

	// clusterProfileCRDPresent indicates the ClusterProfile CRD is installed at startup.
	// When it is not, the ClusterProfile watch is added once the CRD is served.
	clusterProfileCRDPresent bool

	// clusterProfileReader reads ClusterProfiles. It is nil until they can be read:
	// from the start when the CRD is present at startup, or once a CRD installed
	// later is served.
	clusterProfileReader atomic.Pointer[clusterProfileReader]

	logName     string
	roleTracker *roletracker.RoleTracker

	clientConnection *configapi.ClientConnection
}

type clusterProfileReader struct {
	client.Reader
}

type clusterProfileAccessProvider interface {
	BuildConfigFromCP(clusterprofile *inventoryv1alpha2.ClusterProfile) (*rest.Config, error)
}

type NoOpClusterProfileAccessProvider struct{}

func (NoOpClusterProfileAccessProvider) BuildConfigFromCP(clusterprofile *inventoryv1alpha2.ClusterProfile) (*rest.Config, error) {
	return nil, errors.New("no access provider configured")
}

var _ clusterProfileAccessProvider = (*access.Config)(nil)
var _ clusterProfileAccessProvider = (*NoOpClusterProfileAccessProvider)(nil)

var _ manager.Runnable = (*clustersReconciler)(nil)
var _ reconcile.Reconciler = (*clustersReconciler)(nil)
var _ predicate.Predicate = (*clustersReconciler)(nil)
var _ capacityprovider.WorkerClients = (*clustersReconciler)(nil)

func (c *clustersReconciler) Start(ctx context.Context) error {
	c.rootContext = ctx
	go c.runGC(ctx)
	return nil
}

func (c *clustersReconciler) stopAndRemoveCluster(clusterName string, background bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if rc, found := c.remoteClients[clusterName]; found {
		if background {
			rc.cancelConnectionAttempt()
		}
		rc.StopWatchers()
		delete(c.remoteClients, clusterName)
	}
	metrics.ClearMultiKueueClusterMetrics(clusterName)
}

// disconnectCluster marks the remoteClient for clusterName as disconnected
// without removing it from the map. This allows the workload reconciler to
// detect the disconnection and apply the workerLostTimeout delay.
func (c *clustersReconciler) disconnectCluster(clusterName string, background bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if rc, found := c.remoteClients[clusterName]; found {
		if background {
			rc.cancelConnectionAttempt()
		}
		rc.StopWatchers()
		rc.connState.markDisconnected(rc.clock.Now())
	}
}

// findOrCreateRemoteClient returns the remoteClient for clusterName, creating
// one if absent. Only the brief map operation runs under c.lock.
func (c *clustersReconciler) findOrCreateRemoteClient(clusterName, origin string) *remoteClient {
	c.lock.Lock()
	defer c.lock.Unlock()

	client, found := c.remoteClients[clusterName]
	if !found {
		client = newRemoteClient(c.localClient, c.wlUpdateCh, c.watchEndedCh, c.cqUpdateCh, origin, clusterName, c.adapters)
		client.dispatcherName = c.dispatcherName
		if c.builderOverride != nil {
			client.builderOverride = c.builderOverride
		}
		c.remoteClients[clusterName] = client
	}
	return client
}

func (rc *remoteClient) cancelConnectionAttempt() {
	rc.attemptMu.Lock()
	defer rc.attemptMu.Unlock()
	if rc.attempt != nil {
		rc.attempt.superseded = true
		rc.attempt.cancel()
	}
	rc.outcome = nil
}

// backgroundConnection returns nil while a connection attempt owns the next reconciliation.
func (rc *remoteClient) backgroundConnection(rootCtx context.Context, config *clientConfig) *connectionResult {
	rc.attemptMu.Lock()
	defer rc.attemptMu.Unlock()

	outcome := rc.outcome
	rc.outcome = nil
	if outcome != nil && equality.Semantic.DeepEqual(outcome.config, config) {
		if outcome.err != nil {
			// Queue latency counts toward backoff. A zero RequeueAfter would skip the retry.
			remaining := rc.getRetryConnNextAttempt().Sub(rc.clock.Now())
			outcome.retryAfter = new(max(remaining, time.Nanosecond))
			return outcome
		}
		// A watch can disconnect again before the queue delivers the success event.
		if outcome.retryAfter != nil || rc.connState.isConnected() {
			return outcome
		}
	}
	previous := rc.attempt
	if previous != nil {
		if !previous.superseded && equality.Semantic.DeepEqual(previous.config, config) {
			return nil
		}
		previous.superseded = true
		previous.cancel()
	} else {
		// A completed attempt releases updateConfigLock before clearing itself,
		// so reading the applied config here cannot wait for a background attempt.
		rc.updateConfigLock.Lock()
		configChanged := !equality.Semantic.DeepEqual(config, rc.config)
		rc.updateConfigLock.Unlock()
		if !configChanged {
			if rc.connState.isConnected() {
				return &connectionResult{}
			}
			if delay := rc.getRetryConnNextAttempt().Sub(rc.clock.Now()); delay > 0 {
				return &connectionResult{retryAfter: &delay}
			}
		}
	}

	ctx, cancel := context.WithCancel(rootCtx)
	attempt := &connectionAttempt{config: config, cancel: cancel, done: make(chan struct{})}
	rc.attempt = attempt
	rc.connState.markDisconnected(rc.clock.Now())
	go rc.runConnectionAttempt(ctx, rootCtx, attempt, previous)
	return nil
}

func (rc *remoteClient) runConnectionAttempt(ctx, rootCtx context.Context, attempt, previous *connectionAttempt) {
	if previous != nil {
		<-previous.done
	}
	rc.updateConfigLock.Lock()
	var result *connectionResult
	if ctx.Err() == nil {
		hadClientBefore := rc.getClient() != nil
		refreshed, retryAfter, err := rc.refreshWatchers(ctx, attempt.config, attempt)
		result = &connectionResult{config: attempt.config, shouldResync: hadClientBefore && refreshed, retryAfter: retryAfter, err: err}
	}
	if result == nil || result.err != nil || result.retryAfter != nil {
		attempt.cancel()
	}
	rc.updateConfigLock.Unlock()

	rc.attemptMu.Lock()
	publish := result != nil && !attempt.superseded && rootCtx.Err() == nil
	if rc.attempt == attempt {
		rc.attempt = nil
	}
	if publish {
		if result.err != nil {
			rc.connectionFailureBackoff(attempt.watchInProgress)
		}
		rc.outcome = result
	}
	close(attempt.done)
	rc.attemptMu.Unlock()
	if publish {
		rc.queueConnectionAttemptEndedEvent(rootCtx)
	}
}

func (rc *remoteClient) queueConnectionAttemptEndedEvent(ctx context.Context) {
	// Reconcile only needs the name to consume the stored outcome.
	cluster := &kueue.MultiKueueCluster{Name: rc.clusterName}
	select {
	case rc.watchEndedCh <- event.GenericEvent{Object: cluster}:
	case <-ctx.Done():
	}
}

func (rc *remoteClient) setRemoteClientConfig(ctx, rootCtx context.Context, config *clientConfig, background bool) *connectionResult {
	clientLog := ctrl.LoggerFrom(rootCtx).WithValues("multiKueueCluster", klog.KRef("", rc.clusterName))
	clientCtx := ctrl.LoggerInto(rootCtx, clientLog)

	var result *connectionResult
	if background {
		if !config.usesExecCredentials() {
			result = rc.backgroundConnection(clientCtx, config)
			if result == nil {
				return nil
			}
		} else {
			// TODO(#21609): Connect exec-credential workers in the background once plugin calls can be cancelled.
			rc.cancelConnectionAttempt()
		}
	}
	rc.updateConfigLock.Lock()
	defer rc.updateConfigLock.Unlock()
	if result == nil {
		hadClientBefore := rc.getClient() != nil
		refreshed, retryAfter, err := rc.updateConfigAndRefreshWatchers(clientCtx, config)
		result = &connectionResult{shouldResync: hadClientBefore && refreshed, retryAfter: retryAfter, err: err}
	}
	if result.err != nil {
		return result
	}
	if result.retryAfter != nil {
		if logV := ctrl.LoggerFrom(ctx).V(3); logV.Enabled() {
			logV.Info("Reconnect deferred, backoff not elapsed", "retryAfter", *result.retryAfter, "failedAttempts", rc.getFailedConnAttempts())
		}
		return result
	}

	if result.shouldResync || rc.resyncPending {
		rc.resyncPending = true
		result.retryAfter = rc.requeueWorkloadsForCluster(ctx)
		if result.retryAfter != nil {
			return result
		}
		rc.resyncPending = false
	}

	return result
}

func (c *clustersReconciler) controllerFor(acName string) (*remoteClient, bool) {
	c.lock.RLock()
	defer c.lock.RUnlock()

	rc, f := c.remoteClients[acName]
	return rc, f
}

// ConnectedClient returns the client of a connected worker cluster. It is used by the
// MultiKueue CapacityProvider controller.
func (c *clustersReconciler) ConnectedClient(ctx context.Context, clusterName string) (client.Reader, bool) {
	log := ctrl.LoggerFrom(ctx).WithValues("workerCluster", clusterName)
	rc, found := c.controllerFor(clusterName)
	if !found {
		log.V(3).Info("Worker cluster client not found, skipping it in quota aggregation")
		return nil, false
	}
	if !rc.connState.isConnected() {
		log.V(3).Info("Worker cluster client not connected, skipping it in quota aggregation")
		return nil, false
	}
	workerClient := rc.getClient()
	if workerClient == nil {
		log.V(3).Info("Worker cluster client is nil, skipping it in quota aggregation")
		return nil, false
	}
	return workerClient, true
}

func (c *clustersReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	cluster := &kueue.MultiKueueCluster{}

	err := c.localClient.Get(ctx, req.NamespacedName, cluster)
	if client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile MultiKueueCluster")

	// Warn about deprecated Path usage when the validation feature gate is off.
	if cluster.Spec.ClusterSource.KubeConfig != nil &&
		cluster.Spec.ClusterSource.KubeConfig.LocationType == kueue.PathLocationType &&
		!features.Enabled(features.MultiKueueKubeConfigPathValidation) {
		c.recorder.Eventf(cluster, nil, corev1.EventTypeWarning, "DeprecatedPathUsage", "DeprecatedPathUsage",
			"Using locationType=Path without MultiKueueKubeConfigPathValidation feature gate is deprecated and will be removed in a future release. "+
				"Enable the MultiKueueKubeConfigPathValidation feature gate and place kubeconfig files under /etc/multikueue/kubeconfigs/.")
	}

	background := features.Enabled(features.MultiKueueConnectInBackground)
	if err != nil || !cluster.DeletionTimestamp.IsZero() {
		c.stopAndRemoveCluster(req.Name, background)
		return reconcile.Result{}, nil //nolint:nilerr // nil is intentional, as either the cluster is deleted, or not found
	}

	// Add the client before loading its config, so that a cluster whose config fails to load is
	// tracked as disconnected, e.g. after a restart, and the workerLostTimeout of the workloads
	// admitted on it can expire.
	rc := c.findOrCreateRemoteClient(req.Name, c.origin)

	clientConfig, reason, err := c.loadClientConfig(ctx, cluster)
	if err != nil {
		c.disconnectCluster(req.Name, background)
		if updateErr := c.updateStatus(ctx, cluster, false, reason, fmt.Sprintf("load client config failed: %v", err)); updateErr != nil {
			return reconcile.Result{}, fmt.Errorf("%w: %w after failing to load client config: %w", errStatusUpdateFailed, updateErr, err)
		}
		// Skip triggering another reconciliation without config present,
		// it will be triggered again when the ClusterProfile or the Secret gets created
		if apierrors.IsNotFound(err) {
			log.V(3).Info("Client config not found, waiting for it to be created", "reason", reason, "error", err)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("failed to load client config, reason: %s, error: %w", reason, err)
	}

	result := rc.setRemoteClientConfig(ctx, c.rootContext, clientConfig, background)
	if result == nil {
		return reconcile.Result{}, nil
	}
	retryAfter, err := result.retryAfter, result.err
	if err != nil {
		log.Error(err, "Failed to set client config", "retryAfter", ptr.Deref(retryAfter, 0))
		c.disconnectCluster(req.Name, background)
		if err := c.updateStatus(ctx, cluster, false, "ClientConnectionFailed", err.Error()); err != nil {
			return reconcile.Result{}, err
		} else {
			return reconcile.Result{RequeueAfter: ptr.Deref(retryAfter, 0)}, nil
		}
	} else if retryAfter != nil {
		return reconcile.Result{RequeueAfter: ptr.Deref(retryAfter, 0)}, nil
	}

	message, requeueAfter := c.connectedMessage(cluster.Name)
	if err := c.updateStatus(ctx, cluster, true, "Active", message); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	return reconcile.Result{RequeueAfter: ptr.Deref(requeueAfter, 0)}, nil
}

// connectedMessage returns the Active condition message for a connected worker. An adapter
// watch that has been failing for at least workerLostTimeout is listed, so that a lasting
// failure is visible while the worker stays Active. A shorter failure is not listed, so that
// a single watch reconnection does not change the condition. It also returns when to reconcile
// again to list a watch that is failing but has not yet reached workerLostTimeout.
func (c *clustersReconciler) connectedMessage(clusterName string) (string, *time.Duration) {
	const connected = "Connected"
	rc, found := c.controllerFor(clusterName)
	if !found {
		return connected, nil
	}
	failures, untilNext := rc.adapterWatchFailuresOlderThan(c.workerLostTimeout)
	if len(failures) == 0 {
		return connected, untilNext
	}
	parts := make([]string, 0, len(failures)+1)
	parts = append(parts, connected)
	for _, f := range failures {
		parts = append(parts, fmt.Sprintf("unable to watch %s since %s", f.kind, f.since.UTC().Format(time.RFC3339)))
	}
	return strings.Join(parts, "; "), untilNext
}

func (c *clustersReconciler) loadClientConfig(ctx context.Context, cluster *kueue.MultiKueueCluster) (*clientConfig, string, error) {
	if cluster.Spec.ClusterSource.ClusterProfileRef != nil {
		if !features.Enabled(features.MultiKueueClusterProfile) {
			return nil, "MultiKueueClusterProfileFeatureDisabled", errClusterProfileGateDisabled
		}
		restConfig, err := c.getRestConfigFromClusterProfile(ctx, cluster.Spec.ClusterSource.ClusterProfileRef)
		if err != nil {
			return nil, "BadClusterProfile", err
		}
		opts := validateRestConfigOptions{
			// ExecProvider is allowed for ClusterProfile access plugins.
			allowExecProvider: true,
		}
		if err := validateRestConfig(restConfig, opts); err != nil {
			return nil, "BadRestConfig", err
		}
		return &clientConfig{RestConfig: restConfig, ClientConnection: c.clientConnection}, "", nil
	}

	kubeConfig, err := c.getKubeConfig(ctx, cluster.Spec.ClusterSource.KubeConfig)
	if err != nil {
		return nil, "BadKubeConfig", err
	}

	if err := validateKubeconfig(kubeConfig); err != nil {
		return nil, "InsecureKubeConfig", err
	}
	return &clientConfig{Kubeconfig: kubeConfig, ClientConnection: c.clientConnection}, "", nil
}

// validateKubeconfig checks that the provided kubeconfig content is safe to use
// in a MultiKueueCluster context.
func validateKubeconfig(kubeconfig []byte) error {
	// Parse the raw kubeconfig
	config, err := clientcmd.Load(kubeconfig)
	if err != nil {
		return fmt.Errorf("failed to parse kubeconfig(apiconfig): %w", err)
	}
	if config.AuthInfos != nil {
		for _, authInfo := range config.AuthInfos {
			// Token is allowed due to service account tokens usage
			if authInfo.TokenFile != "" {
				return errTokenFileNotAllowed
			}
		}
	}
	// Validate each cluster config
	for name, cluster := range config.Clusters {
		// Require TLS
		if cluster.InsecureSkipTLSVerify {
			return fmt.Errorf("insecure TLS verification is not allowed for cluster %s", name)
		}
		// Require CA cert data (not file paths)
		if cluster.CertificateAuthority != "" {
			return fmt.Errorf("certificate-authority file paths are not allowed, use certificate-authority-data for cluster %s", name)
		}
		// Validate server URL
		if cluster.Server == "" {
			return fmt.Errorf("server URL is required for cluster %s", name)
		}
	}

	// Get the restconfig to validate the final settings
	restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return err
	}

	return validateRestConfig(restConfig, validateRestConfigOptions{})
}

type validateRestConfigOptions struct {
	allowExecProvider bool
}

func validateRestConfig(restConfig *rest.Config, opts validateRestConfigOptions) error {
	// Block dangerous auth mechanisms
	// BearerTokenFile is not allowed.
	// Instead BearerToken is allowed due to service account tokens usage.
	if restConfig.BearerTokenFile != "" {
		return errBearerTokenFileNotAllowed
	}
	// lowercase the host to allow FQDN with uppercase letters
	if !isValidHostname(strings.ToLower(restConfig.Host)) {
		return errUntrustedServerEndpoint
	}
	if restConfig.Username != "" || restConfig.Password != "" {
		return errors.New("basic auth is not allowed")
	}
	if restConfig.ExecProvider != nil && !opts.allowExecProvider {
		return errors.New("exec plugins are not allowed")
	}
	if restConfig.AuthProvider != nil {
		return errors.New("auth providers are not allowed")
	}
	return nil
}

func isValidHostname(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return false
	}
	host := u.Hostname()
	// Check if host is a valid IP
	if net.ParseIP(host) != nil {
		return true
	}
	// Check if host is a valid DNS hostname
	errs := validation.IsDNS1123Subdomain(host)
	return len(errs) == 0
}

func (c *clustersReconciler) getKubeConfig(ctx context.Context, ref *kueue.KubeConfig) ([]byte, error) {
	if ref == nil {
		return nil, errors.New("kubeconfig reference is nil")
	}

	if ref.LocationType == kueue.SecretLocationType {
		return c.getKubeConfigFromSecret(ctx, ref.Location)
	}
	// Otherwise it's path
	return c.getKubeConfigFromPath(ref.Location)
}

func (c *clustersReconciler) getRestConfigFromClusterProfile(ctx context.Context, profileRef *kueue.ClusterProfileReference) (*rest.Config, error) {
	reader := c.clusterProfileReader.Load()
	if reader == nil {
		return nil, errClusterProfileAPINotServed
	}
	cp := &inventoryv1alpha2.ClusterProfile{}
	if err := reader.Get(ctx, types.NamespacedName{Name: profileRef.Name, Namespace: c.configNamespace}, cp); err != nil {
		return nil, err
	}

	return c.clusterProfileAccessProvider.BuildConfigFromCP(cp)
}

func (c *clustersReconciler) getKubeConfigFromSecret(ctx context.Context, secretName string) ([]byte, error) {
	sec := corev1.Secret{}
	secretObjKey := types.NamespacedName{
		Namespace: c.configNamespace,
		Name:      secretName,
	}
	err := c.localClient.Get(ctx, secretObjKey, &sec)
	if err != nil {
		return nil, err
	}

	kconfigBytes, found := sec.Data[kueue.MultiKueueConfigSecretKey]
	if !found {
		return nil, fmt.Errorf("key %q not found in secret %q", kueue.MultiKueueConfigSecretKey, secretName)
	}

	return kconfigBytes, nil
}

// errPathNotAllowed is returned when the resolved kubeconfig path escapes the
// configured allowed prefix directory.
var errPathNotAllowed = errors.New("kubeconfig path is not under the allowed prefix")

// validateKubeConfigPath resolves symlinks and ensures the resulting absolute
// path is located under allowedPrefix when the MultiKueueKubeConfigPathValidation
// feature gate is enabled (the default). When the gate is disabled, any
// path is accepted (legacy unsafe behavior).
func validateKubeConfigPath(ctx context.Context, rawPath, allowedPrefix string) (string, error) {
	if !features.Enabled(features.MultiKueueKubeConfigPathValidation) {
		// Legacy unsafe behavior: accept any path.
		log := ctrl.LoggerFrom(ctx)
		log.V(3).Info("Accepting the kubeconfig path without validation because MultiKueueKubeConfigPathValidation is disabled")
		return rawPath, nil
	}
	if rawPath == "" {
		return "", errKubeConfigPathEmpty
	}

	cleaned := filepath.Clean(rawPath)

	// Reject paths where any component is exactly ".." after cleaning.
	if slices.Contains(strings.Split(cleaned, string(filepath.Separator)), "..") {
		return "", fmt.Errorf(`%w: path contains ".."`, errPathNotAllowed)
	}

	// Require an absolute path.
	if !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%w: path must be absolute", errPathNotAllowed)
	}

	// Resolve symlinks and get the absolute path of the allowed prefix.
	// If the prefix directory does not exist, no kubeconfig can be under it.
	resolvedPrefix, err := filepath.EvalSymlinks(allowedPrefix)
	if err != nil {
		return "", fmt.Errorf("%w: %q is not under %q", errPathNotAllowed, cleaned, filepath.Clean(allowedPrefix))
	}
	allowedAbs, err := filepath.Abs(resolvedPrefix)
	if err != nil {
		return "", fmt.Errorf("cannot resolve allowed prefix: %w", err)
	}

	// Resolve symlinks so an attacker cannot use a symlink to escape.
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("cannot resolve kubeconfig path symlinks: %w", err)
	}

	// Ensure the prefix directory boundary is respected.
	// Add a trailing separator so "/etc/kueue" does not match "/etc/kueue-other".
	prefixWithSep := allowedAbs + string(filepath.Separator)
	if !strings.HasPrefix(resolved+string(filepath.Separator), prefixWithSep) {
		return "", fmt.Errorf("%w: %q is not under %q", errPathNotAllowed, resolved, allowedAbs)
	}

	return resolved, nil
}

func (c *clustersReconciler) getKubeConfigFromPath(rawPath string) ([]byte, error) {
	validated, err := validateKubeConfigPath(c.rootContext, rawPath, c.kubeConfigPathPrefix)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(validated)
}

func (c *clustersReconciler) updateStatus(ctx context.Context, cluster *kueue.MultiKueueCluster, active bool, reason, message string) error {
	if !active {
		if rc, found := c.controllerFor(cluster.Name); found {
			if attempts := rc.getFailedConnAttempts(); attempts > 0 {
				message = fmt.Sprintf("%s; connection attempts: %d, next connection attempt: %s",
					message, attempts, rc.getRetryConnNextAttempt().UTC().Format(time.RFC3339))
			}
		}
	}

	newCondition := metav1.Condition{
		Type:               kueue.MultiKueueClusterActive,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: cluster.Generation,
	}
	if active {
		newCondition.Status = metav1.ConditionTrue
	}

	// Do not skip the update when the cached condition already matches.
	// The cache may be stale, and Update() filters status-only events, so a
	// skipped write is never retried. A stale object fails with a conflict
	// and the reconcile is requeued.
	apimeta.SetStatusCondition(&cluster.Status.Conditions, newCondition)
	return c.localClient.Status().Update(ctx, cluster)
}

func (c *clustersReconciler) runGC(ctx context.Context) {
	log := ctrl.LoggerFrom(ctx).WithName("MultiKueueGC")
	if c.gcInterval == 0 {
		log.V(1).Info("Garbage Collection is disabled")
		return
	}
	log.V(1).Info("Starting Garbage Collector")
	for {
		select {
		case <-ctx.Done():
			log.V(1).Info("Garbage Collector Stopped")
			return
		case <-time.After(c.gcInterval):
			log.V(4).Info("Run Garbage Collection for Lost Remote Workloads")
			for _, rc := range c.getRemoteClients() {
				rc.runGC(ctrl.LoggerInto(ctx, log.WithValues("multiKueueCluster", klog.KRef("", rc.clusterName))))
			}
		}
	}
}

func (c *clustersReconciler) getRemoteClients() []*remoteClient {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return slices.Collect(maps.Values(c.remoteClients))
}

// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=multikueueclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=multikueueclusters/status,verbs=get;update;patch

type clustersReconcilerOptions struct {
	gcInterval                   time.Duration
	origin                       string
	fsWatcher                    *KubeConfigFSWatcher
	adapters                     map[string]jobframework.MultiKueueAdapter
	clusterProfileAccessProvider clusterProfileAccessProvider
	clusterProfileCRDPresent     bool
	roleTracker                  *roletracker.RoleTracker
	recorder                     events.EventRecorder
	clientConnection             *configapi.ClientConnection
	workerLostTimeout            time.Duration
	dispatcherName               string
}

type clustersReconcilerOption func(*clustersReconcilerOptions)

func withGCInterval(gcInterval time.Duration) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.gcInterval = gcInterval
	}
}

func withOrigin(origin string) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.origin = origin
	}
}

func withFSWatcher(fsWatcher *KubeConfigFSWatcher) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.fsWatcher = fsWatcher
	}
}

func withAdapters(adapters map[string]jobframework.MultiKueueAdapter) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.adapters = adapters
	}
}

func withClusterProfileAccessProvider(cpAccessProvider clusterProfileAccessProvider) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.clusterProfileAccessProvider = cpAccessProvider
	}
}

func withClusterProfileCRDPresent(present bool) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.clusterProfileCRDPresent = present
	}
}

func withRoleTracker(roleTracker *roletracker.RoleTracker) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.roleTracker = roleTracker
	}
}

func withEventRecorder(recorder events.EventRecorder) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.recorder = recorder
	}
}

func withClientConnection(clientConnection *configapi.ClientConnection) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.clientConnection = clientConnection
	}
}

func withClusterWorkerLostTimeout(d time.Duration) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.workerLostTimeout = d
	}
}

func withClustersDispatcherName(dispatcherName string) clustersReconcilerOption {
	return func(o *clustersReconcilerOptions) {
		o.dispatcherName = dispatcherName
	}
}

func newClustersReconciler(
	c client.Client,
	namespace string,
	opts ...clustersReconcilerOption,
) *clustersReconciler {
	options := clustersReconcilerOptions{
		origin:            defaultOrigin,
		workerLostTimeout: defaultWorkerLostTimeout,
		dispatcherName:    configapi.MultiKueueDispatcherModeAllAtOnce,
	}
	for _, opt := range opts {
		opt(&options)
	}
	if options.clusterProfileAccessProvider == nil {
		options.clusterProfileAccessProvider = &NoOpClusterProfileAccessProvider{}
	}
	r := &clustersReconciler{
		localClient:                  c,
		configNamespace:              namespace,
		kubeConfigPathPrefix:         defaultKubeConfigPathPrefix,
		recorder:                     options.recorder,
		remoteClients:                make(map[string]*remoteClient),
		wlUpdateCh:                   make(chan event.TypedGenericEvent[workloadEvent], eventChBufferSize),
		watchEndedCh:                 make(chan event.GenericEvent, eventChBufferSize),
		cqUpdateCh:                   make(chan event.TypedGenericEvent[kueue.ClusterQueueReference], eventChBufferSize),
		gcInterval:                   options.gcInterval,
		origin:                       options.origin,
		workerLostTimeout:            options.workerLostTimeout,
		dispatcherName:               options.dispatcherName,
		fsWatcher:                    options.fsWatcher,
		adapters:                     options.adapters,
		clusterProfileAccessProvider: options.clusterProfileAccessProvider,
		clusterProfileCRDPresent:     options.clusterProfileCRDPresent,
		logName:                      "multikueue-multikueuecluster-reconciler",
		roleTracker:                  options.roleTracker,
		clientConnection:             options.clientConnection,
	}
	if options.clusterProfileCRDPresent {
		r.clusterProfileReader.Store(&clusterProfileReader{Reader: c})
	}
	return r
}

func (c *clustersReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(c.logName), c.roleTracker)
}

func (c *clustersReconciler) setupWithManager(mgr ctrl.Manager) error {
	err := mgr.Add(c)
	if err != nil {
		return err
	}

	syncHndl := handler.Funcs{
		GenericFunc: func(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			q.Add(reconcile.Request{
				Name: e.Object.GetName()})
		},
	}

	fsWatcherHndl := handler.Funcs{
		GenericFunc: func(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			// batch the events
			q.AddAfter(reconcile.Request{
				Name: e.Object.GetName()}, 100*time.Millisecond)
		},
	}

	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		Named("multikueue_cluster").
		For(&kueue.MultiKueueCluster{}).
		Watches(&corev1.Secret{}, &secretHandler{client: c.localClient}).
		WatchesRawSource(source.Channel(c.watchEndedCh, syncHndl)).
		WatchesRawSource(source.Channel(c.fsWatcher.reconcile, fsWatcherHndl)).
		WithEventFilter(c).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(c.roleTracker, "multikueue-multikueuecluster-reconciler"),
		})
	if c.shouldWatchClusterProfiles() {
		systemNamespacePredicate := predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetNamespace() == c.configNamespace
		})

		controllerBuilder = controllerBuilder.
			Watches(&inventoryv1alpha2.ClusterProfile{}, &clusterProfileHandler{client: c.localClient}, builder.WithPredicates(systemNamespacePredicate))
	}

	mkcController, err := controllerBuilder.Build(c)
	if err != nil {
		return err
	}

	if features.Enabled(features.MultiKueueClusterProfile) && !c.clusterProfileCRDPresent {
		// The ClusterProfile CRD may be installed after Kueue starts. The manager cache has no
		// namespaced entry for ClusterProfiles in that case, and the RBAC only allows reading them
		// in the Kueue namespace, so the watch uses a dedicated cache scoped to that namespace.
		return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			log := c.logger()
			gvk := inventoryv1alpha2.GroupVersion.WithKind("ClusterProfile")
			jobframework.WaitForAPI(ctx, mgr, log, gvk, func() {
				if err := c.watchClusterProfiles(ctx, log, mgr, mkcController); err != nil {
					log.Error(err, "Unable to watch ClusterProfiles")
					return
				}
				log.V(1).Info("Watching ClusterProfiles as the ClusterProfile API is now served")
			})
			return nil
		}))
	}
	return nil
}

// watchClusterProfiles starts watching and reading ClusterProfiles through a cache scoped to
// the Kueue namespace.
func (c *clustersReconciler) watchClusterProfiles(ctx context.Context, log logr.Logger, mgr ctrl.Manager, mkcController controller.Controller) error {
	cpCache, err := c.newClusterProfileCache(ctx, log, mgr)
	if err != nil {
		return err
	}
	if err := mgr.Add(cpCache); err != nil {
		return fmt.Errorf("failed to add the ClusterProfile cache: %w", err)
	}
	if _, err := cpCache.GetInformer(ctx, &inventoryv1alpha2.ClusterProfile{}); err != nil {
		return fmt.Errorf("failed to get the ClusterProfile informer: %w", err)
	}
	// Publish the reader once the cache is synced and before adding the watch, so the
	// reconciles triggered by the initial ClusterProfile events can read ClusterProfiles.
	if !cpCache.WaitForCacheSync(ctx) {
		return errors.New("failed to sync the ClusterProfile cache")
	}
	c.clusterProfileReader.Store(&clusterProfileReader{Reader: cpCache})
	if err := mkcController.Watch(source.Kind[client.Object](cpCache, &inventoryv1alpha2.ClusterProfile{}, &clusterProfileHandler{client: c.localClient}, c)); err != nil {
		return fmt.Errorf("failed to watch ClusterProfiles: %w", err)
	}
	return nil
}

// newClusterProfileCache creates the ClusterProfile cache, retrying with backoff, since
// WaitForAPI does not call watchClusterProfiles again after a failure.
func (c *clustersReconciler) newClusterProfileCache(ctx context.Context, log logr.Logger, mgr ctrl.Manager) (ctrlcache.Cache, error) {
	backoff := apiwait.Backoff{Duration: time.Second, Factor: 2, Cap: 2 * time.Minute, Steps: math.MaxInt32}
	for {
		cpCache, err := ctrlcache.New(mgr.GetConfig(), ctrlcache.Options{
			Scheme:            mgr.GetScheme(),
			Mapper:            mgr.GetRESTMapper(),
			DefaultNamespaces: map[string]ctrlcache.Config{c.configNamespace: {}},
		})
		if err == nil {
			return cpCache, nil
		}
		log.Error(err, "Unable to create the ClusterProfile cache, retrying")
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("failed to create the ClusterProfile cache: %w", ctx.Err())
		case <-time.After(backoff.Step()):
		}
	}
}

// shouldWatchClusterProfiles reports whether the ClusterProfile watch should be
// registered. Registering the watch without the CRD installed (and therefore
// without a configured cache entry) makes cache sync fail and the manager exit,
// which would break kubeconfig-based MultiKueue on clusters lacking the
// optional CRD.
func (c *clustersReconciler) shouldWatchClusterProfiles() bool {
	return features.Enabled(features.MultiKueueClusterProfile) && c.clusterProfileCRDPresent
}

func (c *clustersReconciler) Generic(e event.GenericEvent) bool {
	return false
}

func (c *clustersReconciler) Create(e event.CreateEvent) bool {
	if cluster, isCluster := e.Object.(*kueue.MultiKueueCluster); isCluster {
		log := c.logger().WithValues("multiKueueCluster", klog.KObj(cluster))
		log.V(3).Info("MultiKueueCluster create event")
		if cluster.Spec.ClusterSource.KubeConfig != nil && cluster.Spec.ClusterSource.KubeConfig.LocationType == kueue.PathLocationType {
			if validated, err := validateKubeConfigPath(c.rootContext, cluster.Spec.ClusterSource.KubeConfig.Location, c.kubeConfigPathPrefix); err != nil {
				log.Error(err, "Rejecting FS watch for invalid path")
			} else if err := c.fsWatcher.AddOrUpdate(cluster.Name, validated); err != nil {
				log.Error(err, "Failed to add or update kubeconfig FS watch")
			}
		}
	}
	return true
}

func (c *clustersReconciler) Update(e event.UpdateEvent) bool {
	clusterNew, isClusterNew := e.ObjectNew.(*kueue.MultiKueueCluster)
	clusterOld, isClusterOld := e.ObjectOld.(*kueue.MultiKueueCluster)
	if !isClusterNew || !isClusterOld {
		return true
	}
	log := c.logger().WithValues("multiKueueCluster", klog.KObj(clusterNew))
	log.V(3).Info("MultiKueueCluster update event")

	clusterNewHasKubeConfigPath := clusterNew.Spec.ClusterSource.KubeConfig != nil && clusterNew.Spec.ClusterSource.KubeConfig.LocationType == kueue.PathLocationType
	clusterOldHasKubeConfigPath := clusterOld.Spec.ClusterSource.KubeConfig != nil && clusterOld.Spec.ClusterSource.KubeConfig.LocationType == kueue.PathLocationType
	if clusterOldHasKubeConfigPath && !clusterNewHasKubeConfigPath {
		err := c.fsWatcher.Remove(clusterOld.Name)
		if err != nil {
			log.Error(err, "Failed to remove kubeconfig FS watch")
		}
	}

	if clusterNewHasKubeConfigPath {
		if validated, err := validateKubeConfigPath(c.rootContext, clusterNew.Spec.ClusterSource.KubeConfig.Location, c.kubeConfigPathPrefix); err != nil {
			log.Error(err, "Rejecting FS watch for invalid path")
		} else if err := c.fsWatcher.AddOrUpdate(clusterNew.Name, validated); err != nil {
			log.Error(err, "Failed to add or update kubeconfig FS watch")
		}
	}
	if !clusterNew.DeletionTimestamp.IsZero() {
		return true
	}
	return clusterOld.Generation != clusterNew.Generation
}

func (c *clustersReconciler) Delete(e event.DeleteEvent) bool {
	if cluster, isCluster := e.Object.(*kueue.MultiKueueCluster); isCluster {
		log := c.logger().WithValues("multiKueueCluster", klog.KObj(cluster))
		log.V(3).Info("MultiKueueCluster delete event")
		if cluster.Spec.ClusterSource.KubeConfig != nil && cluster.Spec.ClusterSource.KubeConfig.LocationType == kueue.PathLocationType {
			err := c.fsWatcher.Remove(cluster.Name)
			if err != nil {
				log.Error(err, "Failed to remove kubeconfig FS watch")
			}
		}
	}
	return true
}

type secretHandler struct {
	client client.Client
}

var _ handler.EventHandler = (*secretHandler)(nil)

func (s *secretHandler) Create(ctx context.Context, event event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	secret, isSecret := event.Object.(*corev1.Secret)
	if !isSecret {
		ctrl.LoggerFrom(ctx).V(1).Info("Ignoring create event for an object that is not a Secret", "type", fmt.Sprintf("%T", event.Object))
		return
	}
	if err := s.queue(ctx, secret, q); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue MultiKueueClusters for Secret create event", "secret", klog.KObj(event.Object))
	}
}

func (s *secretHandler) Update(ctx context.Context, event event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	secret, isSecret := event.ObjectNew.(*corev1.Secret)
	if !isSecret {
		ctrl.LoggerFrom(ctx).V(1).Info("Ignoring update event for an object that is not a Secret", "type", fmt.Sprintf("%T", event.ObjectNew))
		return
	}
	if err := s.queue(ctx, secret, q); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue MultiKueueClusters for Secret update event", "secret", klog.KObj(secret))
	}
}

func (s *secretHandler) Delete(ctx context.Context, event event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	secret, isSecret := event.Object.(*corev1.Secret)
	if !isSecret {
		ctrl.LoggerFrom(ctx).V(1).Info("Ignoring delete event for an object that is not a Secret", "type", fmt.Sprintf("%T", event.Object))
		return
	}
	if err := s.queue(ctx, secret, q); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue MultiKueueClusters for Secret delete event", "secret", klog.KObj(event.Object))
	}
}

func (s *secretHandler) Generic(ctx context.Context, event event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	secret, isSecret := event.Object.(*corev1.Secret)
	if !isSecret {
		ctrl.LoggerFrom(ctx).V(1).Info("Ignoring generic event for an object that is not a Secret", "type", fmt.Sprintf("%T", event.Object))
		return
	}
	if err := s.queue(ctx, secret, q); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue MultiKueueClusters for Secret generic event", "secret", klog.KObj(event.Object))
	}
}

func (s *secretHandler) queue(ctx context.Context, secret *corev1.Secret, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	users := &kueue.MultiKueueClusterList{}
	if err := s.client.List(ctx, users, client.MatchingFields{mkindexer.UsingKubeConfigs: strings.Join([]string{secret.Namespace, secret.Name}, "/")}); err != nil {
		return err
	}

	for _, user := range users.Items {
		req := reconcile.Request{
			Name: user.Name,
		}
		q.Add(req)
	}
	return nil
}

type clusterProfileHandler struct {
	client client.Client
}

var _ handler.EventHandler = (*clusterProfileHandler)(nil)

func (cp *clusterProfileHandler) Create(ctx context.Context, event event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	cp.handleEvent(ctx, event.Object, q)
}

func (cp *clusterProfileHandler) Update(ctx context.Context, event event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	cp.handleEvent(ctx, event.ObjectNew, q)
}

func (cp *clusterProfileHandler) Delete(ctx context.Context, event event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	cp.handleEvent(ctx, event.Object, q)
}

func (cp *clusterProfileHandler) Generic(ctx context.Context, event event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (cp *clusterProfileHandler) handleEvent(ctx context.Context, object client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	clusterprofile, isClusterProfile := object.(*inventoryv1alpha2.ClusterProfile)
	if !isClusterProfile {
		ctrl.LoggerFrom(ctx).V(1).Info("Ignoring event for an object that is not a ClusterProfile", "type", fmt.Sprintf("%T", object))
		return
	}

	mkcList := &kueue.MultiKueueClusterList{}
	if err := cp.client.List(ctx, mkcList, client.MatchingFields{mkindexer.UsingClusterProfiles: strings.Join([]string{clusterprofile.Namespace, clusterprofile.Name}, "/")}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to queue MultiKueueClusters for ClusterProfile event", "clusterProfile", klog.KObj(object))
		return
	}

	for _, mkc := range mkcList.Items {
		req := reconcile.Request{
			Name: mkc.Name,
		}
		q.Add(req)
	}
}

func deletedObjectState[T client.Object](obj any) (T, error) {
	var zero T
	typedObj, ok := obj.(T)
	if ok {
		return typedObj, nil
	}
	tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
	if !ok {
		return zero, fmt.Errorf("unknown object type %T", obj)
	}
	typedObj, ok = tombstone.Obj.(T)
	if !ok {
		return zero, fmt.Errorf("tombstone contained object of type %T, expected %T", tombstone.Obj, zero)
	}
	return typedObj, nil
}
