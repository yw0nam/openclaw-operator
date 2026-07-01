/*
Copyright 2026 Paperclip Inc.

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

package waker

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Outcome labels attached to the waker metrics. The four load-bearing outcomes
// required by the design are ok, bad-token, not-found and patch-error. The rest
// are internal refinements; the HTTP response for bad-token and not-found is
// byte-for-byte identical regardless of which outcome the metric records.
const (
	outcomeOK         = "ok"
	outcomeBadToken   = "bad-token"
	outcomeNotFound   = "not-found"
	outcomePatchError = "patch-error"
	outcomeBadRequest = "bad-request"
	outcomeError      = "error"
	outcomePanic      = "panic"
)

// metrics bundles the Prometheus instruments for the waker.
type metrics struct {
	requests *prometheus.CounterVec
	latency  *prometheus.HistogramVec
}

// newMetrics builds and registers the waker instruments on the given registerer.
func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		requests: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "openclaw_waker_requests_total",
				Help: "Total wake requests by outcome.",
			},
			[]string{"outcome"},
		),
		latency: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "openclaw_waker_request_duration_seconds",
				Help:    "Wake request handling duration in seconds by outcome.",
				Buckets: prometheus.DefBuckets,
			},
			[]string{"outcome"},
		),
	}
	reg.MustRegister(m.requests, m.latency)
	return m
}

// record increments the request counter and observes the latency for outcome.
func (m *metrics) record(outcome string, d time.Duration) {
	m.requests.WithLabelValues(outcome).Inc()
	m.latency.WithLabelValues(outcome).Observe(d.Seconds())
}
