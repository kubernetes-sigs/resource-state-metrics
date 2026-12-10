/*
Copyright 2026 The Kubernetes resource-state-metrics Authors.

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
package internal

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/klog/v2"
)

func serveProbe(t *testing.T, p probe, logger klog.Logger) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, p.text(), nil)
	p.probe(logger).ServeHTTP(rec, req)

	return rec
}

// TestProbes_ServingProbesPass checks that /livez and /healthz pass without asking anything: an API server outage must
// not restart the container, which cannot fix it.
func TestProbes_ServingProbesPass(t *testing.T) {
	t.Parallel()

	for _, prober := range []probe{newLivez("test"), newHealthz("test")} {
		t.Run(strings.TrimPrefix(prober.text(), "/"), func(t *testing.T) {
			t.Parallel()

			rec := serveProbe(t, prober, klog.Background())
			if rec.Code != http.StatusOK || rec.Body.String() != http.StatusText(http.StatusOK) {
				t.Fatalf("GET %s = %d %q, want %d %q", prober.text(), rec.Code, rec.Body.String(), http.StatusOK, http.StatusText(http.StatusOK))
			}
		})
	}
}

// gathererFunc adapts a function to prometheus.Gatherer.
type gathererFunc func() ([]*dto.MetricFamily, error)

func (f gathererFunc) Gather() ([]*dto.MetricFamily, error) { return f() }

// TestReadyz checks that /readyz passes only while the telemetry registry gathers at least one metric, as in
// kube-state-metrics.
func TestReadyz(t *testing.T) {
	t.Parallel()

	withGauge := prometheus.NewRegistry()
	withGauge.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_value", Help: "Test value."}))

	// A vector without children gathers no metrics.
	withEmptyVec := prometheus.NewRegistry()
	withEmptyVec.MustRegister(prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_value", Help: "Test value."}, []string{"label"}))

	tests := map[string]struct {
		gatherer   prometheus.Gatherer
		wantStatus int
	}{
		"a registered metric": {gatherer: withGauge, wantStatus: http.StatusOK},
		"an empty registry":   {gatherer: prometheus.NewRegistry(), wantStatus: http.StatusServiceUnavailable},
		"an empty vector":     {gatherer: withEmptyVec, wantStatus: http.StatusServiceUnavailable},
		"a failing gather": {
			gatherer:   gathererFunc(func() ([]*dto.MetricFamily, error) { return nil, errors.New("collector failed") }),
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logs []string

			logger := funcr.New(func(prefix, args string) { logs = append(logs, prefix+" "+args) }, funcr.Options{})

			rec := serveProbe(t, newReadyz("test", test.gatherer), logger)
			if rec.Code != test.wantStatus || rec.Body.String() != http.StatusText(test.wantStatus) {
				t.Fatalf("GET /readyz = %d %q, want %d %q", rec.Code, rec.Body.String(), test.wantStatus, http.StatusText(test.wantStatus))
			}

			// A failure says why in the log; a pass logs nothing.
			if failed := test.wantStatus != http.StatusOK; failed != (len(logs) == 1 && strings.Contains(logs[0], `"msg"="probe failed"`)) {
				t.Errorf("logs = %q, want one \"probe failed\" entry: %t", logs, failed)
			}
		})
	}
}
