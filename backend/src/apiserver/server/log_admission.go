// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	maxActiveLogs    = 32
	maxFollowingLogs = maxActiveLogs / 2
)

var (
	logActive = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kfp_run_log_active",
		Help: "Admitted log requests, including lookup and authorization.",
	}, []string{"kind"})
	logRejected = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kfp_run_log_rejected_total",
		Help: "Log requests rejected without queueing.",
	}, []string{"kind"})
	logCanceled = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kfp_run_log_canceled_total",
		Help: "Log requests canceled or expired.",
	}, []string{"kind"})
	logDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kfp_run_log_duration_seconds",
		Help:    "Time spent serving an admitted log request.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 300, 1800},
	}, []string{"kind"})
	logFirstByte = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "kfp_run_log_first_byte_seconds",
		Help: "Time from admission to first log write.",
	}, []string{"kind"})
	logBytes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kfp_run_log_bytes_total",
		Help: "Log bytes written to clients.",
	}, []string{"kind"})
)

// Both HTTP aliases use the same server. Do not queue excess work on the
// database or Kubernetes clients. Leave half of the slots available to
// finite reads and archive context requests even during long follows.
type logAdmission struct {
	callers, namespaces logShare
	mu                  sync.Mutex
	active, follows     int
}

func (a *logAdmission) acquire(kind string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active >= maxActiveLogs || (kind == "follow" && a.follows >= maxFollowingLogs) {
		return false
	}
	a.active++
	if kind == "follow" {
		a.follows++
	}
	logActive.WithLabelValues(kind).Inc()
	return true
}

func (a *logAdmission) release(kind string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active--
	if kind == "follow" {
		a.follows--
	}
	logActive.WithLabelValues(kind).Dec()
}

// Keyed limits only apply in multi-user mode. No identity survives the last
// request and metrics never contain caller or namespace labels.
type logShare struct {
	mu   sync.Mutex
	used map[string]*logUsage
}

type logUsage struct{ active, follows int }

// Keep half of each share available for requests that do not follow.
func (s *logShare) acquire(key, kind string, limit int) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used == nil {
		s.used = make(map[string]*logUsage)
	}
	u := s.used[key]
	if u == nil {
		u = &logUsage{}
		s.used[key] = u
	}
	follow := kind == "follow"
	if u.active >= limit || follow && u.follows >= limit/2 {
		return nil, false
	}
	u.active++
	if follow {
		u.follows++
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		u.active--
		if follow {
			u.follows--
		}
		if u.active == 0 {
			delete(s.used, key)
		}
	}, true
}
