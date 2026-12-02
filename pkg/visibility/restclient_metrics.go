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

package visibility

import (
	"math"
	"strconv"
	"sync/atomic"
	"time"

	clientmetrics "k8s.io/client-go/tools/metrics"
	k8smetrics "k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
)

// The client-go exec plugin and transport metrics that the visibility server reports.
// They mirror k8s.io/component-base/metrics/prometheus/restclient, without its request metrics.
// Importing that package would install its request metrics first, and client-go keeps only the first registration,
// so the request metrics would not reach the manager metrics endpoint.
var (
	execPluginCertTTLAdapter = &expiryToTTLAdapter{}

	execPluginCertTTL = k8smetrics.NewGaugeFunc(
		&k8smetrics.GaugeOpts{
			Name: "rest_client_exec_plugin_ttl_seconds",
			Help: "Gauge of the shortest TTL (time-to-live) of the client " +
				"certificate(s) managed by the auth exec plugin. The value " +
				"is in seconds until certificate expiry (negative if " +
				"already expired). If auth exec plugins are unused or manage no " +
				"TLS certificates, the value will be +INF.",
			StabilityLevel: k8smetrics.ALPHA,
		},
		func() float64 {
			expiry := execPluginCertTTLAdapter.expiry.Load()
			if expiry == nil {
				return math.Inf(1)
			}
			return time.Until(*expiry).Seconds()
		},
	)

	execPluginCertRotation = k8smetrics.NewHistogram(
		&k8smetrics.HistogramOpts{
			Name: "rest_client_exec_plugin_certificate_rotation_age",
			Help: "Histogram of the number of seconds the last auth exec " +
				"plugin client certificate lived before being rotated. " +
				"If auth exec plugin client certificates are unused, " +
				"histogram will contain no data.",
			StabilityLevel: k8smetrics.ALPHA,
			Buckets: []float64{
				600,       // 10 minutes
				1800,      // 30 minutes
				3600,      // 1  hour
				14400,     // 4  hours
				86400,     // 1  day
				604800,    // 1  week
				2592000,   // 1  month
				7776000,   // 3  months
				15552000,  // 6  months
				31104000,  // 1  year
				124416000, // 4  years
			},
		},
	)

	execPluginCalls = k8smetrics.NewCounterVec(
		&k8smetrics.CounterOpts{
			StabilityLevel: k8smetrics.ALPHA,
			Name:           "rest_client_exec_plugin_call_total",
			Help: "Number of calls to an exec plugin, partitioned by the type of " +
				"event encountered (no_error, plugin_execution_error, plugin_not_found_error, " +
				"client_internal_error) and an optional exit code. The exit code will " +
				"be set to 0 if and only if the plugin call was successful.",
		},
		[]string{"code", "call_status"},
	)

	transportCacheEntries = k8smetrics.NewGauge(
		&k8smetrics.GaugeOpts{
			Name:           "rest_client_transport_cache_entries",
			StabilityLevel: k8smetrics.ALPHA,
			Help:           "Number of transport entries in the internal cache.",
		},
	)

	transportCacheCalls = k8smetrics.NewCounterVec(
		&k8smetrics.CounterOpts{
			Name:           "rest_client_transport_create_calls_total",
			StabilityLevel: k8smetrics.ALPHA,
			Help: "Number of calls to get a new transport, partitioned by the result of the operation " +
				"hit: obtained from the cache, miss: created and added to the cache, miss-gc: recreated and added back to the cache after being garbage collected, uncacheable: created and not cached",
		},
		[]string{"result"},
	)

	transportCAReloads = k8smetrics.NewCounterVec(
		&k8smetrics.CounterOpts{
			Name:           "rest_client_transport_ca_reload_total",
			StabilityLevel: k8smetrics.ALPHA,
			Help:           "Number of times a CA reload is attempted, partitioned by the result and reason for the reload attempt",
		},
		[]string{"result", "reason"},
	)

	transportCertRotationGCCalls = k8smetrics.NewCounter(
		&k8smetrics.CounterOpts{
			Name:           "rest_client_transport_cert_rotation_gc_calls_total",
			StabilityLevel: k8smetrics.ALPHA,
			Help:           "Number of times a cert rotation goroutine cancel func is called via GC cleanup of the associated transport",
		},
	)

	transportCacheGCCalls = k8smetrics.NewCounterVec(
		&k8smetrics.CounterOpts{
			Name:           "rest_client_transport_cache_gc_calls_total",
			StabilityLevel: k8smetrics.ALPHA,
			Help:           "Number of times a GC cleanup attempts to delete a transport cache entry, partitioned by the result: deleted, skipped",
		},
		[]string{"result"},
	)
)

// init registers the exec plugin and transport metrics and installs them in client-go.
// It sets the client-go metrics directly, because clientmetrics.Register applies only its first call,
// which controller-runtime makes for the request metrics.
// The request metrics stay with controller-runtime, which reports them on the manager metrics endpoint.
func init() {
	legacyregistry.RawMustRegister(execPluginCertTTL)
	legacyregistry.MustRegister(execPluginCertRotation)
	legacyregistry.MustRegister(execPluginCalls)
	legacyregistry.MustRegister(transportCacheEntries)
	legacyregistry.MustRegister(transportCacheCalls)
	legacyregistry.MustRegister(transportCAReloads)
	legacyregistry.MustRegister(transportCertRotationGCCalls)
	legacyregistry.MustRegister(transportCacheGCCalls)

	clientmetrics.ClientCertExpiry = execPluginCertTTLAdapter
	clientmetrics.ClientCertRotationAge = &rotationAdapter{m: execPluginCertRotation}
	clientmetrics.ExecPluginCalls = &callsAdapter{m: execPluginCalls}
	clientmetrics.TransportCacheEntries = &transportCacheAdapter{m: transportCacheEntries}
	clientmetrics.TransportCreateCalls = &transportCacheCallsAdapter{m: transportCacheCalls}
	clientmetrics.TransportCAReloads = &transportCAReloadsAdapter{m: transportCAReloads}
	clientmetrics.TransportCertRotationGCCalls = &transportCertRotationGCCallsAdapter{m: transportCertRotationGCCalls}
	clientmetrics.TransportCacheGCCalls = &transportCacheGCCallsAdapter{m: transportCacheGCCalls}
}

type expiryToTTLAdapter struct {
	expiry atomic.Pointer[time.Time]
}

func (e *expiryToTTLAdapter) Set(expiry *time.Time) {
	e.expiry.Store(expiry)
}

type rotationAdapter struct {
	m *k8smetrics.Histogram
}

func (r *rotationAdapter) Observe(d time.Duration) {
	r.m.Observe(d.Seconds())
}

type callsAdapter struct {
	m *k8smetrics.CounterVec
}

func (r *callsAdapter) Increment(code int, callStatus string) {
	r.m.WithLabelValues(strconv.Itoa(code), callStatus).Inc()
}

type transportCacheAdapter struct {
	m *k8smetrics.Gauge
}

func (t *transportCacheAdapter) Observe(value int) {
	t.m.Set(float64(value))
}

type transportCacheCallsAdapter struct {
	m *k8smetrics.CounterVec
}

func (t *transportCacheCallsAdapter) Increment(result string) {
	t.m.WithLabelValues(result).Inc()
}

type transportCAReloadsAdapter struct {
	m *k8smetrics.CounterVec
}

func (t *transportCAReloadsAdapter) Increment(result, reason string) {
	t.m.WithLabelValues(result, reason).Inc()
}

type transportCertRotationGCCallsAdapter struct {
	m *k8smetrics.Counter
}

func (t *transportCertRotationGCCallsAdapter) Increment() {
	t.m.Inc()
}

type transportCacheGCCallsAdapter struct {
	m *k8smetrics.CounterVec
}

func (t *transportCacheGCCallsAdapter) Increment(result string) {
	t.m.WithLabelValues(result).Inc()
}
