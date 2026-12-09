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
	"errors"
	"path"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// listWatchCounters count the list and watch calls of the stores' reflectors by result, as kube-state-metrics'
// kube_state_metrics_list_total and kube_state_metrics_watch_total do. The probes do not depend on the Kubernetes API,
// so these counters are what show that the stores lost it and serve the last state they saw.
type listWatchCounters struct {
	lists   *prometheus.CounterVec
	watches *prometheus.CounterVec
}

func newListWatchCounters(registerer prometheus.Registerer, namespace string) *listWatchCounters {
	return &listWatchCounters{
		lists: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "list_total",
			Help:      "Total number of list calls for the resources the stores watch, by result.",
		}, []string{"result", "resource"}),
		watches: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "watch_total",
			Help:      "Total number of watch calls for the resources the stores watch, by result.",
		}, []string{"result", "resource"}),
	}
}

// countList counts a list call for gvr that ended with err.
func (c *listWatchCounters) countList(ctx context.Context, gvr schema.GroupVersionResource, err error) {
	if c != nil {
		count(ctx, c.lists, gvr, err)
	}
}

// countWatch counts a watch call for gvr that ended with err.
func (c *listWatchCounters) countWatch(ctx context.Context, gvr schema.GroupVersionResource, err error) {
	if c != nil {
		count(ctx, c.watches, gvr, err)
	}
}

func count(ctx context.Context, counter *prometheus.CounterVec, gvr schema.GroupVersionResource, err error) {
	result := "success"

	if err != nil {
		// A call cut short because its store stopped, e.g. when its ResourceMetricsMonitor changed, did not fail.
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return
		}

		result = "error"
	}

	counter.WithLabelValues(result, resourceLabel(gvr)).Inc()
}

// resourceLabel names gvr as group/version/resource, or version/resource for the core group, e.g. apps/v1/deployments.
func resourceLabel(gvr schema.GroupVersionResource) string {
	return path.Join(gvr.Group, gvr.Version, gvr.Resource)
}
