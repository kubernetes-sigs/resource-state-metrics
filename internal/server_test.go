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
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func TestMainServer_ExternalEndpoint(t *testing.T) {
	t.Parallel()

	var stores sync.Map

	srv := buildMainServer(t, &stores, fake.NewSimpleClientset())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/external", nil)
	// Prefer Prometheus text so an empty collector registry yields an empty
	// body instead of an OpenMetrics `# EOF` trailer.
	req.Header.Set("Accept", "text/plain")

	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /external status = %d, want %d", rec.Code, http.StatusOK)
	}

	contentType := rec.Header().Get("Content-Type")
	if contentType == "" {
		t.Fatal("GET /external missing Content-Type header")
	}

	if body := rec.Body.String(); body != "" {
		t.Fatalf("GET /external body = %q, want empty (no external collectors registered)", body)
	}
}

func TestMainServer_MetricsEndpoint(t *testing.T) {
	t.Parallel()

	const sample = "# TYPE foo gauge\nfoo 1\n"

	store := &StoreType{
		headers: []string{"# TYPE foo gauge"},
		metrics: map[types.UID][]string{
			"sample": {"foo 1\n"},
		},
	}

	var stores sync.Map

	stores.Store("bars", []*StoreType{store})

	srv := buildMainServer(t, &stores, fake.NewSimpleClientset())

	tests := []struct {
		name         string
		accept       string
		setAccept    bool
		wantBody     string
		wantTypePart string
	}{
		{
			name:         "prometheus text omits the openmetrics trailer",
			accept:       "text/plain",
			setAccept:    true,
			wantBody:     sample,
			wantTypePart: "text/plain",
		},
		{
			name:         "openmetrics writes the eof trailer",
			accept:       "application/openmetrics-text;version=1.0.0",
			setAccept:    true,
			wantBody:     sample + "# EOF\n",
			wantTypePart: "application/openmetrics-text; version=1.0.0",
		},
		{
			name:         "missing accept falls back to prometheus text",
			wantBody:     sample,
			wantTypePart: "text/plain",
		},
		{
			name:         "wildcard accept falls back to prometheus text",
			accept:       "*/*",
			setAccept:    true,
			wantBody:     sample,
			wantTypePart: "text/plain",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
			if testCase.setAccept {
				req.Header.Set("Accept", testCase.accept)
			}

			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /metrics status = %d, want %d", rec.Code, http.StatusOK)
			}

			contentType := rec.Header().Get("Content-Type")
			if !strings.Contains(contentType, testCase.wantTypePart) {
				t.Fatalf("GET /metrics Content-Type = %q, want it to contain %q", contentType, testCase.wantTypePart)
			}

			if body := rec.Body.String(); body != testCase.wantBody {
				t.Fatalf("GET /metrics body = %q, want %q", body, testCase.wantBody)
			}
		})
	}
}

func TestMainServer_MetricsEndpointSkipsBadStore(t *testing.T) {
	t.Parallel()

	const sample = "# TYPE foo gauge\nfoo 1\n"

	store := &StoreType{
		headers: []string{"# TYPE foo gauge"},
		metrics: map[types.UID][]string{
			"sample": {"foo 1\n"},
		},
	}

	// Range order is random. Repeating catches a handler that stops on the bad
	// entry, which still writes the sample when the real store is visited first.
	for range 32 {
		var stores sync.Map

		stores.Store("bars", []*StoreType{store})
		stores.Store("bad", "not-a-store")

		srv := buildMainServer(t, &stores, fake.NewSimpleClientset())

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
		req.Header.Set("Accept", "text/plain")

		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want %d", rec.Code, http.StatusOK)
		}

		if body := rec.Body.String(); body != sample {
			t.Fatalf("GET /metrics body = %q, want %q", body, sample)
		}
	}
}

func TestMainServer_ProbeEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		path       string
		apiStatus  int
		wantStatus int
	}{
		{
			name:       "healthz healthy api returns 200",
			path:       "/healthz",
			apiStatus:  http.StatusOK,
			wantStatus: http.StatusOK,
		},
		{
			name:       "healthz unhealthy api returns 503",
			path:       "/healthz",
			apiStatus:  http.StatusInternalServerError,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "livez healthy api returns 200",
			path:       "/livez",
			apiStatus:  http.StatusOK,
			wantStatus: http.StatusOK,
		},
		{
			name:       "livez unhealthy api returns 503",
			path:       "/livez",
			apiStatus:  http.StatusInternalServerError,
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			// Answer only this path so a mux mix-up that hits the other probe
			// gets a 404 from the stub and fails the healthy cases.
			client := newProbeClient(t, map[string]int{testCase.path: testCase.apiStatus})

			var stores sync.Map

			srv := buildMainServer(t, &stores, client)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testCase.path, nil)
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			if rec.Code != testCase.wantStatus {
				t.Fatalf("GET %s status = %d, want %d", testCase.path, rec.Code, testCase.wantStatus)
			}

			if got := rec.Body.String(); got != http.StatusText(testCase.wantStatus) {
				t.Fatalf("GET %s body = %q, want %q", testCase.path, got, http.StatusText(testCase.wantStatus))
			}
		})
	}
}

func TestSelfServer_ReadyzEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		apiStatus  int
		wantStatus int
	}{
		{
			name:       "healthy api returns 200",
			apiStatus:  http.StatusOK,
			wantStatus: http.StatusOK,
		},
		{
			name:       "unhealthy api returns 503",
			apiStatus:  http.StatusInternalServerError,
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newProbeClient(t, map[string]int{"/readyz": testCase.apiStatus})

			srv := newSelfServer("127.0.0.1:0").build(context.Background(), client, prometheus.NewRegistry())
			if srv == nil {
				t.Fatal("selfServer.build returned nil")
			}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil)
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)

			if rec.Code != testCase.wantStatus {
				t.Fatalf("GET /readyz status = %d, want %d", rec.Code, testCase.wantStatus)
			}

			if got := rec.Body.String(); got != http.StatusText(testCase.wantStatus) {
				t.Fatalf("GET /readyz body = %q, want %q", got, http.StatusText(testCase.wantStatus))
			}
		})
	}
}

func buildMainServer(t *testing.T, stores *sync.Map, client kubernetes.Interface) *http.Server {
	t.Helper()

	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "test_http_request_duration_seconds",
		Help: "Test histogram for main server request durations.",
	}, []string{"handler", "method", "code"})

	srv := newMainServer("127.0.0.1:0", "", stores, duration).build(
		context.Background(),
		client,
		prometheus.NewRegistry(),
	)
	if srv == nil {
		t.Fatal("mainServer.build returned nil")
	}

	return srv
}

// newProbeClient returns a client whose API server answers each probe path with the given status.
func newProbeClient(t *testing.T, statusByPath map[string]int) kubernetes.Interface {
	t.Helper()

	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		status, ok := statusByPath[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)

			return
		}

		writer.WriteHeader(status)
	}))
	t.Cleanup(api.Close)

	client, err := kubernetes.NewForConfig(&rest.Config{Host: api.URL})
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig: %v", err)
	}

	return client
}
