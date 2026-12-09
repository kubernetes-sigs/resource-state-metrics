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
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
)

// The probes follow kube-state-metrics in answering locally, except that /livez does not ask the Kubernetes API either:
//   - /livez (liveness) and /healthz report that the process is up and serving HTTP. The kubelet restarts containers
//     whose liveness probe fails, and a restart cannot fix an unreachable API server; it only drops the informer
//     caches, which then have to be listed again from an API server that is just recovering.
//   - /readyz (readiness) reports that the telemetry registry gathers metrics, as kube-state-metrics does. It does not
//     depend on the API either: an API outage hits every replica at once, so taking them out of the Service would leave
//     no endpoint to scrape, not even for the last known state the stores still hold.

// probe defines behaviours for a health-check probe.
type probe interface {
	server() string
	text() string
	probe(logger klog.Logger) http.Handler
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

func (h healthz) probe(logger klog.Logger) http.Handler {
	return serving(h, logger)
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

func (l livez) probe(logger klog.Logger) http.Handler {
	return serving(l, logger)
}

// readyz implements the probe interface.
type readyz struct {
	source   string
	asString string
	// gatherer is the telemetry registry, which has to gather at least one metric for the probe to pass.
	gatherer prometheus.Gatherer
}

// newReadyz returns a new readyz probe.
func newReadyz(source string, gatherer prometheus.Gatherer) probe {
	return readyz{
		source:   source,
		asString: "/readyz",
		gatherer: gatherer,
	}
}

func (r readyz) server() string {
	return r.source
}

func (r readyz) text() string {
	return r.asString
}

// errNoMetrics reports a telemetry registry that gathered nothing.
var errNoMetrics = errors.New("the telemetry registry gathered no metrics")

func (r readyz) probe(logger klog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := gathersMetrics(r.gatherer); err != nil {
			logger.Error(err, "probe failed", "probeType", r.text(), "source", r.server())
			writeStatus(w, http.StatusServiceUnavailable, logger, r)

			return
		}

		writeStatus(w, http.StatusOK, logger, r)
	})
}

// gathersMetrics returns an error unless gatherer gathers at least one metric.
func gathersMetrics(gatherer prometheus.Gatherer) error {
	families, err := gatherer.Gather()
	if err != nil {
		return fmt.Errorf("gathering metrics: %w", err)
	}

	for _, family := range families {
		if len(family.GetMetric()) > 0 {
			return nil
		}
	}

	return errNoMetrics
}

// serving returns a handler that always reports p as passing: answering at all shows the process serves HTTP.
func serving(p probe, logger klog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, http.StatusOK, logger, p)
	})
}

// writeStatus writes code and its status text, and logs a failed write.
func writeStatus(w http.ResponseWriter, code int, logger klog.Logger, p probe) {
	w.WriteHeader(code)

	n, err := w.Write([]byte(http.StatusText(code)))
	if err != nil {
		logger.Error(err, fmt.Sprintf("error writing response after %d bytes", n), "probeType", p.text(), "source", p.server())
	}
}
