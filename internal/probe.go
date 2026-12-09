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
	"fmt"
	"net/http"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

// probeTimeout bounds each probe's request to the Kubernetes API. It stays
// below the 5s timeoutSeconds of the shipped manifests, so a stalled API server
// gets a 503 instead of a kubelet-side timeout.
const probeTimeout = 4 * time.Second

// probe defines behaviours for a health-check probe.
type probe interface {
	server() string
	text() string
	probe(logger klog.Logger, client kubernetes.Interface) http.Handler
}

// healthz implements the probe interface.
type healthz struct {
	source   string
	asString string
}

func newHealthz(source string) probe {
	return healthz{
		source:   source,
		asString: "/healthz",
	}
}

func (h healthz) server() string {
	return h.source
}

func (h healthz) text() string {
	return h.asString
}

func (h healthz) probe(logger klog.Logger, client kubernetes.Interface) http.Handler {
	return genericProbe(h, logger, client)
}

// livez implements the probe interface.
type livez struct {
	source   string
	asString string
}

// newLivez returns a new livez probe.
func newLivez(source string) probe {
	return livez{
		source:   source,
		asString: "/livez",
	}
}

func (l livez) server() string {
	return l.source
}

func (l livez) text() string {
	return l.asString
}

// probe reports that the process is up and serving HTTP. It deliberately does
// not ask the Kubernetes API: the kubelet restarts containers whose liveness
// probe fails, and an API server outage must not restart healthy exporters.
// API reachability is covered by /readyz and /healthz instead.
func (l livez) probe(logger klog.Logger, _ kubernetes.Interface) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)

		n, err := w.Write([]byte(http.StatusText(http.StatusOK)))
		if err != nil {
			logger.Error(err, fmt.Sprintf("error writing response after %d bytes", n), "probeType", l.text(), "source", l.server())
		}
	})
}

// readyz implements the probe interface.
type readyz struct {
	source   string
	asString string
}

// newReadyz returns a new readyz probe.
func newReadyz(source string) probe {
	return readyz{
		source:   source,
		asString: "/readyz",
	}
}

func (r readyz) server() string {
	return r.source
}

func (r readyz) text() string {
	return r.asString
}

func (r readyz) probe(logger klog.Logger, client kubernetes.Interface) http.Handler {
	return genericProbe(r, logger, client)
}

// genericProbe returns an http.Handler that delegates probes to the Kubernetes API.
// The API request is bound to the incoming request and to probeTimeout, so a
// stalled API server cannot leave probe handlers blocked.
func genericProbe(prober probe, logger klog.Logger, client kubernetes.Interface) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx, cancel := context.WithTimeout(request.Context(), probeTimeout)
		defer cancel()

		got := client.CoreV1().RESTClient().Get().AbsPath(prober.text()).Do(ctx)
		if probeErr := got.Error(); probeErr != nil {
			// The error text can be empty (e.g. a bare 403), so log the code too.
			var statusCode int
			got.StatusCode(&statusCode)
			logger.Error(probeErr, "probe failed", "statusCode", statusCode, "probeType", prober.text(), "source", prober.server())

			writer.WriteHeader(http.StatusServiceUnavailable)

			n, err := writer.Write([]byte(http.StatusText(http.StatusServiceUnavailable)))
			if err != nil {
				logger.Error(err, fmt.Sprintf("error writing response after %d bytes", n), "probeType", prober.text(), "source", prober.server())
			}

			return
		}

		writer.WriteHeader(http.StatusOK)

		n, err := writer.Write([]byte(http.StatusText(http.StatusOK)))
		if err != nil {
			logger.Error(err, fmt.Sprintf("error writing response after %d bytes", n), "probeType", prober.text(), "source", prober.server())

			return
		}
	})
}
