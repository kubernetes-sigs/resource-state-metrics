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
	"fmt"
	"sync"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/internal/version"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	listers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/listers/resourcestatemetrics/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

type eventType int

const (
	addEvent eventType = iota
	updateEvent
	deleteEvent

	// defaultCardinalityPollInterval is how often the cardinality poller checks for store metrics before computing cardinality status.
	// NOTE This should be small enough to catch high-cardinality scenarios in a timely manner, but not so small as to cause excessive API calls or CPU usage while waiting for metrics to appear.
	defaultCardinalityPollInterval = 500 * time.Millisecond
	// defaultCardinalityPollTimeout is the maximum time to wait for store metrics to appear before computing cardinality status anyway.
	defaultCardinalityPollTimeout = 5 * time.Second
)

// managedByLabel is the recommended label that names the tool managing an object.
const managedByLabel = "app.kubernetes.io/managed-by"

func (e eventType) String() string {
	return []string{"addEvent", "updateEvent", "deleteEvent"}[e]
}

func (c *Controller) handleEvent(ctx context.Context, event string, object metav1.Object) error {
	logger := klog.FromContext(ctx)
	status := "success"

	switch err := c.runEvent(ctx, event, object); {
	case skipped(err):
		status = "skipped"

		logger.V(2).Info("Skipping event", "resource", klog.KObj(object), "event", event, "reason", err)
	case err != nil:
		status = "failed"

		logger.Error(err, "cannot handle event", "resource", klog.KObj(object), "event", event)
	}

	c.eventsProcessed.WithLabelValues(object.GetNamespace(), object.GetName(), event, status).Inc()

	return nil
}

// runEvent prepares the monitor, processes the event and marks the monitor processed, and returns the first error.
func (c *Controller) runEvent(ctx context.Context, event string, object metav1.Object) error {
	resource, err := c.validateAndPrepareResource(ctx, object, event)
	if err != nil {
		return fmt.Errorf("resource validation and preparation failed: %w", err)
	}

	// emitDone is closed after emitSuccess completes so that the cardinality
	// goroutine (started inside processAddOrUpdate) can safely update the
	// resource status without racing with emitSuccess.
	emitDone := make(chan struct{})
	defer close(emitDone)

	if err := c.processEvent(ctx, event, resource, emitDone); err != nil {
		return fmt.Errorf("event processing failed: %w", err)
	}

	if _, err := c.emitSuccess(ctx, resource, metav1.ConditionTrue, fmt.Sprintf("Event handler successfully processed event: %s", event)); err != nil {
		return fmt.Errorf("failed to emit success on %s: %w", klog.KObj(resource), err)
	}

	return nil
}

// skipped reports whether an event's error means it's skipped rather than failed: its monitor was replaced under the
// same name, or a build from a newer spec is installed.
func skipped(err error) bool {
	return errors.Is(err, errReplaced) || errors.Is(err, errSuperseded)
}

func (c *Controller) validateAndPrepareResource(ctx context.Context, o metav1.Object, event string) (*v1alpha1.ResourceMetricsMonitor, error) {
	resource, ok := o.(*v1alpha1.ResourceMetricsMonitor)
	if !ok {
		return nil, fmt.Errorf("invalid object type %T", o)
	}

	if err := c.updateMetadata(ctx, resource); err != nil {
		return nil, fmt.Errorf("failed to update metadata for %s: %w", klog.KObj(resource), err)
	}

	updatedResource, err := c.emitSuccess(ctx, resource, metav1.ConditionFalse, fmt.Sprintf("Event handler received event: %s", event))
	if err != nil {
		return nil, fmt.Errorf("failed to emit success on %s: %w", klog.KObj(resource), err)
	}

	return updatedResource, nil
}

func (c *Controller) processEvent(ctx context.Context, event string, resource *v1alpha1.ResourceMetricsMonitor, emitDone <-chan struct{}) error {
	switch event {
	case addEvent.String(), updateEvent.String():
		return c.processAddOrUpdate(ctx, resource, emitDone)
	default:
		c.emitFailure(ctx, resource, fmt.Sprintf("Unknown event type: %s", event))

		return fmt.Errorf("unknown event type: %s", event)
	}
}

func (c *Controller) processAddOrUpdate(ctx context.Context, resource *v1alpha1.ResourceMetricsMonitor, emitDone <-chan struct{}) error {
	namespace, name, uid := resource.GetNamespace(), resource.GetName(), resource.GetUID()

	gate := c.claimSeries(namespace, name, uid)
	if gate == nil {
		return errReplaced
	}

	// The build's reflectors run on their own context, so a build that isn't installed can stop them.
	buildCtx, stopBuild := context.WithCancel(ctx)

	built := newConfigurer(
		c.dynamicClientset,
		c.resourceDiscovery,
		resource,
		*c.options.CELCostLimit,
		time.Duration(*c.options.CELTimeout)*time.Second,
		c.evaluations.gated(gate),
		*c.options.ResourceCardinalityDefault,
		*c.options.CardinalityWarningRatio,
		time.Duration(*c.options.StarlarkTimeout)*time.Second,
		*c.options.StarlarkMaxSteps,
	).build(buildCtx)
	built.stop = stopBuild

	if err := c.installBuild(namespace, name, uid, built); err != nil {
		built.stopReflectors()

		return err
	}

	// The pass waits until the stores have listed, so it counts complete data, and until emitSuccess has written the
	// status, so their status updates don't overwrite each other. It waits on buildCtx, so a build that is dropped or
	// replaced before its stores list ends its pass at once instead of polling stores that will never sync.
	c.cardinalityPasses.Go(func() {
		_ = wait.PollUntilContextTimeout(buildCtx, c.cardinalityPollInterval, c.cardinalityPollTimeout, true, func(_ context.Context) (bool, error) {
			if len(built.stores) == 0 {
				return false, nil
			}

			for _, store := range built.stores {
				if !store.IsSynced() {
					return false, nil
				}
			}

			return true, nil
		})

		<-emitDone

		if buildCtx.Err() != nil {
			return
		}

		if err := c.updateCardinalityStatus(ctx, resource, built); err != nil {
			klog.FromContext(ctx).Error(err, "failed to update cardinality status")
		}
	})

	return nil
}

// handleDelete tears down a deleted monitor. It skips validateAndPrepareResource and emitSuccess, which would fail
// with NotFound for a monitor the API server no longer has.
func (c *Controller) handleDelete(namespace, name string, uid types.UID) {
	c.processDelete(namespace, name, uid)
	c.eventsProcessed.WithLabelValues(namespace, name, deleteEvent.String(), "success").Inc()
}

// processDelete removes the monitor's stores and its global cardinality, and its series while it still owns them; a
// monitor recreated under the same name may have claimed them already. It holds seriesOwnersMu throughout, so it
// doesn't interleave with the part of a cardinality pass that records gauges and the global total; the pass's status
// write happens outside the lock and finds the build no longer current.
func (c *Controller) processDelete(namespace, name string, uid types.UID) {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	c.dropBuild(uid)

	key := namespace + "/" + name
	if c.seriesOwners[key] == uid {
		delete(c.seriesOwners, key)
		c.forgetMonitorSeries(namespace, name)
	}
}

// dropBuild stops serving a deleted or replaced monitor's installed build, stops its reflectors, stops counting the
// evaluations of all its builds and removes its global cardinality. The caller holds seriesOwnersMu and forgets the
// monitor's series afterwards, which its builds can then no longer bring back.
func (c *Controller) dropBuild(uid types.UID) {
	c.stores.Delete(uid)

	if gate := c.evaluationGates[uid]; gate != nil {
		gate.close()
		delete(c.evaluationGates, uid)
	}

	// Stop the build's reflectors, or each dropped build leaves one watch and goroutine per store running.
	if monitor, ok := c.installed[uid]; ok {
		monitor.build.stopReflectors()
	}

	delete(c.installed, uid)
	c.globalCardinalityManager.DeleteResource(uid)
	c.globalCardinality.Set(float64(c.globalCardinalityManager.GetGlobalTotal()))
}

// monitorLister reads ResourceMetricsMonitors from the informer cache.
func (c *Controller) monitorLister() listers.ResourceMetricsMonitorLister {
	return c.rsmInformerFactory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Lister()
}

// errReplaced reports an event for a monitor that isn't the one the informer has under that name: a deleted monitor's
// event that ran late, or a monitor the API server returned before the informer saw it, whose own add builds it later.
// Building it would take the series of the monitor the informer has, so it's skipped.
var errReplaced = errors.New("monitor replaced under the same name")

// errSuperseded reports a build made from an older spec than the build installed for the monitor, as when an add and
// an update of it build at once and the add finishes last.
var errSuperseded = errors.New("build superseded by a newer spec")

// installedMonitor is a monitor's installed build, and the lock its cardinality passes persist its status under.
type installedMonitor struct {
	build      *builtMonitor
	statusLock sync.Mutex
}

// claimSeries makes uid the owner of the monitor's series, unless the informer has a different UID under the name, and
// returns the gate its builds count evaluations through, or nil if it didn't claim them. A deleted monitor's series
// still owned under the name are removed first, counters included, so the new monitor starts clean.
func (c *Controller) claimSeries(namespace, name string, uid types.UID) *evaluationGate {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if current, err := c.monitorLister().ResourceMetricsMonitors(namespace).Get(name); err != nil || current.GetUID() != uid {
		return nil
	}

	key := namespace + "/" + name
	if previous, owned := c.seriesOwners[key]; owned && previous != uid {
		// The previous monitor under this name is gone, even if its delete hasn't run yet: stop serving its build, or
		// a scrape returns both monitors' series until it does.
		c.dropBuild(previous)
		c.forgetMonitorSeries(namespace, name)
	}

	c.seriesOwners[key] = uid

	gate := c.evaluationGates[uid]
	if gate == nil {
		gate = &evaluationGate{}
		c.evaluationGates[uid] = gate
	}

	return gate
}

// installBuild installs a build's stores and duplicate gauges. It refuses with errReplaced if a monitor recreated
// under the same name claimed the series since this one did, and with errSuperseded if a build from a newer spec of
// the monitor is installed. The monitor's gauges are cleared first, which drops those of stores and families removed
// from the spec; the cardinality pass sets the rest again.
func (c *Controller) installBuild(namespace, name string, uid types.UID, built *builtMonitor) error {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if c.seriesOwners[namespace+"/"+name] != uid {
		return errReplaced
	}

	monitor, ok := c.installed[uid]
	if ok && monitor.build.specGeneration > built.specGeneration {
		return errSuperseded
	}

	if !ok {
		monitor = &installedMonitor{}
		c.installed[uid] = monitor
	}

	// The replaced build's reflectors run on their own context, so they keep watching unless it is stopped.
	if monitor.build != nil {
		monitor.build.stopReflectors()
	}

	monitor.build = built
	c.stores.Store(uid, built.stores)
	c.forgetMonitorGauges(namespace, name)

	for key, count := range built.duplicateStores {
		c.duplicateStores.WithLabelValues(namespace, name, key).Set(float64(count))
	}

	for family, count := range built.duplicateFamilies {
		c.duplicateFamilies.WithLabelValues(namespace, name, family).Set(float64(count))
	}

	c.resourcesMonitored.WithLabelValues(namespace, name).Set(1)

	return nil
}

// current reports whether uid owns the monitor's series and built is its installed build. A delete, a recreated
// monitor's claim and a newer build's install each change one of those. The caller holds seriesOwnersMu.
func (c *Controller) current(namespace, name string, uid types.UID, built *builtMonitor) bool {
	monitor := c.installed[uid]

	return c.seriesOwners[namespace+"/"+name] == uid && monitor != nil && monitor.build == built
}

// isCurrent reports whether built is uid's installed build and uid owns the monitor's series.
func (c *Controller) isCurrent(namespace, name string, uid types.UID, built *builtMonitor) bool {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	return c.current(namespace, name, uid, built)
}

// whileCurrent runs write under seriesOwnersMu if built is still current, and reports whether it ran.
func (c *Controller) whileCurrent(namespace, name string, uid types.UID, built *builtMonitor, write func()) bool {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if !c.current(namespace, name, uid, built) {
		return false
	}

	write()

	return true
}

// statusLockFor returns the lock the cardinality passes of uid's monitor persist its status under, or nil once built
// is no longer current. The lock lives with the installed build, so a late pass can't bring back a deleted monitor's.
func (c *Controller) statusLockFor(namespace, name string, uid types.UID, built *builtMonitor) *sync.Mutex {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if !c.current(namespace, name, uid, built) {
		return nil
	}

	return &c.installed[uid].statusLock
}

// forgetMonitorSeries removes every series labelled with a monitor's namespace and name, whatever its other labels,
// so a store, family or level the monitor no longer reports can't be missed. events_processed_total stays: it counts
// what happened to the monitor, its delete included.
func (c *Controller) forgetMonitorSeries(namespace, name string) {
	c.resourcesMonitored.DeleteLabelValues(namespace, name)
	c.forgetMonitorGauges(namespace, name)
	c.cardinalityExceeded.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
	c.evaluations.forget(namespace, name)
}

// forgetMonitorGauges removes the gauges a build and its cardinality pass set, but not resources_monitored_info, which
// every build sets to the same value. The monitor's counters stay, so an update doesn't reset them.
func (c *Controller) forgetMonitorGauges(namespace, name string) {
	c.resourceCardinality.DeleteLabelValues(namespace, name)
	c.resourceCardinalityLimit.DeleteLabelValues(namespace, name)

	monitor := prometheus.Labels{"namespace": namespace, "name": name}
	for _, vec := range []*prometheus.GaugeVec{
		c.storeCardinality,
		c.storeCardinalityLimit,
		c.familyCardinality,
		c.familyCardinalityLimit,
		c.duplicateStores,
		c.duplicateFamilies,
	} {
		vec.DeletePartialMatch(monitor)
	}
}

// getMonitor fetches the monitor by name, or errReplaced if the name now belongs to a monitor with another UID.
func (c *Controller) getMonitor(ctx context.Context, namespace, name string, uid types.UID) (*v1alpha1.ResourceMetricsMonitor, error) {
	got, err := c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get %s: %w", klog.KRef(namespace, name), err)
	}

	if got.GetUID() != uid {
		return nil, errReplaced
	}

	return got, nil
}

func (c *Controller) emitSuccess(ctx context.Context, monitor *v1alpha1.ResourceMetricsMonitor, statusBool metav1.ConditionStatus, message string) (*v1alpha1.ResourceMetricsMonitor, error) {
	kObj := klog.KObj(monitor).String()

	resource, err := c.getMonitor(ctx, monitor.GetNamespace(), monitor.GetName(), monitor.GetUID())
	if err != nil {
		return nil, err
	}

	resource.Status.Set(resource, metav1.Condition{
		Type:    v1alpha1.ConditionType[v1alpha1.ConditionTypeProcessed],
		Status:  statusBool,
		Message: message,
	})

	resource, err = c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(resource.GetNamespace()).
		UpdateStatus(ctx, resource, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to update the status of %s: %w", kObj, err)
	}

	return resource, nil
}

func (c *Controller) emitFailure(ctx context.Context, monitor *v1alpha1.ResourceMetricsMonitor, message string) {
	kObj := klog.KObj(monitor).String()

	resource, err := c.getMonitor(ctx, monitor.GetNamespace(), monitor.GetName(), monitor.GetUID())
	if errors.Is(err, errReplaced) {
		return
	}

	if err != nil {
		utilruntime.HandleError(err)

		return
	}

	resource.Status.Set(resource, metav1.Condition{
		Type:    v1alpha1.ConditionType[v1alpha1.ConditionTypeFailed],
		Status:  metav1.ConditionTrue,
		Message: message,
	})

	_, err = c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(resource.GetNamespace()).
		UpdateStatus(ctx, resource, metav1.UpdateOptions{})
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("failed to emit failure on %s: %w", kObj, err))
	}
}

func (c *Controller) updateMetadata(ctx context.Context, resource *v1alpha1.ResourceMetricsMonitor) error {
	logger := klog.FromContext(ctx)
	kObj := klog.KObj(resource).String()

	return wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(pollCtx context.Context) (bool, error) {
		gotResource, err := c.getMonitor(pollCtx, resource.GetNamespace(), resource.GetName(), resource.GetUID())
		if err != nil {
			return false, err
		}

		resource = gotResource.DeepCopy()

		if resource.Labels == nil {
			resource.Labels = make(map[string]string)
		}

		// Another tool may own the monitor and rely on its own value, so only fill the label in when it's missing.
		if _, ok := resource.Labels[managedByLabel]; !ok {
			resource.Labels[managedByLabel] = version.ControllerName.String()
		}

		if revision := version.Revision(); revision != "" {
			resource.Labels["app.kubernetes.io/version"] = revision
		} else {
			logger.Error(errors.New("failed to get revision SHA, continuing anyway"), "cannot set version label")
		}

		resource, err = c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(resource.GetNamespace()).Update(pollCtx, resource, metav1.UpdateOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to update %s: %w", kObj, err)
		}

		return true, nil
	})
}

// cardinalityAggregation holds aggregated cardinality data from stores.
type cardinalityAggregation struct {
	totalCardinality int64
	perStore         map[string]int64
	perStoreLimit    map[string]int64
	perFamily        map[string]int64
	perFamilyLimit   map[string]int64
	cutoffFamilies   []string
	violations       []ThresholdViolation
}

// aggregateStoreCardinality aggregates cardinality data from all stores.
func (c *Controller) aggregateStoreCardinality(stores []*StoreType, resource *v1alpha1.ResourceMetricsMonitor) cardinalityAggregation {
	agg := cardinalityAggregation{
		perStore:       make(map[string]int64),
		perStoreLimit:  make(map[string]int64),
		perFamily:      make(map[string]int64),
		perFamilyLimit: make(map[string]int64),
	}

	for _, store := range stores {
		if store.cardinalityTracker == nil {
			continue
		}

		storeID := store.GetStoreIdentifier()
		storeTotal := store.cardinalityTracker.GetStoreTotal()
		agg.perStore[storeID] = storeTotal
		agg.perStoreLimit[storeID] = store.cardinalityTracker.GetStoreThreshold()
		agg.totalCardinality += storeTotal

		familyCards := store.cardinalityTracker.GetAllFamilyCardinalities()
		for family, count := range familyCards {
			agg.perFamily[family] += count
		}

		familyLimits := store.cardinalityTracker.GetAllFamilyThresholds()
		for family, limit := range familyLimits {
			// Use max if family appears in multiple stores (unusual but possible)
			if limit > agg.perFamilyLimit[family] {
				agg.perFamilyLimit[family] = limit
			}
		}

		agg.cutoffFamilies = append(agg.cutoffFamilies, store.cardinalityTracker.GetCutoffFamilies()...)

		violations := store.checkAndApplyThresholds()
		for i := range violations {
			violations[i].StoreName = storeID
			violations[i].RMMName = resource.GetName()
			violations[i].RMMNamespace = resource.GetNamespace()
		}

		agg.violations = append(agg.violations, violations...)
	}

	return agg
}

// hasThresholdExceeded checks if any violation indicates a threshold exceeded (not just warning).
func hasThresholdExceeded(violations []ThresholdViolation) bool {
	for _, v := range violations {
		if v.Severity == SeverityCutoff {
			return true
		}
	}

	return false
}

// updateCardinalityStatus aggregates cardinality from all stores for an RMM and updates status.
func (c *Controller) updateCardinalityStatus(ctx context.Context, resource *v1alpha1.ResourceMetricsMonitor, built *builtMonitor) error {
	logger := klog.FromContext(ctx)
	kObj := klog.KObj(resource).String()

	agg := c.aggregateStoreCardinality(built.stores, resource)

	// A pass of a build that a delete, a monitor recreated under the same name or a newer build has replaced records
	// nothing: its counts would stay in the global total and on series that are no longer its.
	recorded := c.whileCurrent(resource.GetNamespace(), resource.GetName(), resource.GetUID(), built, func() {
		c.globalCardinalityManager.UpdateResource(resource.GetUID(), agg.totalCardinality)

		resourceViolations := c.globalCardinalityManager.CheckThresholds(resource.GetUID(), 0)
		for i := range resourceViolations {
			resourceViolations[i].RMMName = resource.GetName()
			resourceViolations[i].RMMNamespace = resource.GetNamespace()
		}

		agg.violations = append(agg.violations, resourceViolations...)

		c.updateCardinalityMetrics(resource, agg)
		c.recordCardinalityViolations(resource, agg.violations)
	})
	if !recorded {
		logger.V(4).Info("Skipping cardinality status of a replaced build", "resource", kObj)

		return nil
	}

	return c.persistCardinalityStatus(ctx, resource, built, agg)
}

// recordCardinalityViolations increments the cardinality_exceeded_total metric for violations.
func (c *Controller) recordCardinalityViolations(resource *v1alpha1.ResourceMetricsMonitor, violations []ThresholdViolation) {
	for _, v := range violations {
		if v.Severity == SeverityCutoff {
			c.cardinalityExceeded.WithLabelValues(
				resource.GetNamespace(),
				resource.GetName(),
				string(v.Level),
				v.Name,
			).Inc()
		}
	}
}

// persistCardinalityStatus updates the RMM status with cardinality information.
func (c *Controller) persistCardinalityStatus(ctx context.Context, resource *v1alpha1.ResourceMetricsMonitor, built *builtMonitor, agg cardinalityAggregation) error {
	namespace, name, uid := resource.GetNamespace(), resource.GetName(), resource.GetUID()

	// One pass of the monitor persists at a time, and only while its build is installed, so an older build's status
	// can't land after a newer build's.
	lock := c.statusLockFor(namespace, name, uid, built)
	if lock == nil {
		return nil
	}

	lock.Lock()
	defer lock.Unlock()

	// Other events of the monitor write its status too, so an update can conflict; retry it while the build is current.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !c.isCurrent(namespace, name, uid, built) {
			return nil
		}

		gotResource, err := c.getMonitor(ctx, namespace, name, uid)
		if errors.Is(err, errReplaced) || apierrors.IsNotFound(err) {
			// The monitor was replaced or deleted since the pass started; its delete event tears it down.
			return nil
		}

		if err != nil {
			return err
		}

		gotResource.Status.Cardinality = &v1alpha1.CardinalityStatus{
			Total:              agg.totalCardinality,
			PerStore:           agg.perStore,
			PerFamily:          agg.perFamily,
			ThresholdsExceeded: hasThresholdExceeded(agg.violations),
			CutoffFamilies:     agg.cutoffFamilies,
			LastUpdated:        metav1.Now(),
		}

		c.setCardinalityConditions(gotResource, agg.violations)

		_, err = c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(namespace).UpdateStatus(ctx, gotResource, metav1.UpdateOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}

		return err
	})
	if err != nil {
		return fmt.Errorf("failed to persist the cardinality status of %s: %w", klog.KObj(resource), err)
	}

	return nil
}

// updateCardinalityMetrics updates the Prometheus cardinality metrics.
func (c *Controller) updateCardinalityMetrics(resource *v1alpha1.ResourceMetricsMonitor, agg cardinalityAggregation) {
	namespace := resource.GetNamespace()
	name := resource.GetName()

	for storeID, count := range agg.perStore {
		c.storeCardinality.WithLabelValues(namespace, name, storeID).Set(float64(count))
	}

	for storeID, limit := range agg.perStoreLimit {
		c.storeCardinalityLimit.WithLabelValues(namespace, name, storeID).Set(float64(limit))
	}

	for family, count := range agg.perFamily {
		// We don't have per-store breakdown for family metrics here, so use empty store label.
		c.familyCardinality.WithLabelValues(namespace, name, "", family).Set(float64(count))
	}

	for family, limit := range agg.perFamilyLimit {
		c.familyCardinalityLimit.WithLabelValues(namespace, name, "", family).Set(float64(limit))
	}

	c.resourceCardinality.WithLabelValues(namespace, name).Set(float64(agg.totalCardinality))

	// Resource limit comes from config or default
	resourceLimit := c.globalCardinalityManager.GetResourceDefaultThreshold()
	c.resourceCardinalityLimit.WithLabelValues(namespace, name).Set(float64(resourceLimit))

	c.globalCardinality.Set(float64(c.globalCardinalityManager.GetGlobalTotal()))
	c.globalCardinalityLimit.Set(float64(c.globalCardinalityManager.GetGlobalThreshold()))
}

// setCardinalityConditions sets the appropriate cardinality conditions on the resource.
func (c *Controller) setCardinalityConditions(resource *v1alpha1.ResourceMetricsMonitor, violations []ThresholdViolation) {
	hasWarning := false
	hasCutoff := false

	for _, v := range violations {
		switch v.Severity {
		case SeverityWarning:
			hasWarning = true
		case SeverityCutoff:
			hasCutoff = true
		}
	}

	// Set CardinalityCutoff condition. When not cut off but a warning is active,
	// the reason reflects that we are in the warning zone even though generation
	// has not been halted.
	if hasCutoff {
		resource.Status.Set(resource, metav1.Condition{
			Type:   v1alpha1.ConditionType[v1alpha1.ConditionTypeCardinalityCutoff],
			Status: metav1.ConditionTrue,
		})
	} else {
		reason := v1alpha1.ConditionReasonFalse[v1alpha1.ConditionTypeCardinalityCutoff]
		if hasWarning {
			reason = v1alpha1.ConditionReasonTrue[v1alpha1.ConditionTypeCardinalityWarning]
		}

		resource.Status.Set(resource, metav1.Condition{
			Type:   v1alpha1.ConditionType[v1alpha1.ConditionTypeCardinalityCutoff],
			Status: metav1.ConditionFalse,
			Reason: reason,
		})
	}

	// Set CardinalityWarning condition. Warning persists even when cutoff is active —
	// exceeding the threshold implies being above the warning level too.
	if hasWarning || hasCutoff {
		resource.Status.Set(resource, metav1.Condition{
			Type:   v1alpha1.ConditionType[v1alpha1.ConditionTypeCardinalityWarning],
			Status: metav1.ConditionTrue,
		})
	} else {
		resource.Status.Set(resource, metav1.Condition{
			Type:   v1alpha1.ConditionType[v1alpha1.ConditionTypeCardinalityWarning],
			Status: metav1.ConditionFalse,
		})
	}
}
