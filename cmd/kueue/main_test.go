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

package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	clientmetrics "k8s.io/client-go/tools/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// The client-go metrics providers are process-wide, and the first one installed during package initialization wins.
// These tests run with the import graph of the kueue binary.
// They check that the request metrics report to the controller-runtime registry, which the manager metrics endpoint serves,
// and that the exec plugin and transport metrics report to the legacy registry, which the visibility server serves.
// Each check compares the series before and after the action, so that series from an earlier run under -count do not satisfy it.

func TestManagerMetricsRegistryHasRESTClientMetrics(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The first request is throttled, so that the client retries it.
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"major":"1","minor":"0","gitVersion":"v1.0.0"}`)
	}))
	defer srv.Close()

	// The client connects to localhost, so that it resolves the host name.
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("Failed to parse the server URL: %v", err)
	}
	u.Host = "localhost:" + u.Port()

	type series struct {
		family, labelName, labelValue string
	}
	want := []series{
		{"rest_client_requests_total", "host", u.Host},
		{"rest_client_request_duration_seconds", "host", u.Host},
		{"rest_client_dns_resolution_duration_seconds", "host", "localhost"},
		{"rest_client_request_size_bytes", "host", u.Host},
		{"rest_client_response_size_bytes", "host", u.Host},
		{"rest_client_rate_limiter_duration_seconds", "host", u.Host},
		{"rest_client_request_retries_total", "host", u.Host},
	}
	before := make([]float64, len(want))
	for i, s := range want {
		before[i] = seriesValue(t, ctrlmetrics.Registry, s.family, map[string]string{s.labelName: s.labelValue})
	}

	client, err := discovery.NewDiscoveryClientForConfig(&rest.Config{Host: u.String()})
	if err != nil {
		t.Fatalf("Failed to create the discovery client: %v", err)
	}
	if _, err := client.ServerVersion(); err != nil {
		t.Fatalf("Failed to request the server version: %v", err)
	}
	// The server gets the throttled request and its retry.
	if diff := cmp.Diff(int32(2), requests.Load()); diff != "" {
		t.Fatalf("Unexpected number of requests to the server (-want,+got):\n%s", diff)
	}

	for i, s := range want {
		if after := seriesValue(t, ctrlmetrics.Registry, s.family, map[string]string{s.labelName: s.labelValue}); after <= before[i] {
			t.Errorf("%s{%s=%q} did not increase in the controller-runtime metrics registry: before %v, after %v", s.family, s.labelName, s.labelValue, before[i], after)
		}
	}
}

func TestVisibilityMetricsRegistryHasRESTClientExecPluginAndTransportMetrics(t *testing.T) {
	legacy := legacyregistry.DefaultGatherer
	counters := []struct {
		family string
		labels map[string]string
		record func()
	}{
		{
			family: "rest_client_exec_plugin_call_total",
			labels: map[string]string{"code": "2", "call_status": "plugin_execution_error"},
			record: func() { clientmetrics.ExecPluginCalls.Increment(2, "plugin_execution_error") },
		},
		{
			family: "rest_client_transport_create_calls_total",
			labels: map[string]string{"result": "hit"},
			record: func() { clientmetrics.TransportCreateCalls.Increment("hit") },
		},
		{
			family: "rest_client_transport_ca_reload_total",
			labels: map[string]string{"result": "failure", "reason": "metrics_wiring_test"},
			record: func() { clientmetrics.TransportCAReloads.Increment("failure", "metrics_wiring_test") },
		},
		{
			family: "rest_client_transport_cert_rotation_gc_calls_total",
			record: func() { clientmetrics.TransportCertRotationGCCalls.Increment() },
		},
		{
			family: "rest_client_transport_cache_gc_calls_total",
			labels: map[string]string{"result": "deleted"},
			record: func() { clientmetrics.TransportCacheGCCalls.Increment("deleted") },
		},
	}
	for _, c := range counters {
		before := seriesValue(t, legacy, c.family, c.labels)
		c.record()
		if diff := cmp.Diff(before+1, seriesValue(t, legacy, c.family, c.labels)); diff != "" {
			t.Errorf("Unexpected %s with labels %v in the legacy metrics registry after one increment (-want,+got):\n%s", c.family, c.labels, diff)
		}
	}

	// The rotation age is recorded in seconds.
	countBefore := seriesValue(t, legacy, "rest_client_exec_plugin_certificate_rotation_age", nil)
	sumBefore := histogramSum(t, legacy, "rest_client_exec_plugin_certificate_rotation_age")
	clientmetrics.ClientCertRotationAge.Observe(time.Hour)
	if diff := cmp.Diff(countBefore+1, seriesValue(t, legacy, "rest_client_exec_plugin_certificate_rotation_age", nil)); diff != "" {
		t.Errorf("Unexpected rest_client_exec_plugin_certificate_rotation_age sample count after one observation (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(sumBefore+time.Hour.Seconds(), histogramSum(t, legacy, "rest_client_exec_plugin_certificate_rotation_age")); diff != "" {
		t.Errorf("Unexpected rest_client_exec_plugin_certificate_rotation_age sample sum after observing 1h (-want,+got):\n%s", diff)
	}

	// The gauge reports the last value, so the check sets a value that differs from the current one.
	entries := int(seriesValue(t, legacy, "rest_client_transport_cache_entries", nil)) + 1
	clientmetrics.TransportCacheEntries.Observe(entries)
	if diff := cmp.Diff(float64(entries), seriesValue(t, legacy, "rest_client_transport_cache_entries", nil)); diff != "" {
		t.Errorf("Unexpected rest_client_transport_cache_entries in the legacy metrics registry (-want,+got):\n%s", diff)
	}

	// The TTL is +Inf without a certificate, and the seconds until the expiry otherwise.
	ttl := func() float64 { return seriesValue(t, legacy, "rest_client_exec_plugin_ttl_seconds", nil) }
	if got := ttl(); !math.IsInf(got, 1) {
		t.Errorf("rest_client_exec_plugin_ttl_seconds without a certificate = %v, want +Inf", got)
	}
	t.Cleanup(func() { clientmetrics.ClientCertExpiry.Set(nil) })
	for _, tc := range []struct {
		name   string
		expiry time.Duration
	}{
		{name: "a valid", expiry: time.Hour},
		{name: "an expired", expiry: -time.Hour},
	} {
		expiry := time.Now().Add(tc.expiry)
		clientmetrics.ClientCertExpiry.Set(&expiry)
		// The gauge is read after the expiry is set, so it is at most the expiry and at most a minute below it.
		if got, want := ttl(), tc.expiry.Seconds(); got > want || got < want-time.Minute.Seconds() {
			t.Errorf("rest_client_exec_plugin_ttl_seconds with %s certificate = %v, want in [%v, %v]", tc.name, got, want-time.Minute.Seconds(), want)
		}
	}
	clientmetrics.ClientCertExpiry.Set(nil)
	if got := ttl(); !math.IsInf(got, 1) {
		t.Errorf("rest_client_exec_plugin_ttl_seconds after the certificate is cleared = %v, want +Inf", got)
	}

	// The request metrics report only to the controller-runtime registry.
	families, err := legacy.Gather()
	if err != nil {
		t.Fatalf("Failed to gather the legacy metrics registry: %v", err)
	}
	for _, mf := range families {
		if name := mf.GetName(); strings.HasPrefix(name, "rest_client_") &&
			!strings.HasPrefix(name, "rest_client_exec_plugin_") && !strings.HasPrefix(name, "rest_client_transport_") {
			t.Errorf("%s is in the legacy metrics registry, want it only in the controller-runtime metrics registry", name)
		}
	}
}

// The TTL gauge is collected while the client sets the expiry of a rotated certificate.
// Run it with -race to check that the two do not race.
func TestVisibilityMetricsExecPluginTTLWithConcurrentExpiryUpdates(t *testing.T) {
	t.Cleanup(func() { clientmetrics.ClientCertExpiry.Set(nil) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			expiry := time.Now().Add(time.Duration(i+1) * time.Minute)
			clientmetrics.ClientCertExpiry.Set(&expiry)
		}
	}()
	for range 100 {
		seriesValue(t, legacyregistry.DefaultGatherer, "rest_client_exec_plugin_ttl_seconds", nil)
	}
	<-done
}

func TestManagerMetricsRegistryHasControllerWorkqueueMetrics(t *testing.T) {
	// The name is unique, so that a series from an earlier run under -count does not satisfy the check.
	name := fmt.Sprintf("metrics_wiring_test_controller_%d", time.Now().UnixNano())
	c, err := controller.NewUnmanaged(name, controller.Options{
		Reconciler: reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
			return reconcile.Result{}, nil
		}),
		SkipNameValidation: new(true),
	})
	if err != nil {
		t.Fatalf("Failed to create the controller: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = c.Start(ctx)
	}()
	defer func() {
		cancel()
		const shutdownTimeout = 10 * time.Second
		deadline := time.After(shutdownTimeout)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		start := time.Now()
		for {
			select {
			case <-stopped:
				return
			case <-ticker.C:
				t.Logf("Still waiting for the controller %q to stop after %v", name, time.Since(start).Round(time.Second))
			case <-deadline:
				t.Errorf("The controller %q did not stop within %v", name, shutdownTimeout)
				return
			}
		}
	}()

	const timeout = 10 * time.Second
	t.Logf("Waiting up to %v for workqueue_adds_total{name=%q} in the controller-runtime metrics registry", timeout, name)
	start := time.Now()
	lastLog := start
	err = wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, timeout, true, func(context.Context) (bool, error) {
		if registryHasSeries(t, ctrlmetrics.Registry, "workqueue_adds_total", "name", name) {
			return true, nil
		}
		if time.Since(lastLog) >= time.Second {
			lastLog = time.Now()
			t.Logf("Still waiting for workqueue_adds_total{name=%q} after %v", name, time.Since(start).Round(time.Second))
		}
		return false, nil
	})
	if err != nil {
		t.Errorf("workqueue_adds_total{name=%q} is not in the controller-runtime metrics registry after %v: %v", name, timeout, err)
	}
}

func registryHasSeries(t *testing.T, gatherer prometheus.Gatherer, family, labelName, labelValue string) bool {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatalf("Failed to gather the metrics registry: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, m := range mf.GetMetric() {
			if hasLabel(m, labelName, labelValue) {
				return true
			}
		}
	}
	return false
}

// seriesValue returns the sum of the series of family that have all the labels.
// A counter or gauge adds its value, and a histogram adds its sample count.
func seriesValue(t *testing.T, gatherer prometheus.Gatherer, family string, labels map[string]string) float64 {
	t.Helper()
	var sum float64
	for _, m := range matchingSeries(t, gatherer, family, labels) {
		switch {
		case m.GetCounter() != nil:
			sum += m.GetCounter().GetValue()
		case m.GetGauge() != nil:
			sum += m.GetGauge().GetValue()
		case m.GetHistogram() != nil:
			sum += float64(m.GetHistogram().GetSampleCount())
		}
	}
	return sum
}

// histogramSum returns the sum of the samples of all the series of the histogram family.
func histogramSum(t *testing.T, gatherer prometheus.Gatherer, family string) float64 {
	t.Helper()
	var sum float64
	for _, m := range matchingSeries(t, gatherer, family, nil) {
		sum += m.GetHistogram().GetSampleSum()
	}
	return sum
}

func matchingSeries(t *testing.T, gatherer prometheus.Gatherer, family string, labels map[string]string) []*dto.Metric {
	t.Helper()
	families, err := gatherer.Gather()
	if err != nil {
		t.Fatalf("Failed to gather the metrics registry: %v", err)
	}
	var series []*dto.Metric
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, m := range mf.GetMetric() {
			matches := true
			for name, value := range labels {
				matches = matches && hasLabel(m, name, value)
			}
			if matches {
				series = append(series, m)
			}
		}
	}
	return series
}

func hasLabel(m *dto.Metric, name, value string) bool {
	for _, l := range m.GetLabel() {
		if l.GetName() == name && l.GetValue() == value {
			return true
		}
	}
	return false
}
