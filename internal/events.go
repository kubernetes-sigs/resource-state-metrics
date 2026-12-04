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
	"regexp"
	"sync"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/internal/version"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	listers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/listers/resourcestatemetrics/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

// revisionSHARegex extracts the git revision from version.Version() output.
var revisionSHARegex = regexp.MustCompile(`revision:\s*(\S+)\)`) //nolint:forbidigo // package-level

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

func (e eventType) String() string {
	return []string{"addEvent", "updateEvent", "deleteEvent"}[e]
}

func (c *Controller) handleEvent(ctx context.Context, event string, object metav1.Object) error {
	logger := klog.FromContext(ctx)

	resource, err := c.validateAndPrepareResource(ctx, object, event)
	if skipped(err) {
		return c.skipEvent(ctx, object, event, err)
	}

	if err != nil {
		logger.Error(err, "resource validation and preparation failed")
		c.eventsProcessed.WithLabelValues(object.GetNamespace(), object.GetName(), event, "failed").Inc()

		return nil
	}

	// emitDone is closed after emitSuccess completes so that the cardinality
	// goroutine (started inside processAddOrUpdate) can safely update the
	// resource status without racing with emitSuccess.
	emitDone := make(chan struct{})
	defer close(emitDone)

	err = c.processEvent(ctx, event, resource, emitDone)
	if skipped(err) {
		return c.skipEvent(ctx, resource, event, err)
	}

	if err != nil {
		logger.Error(err, "event processing failed")
		c.eventsProcessed.WithLabelValues(resource.GetNamespace(), resource.GetName(), event, "failed").Inc()

		return nil
	}

	_, err = c.emitSuccess(ctx, resource, metav1.ConditionTrue, fmt.Sprintf("Event handler successfully processed event: %s", event))
	if skipped(err) {
		return c.skipEvent(ctx, resource, event, err)
	}

	if err != nil {
		logger.Error(fmt.Errorf("failed to emit success on %s: %w", klog.KObj(resource).String(), err), "cannot update the resource")
		c.eventsProcessed.WithLabelValues(resource.GetNamespace(), resource.GetName(), event, "failed").Inc()

		return nil
	}

	c.eventsProcessed.WithLabelValues(resource.GetNamespace(), resource.GetName(), event, "success").Inc()

	return nil
}

// skipped reports whether an event's error means it's skipped rather than failed.
func skipped(err error) bool {
	return errors.Is(err, errReplaced) || errors.Is(err, errSuperseded)
}

// skipEvent logs and counts an event skipped for a monitor replaced under the same name, or for a build superseded by
// a newer spec.
func (c *Controller) skipEvent(ctx context.Context, object metav1.Object, event string, reason error) error {
	klog.FromContext(ctx).V(2).Info("Skipping event", "resource", klog.KObj(object), "event", event, "reason", reason)
	c.eventsProcessed.WithLabelValues(object.GetNamespace(), object.GetName(), event, "skipped").Inc()

	return nil
}

func (c *Controller) validateAndPrepareResource(ctx context.Context, o metav1.Object, event string) (*v1alpha1.ResourceMetricsMonitor, error) {
	logger := klog.FromContext(ctx)

	resource, ok := o.(*v1alpha1.ResourceMetricsMonitor)
	if !ok {
		logger.Error(errors.New("failed to cast object to ResourceMetricsMonitor"), "cannot handle event")

		return nil, errors.New("invalid object type")
	}

	if err := c.updateMetadata(ctx, resource); err != nil {
		if !skipped(err) {
			logger.Error(fmt.Errorf("failed to update metadata for %s: %w", klog.KObj(resource).String(), err), "cannot handle event")
		}

		return nil, err
	}

	updatedResource, err := c.emitSuccess(ctx, resource, metav1.ConditionFalse, fmt.Sprintf("Event handler received event: %s", event))
	if err != nil {
		if !skipped(err) {
			logger.Error(fmt.Errorf("failed to emit success on %s: %w", klog.KObj(resource).String(), err), "cannot update the resource")
		}

		return nil, err
	}

	return updatedResource, nil
}

func (c *Controller) processEvent(ctx context.Context, event string, resource *v1alpha1.ResourceMetricsMonitor, emitDone <-chan struct{}) error {
	switch event {
	case addEvent.String(), updateEvent.String():
		return c.processAddOrUpdate(ctx, resource, emitDone)
	default:
		logger := klog.FromContext(ctx)
		logger.Error(fmt.Errorf("unknown event type (%s)", event), "cannot process the resource")
		c.emitFailure(ctx, resource, fmt.Sprintf("Unknown event type: %s", event))

		return fmt.Errorf("unknown event type: %s", event)
	}
}

func (c *Controller) processAddOrUpdate(ctx context.Context, resource *v1alpha1.ResourceMetricsMonitor, emitDone <-chan struct{}) error {
	namespace, name, uid := resource.GetNamespace(), resource.GetName(), resource.GetUID()

	if !c.claimSeries(namespace, name, uid) {
		return errReplaced
	}

	build := newConfigurer(
		c.dynamicClientset,
		c.resourceDiscovery,
		resource,
		*c.options.CELCostLimit,
		time.Duration(*c.options.CELTimeout)*time.Second,
		c.evaluations,
		*c.options.ResourceCardinalityDefault,
		*c.options.CardinalityWarningRatio,
		time.Duration(*c.options.StarlarkTimeout)*time.Second,
		*c.options.StarlarkMaxSteps,
	).build(ctx)
	build.specGeneration = resource.GetGeneration()
	built := &build

	if err := c.installBuild(namespace, name, uid, built); err != nil {
		return err
	}

	// The goroutine waits for all store reflectors to complete their initial list (synced)
	// so that cardinality is calculated with complete data rather than partial results.
	// It then waits on emitDone to ensure emitSuccess has completed its status update
	// before persistCardinalityStatus runs, preventing concurrent Get-Modify-Update
	// cycles from overwriting each other's changes.
	c.cardinalityPasses.Go(func() {
		_ = wait.PollUntilContextTimeout(ctx, c.cardinalityPollInterval, c.cardinalityPollTimeout, true, func(_ context.Context) (bool, error) {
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

		if ctx.Err() != nil {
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
	resource := &v1alpha1.ResourceMetricsMonitor{}
	resource.SetNamespace(namespace)
	resource.SetName(name)
	resource.SetUID(uid)

	c.processDelete(resource)
	c.eventsProcessed.WithLabelValues(namespace, name, deleteEvent.String(), "success").Inc()
}

func (c *Controller) processDelete(resource *v1alpha1.ResourceMetricsMonitor) {
	namespace, name, uid := resource.GetNamespace(), resource.GetName(), resource.GetUID()

	// Under seriesOwnersMu, so a cardinality pass of this monitor runs entirely before or after it, and an add that
	// claimed the series since can't lose them.
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	c.stores.Delete(uid)
	delete(c.builds, uid)
	delete(c.statusLocks, uid)
	c.globalCardinalityManager.DeleteResource(uid)
	c.globalCardinality.Set(float64(c.globalCardinalityManager.GetGlobalTotal()))

	// The series are this monitor's only while it owns them; a monitor recreated under the same name may have claimed
	// them already.
	key := namespace + "/" + name
	if owner, owned := c.seriesOwners[key]; owned && owner == uid {
		delete(c.seriesOwners, key)
		c.forgetMonitorSeries(namespace, name)
	}
}

// monitorLister reads ResourceMetricsMonitors from the informer cache.
func (c *Controller) monitorLister() listers.ResourceMetricsMonitorLister {
	return c.rsmInformerFactory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Lister()
}

// errReplaced reports an add or update for a monitor that isn't the one the informer has under that name: a deleted
// monitor's event that ran late, or a monitor the API server returned that the informer never saw. Building it would
// take the series of the monitor the informer has, so it's skipped.
var errReplaced = errors.New("monitor replaced under the same name")

// errSuperseded reports a build made from an older spec than the build installed for the monitor, as when an add and
// an update of it build at once and the add finishes last.
var errSuperseded = errors.New("build superseded by a newer spec")

// claimSeries makes uid the owner of the monitor's series and reports whether it did. It refuses a UID the informer
// doesn't have under that name. If a deleted monitor of the same name still owns the series, they're removed first,
// counters included, so the new monitor starts clean.
func (c *Controller) claimSeries(namespace, name string, uid types.UID) bool {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if !c.informerHas(namespace, name, uid) {
		return false
	}

	if c.seriesOwners == nil {
		c.seriesOwners = map[string]types.UID{}
	}

	key := namespace + "/" + name
	if previous, owned := c.seriesOwners[key]; owned && previous != uid {
		c.forgetMonitorSeries(namespace, name)
	}

	c.seriesOwners[key] = uid

	return true
}

// informerHas reports whether the informer cache holds uid under the monitor's name. The event came from the cache, so
// a mismatch means the API server returned a different monitor under the name: a deleted monitor's event that ran late,
// or a monitor newer than the cache, whose own add builds it once the informer catches up. Without an informer, as in
// unit tests, every UID counts as current.
func (c *Controller) informerHas(namespace, name string, uid types.UID) bool {
	if c.rsmInformerFactory == nil {
		return true
	}

	current, err := c.monitorLister().ResourceMetricsMonitors(namespace).Get(name)

	return err == nil && current.GetUID() == uid
}

// installBuild installs a build's stores and duplicate gauges. It refuses with errReplaced if a monitor recreated under
// the same name claimed the series since this one did, and with errSuperseded if a build made from a newer spec of the
// monitor is installed. All of the monitor's gauges are cleared first, which drops those of stores and families removed from
// the spec; the cardinality pass sets the rest again.
func (c *Controller) installBuild(namespace, name string, uid types.UID, built *builtMonitor) error {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if c.seriesOwners[namespace+"/"+name] != uid {
		return errReplaced
	}

	if installed := c.builds[uid]; installed != nil && installed.specGeneration > built.specGeneration {
		return errSuperseded
	}

	if c.builds == nil {
		c.builds = map[types.UID]*builtMonitor{}
		c.statusLocks = map[types.UID]*sync.Mutex{}
	}

	c.builds[uid] = built
	if c.statusLocks[uid] == nil {
		c.statusLocks[uid] = &sync.Mutex{}
	}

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

// whileCurrent runs write under seriesOwnersMu if uid still owns the monitor's series and built is its installed
// build, and reports whether it ran. A delete, a recreated monitor's claim and a newer build's install all change one
// of those under the same lock.
func (c *Controller) whileCurrent(namespace, name string, uid types.UID, built *builtMonitor, write func()) bool {
	c.seriesOwnersMu.Lock()
	defer c.seriesOwnersMu.Unlock()

	if c.seriesOwners[namespace+"/"+name] != uid || c.builds[uid] != built {
		return false
	}

	write()

	return true
}

// statusLockFor returns the lock under which the cardinality passes of uid's monitor persist its status, or nil once
// built is no longer its installed build. Only installBuild creates the lock, so a late pass can't bring back the lock
// of a deleted monitor.
func (c *Controller) statusLockFor(namespace, name string, uid types.UID, built *builtMonitor) *sync.Mutex {
	var lock *sync.Mutex

	c.whileCurrent(namespace, name, uid, built, func() { lock = c.statusLocks[uid] })

	return lock
}

// forgetMonitorSeries removes every series labelled with a monitor's namespace and name, whatever its other labels,
// so a store, family or level the monitor no longer reports can't be missed. events_processed_total stays: it counts
// what happened to the monitor, its delete included.
func (c *Controller) forgetMonitorSeries(namespace, name string) {
	c.forgetMonitorGauges(namespace, name)
	c.cardinalityExceeded.DeletePartialMatch(prometheus.Labels{"namespace": namespace, "name": name})
	c.evaluations.forget(namespace, name)
}

// forgetMonitorGauges removes the gauges that describe a monitor's current state. Its counters stay, so an update
// doesn't reset them.
func (c *Controller) forgetMonitorGauges(namespace, name string) {
	monitor := prometheus.Labels{"namespace": namespace, "name": name}

	for _, vec := range []*prometheus.GaugeVec{
		c.resourcesMonitored,
		c.resourceCardinality,
		c.resourceCardinalityLimit,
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

func (c *Controller) emitSuccess(ctx context.Context, monitor *v1alpha1.ResourceMetricsMonitor, statusBool metav1.ConditionStatus, message string) (*v1alpha1.ResourceMetricsMonitor, error) {
	kObj := klog.KObj(monitor).String()

	resource, err := c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(monitor.GetNamespace()).
		Get(ctx, monitor.GetName(), metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get %s: %w", kObj, err)
	}

	if resource.GetUID() != monitor.GetUID() {
		return nil, errReplaced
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

	resource, err := c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(monitor.GetNamespace()).
		Get(ctx, monitor.GetName(), metav1.GetOptions{})
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("failed to get %s: %w", kObj, err))

		return
	}

	if resource.GetUID() != monitor.GetUID() {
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
		gotResource, err := c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(resource.GetNamespace()).Get(pollCtx, resource.GetName(), metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to get %s: %w", kObj, err)
		}

		if gotResource.GetUID() != resource.GetUID() {
			return false, errReplaced
		}

		resource = gotResource.DeepCopy()

		if resource.Labels == nil {
			resource.Labels = make(map[string]string)
		}

		resource.Labels["app.kubernetes.io/managed-by"] = version.ControllerName.String()
		revisionSHA := revisionSHARegex.FindStringSubmatch(version.Version())

		if len(revisionSHA) > 1 {
			resource.Labels["app.kubernetes.io/version"] = revisionSHA[1]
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
		if !c.whileCurrent(namespace, name, uid, built, func() {}) {
			return nil
		}

		gotResource, err := c.rsmClientset.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}

		// The name may belong to a monitor recreated since; this status describes the deleted one.
		if gotResource.GetUID() != uid {
			return nil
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
