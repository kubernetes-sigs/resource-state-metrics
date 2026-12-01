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
	"testing"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	rsmfake "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned/fake"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/options"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// watchCounter records every watch the fake dynamic client hands out, so a test can tell how many are still open.
type watchCounter struct {
	mu       sync.Mutex
	watchers []*watch.FakeWatcher
}

func (wc *watchCounter) reactor(clienttesting.Action) (bool, watch.Interface, error) {
	wc.mu.Lock()
	defer wc.mu.Unlock()

	w := watch.NewFakeWithChanSize(10, false)
	wc.watchers = append(wc.watchers, w)

	return true, w, nil
}

// open returns the number of watches that were handed out and not stopped yet.
func (wc *watchCounter) open() int {
	wc.mu.Lock()
	defer wc.mu.Unlock()

	n := 0

	for _, w := range wc.watchers {
		if !w.IsStopped() {
			n++
		}
	}

	return n
}

// waitForWatches polls until at least n watches have been handed out, so a check doesn't run before a new reflector
// has started watching.
func waitForWatches(t *testing.T, wc *watchCounter, n int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		wc.mu.Lock()
		got := len(wc.watchers)
		wc.mu.Unlock()

		if got >= n {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("only %d watches were started, want %d", got, n)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// waitForOpenWatches polls for up to five seconds until want watches are open, and returns the last count it saw.
func waitForOpenWatches(wc *watchCounter, want int) int {
	deadline := time.Now().Add(5 * time.Second)

	for {
		got := wc.open()
		if got == want || time.Now().After(deadline) {
			return got
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// newFooMonitor returns a monitor with one unstructured store for Foos, whose family help text tells builds apart.
func newFooMonitor(generation int64, help string) *v1alpha1.ResourceMetricsMonitor {
	return &v1alpha1.ResourceMetricsMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "default", UID: "rmm-uid", ResourceVersion: "1", Generation: generation},
		Spec: v1alpha1.ResourceMetricsMonitorSpec{Configuration: v1alpha1.Configuration{Stores: []v1alpha1.Store{{
			Group: "samplecontroller.k8s.io", Version: "v1alpha1", Kind: "Foo", Resource: "foos",
			Resolver: v1alpha1.ResolverTypeUnstructured,
			Families: []v1alpha1.Family{{Name: "foos", Help: help, Metrics: []v1alpha1.Metric{{Value: "1"}}}},
		}}}},
	}
}

// newTestController returns a controller with fake clients whose dynamic client counts the Foo watches it hands out.
// It isn't started: tests drive processAddOrUpdate and processDelete directly.
func newTestController(t *testing.T, monitor *v1alpha1.ResourceMetricsMonitor) (*Controller, *watchCounter) {
	t.Helper()

	foos := schema.GroupVersionResource{Group: "samplecontroller.k8s.io", Version: "v1alpha1", Resource: "foos"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{foos: "FooList"})

	watches := &watchCounter{}
	dynamicClient.PrependWatchReactor("foos", watches.reactor)

	kubeClient := kubefake.NewClientset()
	workers := 1
	opts := &options.Options{Workers: &workers}
	opts.Read()

	controller := NewController(t.Context(), opts, kubeClient, rsmfake.NewSimpleClientset(monitor), dynamicClient, kubeClient.Discovery())
	controller.registerMetrics(prometheus.NewRegistry())

	return controller, watches
}

// The reflectors of a ResourceMetricsMonitor must stop when its stores are rebuilt on a spec update or removed on
// delete, so that there is exactly one set of watches per active monitor.
func TestController_reflectorsStopWithTheirMonitor(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	monitor := newFooMonitor(1, "v1")
	controller, watches := newTestController(t, monitor)

	emitDone := make(chan struct{})
	close(emitDone)

	if err := controller.processAddOrUpdate(ctx, &controller.stores, "addEvent", monitor, emitDone); err != nil {
		t.Fatalf("processAddOrUpdate (add): %v", err)
	}

	waitForWatches(t, watches, 1)

	if got := waitForOpenWatches(watches, 1); got != 1 {
		t.Fatalf("after add: %d open watches, want 1", got)
	}

	// A spec change rebuilds the stores. The old reflector must stop.
	for i := range 3 {
		updated := newFooMonitor(int64(i+2), "v"+string(rune('2'+i)))

		if err := controller.processAddOrUpdate(ctx, &controller.stores, "updateEvent", updated, emitDone); err != nil {
			t.Fatalf("processAddOrUpdate (update %d): %v", i+1, err)
		}

		// Let the new reflector start watching before the next update: one watch from the add plus one per rebuild.
		waitForWatches(t, watches, i+2)
	}

	if got := waitForOpenWatches(watches, 1); got != 1 {
		t.Errorf("after 3 spec updates: %d open watches, want 1 (the old reflectors are still running)", got)
	}

	// Deleting the monitor must stop its reflectors.
	if err := controller.processDelete(&controller.stores, monitor); err != nil {
		t.Fatalf("processDelete: %v", err)
	}

	if got := waitForOpenWatches(watches, 0); got != 0 {
		t.Errorf("after delete: %d open watches, want 0 (no reflector was stopped)", got)
	}
}
