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
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// TestListWatchCounters checks that the stores' list and watch calls are counted by result, so an API server the
// stores cannot reach shows up in the metrics.
func TestListWatchCounters(t *testing.T) {
	t.Parallel()

	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}

	for name, failing := range map[string]bool{"reachable API": false, "unreachable API": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{gvr: "DeploymentList"})

			if failing {
				down := errors.New("connection refused")

				client.PrependReactor("list", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, down
				})
				client.PrependWatchReactor("deployments", func(clienttesting.Action) (bool, watch.Interface, error) {
					return true, nil, down
				})
			}

			counters := newListWatchCounters(prometheus.NewRegistry(), "test")
			lw := cache.ToListerWatcherWithContext(buildLW(client, "", "", gvr, counters))

			if _, err := lw.ListWithContext(t.Context(), metav1.ListOptions{}); (err != nil) != failing {
				t.Fatalf("List error = %v, want an error: %t", err, failing)
			}

			if w, err := lw.WatchWithContext(t.Context(), metav1.ListOptions{}); (err != nil) != failing {
				t.Fatalf("Watch error = %v, want an error: %t", err, failing)
			} else if w != nil {
				w.Stop()
			}

			result := map[bool]string{false: "success", true: "error"}[failing]
			for call, counter := range map[string]*prometheus.CounterVec{"list": counters.lists, "watch": counters.watches} {
				if got := testutil.ToFloat64(counter.WithLabelValues(result, "apps/v1/deployments")); got != 1 {
					t.Errorf("%s calls with result %q = %v, want 1", call, result, got)
				}

				if got := testutil.CollectAndCount(counter); got != 1 {
					t.Errorf("%s series = %d, want only the %q one", call, got, result)
				}
			}
		})
	}
}

// TestListWatchCounters_StoppedStore checks that a call cut short because its store stopped is not counted as failed.
func TestListWatchCounters_StoppedStore(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	counters := newListWatchCounters(prometheus.NewRegistry(), "test")
	counters.countList(ctx, schema.GroupVersionResource{Version: "v1", Resource: "pods"}, context.Canceled)

	if got := testutil.CollectAndCount(counters.lists); got != 0 {
		t.Errorf("list series = %d, want none for a canceled call", got)
	}

	// The same error while the store still runs, e.g. from a client-side timeout, is a failure.
	counters.countList(t.Context(), schema.GroupVersionResource{Version: "v1", Resource: "pods"}, context.Canceled)

	if got := testutil.ToFloat64(counters.lists.WithLabelValues("error", "v1/pods")); got != 1 {
		t.Errorf("failed list calls = %v, want 1", got)
	}
}
