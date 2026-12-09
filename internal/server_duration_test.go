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
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/client-go/kubernetes/fake"
)

// TestMainServer_RequestDurationPerHandler checks that /metrics and /external requests land in separate series of the
// request duration histogram, told apart by their "handler" label.
func TestMainServer_RequestDurationPerHandler(t *testing.T) {
	t.Parallel()

	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "test_http_request_duration_seconds",
		Help: "Test histogram for main server request durations.",
	}, []string{"handler", "method", "code"})

	srv := newMainServer("127.0.0.1:0", "", &sync.Map{}, duration).build(
		context.Background(),
		fake.NewSimpleClientset(),
		prometheus.NewRegistry(),
	)

	requests := map[string]uint64{"/metrics": 2, "/external": 1}
	for path, count := range requests {
		for range count {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			srv.Handler.ServeHTTP(httptest.NewRecorder(), req)
		}
	}

	// Only successful requests count, so a broken endpoint cannot pass.
	for path, count := range requests {
		observed := &dto.Metric{}

		observer, ok := duration.WithLabelValues(path, "get", "200").(prometheus.Metric)
		if !ok {
			t.Fatal("histogram observer is not a prometheus.Metric")
		}

		if err := observer.Write(observed); err != nil {
			t.Fatal(err)
		}

		if got := observed.GetHistogram().GetSampleCount(); got != count {
			t.Errorf("successful requests with handler=%q = %d, want %d", path, got, count)
		}
	}
}
