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
	"sync"
	"testing"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned/fake"
	informers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/informers/externalversions"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
)

// newTestController returns a Controller with just enough state initialized
// to exercise handleEvent's delete path: the metrics processDelete touches,
// and the cardinality manager. It deliberately leaves rsmClientset nil, since
// a correctly handled delete must never need to reach the API server.
func newTestController() *Controller {
	return &Controller{
		globalCardinalityManager: NewGlobalCardinalityManager(0, 0, 0),
		metrics: metrics{
			resourcesMonitored:       prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "resources_monitored_info", Help: "test"}, []string{"namespace", "name"}),
			eventsProcessed:          prometheus.NewCounterVec(prometheus.CounterOpts{Name: "events_processed_total", Help: "test"}, []string{"namespace", "name", "event_type", "status"}),
			resourceCardinality:      prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "resource_cardinality", Help: "test"}, []string{"namespace", "name"}),
			resourceCardinalityLimit: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "resource_cardinality_limit", Help: "test"}, []string{"namespace", "name"}),
			storeCardinality:         prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "store_cardinality", Help: "test"}, []string{"namespace", "name", "store"}),
			storeCardinalityLimit:    prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "store_cardinality_limit", Help: "test"}, []string{"namespace", "name", "store"}),
			familyCardinality:        prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "family_cardinality", Help: "test"}, []string{"namespace", "name", "store", "family"}),
			familyCardinalityLimit:   prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "family_cardinality_limit", Help: "test"}, []string{"namespace", "name", "store", "family"}),
			duplicateStores:          prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "duplicate_stores", Help: "test"}, []string{"namespace", "name", "store"}),
			duplicateFamilies:        prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "duplicate_families", Help: "test"}, []string{"namespace", "name", "family"}),
			cardinalityExceeded:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "cardinality_exceeded_total", Help: "test"}, []string{"namespace", "name", "level", "entity"}),
			evaluations:              newEvaluationCounters(prometheus.NewRegistry(), ""),
			globalCardinality:        prometheus.NewGauge(prometheus.GaugeOpts{Name: "global_cardinality", Help: "test"}),
		},
	}
}

// TestHandleEvent_DeleteTearsDownStore reproduces the "deleting an RMM never
// tears down its stores" issue: a store is seeded under a resource's UID,
// then a deleteEvent is fired through handleEvent for a resource the API
// server no longer has (rsmClientset is nil here, so any Get/UpdateStatus
// call would panic, exactly mirroring what a real NotFound would trigger).
// Before the fix, handleEvent always called validateAndPrepareResource
// first, which would fail for a deleted resource and return before
// processDelete ever ran, leaking the store.
func TestHandleEvent_DeleteTearsDownStore(t *testing.T) {
	t.Parallel()

	c := newTestController()

	uid := uuid.NewUUID()
	resource := &v1alpha1.ResourceMetricsMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "deleted-rmm",
			Namespace: "default",
			UID:       uid,
		},
	}

	var stores sync.Map
	stores.Store(uid, []*StoreType{})

	if err := c.handleEvent(context.Background(), &stores, deleteEvent.String(), resource); err != nil {
		t.Fatalf("handleEvent returned an error: %v", err)
	}

	if _, ok := stores.Load(uid); ok {
		t.Fatalf("store for UID %q still present after delete event; handleEvent did not tear it down", uid)
	}
}

// processDelete removes every series of the deleted monitor, whatever its other labels, and leaves other monitors'.
func TestProcessDelete_removesEveryMonitorSeries(t *testing.T) {
	t.Parallel()

	controller := newTestController()

	for _, name := range []string{"gone", "kept"} {
		controller.resourcesMonitored.WithLabelValues("ns", name).Set(1)
		controller.resourceCardinality.WithLabelValues("ns", name).Set(1)
		controller.resourceCardinalityLimit.WithLabelValues("ns", name).Set(1)
		controller.storeCardinality.WithLabelValues("ns", name, "v1/Pod").Set(1)
		controller.storeCardinalityLimit.WithLabelValues("ns", name, "v1/Pod").Set(1)
		// The store label is empty on family series, so rebuilding the label set from the store ID would miss them.
		controller.familyCardinality.WithLabelValues("ns", name, "", "f").Set(1)
		controller.familyCardinalityLimit.WithLabelValues("ns", name, "", "f").Set(1)
		controller.duplicateStores.WithLabelValues("ns", name, "v1/Pod").Set(0)
		// A family that never produced a sample has no cardinality tracker entry but still has this series.
		controller.duplicateFamilies.WithLabelValues("ns", name, "quiet").Set(0)
		controller.cardinalityExceeded.WithLabelValues("ns", name, "family", "f").Inc()
	}

	resource := &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: "ns", UID: uuid.NewUUID()}}

	var stores sync.Map
	if err := controller.processDelete(&stores, resource); err != nil {
		t.Fatalf("processDelete returned an error: %v", err)
	}

	for _, collector := range []prometheus.Collector{
		controller.resourcesMonitored, controller.resourceCardinality, controller.resourceCardinalityLimit, controller.storeCardinality,
		controller.storeCardinalityLimit, controller.familyCardinality, controller.familyCardinalityLimit, controller.duplicateStores,
		controller.duplicateFamilies, controller.cardinalityExceeded,
	} {
		if got := testutil.CollectAndCount(collector); got != 1 {
			t.Errorf("%d series left in a vec after the delete, want only the kept monitor's", got)
		}
	}
}

// A delete processed after the monitor was recreated under the same name tears down the deleted monitor's stores,
// not the new one's, and leaves the series, which now belong to the new monitor.
func TestSyncHandler_deleteAfterRecreate(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()

	factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
	recreated := &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: newUID}}

	if err := factory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Informer().GetIndexer().Add(recreated); err != nil {
		t.Fatalf("adding the recreated monitor to the cache: %v", err)
	}

	controller.rsmInformerFactory = factory
	controller.stores.Store(oldUID, []*StoreType{})
	controller.stores.Store(newUID, []*StoreType{})
	controller.resourcesMonitored.WithLabelValues("ns", "rmm").Set(1)

	if err := controller.syncHandler(t.Context(), "ns/rmm", deleteEvent.String(), oldUID); err != nil {
		t.Fatalf("syncHandler returned an error: %v", err)
	}

	if _, ok := controller.stores.Load(oldUID); ok {
		t.Error("the deleted monitor's stores are still installed")
	}

	if _, ok := controller.stores.Load(newUID); !ok {
		t.Error("the recreated monitor's stores were torn down")
	}

	if got := testutil.CollectAndCount(controller.resourcesMonitored); got != 1 {
		t.Errorf("resources_monitored_info series = %d, want the recreated monitor's to stay", got)
	}
}
