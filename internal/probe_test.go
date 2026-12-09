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
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

// newAPIClient returns a client for a fake API server that runs handler.
func newAPIClient(t *testing.T, handler http.HandlerFunc) kubernetes.Interface {
	t.Helper()

	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)

	client, err := kubernetes.NewForConfig(&rest.Config{Host: api.URL})
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig: %v", err)
	}

	return client
}

func serveProbe(
	t *testing.T,
	p probe,
	logger klog.Logger,
	client kubernetes.Interface,
	req *http.Request,
) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	p.probe(logger, client).ServeHTTP(rec, req)

	return rec
}

func TestProbes_UnhealthyAPI(t *testing.T) {
	t.Parallel()

	client := newAPIClient(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	})

	tests := []struct {
		probe      probe
		wantStatus int
	}{
		// Liveness must not depend on the API server, or an API outage
		// restarts every healthy exporter.
		{probe: newLivez("test"), wantStatus: http.StatusOK},
		{probe: newHealthz("test"), wantStatus: http.StatusServiceUnavailable},
		{probe: newReadyz("test"), wantStatus: http.StatusServiceUnavailable},
	}

	for _, testCase := range tests {
		t.Run(testCase.probe.text(), func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testCase.probe.text(), nil)
			rec := serveProbe(t, testCase.probe, klog.Background(), client, req)

			if rec.Code != testCase.wantStatus {
				t.Fatalf("GET %s status = %d, want %d", testCase.probe.text(), rec.Code, testCase.wantStatus)
			}

			if got, want := rec.Body.String(), http.StatusText(testCase.wantStatus); got != want {
				t.Fatalf("GET %s body = %q, want %q", testCase.probe.text(), got, want)
			}
		})
	}
}

func TestProbes_StalledAPI(t *testing.T) {
	t.Parallel()

	// The fake API server never answers until the test ends.
	unblock := make(chan struct{})
	client := newAPIClient(t, func(_ http.ResponseWriter, request *http.Request) {
		select {
		case <-unblock:
		case <-request.Context().Done():
		}
	})
	t.Cleanup(func() { close(unblock) })

	for _, prober := range []probe{newHealthz("test"), newReadyz("test")} {
		t.Run(prober.text(), func(t *testing.T) {
			t.Parallel()

			// The probe must give up when the caller does, e.g. when kubelet
			// hits its timeoutSeconds.
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			req := httptest.NewRequestWithContext(ctx, http.MethodGet, prober.text(), nil)

			done := make(chan *httptest.ResponseRecorder)

			go func() { done <- serveProbe(t, prober, klog.Background(), client, req) }()

			select {
			case rec := <-done:
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("GET %s status = %d, want %d", prober.text(), rec.Code, http.StatusServiceUnavailable)
				}
			// Well within probeTimeout, so only the caller's cancellation can end the probe in time.
			case <-time.After(probeTimeout / 2):
				t.Fatalf("GET %s still blocked after the request was canceled", prober.text())
			}
		})
	}
}

// roundTripperFunc adapts a function to http.RoundTripper.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// TestProbes_APIRequestDeadline checks that the probe bounds its API request by probeTimeout when the caller set no
// deadline, e.g. when kubelet's timeoutSeconds is longer.
func TestProbes_APIRequestDeadline(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(api.Close)

	for _, prober := range []probe{newHealthz("test"), newReadyz("test")} {
		t.Run(strings.TrimPrefix(prober.text(), "/"), func(t *testing.T) {
			t.Parallel()

			deadlines := make(chan time.Time, 1)
			config := &rest.Config{Host: api.URL, WrapTransport: func(next http.RoundTripper) http.RoundTripper {
				return roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					deadline, ok := request.Context().Deadline()
					if !ok {
						t.Errorf("GET %s: the API request has no deadline", prober.text())
					}

					deadlines <- deadline

					return next.RoundTrip(request)
				})
			}}

			client, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatalf("kubernetes.NewForConfig: %v", err)
			}

			start := time.Now()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, prober.text(), nil)

			if rec := serveProbe(t, prober, klog.Background(), client, req); rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want %d", prober.text(), rec.Code, http.StatusOK)
			}

			end := time.Now()

			// The probe sets its deadline while it runs, so it lies probeTimeout after a moment between start and end.
			if deadline := <-deadlines; deadline.Before(start.Add(probeTimeout)) || deadline.After(end.Add(probeTimeout)) {
				t.Errorf("GET %s: API request deadline is %v after the probe started, want %v", prober.text(), deadline.Sub(start), probeTimeout)
			}
		})
	}
}

func TestProbes_LogAPIError(t *testing.T) {
	t.Parallel()

	client := newAPIClient(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusForbidden)
	})

	var logs []string

	logger := funcr.New(func(prefix, args string) {
		logs = append(logs, prefix+" "+args)
	}, funcr.Options{})

	prober := newHealthz("test")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, prober.text(), nil)

	if rec := serveProbe(t, prober, logger, client, req); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET %s status = %d, want %d", prober.text(), rec.Code, http.StatusServiceUnavailable)
	}

	if len(logs) != 1 || !strings.Contains(logs[0], `"msg"="probe failed"`) || !strings.Contains(logs[0], `"statusCode"=403`) {
		t.Fatalf("logs = %q, want one \"probe failed\" entry with the API status code", logs)
	}
}
