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
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// evaluationCounters counts expression evaluations by resolver and result. A nil value counts nothing.
//
//nolint:godox // The TODO marks the deprecated cel_evaluations_total for removal in the next release.
type evaluationCounters struct {
	resolver *prometheus.CounterVec
	// TODO: remove cel_evaluations_total in the next release, resolver_evaluations_total replaces it.
	cel *prometheus.CounterVec
}

func newEvaluationCounters(registerer prometheus.Registerer, namespace string) *evaluationCounters {
	return &evaluationCounters{
		resolver: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "resolver_evaluations_total",
			Help:      "Total number of expression evaluations by resolver and result.",
		}, []string{"namespace", "name", "family", "resolver", "result"}),
		cel: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "cel_evaluations_total",
			Help:      "Total number of CEL expression evaluations by result. Deprecated, use resolver_evaluations_total with resolver=\"cel\", this alias goes away in the next release.",
		}, []string{"namespace", "name", "family", "result"}),
	}
}

// inc counts one evaluation in resolver_evaluations_total, and in the deprecated CEL counter for a CEL expression.
//
//nolint:godox // The TODO marks the deprecated cel_evaluations_total for removal in the next release.
func (c *evaluationCounters) inc(namespace, name, family string, kind v1alpha1.ResolverType, result string) {
	if c == nil {
		return
	}

	c.resolver.WithLabelValues(namespace, name, family, string(kind), result).Inc()

	// TODO: remove with cel_evaluations_total in the next release.
	if kind == v1alpha1.ResolverTypeCEL {
		c.cel.WithLabelValues(namespace, name, family, result).Inc()
	}
}

// forget removes the series of a deleted ResourceMetricsMonitor, so they don't stay on /metrics.
func (c *evaluationCounters) forget(namespace, name string) {
	if c == nil {
		return
	}

	monitor := prometheus.Labels{"namespace": namespace, "name": name}
	c.resolver.DeletePartialMatch(monitor)
	c.cel.DeletePartialMatch(monitor)
}

// celCounter returns the deprecated CEL counter for the CEL resolver's old Resolve, or nil.
func (c *evaluationCounters) celCounter() *prometheus.CounterVec {
	if c == nil {
		return nil
	}

	return c.cel
}
