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
	"sync"
	"sync/atomic"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Reasons for resolver_evaluation_failures_total. They are also the deprecated cel_evaluations_total's results.
const (
	reasonError   = "error"
	reasonTimeout = "timeout"
)

// countedResolvers are the resolvers a family caches its resolver_evaluations_total child for.
var countedResolvers = [...]v1alpha1.ResolverType{
	v1alpha1.ResolverTypeCEL,
	v1alpha1.ResolverTypeUnstructured,
	v1alpha1.ResolverTypeStarlark,
}

// evaluationCounters counts expression evaluations, following the Prometheus advice for failures: a total of every
// evaluation, and a separate counter of the ones that failed. A missing field is not a failure, so it only counts
// toward the total. A nil value counts nothing.
//
//nolint:godox // The TODO marks the deprecated cel_evaluations_total for removal in the next release.
type evaluationCounters struct {
	evaluations *prometheus.CounterVec
	failures    *prometheus.CounterVec
	// TODO: remove cel_evaluations_total in the next release, the two counters above replace it.
	cel *prometheus.CounterVec
	// gate, if set, stops the counting once its monitor is deleted or replaced under its name (see gated).
	gate *evaluationGate
}

// evaluationGate stops a monitor's evaluations from being counted once the monitor is deleted or replaced under its
// name. Its builds' reflectors can still be evaluating objects after their series are forgotten, and counting those
// evaluations would bring the series back, or add the old monitor's counts to a monitor recreated under the name.
type evaluationGate struct {
	mu     sync.RWMutex
	closed bool
}

// close stops the counting. Once it returns, no evaluation is being counted through the gate, nor will be.
func (g *evaluationGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.closed = true
}

// gated returns counters that share c's series but count nothing once gate is closed.
func (c *evaluationCounters) gated(gate *evaluationGate) *evaluationCounters {
	if c == nil {
		return nil
	}

	return &evaluationCounters{evaluations: c.evaluations, failures: c.failures, cel: c.cel, gate: gate}
}

// evaluationCache holds a family's counter children for the common case, an evaluation that does not fail, so the
// hot path skips hashing the label values on every evaluation. A child is created the first time it is counted, so
// /metrics shows the same series as without the cache.
type evaluationCache struct {
	evaluations [len(countedResolvers)]atomic.Pointer[prometheus.Counter]
	celSuccess  atomic.Pointer[prometheus.Counter]
}

func newEvaluationCounters(registerer prometheus.Registerer, namespace string) *evaluationCounters {
	return &evaluationCounters{
		evaluations: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "resolver_evaluations_total",
			Help:      "Total number of expression evaluations by resolver, failed ones included.",
		}, []string{"namespace", "name", "family", "resolver"}),
		failures: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "resolver_evaluation_failures_total",
			Help:      "Total number of expression evaluations that failed, by resolver and reason.",
		}, []string{"namespace", "name", "family", "resolver", "reason"}),
		cel: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "cel_evaluations_total",
			Help:      "Total number of CEL expression evaluations by result. Deprecated, use resolver_evaluations_total and resolver_evaluation_failures_total, removed in the next release.",
		}, []string{"namespace", "name", "family", "result"}),
	}
}

// inc counts one evaluation of the family's resolver kind. reason is empty unless it failed. The deprecated CEL counter
// also counts a missing field as an error, as the old Resolve counted cel-go's "no such key" error.
//
//nolint:godox // The TODO marks the deprecated cel_evaluations_total for removal in the next release.
func (c *evaluationCounters) inc(cache *evaluationCache, namespace, name, family string, kind v1alpha1.ResolverType, found bool, reason string) {
	if c == nil {
		return
	}

	if c.gate != nil {
		c.gate.mu.RLock()
		defer c.gate.mu.RUnlock()

		if c.gate.closed {
			return
		}
	}

	slot := cache.evaluationsSlot(kind)
	if counter := cached(slot); counter != nil {
		counter.Inc()
	} else {
		store(slot, c.evaluations.WithLabelValues(namespace, name, family, string(kind))).Inc()
	}

	if reason != "" {
		c.failures.WithLabelValues(namespace, name, family, string(kind), reason).Inc()
	}

	// TODO: remove with cel_evaluations_total in the next release.
	if kind != v1alpha1.ResolverTypeCEL {
		return
	}

	switch {
	case reason != "":
		c.cel.WithLabelValues(namespace, name, family, reason).Inc()
	case !found:
		c.cel.WithLabelValues(namespace, name, family, reasonError).Inc()
	default:
		if counter := cached(&cache.celSuccess); counter != nil {
			counter.Inc()
		} else {
			store(&cache.celSuccess, c.cel.WithLabelValues(namespace, name, family, "success")).Inc()
		}
	}
}

// evaluationsSlot returns the cache slot for a resolver's resolver_evaluations_total child, or nil for an unknown one.
func (cache *evaluationCache) evaluationsSlot(kind v1alpha1.ResolverType) *atomic.Pointer[prometheus.Counter] {
	for idx, counted := range countedResolvers {
		if counted == kind {
			return &cache.evaluations[idx]
		}
	}

	return nil
}

// cached returns the child a cache slot holds, or nil if it has none yet. A nil slot holds nothing.
func cached(slot *atomic.Pointer[prometheus.Counter]) prometheus.Counter {
	if slot == nil {
		return nil
	}

	if counter := slot.Load(); counter != nil {
		return *counter
	}

	return nil
}

// store keeps a child in a cache slot and returns it. Two evaluations racing on first use look up the same child,
// so either store is fine. A nil slot keeps nothing.
func store(slot *atomic.Pointer[prometheus.Counter], counter prometheus.Counter) prometheus.Counter {
	if slot != nil {
		slot.Store(&counter)
	}

	return counter
}

// forget removes the series of a deleted ResourceMetricsMonitor, so they don't stay on /metrics.
func (c *evaluationCounters) forget(namespace, name string) {
	if c == nil {
		return
	}

	monitor := prometheus.Labels{"namespace": namespace, "name": name}
	c.evaluations.DeletePartialMatch(monitor)
	c.failures.DeletePartialMatch(monitor)
	c.cel.DeletePartialMatch(monitor)
}

// celCounter returns the deprecated CEL counter for the CEL resolver's old Resolve, or nil.
func (c *evaluationCounters) celCounter() *prometheus.CounterVec {
	if c == nil {
		return nil
	}

	return c.cel
}
