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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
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
		cardinalityPollInterval: 10 * time.Millisecond,
		cardinalityPollTimeout:  2 * time.Second,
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

	controller.processDelete(resource)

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
	controller.dynamicClientset = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{pods: "PodList"})
	controller.resourceDiscovery = noWildcards{}

	objects := make([]kruntime.Object, 0, len(monitors))
	for _, monitor := range monitors {
		objects = append(objects, monitor.DeepCopy())
	}

	controller.rsmClientset = fake.NewSimpleClientset(objects...)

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
		store.Families = append(store.Families, v1alpha1.Family{
			Name: family, Help: "h", CardinalityLimit: 10, Metrics: []v1alpha1.Metric{{Value: "1"}},
		})
	}

	return &v1alpha1.ResourceMetricsMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: uid},
		Spec:       v1alpha1.ResourceMetricsMonitorSpec{Configuration: v1alpha1.Configuration{Stores: []v1alpha1.Store{store}}},
	}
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
	controller := newBuildingController(t, podMonitor(uid))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		controller.cardinalityPasses.Wait()
	})

	emitted := make(chan struct{})
	close(emitted)

	process := func(monitor *v1alpha1.ResourceMetricsMonitor) error {
		return controller.processAddOrUpdate(ctx, monitor, emitted)
	}

	if err := process(podMonitor(uid, "kept", "dropped")); err != nil {
		t.Fatalf("add: %v", err)
	}

	waitForLabels(t, controller.familyCardinalityLimit, "family", "dropped", "kept")

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"dropped", "kept"}) {
		t.Fatalf("duplicate_families after the add = %v, want both families", got)
	}

	if err := process(podMonitor(uid, "kept")); err != nil {
		t.Fatalf("update: %v", err)
	}

	waitForLabels(t, controller.familyCardinalityLimit, "family", "kept")

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"kept"}) {
		t.Errorf("duplicate_families after the update = %v, want only the kept family", got)
	}

	if err := process(podMonitor(replacedUID, "other")); !errors.Is(err, errReplaced) {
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
	if err := process(withGeneration(podMonitor(uid, "newer"), 3)); err != nil {
		t.Fatalf("update from generation 3: %v", err)
	}

	if err := process(withGeneration(podMonitor(uid, "older"), 2)); !errors.Is(err, errSuperseded) {
		t.Errorf("build from generation 2 after generation 3 returned %v, want errSuperseded", err)
	}

	if got := labelValues(t, controller.duplicateFamilies, "family"); !slices.Equal(got, []string{"newer"}) {
		t.Errorf("duplicate_families after the superseded build = %v, want the newer spec's", got)
	}
}

// installedBuild claims the series of ns/rmm for uid and installs an empty build, as an add does.
func installedBuild(t *testing.T, controller *Controller, uid types.UID) *builtMonitor {
	t.Helper()

	built := &builtMonitor{}
	if !controller.claimSeries("ns", "rmm", uid) || controller.installBuild("ns", "rmm", uid, built) != nil {
		t.Fatalf("installing a build for %s", uid)
	}

	return built
}

// rmm returns the monitor ns/rmm with the given UID and nothing else.
func rmm(uid types.UID) *v1alpha1.ResourceMetricsMonitor {
	return &v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: uid}}
}

// A build installs only while its monitor owns the series and no build from a newer spec is installed.
func TestInstallBuild(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	oldUID, newUID := uuid.NewUUID(), uuid.NewUUID()

	controller.claimSeries("ns", "rmm", oldUID)
	controller.claimSeries("ns", "rmm", newUID)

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

	for _, change := range []struct {
		name  string
		apply func(t *testing.T, controller *Controller, uid types.UID)
		want  bool
	}{
		{name: "current", apply: func(*testing.T, *Controller, types.UID) {}, want: true},
		{name: "deleted", apply: func(_ *testing.T, controller *Controller, uid types.UID) { controller.processDelete(rmm(uid)) }},
		{name: "recreated", apply: func(_ *testing.T, controller *Controller, _ types.UID) {
			controller.claimSeries("ns", "rmm", uuid.NewUUID())
		}},
		{name: "rebuilt", apply: func(t *testing.T, controller *Controller, uid types.UID) {
			t.Helper()

			if err := controller.installBuild("ns", "rmm", uid, &builtMonitor{stores: []*StoreType{{Kind: "Pod"}}}); err != nil {
				t.Fatalf("rebuilding: %v", err)
			}
		}},
		{name: "rebuilt empty", apply: func(t *testing.T, controller *Controller, uid types.UID) {
			t.Helper()

			if err := controller.installBuild("ns", "rmm", uid, &builtMonitor{}); err != nil {
				t.Fatalf("rebuilding: %v", err)
			}
		}},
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

		workers.Go(func() { controller.processDelete(rmm(uid)) })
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
		apply func(controller *Controller, uid types.UID)
	}{
		{name: "recreated", apply: func(controller *Controller, _ types.UID) { controller.claimSeries("ns", "rmm", uuid.NewUUID()) }},
		{name: "rebuilt", apply: func(controller *Controller, uid types.UID) { installedBuild(t, controller, uid) }},
	} {
		t.Run(replace.name, func(t *testing.T) {
			t.Parallel()

			controller := newTestController()
			uid := uuid.NewUUID()
			older := installedBuild(t, controller, uid)
			replace.apply(controller, uid)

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

	persisted := func(t *testing.T, controller *Controller) *v1alpha1.CardinalityStatus {
		t.Helper()

		got, err := controller.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns").Get(t.Context(), "rmm", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("getting ns/rmm: %v", err)
		}

		return got.Status.Cardinality
	}

	t.Run("older build", func(t *testing.T) {
		t.Parallel()

		controller := newTestController()
		uid := uuid.NewUUID()
		controller.rsmClientset = fake.NewSimpleClientset(rmm(uid))
		older := installedBuild(t, controller, uid)
		newer := installedBuild(t, controller, uid)

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), older, cardinalityAggregation{totalCardinality: 1}); err != nil {
			t.Fatalf("persisting the older build: %v", err)
		}

		if status := persisted(t, controller); status != nil {
			t.Fatalf("status after the older build's pass = %+v, want none", status)
		}

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), newer, cardinalityAggregation{totalCardinality: 2}); err != nil {
			t.Fatalf("persisting the newer build: %v", err)
		}

		if status := persisted(t, controller); status == nil || status.Total != 2 {
			t.Errorf("status after the newer build's pass = %+v, want its total of 2", status)
		}
	})

	t.Run("recreated monitor", func(t *testing.T) {
		t.Parallel()

		controller := newTestController()
		uid := uuid.NewUUID()
		controller.rsmClientset = fake.NewSimpleClientset(rmm(uuid.NewUUID()))
		built := installedBuild(t, controller, uid)

		if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), built, cardinalityAggregation{totalCardinality: 5}); err != nil {
			t.Fatalf("persistCardinalityStatus: %v", err)
		}

		if status := persisted(t, controller); status != nil {
			t.Errorf("recreated monitor's cardinality status = %+v, want none", status)
		}
	})
}

// emitSuccess and emitFailure write nothing onto a monitor recreated under the name.
func TestEmitStatus_recreatedMonitor(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	controller.rsmClientset = fake.NewSimpleClientset(rmm(uuid.NewUUID()))
	deleted := rmm(uuid.NewUUID())

	if _, err := controller.emitSuccess(t.Context(), deleted, metav1.ConditionTrue, "done"); !errors.Is(err, errReplaced) {
		t.Errorf("emitSuccess returned %v, want errReplaced", err)
	}

	controller.emitFailure(t.Context(), deleted, "failed")

	got, err := controller.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns").Get(t.Context(), "rmm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting the recreated monitor: %v", err)
	}

	if len(got.Status.Conditions) != 0 {
		t.Errorf("recreated monitor's conditions = %+v, want none", got.Status.Conditions)
	}
}

// checkSkippedWrites checks what a skipped event left on the monitor the API server has under ns/rmm: nothing at all on
// the current monitor, and no Processed=True on a stale one.
func checkSkippedWrites(t *testing.T, controller *Controller, current types.UID) {
	t.Helper()

	got, err := controller.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns").Get(t.Context(), "rmm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting ns/rmm: %v", err)
	}

	if got.GetUID() == current && (len(got.GetLabels()) != 0 || len(got.Status.Conditions) != 0) {
		t.Errorf("the replaced monitor's event wrote labels %v or conditions %v onto the current monitor", got.GetLabels(), got.Status.Conditions)
	}

	for _, condition := range got.Status.Conditions {
		if condition.Type == v1alpha1.ConditionType[v1alpha1.ConditionTypeProcessed] && condition.Status == metav1.ConditionTrue {
			t.Errorf("the skipped event marked %s processed", got.GetUID())
		}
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

			stale, current := podMonitor(uuid.NewUUID()), podMonitor(uuid.NewUUID())
			controller := newBuildingController(t, current)

			if replaced.informer {
				controller.rsmClientset = fake.NewSimpleClientset(stale.DeepCopy())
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
	controller.processDelete(rmm(uid))

	if err := controller.persistCardinalityStatus(t.Context(), rmm(uid), built, cardinalityAggregation{}); err != nil {
		t.Fatalf("persistCardinalityStatus: %v", err)
	}

	if len(controller.statusLocks) != 0 {
		t.Errorf("status locks after the delete = %v, want none", controller.statusLocks)
	}
}

// A pass waiting for its monitor's status lock checks again that its build is current once it holds it, so an older
// build's status can't land after a newer build's.
func TestPersistCardinalityStatus_waitsForTheLock(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	uid := uuid.NewUUID()
	controller.rsmClientset = fake.NewSimpleClientset(rmm(uid))
	older := installedBuild(t, controller, uid)

	lock := controller.statusLocks[uid]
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

	got, err := controller.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns").Get(t.Context(), "rmm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting ns/rmm: %v", err)
	}

	if got.Status.Cardinality != nil {
		t.Errorf("status after the older build's pass = %+v, want none", got.Status.Cardinality)
	}
}

// A status update that conflicts with another write is retried.
func TestPersistCardinalityStatus_retriesConflicts(t *testing.T) {
	t.Parallel()

	controller := newTestController()
	uid := uuid.NewUUID()
	client := fake.NewSimpleClientset(rmm(uid))
	controller.rsmClientset = client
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

	got, err := client.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors("ns").Get(t.Context(), "rmm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting ns/rmm: %v", err)
	}

	if got.Status.Cardinality == nil || got.Status.Cardinality.Total != 3 {
		t.Errorf("status after a conflict = %+v, want the retried total of 3", got.Status.Cardinality)
	}
}

// An event of an unknown type is counted as failed once.
func TestHandleEvent_unknownEventCountedOnce(t *testing.T) {
	t.Parallel()

	monitor := podMonitor(uuid.NewUUID())
	controller := newBuildingController(t, monitor)

	if err := controller.handleEvent(t.Context(), "bogusEvent", monitor); err != nil {
		t.Fatalf("handleEvent: %v", err)
	}

	if got := testutil.ToFloat64(controller.eventsProcessed.WithLabelValues("ns", "rmm", "bogusEvent", "failed")); got != 1 {
		t.Errorf("events_processed_total{status=\"failed\"} = %v, want 1", got)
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

		workers.Go(func() {
			controller.processDelete(&v1alpha1.ResourceMetricsMonitor{ObjectMeta: metav1.ObjectMeta{Name: "rmm", Namespace: "ns", UID: oldUID}})
		})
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
