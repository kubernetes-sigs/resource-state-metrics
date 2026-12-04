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
	"reflect"
	"sync"
	"testing"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned/fake"
	informers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/informers/externalversions"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/options"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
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
			globalCardinalityLimit:   prometheus.NewGauge(prometheus.GaugeOpts{Name: "global_cardinality_limit", Help: "test"}),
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
		controller.evaluations.evaluations.WithLabelValues("ns", name, "f", string(v1alpha1.ResolverTypeCEL)).Inc()
	}

	resource := &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: "ns", UID: uuid.NewUUID()}}
	controller.claimSeries("ns", "gone", resource.GetUID())

	var stores sync.Map
	controller.processDelete(&stores, resource)

	for _, collector := range []prometheus.Collector{
		controller.resourcesMonitored, controller.resourceCardinality, controller.resourceCardinalityLimit, controller.storeCardinality,
		controller.storeCardinalityLimit, controller.familyCardinality, controller.familyCardinalityLimit, controller.duplicateStores,
		controller.duplicateFamilies, controller.cardinalityExceeded, controller.evaluations.evaluations,
	} {
		if got := testutil.CollectAndCount(collector); got != 1 {
			t.Errorf("%d series left in a vec after the delete, want only the kept monitor's", got)
		}
	}

	if testutil.ToFloat64(controller.resourcesMonitored.WithLabelValues("ns", "kept")) != 1 ||
		testutil.ToFloat64(controller.cardinalityExceeded.WithLabelValues("ns", "kept", "family", "f")) != 1 {
		t.Error("the kept monitor's series were removed")
	}

	if _, owned := controller.seriesOwners["ns/gone"]; owned {
		t.Error("the deleted monitor still owns its series")
	}
}

// A monitor deleted and recreated under the same name leaves none of its series to the new one, whichever of its
// delete and the new monitor's add runs first, and the delete never removes the new monitor's stores or series.
func TestSyncHandler_deleteAfterRecreate(t *testing.T) {
	t.Parallel()

	setSeries := func(controller *Controller, family string) {
		controller.resourcesMonitored.WithLabelValues("ns", "rmm").Set(1)
		controller.storeCardinality.WithLabelValues("ns", "rmm", "v1/Pod").Set(1)
		controller.familyCardinality.WithLabelValues("ns", "rmm", "", family).Set(1)
		controller.cardinalityExceeded.WithLabelValues("ns", "rmm", "family", family).Inc()
	}

	for _, order := range []struct {
		name            string
		addBeforeDelete bool
	}{
		{name: "delete first"},
		{name: "add first", addBeforeDelete: true},
	} {
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()

			controller := newTestController()
			oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()

			controller.claimSeries("ns", "rmm", oldUID)
			controller.stores.Store(oldUID, []*StoreType{})
			setSeries(controller, "old")

			deleteOld := func() {
				if err := controller.syncHandler(t.Context(), "ns/rmm", deleteEvent.String(), oldUID); err != nil {
					t.Fatalf("syncHandler returned an error: %v", err)
				}
			}

			if !order.addBeforeDelete {
				deleteOld()
			}

			controller.claimSeries("ns", "rmm", newUID)
			controller.stores.Store(newUID, []*StoreType{})
			setSeries(controller, "new")

			if order.addBeforeDelete {
				deleteOld()
			}

			if _, ok := controller.stores.Load(oldUID); ok {
				t.Error("the deleted monitor's stores are still installed")
			}

			if _, ok := controller.stores.Load(newUID); !ok {
				t.Error("the recreated monitor's stores were torn down")
			}

			for _, collector := range []prometheus.Collector{
				controller.resourcesMonitored, controller.storeCardinality, controller.familyCardinality, controller.cardinalityExceeded,
			} {
				if got := testutil.CollectAndCount(collector); got != 1 {
					t.Errorf("%d series in a vec, want only the recreated monitor's", got)
				}
			}

			if got := testutil.ToFloat64(controller.cardinalityExceeded.WithLabelValues("ns", "rmm", "family", "new")); got != 1 {
				t.Errorf("recreated monitor's cardinality_exceeded_total = %v, want 1", got)
			}
		})
	}
}

// noWildcards is a ResourceDiscovery for stores without wildcards.
type noWildcards struct{}

func (noWildcards) ExpandWildcards(store *v1alpha1.Store) ([]v1alpha1.Store, error) {
	return []v1alpha1.Store{*store}, nil
}

// newBuildingController returns a test controller that can build stores, with monitors in its informer cache.
func newBuildingController(t *testing.T, monitors ...*v1alpha1.ResourceMetricsMonitor) *Controller {
	t.Helper()

	controller := newTestController()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	controller.dynamicClientset = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{pods: "PodList"})
	controller.resourceDiscovery = noWildcards{}
	controller.rsmClientset = fake.NewSimpleClientset()

	celCostLimit, celTimeout, cardinalityDefault, warningRatio, starlarkTimeout, starlarkMaxSteps := uint64(1_000_000), 1, int64(0), 0.8, 1, 1000
	controller.options = &options.Options{
		CELCostLimit: &celCostLimit, CELTimeout: &celTimeout, ResourceCardinalityDefault: &cardinalityDefault,
		CardinalityWarningRatio: &warningRatio, StarlarkTimeout: &starlarkTimeout, StarlarkMaxSteps: &starlarkMaxSteps,
	}

	factory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
	for _, monitor := range monitors {
		if err := factory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Informer().GetIndexer().Add(monitor); err != nil {
			t.Fatalf("adding %s to the informer cache: %v", monitor.GetName(), err)
		}
	}

	controller.rsmInformerFactory = factory

	return controller
}

// podMonitor returns a monitor ns/rmm with one Pod store holding the given families.
func podMonitor(uid types.UID, families ...string) *v1alpha1.ResourceMetricsMonitor {
	store := v1alpha1.Store{Version: "v1", Kind: "Pod", Resource: "pods", Resolver: v1alpha1.ResolverTypeUnstructured}
	for _, family := range families {
		store.Families = append(store.Families, v1alpha1.Family{Name: family, Help: "h", Metrics: []v1alpha1.Metric{{Value: "1"}}})
	}

	return &v1alpha1.ResourceMetricsMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: uid},
		Spec:       v1alpha1.ResourceMetricsMonitorSpec{Configuration: v1alpha1.Configuration{Stores: []v1alpha1.Store{store}}},
	}
}

// An update drops the gauges of a family removed from the spec, and an add for a UID the informer no longer has under
// that name builds nothing and leaves the current monitor's series alone.
func TestProcessAddOrUpdate(t *testing.T) {
	t.Parallel()

	uid, replacedUID := uuid.NewUUID(), uuid.NewUUID()
	controller := newBuildingController(t, podMonitor(uid))
	emitted := make(chan struct{})
	close(emitted)

	process := func(monitor *v1alpha1.ResourceMetricsMonitor) error {
		return controller.processAddOrUpdate(t.Context(), &controller.stores, addEvent.String(), monitor, emitted)
	}

	if err := process(podMonitor(uid, "kept", "dropped")); err != nil {
		t.Fatalf("add: %v", err)
	}

	if got := testutil.CollectAndCount(controller.duplicateFamilies); got != 2 {
		t.Fatalf("duplicate_families series after the add = %d, want 2", got)
	}

	if err := process(podMonitor(uid, "kept")); err != nil {
		t.Fatalf("update: %v", err)
	}

	if got := testutil.CollectAndCount(controller.duplicateFamilies); got != 1 {
		t.Errorf("duplicate_families series after the update = %d, want only the kept family's", got)
	}

	if err := process(podMonitor(replacedUID, "other")); !errors.Is(err, errReplaced) {
		t.Errorf("add for a replaced UID returned %v, want errReplaced", err)
	}

	if _, ok := controller.stores.Load(replacedUID); ok {
		t.Error("stores were built for a UID the informer doesn't have")
	}

	if testutil.CollectAndCount(controller.duplicateFamilies) != 1 || testutil.CollectAndCount(controller.resourcesMonitored) != 1 {
		t.Error("the add for a replaced UID changed the current monitor's series")
	}
}

// A relist after a watch gap reports a deleted and recreated monitor as an update. It's queued as the old UID's delete
// and the new monitor's add, even when the spec didn't change.
func TestUpdateHandler_recreatedMonitorIsDeleteAndAdd(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	controller.workqueue = workqueue.NewTypedRateLimitingQueue[workItem](workqueue.DefaultTypedControllerRateLimiter[workItem]())
	t.Cleanup(controller.workqueue.ShutDown)

	oldUID := uuid.NewUUID()
	deleted := &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: oldUID, ResourceVersion: "1"}}
	recreated := &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: uuid.NewUUID(), ResourceVersion: "2"}}

	controller.updateHandler(klog.Background())(deleted, recreated)

	got := map[workItem]bool{}

	for controller.workqueue.Len() > 0 {
		item, _ := controller.workqueue.Get()
		controller.workqueue.Done(item)
		got[item] = true
	}

	want := map[workItem]bool{
		{key: "ns/rmm", event: deleteEvent.String(), uid: oldUID}: true,
		{key: "ns/rmm", event: addEvent.String()}:                 true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("queued %v, want %v", got, want)
	}
}

// Adds and updates queue only the key, so two for the same name are one item even across UIDs. A delete carries its
// UID, from a tombstone too.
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

// A delete of the old monitor running on one worker while the recreated monitor's add runs on another never removes
// the series the add has set since claiming them.
func TestSeriesOwnership_deleteRacingRecreatedAdd(t *testing.T) {
	t.Parallel()

	for range 2000 {
		controller := newTestController()
		oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()
		controller.claimSeries("ns", "rmm", oldUID)
		controller.familyCardinality.WithLabelValues("ns", "rmm", "", "old").Set(1)
		controller.cardinalityExceeded.WithLabelValues("ns", "rmm", "family", "old").Inc()

		var workers sync.WaitGroup

		workers.Go(func() { controller.releaseSeries("ns", "rmm", oldUID) })
		workers.Go(func() {
			controller.claimSeries("ns", "rmm", newUID)
			controller.familyCardinality.WithLabelValues("ns", "rmm", "", "new").Set(1)
		})
		workers.Wait()

		if got := testutil.CollectAndCount(controller.familyCardinality); got != 1 ||
			testutil.ToFloat64(controller.familyCardinality.WithLabelValues("ns", "rmm", "", "new")) != 1 {
			t.Fatalf("family_cardinality series = %d, want only the recreated monitor's", got)
		}

		if got := testutil.CollectAndCount(controller.cardinalityExceeded); got != 0 {
			t.Fatalf("cardinality_exceeded_total series = %d, want the deleted monitor's removed", got)
		}

		if owner := controller.seriesOwners["ns/rmm"]; owner != newUID {
			t.Fatalf("series owner = %q, want the recreated monitor %q", owner, newUID)
		}
	}
}
