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
	"net/http"
	"net/http/httptest"
	"testing"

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

func serveProbe(t *testing.T, p probe, client kubernetes.Interface, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()

	rec := httptest.NewRecorder()
	p.probe(t.Context(), klog.Background(), client).ServeHTTP(rec, req)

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
			rec := serveProbe(t, testCase.probe, client, req)

			if rec.Code != testCase.wantStatus {
				t.Fatalf("GET %s status = %d, want %d", testCase.probe.text(), rec.Code, testCase.wantStatus)
			}

			if got, want := rec.Body.String(), http.StatusText(testCase.wantStatus); got != want {
				t.Fatalf("GET %s body = %q, want %q", testCase.probe.text(), got, want)
			}
		})
	}
}
