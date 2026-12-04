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

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned/fake"
	informers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/informers/externalversions"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

// newTestController returns a Controller with the metrics and cardinality manager a delete touches. rsmClientset stays
// nil, since a delete must never reach the API server.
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

// A delete tears down the monitor's stores without reaching the API server: rsmClientset is nil, so any Get or
// UpdateStatus would panic. Before the fix, the delete went through validateAndPrepareResource, failed with NotFound
// and never reached processDelete.
func TestSyncHandler_deleteTearsDownStores(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	uid := uuid.NewUUID()
	controller.stores.Store(uid, []*StoreType{})

	if err := controller.syncHandler(t.Context(), "default/deleted-rmm", deleteEvent.String(), uid); err != nil {
		t.Fatalf("syncHandler returned an error: %v", err)
	}

	if _, ok := controller.stores.Load(uid); ok {
		t.Errorf("stores for UID %q still installed after the delete", uid)
	}

	if got := testutil.ToFloat64(controller.eventsProcessed.WithLabelValues("default", "deleted-rmm", deleteEvent.String(), "success")); got != 1 {
		t.Errorf("successful deletes counted = %v, want 1", got)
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
	controller.processDelete(&stores, resource)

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

// Adds and updates queue only the key, so two for the same name are one item even across UIDs, and two workers can't
// rebuild one monitor at once. A delete carries its UID, from a tombstone too.
func TestEnqueue_onlyDeletesCarryTheUID(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	controller.workqueue = workqueue.NewTypedRateLimitingQueue[workItem](workqueue.DefaultTypedControllerRateLimiter[workItem]())
	t.Cleanup(controller.workqueue.ShutDown)

	oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()
	monitor := func(uid types.UID) *v1alpha1.ResourceMetricsMonitor {
		return &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: uid}}
	}

	controller.enqueue(monitor(oldUID), addEvent)
	controller.enqueue(monitor(newUID), addEvent)
	controller.enqueue(cache.DeletedFinalStateUnknown{Key: "ns/rmm", Obj: monitor(oldUID)}, deleteEvent)

	if got := controller.workqueue.Len(); got != 2 {
		t.Fatalf("queued items = %d, want one add and one delete", got)
	}

	for range 2 {
		item, _ := controller.workqueue.Get()
		controller.workqueue.Done(item)

		wantUID := types.UID("")
		if item.event == deleteEvent.String() {
			wantUID = oldUID
		}

		if item.uid != wantUID {
			t.Errorf("%s item carries UID %q, want %q", item.event, item.uid, wantUID)
		}
	}
}
