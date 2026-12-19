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

package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/utils/clock"

	"sigs.k8s.io/kueue/pkg/constants"
)

// RayJobMetrics is collected by the RayJob placement controller on the elected leader.
type RayJobMetrics struct {
	*prometheus.Registry
	WorkersReady     prometheus.Histogram
	PartialPlacement *prometheus.HistogramVec

	clock   clock.PassiveClock
	mu      sync.Mutex
	held    float64
	seconds float64
	updated time.Time
}

func NewRayJobMetrics(cl clock.PassiveClock) *RayJobMetrics {
	m := &RayJobMetrics{
		Registry: prometheus.NewRegistry(), clock: cl, updated: cl.Now(),
		WorkersReady: prometheus.NewHistogram(prometheus.HistogramOpts{
			Subsystem: constants.KueueName, Name: "rayjob_admitted_until_workers_ready_seconds",
			Help:    "Time from admission of a fixed-size RayJob until all requested worker pods are observed Ready.",
			Buckets: generateExponentialBuckets(14),
		}),
		PartialPlacement: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Subsystem: constants.KueueName, Name: "rayjob_partial_placement_duration_seconds",
			Help:    "Time from first observed partial worker placement until full placement or the admission attempt ends.",
			Buckets: generateExponentialBuckets(14),
		}, []string{"outcome"}),
	}
	m.MustRegister(m.WorkersReady, m.PartialPlacement,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Subsystem: constants.KueueName, Name: "rayjob_partial_placement_held_gpus",
			Help: "GPU requests of bound workers of partially placed fixed-size RayJobs.",
		}, func() float64 {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.held
		}),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Subsystem: constants.KueueName, Name: "rayjob_partial_placement_held_gpu_seconds_total",
			Help: "Cumulative GPU-seconds held by bound workers of partially placed fixed-size RayJobs.",
		}, func() float64 {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.secondsAt(m.clock.Now())
		}),
	)
	return m
}

func (m *RayJobMetrics) secondsAt(now time.Time) float64 {
	return m.seconds + m.held*now.Sub(m.updated).Seconds()
}

// AddHeldGPUs integrates the previous gauge before changing it. Scrapes include
// the still-open interval, without a periodic reconcile of every waiting job.
func (m *RayJobMetrics) AddHeldGPUs(delta float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	m.seconds = m.secondsAt(now)
	m.updated = now
	m.held += delta
}
