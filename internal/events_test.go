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
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned/fake"
	informers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/informers/externalversions"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/options"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

// newTestController returns a Controller with metrics, a cardinality manager and an empty informer cache. rsmClientset
// is nil unless a test sets it, so a test that must not reach the API server panics if it does.
func newTestController() *Controller {
	return &Controller{
		rsmInformerFactory:       informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0),
		seriesOwners:             map[string]types.UID{},
		installed:                map[types.UID]*installedMonitor{},
		evaluationGates:          map[types.UID]*evaluationGate{},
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
		cardinalityPollInterval: 10 * time.Millisecond,
		cardinalityPollTimeout:  2 * time.Second,
	}
}

// rmm returns the monitor ns/rmm with one Pod store holding the given families.
func rmm(uid types.UID, families ...string) *v1alpha1.ResourceMetricsMonitor {
	store := v1alpha1.Store{Version: "v1", Kind: "Pod", Resource: "pods", Resolver: v1alpha1.ResolverTypeUnstructured}
	for _, family := range families {
		store.Families = append(store.Families, v1alpha1.Family{
			Name: family, Help: "h", CardinalityLimit: 10, Metrics: []v1alpha1.Metric{{Value: "1"}},
		})
	}

	return &v1alpha1.ResourceMetricsMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: uid},
		Spec:       v1alpha1.ResourceMetricsMonitorSpec{Configuration: v1alpha1.Configuration{Stores: []v1alpha1.Store{store}}},
	}
}

// cacheMonitor puts the monitor in the controller's informer cache, replacing any of the same name.
func cacheMonitor(t *testing.T, controller *Controller, monitor *v1alpha1.ResourceMetricsMonitor) {
	t.Helper()

	if err := controller.rsmInformerFactory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Informer().GetIndexer().Update(monitor); err != nil {
		t.Fatalf("caching %s: %v", monitor.GetName(), err)
	}
}

// claim makes uid the monitor the informer has under ns/rmm and claims its series, as an add of it does.
func claim(t *testing.T, controller *Controller, uid types.UID) {
	t.Helper()

	cacheMonitor(t, controller, rmm(uid))

	if controller.claimSeries("ns", "rmm", uid) == nil {
		t.Fatalf("claiming the series for %s", uid)
	}
}

// serve makes the API server hold the monitors, and returns its fake client.
func serve(controller *Controller, monitors ...*v1alpha1.ResourceMetricsMonitor) *fake.Clientset {
	objects := make([]kruntime.Object, 0, len(monitors))
	for _, monitor := range monitors {
		objects = append(objects, monitor.DeepCopy())
	}

	client := fake.NewSimpleClientset(objects...)
	controller.rsmClientset = client

	return client
}

// getRMM returns the monitor the API server has under ns/rmm.
func getRMM(t *testing.T, controller *Controller) *v1alpha1.ResourceMetricsMonitor {
	t.Helper()

	got, err := controller.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns").Get(t.Context(), "rmm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting ns/rmm: %v", err)
	}

	return got
}

// newQueue gives the controller a workqueue, and returns a func that drains it.
func newQueue(t *testing.T, controller *Controller) func() []workItem {
	t.Helper()

	controller.workqueue = workqueue.NewTypedRateLimitingQueue[workItem](workqueue.DefaultTypedControllerRateLimiter[workItem]())
	t.Cleanup(controller.workqueue.ShutDown)

	return func() []workItem {
		var items []workItem

		for controller.workqueue.Len() > 0 {
			item, _ := controller.workqueue.Get()
			controller.workqueue.Done(item)
			items = append(items, item)
		}

		return items
	}
}

// A delete tears down the monitor's stores without reaching the API server: rsmClientset is nil, so any Get or
// UpdateStatus would panic.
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

	for _, name := range []string{"rmm", "kept"} {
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

	uid := uuid.NewUUID()
	claim(t, controller, uid)
	controller.processDelete("ns", "rmm", uid)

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

	if _, owned := controller.seriesOwners["ns/rmm"]; owned {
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

			claim(t, controller, oldUID)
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

			claim(t, controller, newUID)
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
	controller.dynamicClientset = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{pods: "PodList"})
	controller.resourceDiscovery = noWildcards{}

	serve(controller, monitors...)

	celCostLimit, celTimeout, cardinalityDefault, warningRatio, starlarkTimeout, starlarkMaxSteps := uint64(1_000_000), 1, int64(0), 0.8, 1, 1000
	controller.options = &options.Options{
		CELCostLimit: &celCostLimit, CELTimeout: &celTimeout, ResourceCardinalityDefault: &cardinalityDefault,
		CardinalityWarningRatio: &warningRatio, StarlarkTimeout: &starlarkTimeout, StarlarkMaxSteps: &starlarkMaxSteps,
	}

	for _, monitor := range monitors {
		cacheMonitor(t, controller, monitor)
	}

	return controller
}

// labelValues returns the sorted values of label across a collector's series.
func labelValues(t *testing.T, collector prometheus.Collector, label string) []string {
	t.Helper()

	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}

	values := []string{}

	for _, family := range families {
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				if pair.GetName() == label {
					values = append(values, pair.GetValue())
				}
			}
		}
	}

	slices.Sort(values)

	return values
}

// waitForLabels waits until the collector's series carry exactly the given values of label, as the cardinality pass
// sets them some time after a build.
func waitForLabels(t *testing.T, collector prometheus.Collector, label string, want ...string) {
	t.Helper()

	var got []string

	err := wait.PollUntilContextTimeout(t.Context(), 20*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		got = labelValues(t, collector, label)

		return slices.Equal(got, want), nil
	})
	if err != nil {
		t.Fatalf("%s values = %v, want %v", label, got, want)
	}
}

// startProcessing returns a context to run processAddOrUpdate on and an emitDone that is already closed. When the test
// ends it cancels the context and waits for the cardinality passes the builds started.
func startProcessing(t *testing.T, controller *Controller) (context.Context, <-chan struct{}) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		controller.cardinalityPasses.Wait()
	})

	emitted := make(chan struct{})
	close(emitted)

	return ctx, emitted
}

// withGeneration sets a monitor's spec generation, which the fake API server leaves alone.
func withGeneration(monitor *v1alpha1.ResourceMetricsMonitor, generation int64) *v1alpha1.ResourceMetricsMonitor {
	monitor.SetGeneration(generation)

	return monitor
}

// An update drops the gauges of a family removed from the spec, both those the build sets and those the cardinality
// pass sets. An add for a UID the informer no longer has under that name builds nothing and leaves the current
// monitor's series alone.
func TestProcessAddOrUpdate(t *testing.T) {
	t.Parallel()

	uid, replacedUID := uuid.NewUUID(), uuid.NewUUID()
	controller := newBuildingController(t, rmm(uid))

	ctx, emitted := startProcessing(t, controller)

	process := func(monitor *v1alpha1.ResourceMetricsMonitor) error {
		return controller.processAddOrUpdate(ctx, monitor, emitted)
	}

	if err := process(rmm(uid, "kept", "dropped")); err != nil {
		t.Fatalf("add: %v", err)
	}

	waitForLabels(t, controller.familyCardinalityLimit, "family", "dropped", "kept")

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"dropped", "kept"}) {
		t.Fatalf("duplicate_families after the add = %v, want both families", got)
	}

	if err := process(rmm(uid, "kept")); err != nil {
		t.Fatalf("update: %v", err)
	}

	waitForLabels(t, controller.familyCardinalityLimit, "family", "kept")

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"kept"}) {
		t.Errorf("duplicate_families after the update = %v, want only the kept family", got)
	}

	if err := process(rmm(replacedUID, "other")); !errors.Is(err, errReplaced) {
		t.Errorf("add for a replaced UID returned %v, want errReplaced", err)
	}

	if _, ok := controller.stores.Load(replacedUID); ok {
		t.Error("stores were built for a UID the informer doesn't have")
	}

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"kept"}) {
		t.Errorf("duplicate_families after the refused add = %v, want the current monitor's", got)
	}

	if owner := controller.seriesOwners["ns/rmm"]; owner != uid {
		t.Errorf("series owner after the refused add = %q, want %q", owner, uid)
	}

	// An add and an update building at once: the update's newer spec installs first, the add's older spec after it.
	if err := process(withGeneration(rmm(uid, "newer"), 3)); err != nil {
		t.Fatalf("update from generation 3: %v", err)
	}

	if err := process(withGeneration(rmm(uid, "older"), 2)); !errors.Is(err, errSuperseded) {
		t.Errorf("build from generation 2 after generation 3 returned %v, want errSuperseded", err)
	}

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"newer"}) {
		t.Errorf("duplicate_families after the superseded build = %v, want the newer spec's", got)
	}
}

// installedBuild claims the series of ns/rmm for uid and installs an empty build, as an add does.
func installedBuild(t *testing.T, controller *Controller, uid types.UID) *builtMonitor {
	t.Helper()

	claim(t, controller, uid)

	built := &builtMonitor{}
	if err := controller.installBuild("ns", "rmm", uid, built); err != nil {
		t.Fatalf("installing a build for %s: %v", uid, err)
	}

	return built
}

// A build installs only while its monitor owns the series and no build from a newer spec is installed.
func TestInstallBuild(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()

	claim(t, controller, oldUID)
	claim(t, controller, newUID)

	if err := controller.installBuild("ns", "rmm", newUID, &builtMonitor{specGeneration: 2, duplicateFamilies: map[string]int{"new": 0}}); err != nil {
		t.Fatalf("the owner's build was refused: %v", err)
	}

	if err := controller.installBuild("ns", "rmm", oldUID, &builtMonitor{duplicateFamilies: map[string]int{"old": 0}}); !errors.Is(err, errReplaced) {
		t.Errorf("installing a build of the monitor the recreated one replaced returned %v, want errReplaced", err)
	}

	if err := controller.installBuild("ns", "rmm", newUID, &builtMonitor{specGeneration: 1, duplicateFamilies: map[string]int{"older": 0}}); !errors.Is(err, errSuperseded) {
		t.Errorf("installing a build from an older spec returned %v, want errSuperseded", err)
	}

	if _, ok := controller.stores.Load(oldUID); ok {
		t.Error("the replaced monitor's stores were installed")
	}

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"new"}) {
		t.Errorf("duplicate_families = %v, want the newest build's", got)
	}
}

// A cardinality pass records only for the monitor that owns the series, and only for the build it measured, even when
// the newer build is empty too.
func TestWhileCurrent(t *testing.T) {
	t.Parallel()

	rebuild := func(built *builtMonitor) func(*testing.T, *Controller, types.UID) {
		return func(t *testing.T, controller *Controller, uid types.UID) {
			t.Helper()

			if err := controller.installBuild("ns", "rmm", uid, built); err != nil {
				t.Fatalf("rebuilding: %v", err)
			}
		}
	}

	for _, change := range []struct {
		name  string
		apply func(t *testing.T, controller *Controller, uid types.UID)
		want  bool
	}{
		{name: "current", apply: func(*testing.T, *Controller, types.UID) {}, want: true},
		{name: "deleted", apply: func(_ *testing.T, controller *Controller, uid types.UID) { controller.processDelete("ns", "rmm", uid) }},
		{name: "recreated", apply: func(t *testing.T, controller *Controller, _ types.UID) {
			t.Helper()
			claim(t, controller, uuid.NewUUID())
		}},
		{name: "rebuilt", apply: rebuild(&builtMonitor{stores: []*StoreType{{Kind: "Pod"}}})},
		{name: "rebuilt empty", apply: rebuild(&builtMonitor{})},
	} {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()

			controller := newTestController()
			uid := uuid.NewUUID()
			built := installedBuild(t, controller, uid)
			change.apply(t, controller, uid)

			ran := false
			if got := controller.whileCurrent("ns", "rmm", uid, built, func() { ran = true }); got != change.want || ran != change.want {
				t.Errorf("whileCurrent = %t (ran %t), want %t", got, ran, change.want)
			}
		})
	}
}

// A pass that started before a delete records nothing after it, whichever runs first.
func TestWhileCurrent_racingDelete(t *testing.T) {
	t.Parallel()

	for range 2000 {
		controller := newTestController()
		uid := uuid.NewUUID()
		built := installedBuild(t, controller, uid)

		var workers sync.WaitGroup

		workers.Go(func() { controller.processDelete("ns", "rmm", uid) })
		workers.Go(func() {
			controller.whileCurrent("ns", "rmm", uid, built, func() {
				runtime.Gosched() // Lets a delete that isn't held off run between the check and the write.
				controller.resourceCardinality.WithLabelValues("ns", "rmm").Set(1)
			})
		})
		workers.Wait()

		if got := testutil.CollectAndCount(controller.resourceCardinality); got != 0 {
			t.Fatalf("resource_cardinality series = %d after the delete, want 0", got)
		}
	}
}

// The cardinality pass of a replaced build sets no series and never reaches the API server: rsmClientset is nil, so
// persisting the status would panic. That covers a monitor recreated under the same name and an older build of the
// same monitor whose pass ran after a newer build was installed.
func TestUpdateCardinalityStatus_replacedBuild(t *testing.T) {
	t.Parallel()

	for _, replace := range []struct {
		name  string
		apply func(t *testing.T, controller *Controller, uid types.UID)
	}{
		{name: "recreated", apply: func(t *testing.T, controller *Controller, _ types.UID) {
			t.Helper()
			claim(t, controller, uuid.NewUUID())
		}},
		{name: "rebuilt", apply: func(t *testing.T, controller *Controller, uid types.UID) {
			t.Helper()
			installedBuild(t, controller, uid)
		}},
	} {
		t.Run(replace.name, func(t *testing.T) {
			t.Parallel()

			controller := newTestController()
			uid := uuid.NewUUID()
			older := installedBuild(t, controller, uid)
			replace.apply(t, controller, uid)

			if err := controller.updateCardinalityStatus(t.Context(), rmm(uid), older); err != nil {
				t.Fatalf("updateCardinalityStatus: %v", err)
			}

			if got := testutil.CollectAndCount(controller.resourceCardinality); got != 0 {
				t.Errorf("resource_cardinality series = %d, want none from the replaced build", got)
			}
		})
	}
}

// A pass persists its status only while its build is installed, and never onto a monitor recreated under the name.
func TestPersistCardinalityStatus(t *testing.T) {
	t.Parallel()

	t.Run("older build", func(t *testing.T) {
		t.Parallel()

		controller := newTestController()
		uid := uuid.NewUUID()
		serve(controller, rmm(uid))
		older := installedBuild(t, controller, uid)
		newer := installedBuild(t, controller, uid)

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), older, cardinalityAggregation{totalCardinality: 1}); err != nil {
			t.Fatalf("persisting the older build: %v", err)
		}

		if status := getRMM(t, controller).Status.Cardinality; status != nil {
			t.Fatalf("status after the older build's pass = %+v, want none", status)
		}

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), newer, cardinalityAggregation{totalCardinality: 2}); err != nil {
			t.Fatalf("persisting the newer build: %v", err)
		}

		if status := getRMM(t, controller).Status.Cardinality; status == nil || status.Total != 2 {
			t.Errorf("status after the newer build's pass = %+v, want its total of 2", status)
		}
	})

	t.Run("recreated monitor", func(t *testing.T) {
		t.Parallel()

		controller := newTestController()
		uid := uuid.NewUUID()
		serve(controller, rmm(uuid.NewUUID()))
		built := installedBuild(t, controller, uid)

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), built, cardinalityAggregation{totalCardinality: 5}); err != nil {
			t.Fatalf("persistCardinalityStatus: %v", err)
		}

		if status := getRMM(t, controller).Status.Cardinality; status != nil {
			t.Errorf("recreated monitor's cardinality status = %+v, want none", status)
		}
	})

	t.Run("deleted monitor", func(t *testing.T) {
		t.Parallel()

		// The API server no longer has the monitor, but its delete event hasn't run, so its build is still installed.
		controller := newTestController()
		uid := uuid.NewUUID()

		serve(controller)

		built := installedBuild(t, controller, uid)

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), built, cardinalityAggregation{totalCardinality: 5}); err != nil {
			t.Errorf("persistCardinalityStatus = %v, want nil for a deleted monitor", err)
		}
	})
}

// emitSuccess and emitFailure write nothing onto a monitor recreated under the name.
func TestEmitStatus_recreatedMonitor(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	serve(controller, rmm(uuid.NewUUID()))
	deleted := rmm(uuid.NewUUID())

	if _, err := controller.emitSuccess(t.Context(), deleted, metav1.ConditionTrue, "done"); !errors.Is(err, errReplaced) {
		t.Errorf("emitSuccess returned %v, want errReplaced", err)
	}

	controller.emitFailure(t.Context(), deleted, "failed")

	if got := getRMM(t, controller); len(got.Status.Conditions) != 0 {
		t.Errorf("recreated monitor's conditions = %+v, want none", got.Status.Conditions)
	}
}

// checkSkippedWrites checks what a skipped event left on the monitor the API server has under ns/rmm: nothing at all on
// the current monitor, and no Processed=True on a stale one.
func checkSkippedWrites(t *testing.T, controller *Controller, current types.UID) {
	t.Helper()

	got := getRMM(t, controller)
	if got.GetUID() == current && (len(got.GetLabels()) != 0 || len(got.Status.Conditions) != 0) {
		t.Errorf("the replaced monitor's event wrote labels %v or conditions %v onto the current monitor", got.GetLabels(), got.Status.Conditions)
	}

	if meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ConditionType[v1alpha1.ConditionTypeProcessed]) {
		t.Errorf("the skipped event marked %s processed", got.GetUID())
	}
}

// An event for a monitor replaced under the same name is skipped and counted as such: whether the API server already
// returns the new monitor, or still the event's while the informer has the new one.
func TestHandleEvent_replacedMonitorIsSkipped(t *testing.T) {
	t.Parallel()

	for _, replaced := range []struct {
		name     string
		informer bool // the informer, not the API server, holds the new monitor
	}{
		{name: "in the API server"},
		{name: "in the informer", informer: true},
	} {
		t.Run(replaced.name, func(t *testing.T) {
			t.Parallel()

			stale, current := rmm(uuid.NewUUID()), rmm(uuid.NewUUID())
			controller := newBuildingController(t, current)

			if replaced.informer {
				serve(controller, stale)
			}

			if err := controller.handleEvent(t.Context(), updateEvent.String(), stale); err != nil {
				t.Fatalf("handleEvent: %v", err)
			}

			for status, want := range map[string]float64{"skipped": 1, "success": 0, "failed": 0} {
				if got := testutil.ToFloat64(controller.eventsProcessed.WithLabelValues("ns", "rmm", updateEvent.String(), status)); got != want {
					t.Errorf("events_processed_total{status=%q} = %v, want %v", status, got, want)
				}
			}

			if _, ok := controller.stores.Load(stale.GetUID()); ok {
				t.Error("stores were built for the replaced monitor")
			}

			checkSkippedWrites(t, controller, current.GetUID())
		})
	}
}

// A pass that outlives its monitor's delete leaves no status lock behind.
func TestPersistCardinalityStatus_afterDelete(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	uid := uuid.NewUUID()
	built := installedBuild(t, controller, uid)
	controller.processDelete("ns", "rmm", uid)

	if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), built, cardinalityAggregation{}); err != nil {
		t.Fatalf("persistCardinalityStatus: %v", err)
	}

	if len(controller.installed) != 0 {
		t.Errorf("installed monitors after the delete = %v, want none", controller.installed)
	}
}

// A pass waiting for its monitor's status lock checks again that its build is current once it holds it, so an older
// build's status can't land after a newer build's.
func TestPersistCardinalityStatus_waitsForTheLock(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	uid := uuid.NewUUID()
	serve(controller, rmm(uid))
	older := installedBuild(t, controller, uid)

	lock := &controller.installed[uid].statusLock
	lock.Lock()

	persisted := make(chan error)

	go func() {
		persisted <- controller.persistCardinalityStatus(t.Context(), rmm(uid), older, cardinalityAggregation{totalCardinality: 1})
	}()

	// Gives the pass time to find its build current and wait for the lock; the result is the same if it hasn't yet.
	time.Sleep(20 * time.Millisecond)
	installedBuild(t, controller, uid)
	lock.Unlock()

	if err := <-persisted; err != nil {
		t.Fatalf("persistCardinalityStatus: %v", err)
	}

	if status := getRMM(t, controller).Status.Cardinality; status != nil {
		t.Errorf("status after the older build's pass = %+v, want none", status)
	}
}

// A status update that conflicts with another write is retried.
func TestPersistCardinalityStatus_retriesConflicts(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	uid := uuid.NewUUID()
	client := serve(controller, rmm(uid))
	built := installedBuild(t, controller, uid)

	conflicts := 1

	client.PrependReactor("update", "resourcemetricsmonitors", func(action clienttesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() != "status" || conflicts == 0 {
			return false, nil, nil
		}

		conflicts--

		return true, nil, apierrors.NewConflict(v1alpha1.Resource("resourcemetricsmonitors"), "rmm", errors.New("written meanwhile"))
	})

	if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), built, cardinalityAggregation{totalCardinality: 3}); err != nil {
		t.Fatalf("persistCardinalityStatus: %v", err)
	}

	if status := getRMM(t, controller).Status.Cardinality; status == nil || status.Total != 3 {
		t.Errorf("status after a conflict = %+v, want the retried total of 3", status)
	}
}

// An event of an unknown type is counted as failed once.
func TestHandleEvent_unknownEventCountedOnce(t *testing.T) {
	t.Parallel()

	monitor := rmm(uuid.NewUUID())
	controller := newBuildingController(t, monitor)

	if err := controller.handleEvent(t.Context(), "bogusEvent", monitor); err == nil {
		t.Fatal("handleEvent of an unknown event returned nil, want its error")
	}

	if got := testutil.ToFloat64(controller.eventsProcessed.WithLabelValues("ns", "rmm", "bogusEvent", "failed")); got != 1 {
		t.Errorf("events_processed_total{status=\"failed\"} = %v, want 1", got)
	}
}

// newRetryQueue gives the controller a workqueue that requeues a failed item at once, still counting its retries.
func newRetryQueue(t *testing.T, controller *Controller) {
	t.Helper()

	controller.workqueue = workqueue.NewTypedRateLimitingQueue[workItem](workqueue.NewTypedItemExponentialFailureRateLimiter[workItem](0, 0))
	t.Cleanup(controller.workqueue.ShutDown)
}

// A failed event is retried, so a conflict on the monitor's first metadata update still builds its stores.
func TestProcessNextWorkItem_retriesAFailedEvent(t *testing.T) {
	t.Parallel()

	monitor := rmm(uuid.NewUUID(), "f")
	controller := newBuildingController(t, monitor)
	newRetryQueue(t, controller)

	ctx, _ := startProcessing(t, controller)
	conflicts := 1

	serve(controller, monitor).PrependReactor("update", "resourcemetricsmonitors", func(action clienttesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() != "" || conflicts == 0 {
			return false, nil, nil
		}

		conflicts--

		return true, nil, apierrors.NewConflict(v1alpha1.Resource("resourcemetricsmonitors"), "rmm", errors.New("written meanwhile"))
	})

	controller.enqueue(monitor, addEvent)
	controller.processNextWorkItem(ctx)

	if controller.workqueue.Len() == 0 {
		t.Fatal("the failed add was not requeued")
	}

	controller.processNextWorkItem(ctx)

	if _, ok := controller.stores.Load(monitor.GetUID()); !ok {
		t.Error("the retried add built no stores")
	}

	for status, want := range map[string]float64{"failed": 1, "success": 1} {
		if got := testutil.ToFloat64(controller.eventsProcessed.WithLabelValues("ns", "rmm", addEvent.String(), status)); got != want {
			t.Errorf("events_processed_total{status=%q} = %v, want %v", status, got, want)
		}
	}

	if got := controller.workqueue.NumRequeues(workItem{key: "ns/rmm", event: addEvent.String()}); got != 0 {
		t.Errorf("retries after the add succeeded = %d, want 0", got)
	}
}

// An event that keeps failing is dropped after maxEventRetries retries instead of being requeued forever.
func TestProcessNextWorkItem_dropsAnEventAfterMaxRetries(t *testing.T) {
	t.Parallel()

	monitor := rmm(uuid.NewUUID())
	controller := newBuildingController(t, monitor)
	newRetryQueue(t, controller)

	tries := 0

	serve(controller, monitor).PrependReactor("update", "resourcemetricsmonitors", func(action clienttesting.Action) (bool, kruntime.Object, error) {
		if action.GetSubresource() != "" {
			return false, nil, nil
		}

		tries++

		return true, nil, apierrors.NewServiceUnavailable("unavailable")
	})

	controller.enqueue(monitor, addEvent)

	for range maxEventRetries + 1 {
		if controller.workqueue.Len() == 0 {
			t.Fatalf("the event was dropped after %d tries, want %d", tries, maxEventRetries+1)
		}

		controller.processNextWorkItem(t.Context())
	}

	if tries != maxEventRetries+1 {
		t.Errorf("tries = %d, want %d", tries, maxEventRetries+1)
	}

	if got := controller.workqueue.Len(); got != 0 {
		t.Errorf("queue length after the last retry = %d, want 0", got)
	}

	if got := controller.workqueue.NumRequeues(workItem{key: "ns/rmm", event: addEvent.String()}); got != 0 {
		t.Errorf("retries after the event was dropped = %d, want 0", got)
	}
}

// A relist after a watch gap reports a deleted and recreated monitor as an update. It's queued as the old UID's delete
// and the new monitor's add, even when the spec didn't change.
func TestUpdateHandler_recreatedMonitorIsDeleteAndAdd(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	drain := newQueue(t, controller)

	oldUID := uuid.NewUUID()
	deleted, recreated := rmm(oldUID), rmm(uuid.NewUUID())
	deleted.ResourceVersion, recreated.ResourceVersion = "1", "2"

	controller.updateHandler(klog.Background())(deleted, recreated)

	got := drain()

	want := []workItem{
		{key: "ns/rmm", event: deleteEvent.String(), uid: oldUID},
		{key: "ns/rmm", event: addEvent.String()},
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
	drain := newQueue(t, controller)

	oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()

	controller.enqueue(rmm(oldUID), addEvent)
	controller.enqueue(rmm(newUID), addEvent)
	controller.enqueue(cache.DeletedFinalStateUnknown{Key: "ns/rmm", Obj: rmm(oldUID)}, deleteEvent)

	items := drain()
	if len(items) != 2 {
		t.Fatalf("queued items = %v, want one add and one delete", items)
	}

	for _, item := range items {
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
		claim(t, controller, oldUID)
		controller.familyCardinality.WithLabelValues("ns", "rmm", "", "old").Set(1)
		controller.cardinalityExceeded.WithLabelValues("ns", "rmm", "family", "old").Inc()
		cacheMonitor(t, controller, rmm(newUID))

		var workers sync.WaitGroup

		workers.Go(func() { controller.processDelete("ns", "rmm", oldUID) })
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

// A build that isn't installed stops its reflectors, so it doesn't watch for the rest of the process's life.
func TestProcessAddOrUpdate_refusedBuildStopsItsReflectors(t *testing.T) {
	t.Parallel()

	uid := uuid.NewUUID()
	controller := newBuildingController(t, rmm(uid))

	watches := countWatches(t, controller)

	ctx, emitted := startProcessing(t, controller)

	if err := controller.processAddOrUpdate(ctx, withGeneration(rmm(uid, "f"), 3), emitted); err != nil {
		t.Fatalf("update from generation 3: %v", err)
	}

	watches.waitFor(t, 1, 1, "after the installed build")

	if err := controller.processAddOrUpdate(ctx, withGeneration(rmm(uid, "f"), 2), emitted); !errors.Is(err, errSuperseded) {
		t.Fatalf("build from generation 2 returned %v, want errSuperseded", err)
	}

	// The refused build's reflector is stopped before or after it starts watching. A reflector that isn't stopped
	// starts watching and stays open, so give it the chance before checking that only the installed build's watch is.
	_ = wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 2*time.Second, true, func(context.Context) (bool, error) {
		started, _ := watches.counts()

		return started == 2, nil
	})

	started, _ := watches.counts()
	watches.waitFor(t, started, 1, "after the refused build")
}

// A delete, and an update that replaces the installed build, stop the build's reflectors: otherwise each leaves one
// watch and goroutine per store running against the API server.
func TestInstalledBuild_stoppedOnDeleteAndReplace(t *testing.T) {
	t.Parallel()

	uid := uuid.NewUUID()
	controller := newBuildingController(t, rmm(uid))

	watches := countWatches(t, controller)

	ctx, emitted := startProcessing(t, controller)

	if err := controller.processAddOrUpdate(ctx, withGeneration(rmm(uid, "f"), 1), emitted); err != nil {
		t.Fatalf("add: %v", err)
	}

	watches.waitFor(t, 1, 1, "after the add")

	if err := controller.processAddOrUpdate(ctx, withGeneration(rmm(uid, "f"), 2), emitted); err != nil {
		t.Fatalf("update: %v", err)
	}

	// The update's build replaced the add's, so only its watch stays open.
	watches.waitFor(t, 2, 1, "after the update")

	controller.handleDelete("ns", "rmm", uid)

	watches.waitFor(t, 2, 0, "after the delete")
}

// A monitor recreated under the same name drops the old monitor's build when it claims the name, so scrapes never
// return both monitors' series while the old monitor's delete is still queued.
func TestClaimSeries_recreatedMonitorDropsTheOldBuild(t *testing.T) {
	t.Parallel()

	oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()
	controller := newBuildingController(t, rmm(oldUID))
	watches := countWatches(t, controller)

	ctx, emitted := startProcessing(t, controller)

	if err := controller.processAddOrUpdate(ctx, rmm(oldUID, "f"), emitted); err != nil {
		t.Fatalf("old monitor's add: %v", err)
	}

	watches.waitFor(t, 1, 1, "after the old monitor's add")

	monitors := controller.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns")
	if err := monitors.Delete(ctx, "rmm", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting old monitor: %v", err)
	}

	if _, err := monitors.Create(ctx, rmm(newUID, "f"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating new monitor: %v", err)
	}

	cacheMonitor(t, controller, rmm(newUID, "f"))

	if err := controller.processAddOrUpdate(ctx, rmm(newUID, "f"), emitted); err != nil {
		t.Fatalf("recreated monitor's add: %v", err)
	}

	watches.waitFor(t, 2, 1, "after the recreated monitor's add")

	if _, ok := controller.stores.Load(oldUID); ok {
		t.Error("the old monitor's stores are still served")
	}

	controller.seriesOwnersMu.Lock()
	_, installed := controller.installed[oldUID]
	controller.seriesOwnersMu.Unlock()

	if installed {
		t.Error("the old monitor's build is still installed")
	}

	if _, ok := controller.globalCardinalityManager.GetAllResourceCardinalities()[oldUID]; ok {
		t.Error("the old monitor still counts towards the global cardinality")
	}
}

// watchCounter counts the pod watches a controller's builds start, and how many of them are still open.
type watchCounter struct {
	mu       sync.Mutex
	watchers []*watch.FakeWatcher
}

func countWatches(t *testing.T, controller *Controller) *watchCounter {
	t.Helper()

	dynamicClient, ok := controller.dynamicClientset.(*dynamicfake.FakeDynamicClient)
	if !ok {
		t.Fatalf("dynamic client is a %T", controller.dynamicClientset)
	}

	counter := &watchCounter{}

	dynamicClient.PrependWatchReactor("pods", func(clienttesting.Action) (bool, watch.Interface, error) {
		counter.mu.Lock()
		defer counter.mu.Unlock()

		watcher := watch.NewFake()
		counter.watchers = append(counter.watchers, watcher)

		return true, watcher, nil
	})

	return counter
}

// counts returns how many watches were started and how many of them are still open.
func (w *watchCounter) counts() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()

	open := 0

	for _, watcher := range w.watchers {
		if !watcher.IsStopped() {
			open++
		}
	}

	return len(w.watchers), open
}

// waitFor waits until started watches were started and stillOpen of them are open.
func (w *watchCounter) waitFor(t *testing.T, started, stillOpen int, what string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		gotStarted, gotOpen := w.counts()

		return gotStarted == started && gotOpen == stillOpen, nil
	}); err != nil {
		gotStarted, gotOpen := w.counts()
		t.Fatalf("%s: %d watches started and %d open, want %d and %d", what, gotStarted, gotOpen, started, stillOpen)
	}
}

// A build still evaluating after its monitor was deleted or recreated under the name doesn't bring back the series
// forgetting the monitor removed, and doesn't add to the recreated monitor's.
func TestEvaluationGate_droppedMonitorCountsNothing(t *testing.T) {
	t.Parallel()

	for _, drop := range []struct {
		name  string
		apply func(t *testing.T, controller *Controller, uid types.UID)
	}{
		{name: "deleted", apply: func(t *testing.T, controller *Controller, uid types.UID) {
			t.Helper()
			controller.processDelete("ns", "rmm", uid)
		}},
		{name: "recreated", apply: func(t *testing.T, controller *Controller, _ types.UID) {
			t.Helper()
			claim(t, controller, uuid.NewUUID())
		}},
	} {
		t.Run(drop.name, func(t *testing.T) {
			t.Parallel()

			controller := newTestController()
			uid := uuid.NewUUID()
			cacheMonitor(t, controller, rmm(uid))

			gate := controller.claimSeries("ns", "rmm", uid)
			if gate == nil {
				t.Fatal("claiming the series")
			}

			// counters are what the monitor's builds count evaluations through.
			counters := controller.evaluations.gated(gate)
			counters.inc(&evaluationCache{}, "ns", "rmm", "f", v1alpha1.ResolverTypeCEL, true, reasonError)

			if got := testutil.CollectAndCount(controller.evaluations.evaluations); got != 1 {
				t.Fatalf("resolver_evaluations_total series before the drop = %d, want 1", got)
			}

			drop.apply(t, controller, uid)

			// An evaluation the old build's reflectors were still running.
			counters.inc(&evaluationCache{}, "ns", "rmm", "f", v1alpha1.ResolverTypeCEL, true, reasonError)

			for name, vec := range map[string]*prometheus.CounterVec{
				"resolver_evaluations_total":         controller.evaluations.evaluations,
				"resolver_evaluation_failures_total": controller.evaluations.failures,
				"cel_evaluations_total":              controller.evaluations.cel,
			} {
				if got := testutil.CollectAndCount(vec); got != 0 {
					t.Errorf("%s series after the drop = %d, want none", name, got)
				}
			}
		})
	}
}
