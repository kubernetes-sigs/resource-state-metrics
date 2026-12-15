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
	stderrors "errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/kubernetes-sigs/resource-state-metrics/internal/version"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	clientset "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned"
	rsmscheme "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/clientset/versioned/scheme"
	informers "github.com/kubernetes-sigs/resource-state-metrics/pkg/generated/informers/externalversions"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/options"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const (
	rateLimiterBaseDelay = 5 * time.Millisecond
	rateLimiterMaxDelay  = 5 * time.Minute
	rateLimiterQPS       = 50
	rateLimiterBurst     = 300
)

// schemeOnce ensures scheme registration happens only once (thread-safe for parallel tests).
var schemeOnce sync.Once

// workItem is a single workqueue entry. uid is set only for a delete: the monitor is gone from the cache by then,
// and its stores are keyed by UID.
type workItem struct {
	key   string
	event string
	uid   types.UID
}

// NOTE: When adding new metrics, consider revisiting the alerting mixins.
type metrics struct {
	requestDurationVec       *prometheus.HistogramVec
	resourcesMonitored       *prometheus.GaugeVec
	eventsProcessed          *prometheus.CounterVec
	evaluations              *evaluationCounters
	familyCardinality        *prometheus.GaugeVec
	familyCardinalityLimit   *prometheus.GaugeVec
	storeCardinality         *prometheus.GaugeVec
	storeCardinalityLimit    *prometheus.GaugeVec
	resourceCardinality      *prometheus.GaugeVec
	resourceCardinalityLimit *prometheus.GaugeVec
	globalCardinality        prometheus.Gauge
	globalCardinalityLimit   prometheus.Gauge
	cardinalityExceeded      *prometheus.CounterVec
	duplicateStores          *prometheus.GaugeVec
	duplicateFamilies        *prometheus.GaugeVec
}

// Controller is the controller implementation for managed resources.
type Controller struct {
	kubeclientset      kubernetes.Interface
	rsmClientset       clientset.Interface
	dynamicClientset   dynamic.Interface
	resourceDiscovery  ResourceDiscovery
	rsmInformerFactory informers.SharedInformerFactory
	workqueue          workqueue.TypedRateLimitingInterface[workItem]
	recorder           record.EventRecorder
	stores             sync.Map
	// seriesOwners maps namespace/name to the UID that owns the series labelled with them, which a monitor recreated
	// under the name shares with the deleted one. installed holds each UID's installed build. Both are guarded by
	// seriesOwnersMu, which a check and the write it allows hold together.
	seriesOwnersMu sync.Mutex
	seriesOwners   map[string]types.UID
	installed      map[types.UID]*installedMonitor
	// evaluationGates holds, for each monitor that owns its series, the gate its builds count evaluations through.
	evaluationGates map[types.UID]*evaluationGate
	// cardinalityPasses tracks the cardinality goroutines builds start, so tests can wait for them.
	cardinalityPasses sync.WaitGroup
	// cardinalityPollInterval and cardinalityPollTimeout pace a pass's wait for its stores to sync.
	cardinalityPollInterval  time.Duration
	cardinalityPollTimeout   time.Duration
	options                  *options.Options
	globalCardinalityManager *GlobalCardinalityManager

	metrics
}

// NewController returns a new controller instance.

// requestDurationBuckets extends the default buckets past 10s, so a quantile above 10s, which the
// ResourceStateMetricsHighRequestLatency alert looks for, can be told apart from one of exactly 10s. histogram_quantile
// never returns more than the highest finite bucket.
var requestDurationBuckets = slices.Concat(prometheus.DefBuckets, []float64{15, 30, 60})

func NewController(
	ctx context.Context,
	options *options.Options,
	kubeClientset kubernetes.Interface,
	rsmClientset clientset.Interface,
	dynamicClientset dynamic.Interface,
	discoveryClient discovery.DiscoveryInterface,
) *Controller {
	logger := klog.FromContext(ctx)

	schemeOnce.Do(func() {
		utilruntime.Must(rsmscheme.AddToScheme(scheme.Scheme))
	})

	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartStructuredLogging(0)
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{
		Interface: kubeClientset.CoreV1().Events(metav1.NamespaceNone),
	})

	recorder := eventBroadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: version.ControllerName.String()})

	ratelimiter := workqueue.NewTypedMaxOfRateLimiter(
		workqueue.NewTypedItemExponentialFailureRateLimiter[workItem](rateLimiterBaseDelay, rateLimiterMaxDelay),
		&workqueue.TypedBucketRateLimiter[workItem]{Limiter: rate.NewLimiter(rate.Limit(rateLimiterQPS), rateLimiterBurst)},
	)

	controller := &Controller{
		kubeclientset:           kubeClientset,
		rsmClientset:            rsmClientset,
		dynamicClientset:        dynamicClientset,
		resourceDiscovery:       NewResourceDiscovery(discoveryClient, logger),
		rsmInformerFactory:      informers.NewSharedInformerFactory(rsmClientset, 0),
		workqueue:               workqueue.NewTypedRateLimitingQueue[workItem](ratelimiter),
		recorder:                recorder,
		options:                 options,
		seriesOwners:            map[string]types.UID{},
		installed:               map[types.UID]*installedMonitor{},
		evaluationGates:         map[types.UID]*evaluationGate{},
		cardinalityPollInterval: defaultCardinalityPollInterval,
		cardinalityPollTimeout:  defaultCardinalityPollTimeout,
		globalCardinalityManager: NewGlobalCardinalityManager(
			*options.GlobalCardinalityLimit,
			*options.ResourceCardinalityDefault,
			*options.CardinalityWarningRatio,
		),
	}

	controller.registerEventHandlers(logger)

	return controller
}

// Run starts the controller and blocks until the context is cancelled.
func (c *Controller) Run(ctx context.Context, workers int) error {
	return c.run(ctx, workers, nil, nil)
}

// RunWithListeners runs the controller with pre-bound self and main listeners.
// It takes ownership of both listeners and closes them when RunWithListeners returns.
func (c *Controller) RunWithListeners(ctx context.Context, workers int, selfListener, mainListener net.Listener) error {
	if selfListener == nil || mainListener == nil {
		if selfListener != nil {
			_ = selfListener.Close()
		}

		if mainListener != nil {
			_ = mainListener.Close()
		}

		return stderrors.New("both self and main listeners are required")
	}

	return c.run(ctx, workers, selfListener, mainListener)
}

//nolint:funlen // metric registration + server setup is a single cohesive startup sequence
func (c *Controller) run(ctx context.Context, workers int, selfListener, mainListener net.Listener) error {
	defer utilruntime.HandleCrash()
	defer c.workqueue.ShutDown()

	if selfListener != nil {
		defer selfListener.Close()
	}

	if mainListener != nil {
		defer mainListener.Close()
	}

	logger := klog.FromContext(ctx)
	logger.V(1).Info("Starting controller")
	logger.V(4).Info("Waiting for informer caches to sync")

	c.rsmInformerFactory.Start(ctx.Done())

	if ok := cache.WaitForCacheSync(ctx.Done(), c.rsmInformerFactory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Informer().HasSynced); !ok {
		return stderrors.New("failed to wait for caches to sync")
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(
		versioncollector.NewCollector(version.ControllerName.ToSnakeCase()),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{Namespace: version.ControllerName.ToSnakeCase(), ReportErrors: true}),
	)

	namespace := version.ControllerName.ToSnakeCase()
	c.requestDurationVec = promauto.With(registry).NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace,
		Name:      "http_request_duration_seconds",
		Help:      "A histogram of request durations for the main server's /metrics and /external endpoints.",
		Buckets:   requestDurationBuckets,
	}, []string{"handler", "method", "code"})

	c.resourcesMonitored = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "resources_monitored_info",
		Help:      "Information about ResourceMetricsMonitor resources currently being monitored.",
	}, []string{"namespace", "name"})

	c.eventsProcessed = promauto.With(registry).NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "events_processed_total",
		Help:      "Total number of events processed by type and status: success, failed, or skipped for a monitor replaced under the same name or a build superseded by a newer spec.",
	}, []string{"namespace", "name", "event_type", "status"})

	c.evaluations = newEvaluationCounters(registry, namespace)

	c.familyCardinality = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "family_cardinality",
		Help:      "Current cardinality (number of time series) per metric family.",
	}, []string{"namespace", "name", "store", "family"})

	c.familyCardinalityLimit = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "family_cardinality_limit",
		Help:      "Configured cardinality limit per metric family. 0 means unlimited.",
	}, []string{"namespace", "name", "store", "family"})

	c.storeCardinality = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "store_cardinality",
		Help:      "Current cardinality (number of time series) per store.",
	}, []string{"namespace", "name", "store"})

	c.storeCardinalityLimit = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "store_cardinality_limit",
		Help:      "Configured cardinality limit per store. 0 means unlimited.",
	}, []string{"namespace", "name", "store"})

	c.resourceCardinality = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "resource_cardinality",
		Help:      "Current cardinality (number of time series) per ResourceMetricsMonitor.",
	}, []string{"namespace", "name"})

	c.resourceCardinalityLimit = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "resource_cardinality_limit",
		Help:      "Configured cardinality limit per ResourceMetricsMonitor. 0 means unlimited.",
	}, []string{"namespace", "name"})

	c.globalCardinality = promauto.With(registry).NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "global_cardinality",
		Help:      "Current total cardinality (number of time series) across all ResourceMetricsMonitors.",
	})

	c.globalCardinalityLimit = promauto.With(registry).NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "global_cardinality_limit",
		Help:      "Configured global cardinality limit across all ResourceMetricsMonitors. 0 means unlimited.",
	})

	c.cardinalityExceeded = promauto.With(registry).NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "cardinality_exceeded_total",
		Help:      "Total number of times cardinality thresholds were exceeded.",
	}, []string{"namespace", "name", "level", "entity"})

	c.duplicateStores = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "duplicate_stores",
		Help:      "Current number of duplicate stores detected (same GVK from wildcard expansion or explicit config). Resets to 0 when config is fixed.",
	}, []string{"namespace", "name", "store"})

	c.duplicateFamilies = promauto.With(registry).NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "duplicate_families",
		Help:      "Current number of stores sharing the same family name. Resets to 0 when config is fixed.",
	}, []string{"namespace", "name", "family"})

	selfAddr := net.JoinHostPort(*c.options.SelfHost, strconv.Itoa(*c.options.SelfPort))
	mainAddr := net.JoinHostPort(*c.options.MainHost, strconv.Itoa(*c.options.MainPort))

	self := newSelfServer(selfAddr).build(ctx, c.kubeclientset, registry)
	main := newMainServer(mainAddr, *c.options.Kubeconfig, &c.stores, c.requestDurationVec).build(ctx, c.kubeclientset, registry)
	serve := func(server *http.Server, listener net.Listener) error {
		if listener != nil {
			return server.Serve(listener)
		}

		return server.ListenAndServe()
	}

	logger.V(1).Info("Starting workers")

	for range workers {
		go wait.UntilWithContext(ctx, func(ctx context.Context) {
			for c.processNextWorkItem(ctx) {
			}
		}, time.Second)
	}

	go func() {
		logger.V(1).Info("Starting telemetry server on", "address", selfAddr)

		if err := serve(self, selfListener); err != nil {
			logger.Error(err, "stopping telemetry server")
		}
	}()
	go func() {
		logger.V(1).Info("Starting main server on", "address", mainAddr)

		if err := serve(main, mainListener); err != nil {
			logger.Error(err, "stopping main server")
		}
	}()

	<-ctx.Done()
	logger.V(1).Info("Shutting down servers")

	if err := self.Shutdown(ctx); err != nil {
		logger.Error(err, "error shutting down telemetry server")
	}

	if err := main.Shutdown(ctx); err != nil {
		logger.Error(err, "error shutting down main server")
	}

	return nil
}

func (c *Controller) registerEventHandlers(logger klog.Logger) {
	_, err := c.rsmInformerFactory.ResourceStateMetrics().V1alpha1().ResourceMetricsMonitors().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { c.enqueue(obj, addEvent) },
		UpdateFunc: c.updateHandler(logger),
		DeleteFunc: func(obj interface{}) { c.enqueue(obj, deleteEvent) },
	})
	if err != nil {
		logger.Error(err, "error setting up event handlers")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
}

func (c *Controller) updateHandler(logger klog.Logger) func(interface{}, interface{}) {
	return func(oldI, newI interface{}) {
		oldResource, ok := oldI.(*v1alpha1.ResourceMetricsMonitor)
		if !ok {
			logger.Error(stderrors.New("failed to cast old object to ResourceMetricsMonitor"), "cannot handle update event")

			return
		}

		newResource, ok := newI.(*v1alpha1.ResourceMetricsMonitor)
		if !ok {
			logger.Error(stderrors.New("failed to cast new object to ResourceMetricsMonitor"), "cannot handle update event")

			return
		}

		// A relist after a watch gap reports a monitor deleted and recreated under the same name as an update. Queue the
		// delete and the add it stands for, so the old UID's stores go and the new monitor is built whatever its spec.
		if oldResource.GetUID() != newResource.GetUID() {
			c.enqueue(oldI, deleteEvent)
			c.enqueue(newI, addEvent)

			return
		}

		if oldResource.ResourceVersion == newResource.ResourceVersion || reflect.DeepEqual(oldResource.Spec, newResource.Spec) {
			logger.V(10).Info("Skipping event", "[-old +new]", cmp.Diff(oldResource, newResource))

			return
		}

		logger.V(4).Info("Update event", "[-old +new]", cmp.Diff(oldResource.Spec.Configuration, newResource.Spec.Configuration))
		c.enqueue(newI, updateEvent)
	}
}

func (c *Controller) enqueue(obj interface{}, event eventType) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}

	object, err := meta.Accessor(obj)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("error decoding object: %w", err))

		return
	}

	key, err := cache.MetaNamespaceKeyFunc(object)
	if err != nil {
		utilruntime.HandleError(err)

		return
	}

	// Only a delete carries the UID. An add or update looks the monitor up when it runs, so leaving the UID out keeps
	// one queued item per key and event, however many UIDs the name had.
	item := workItem{key: key, event: event.String()}
	if event == deleteEvent {
		item.uid = object.GetUID()
	}

	c.workqueue.Add(item)
}

func (c *Controller) processNextWorkItem(ctx context.Context) bool {
	logger := klog.FromContext(ctx)

	item, shutdown := c.workqueue.Get()
	if shutdown {
		return false
	}

	err := func(item workItem) error {
		defer c.workqueue.Done(item)

		if err := c.syncHandler(ctx, item.key, item.event, item.uid); err != nil {
			c.workqueue.AddRateLimited(item)

			return fmt.Errorf("error syncing '%s': %s, requeuing", item.key, err.Error())
		}

		c.workqueue.Forget(item)
		logger.V(4).Info("Synced", "key", item.key)

		return nil
	}(item)
	if err != nil {
		logger.Error(err, "error processing item")

		return true
	}

	return true
}

func (c *Controller) syncHandler(ctx context.Context, key string, event string, uid types.UID) error {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("Syncing", "key", key, "event", event)

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		logger.Error(err, "invalid resource key", "key", key)

		return nil
	}

	// A delete uses the work item's UID: a lookup by name would find a monitor recreated under the same name since,
	// and tear that one down instead.
	if event == deleteEvent.String() {
		c.handleDelete(namespace, name, uid)

		return nil
	}

	resource, err := c.monitorLister().ResourceMetricsMonitors(namespace).Get(name)
	if err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("error getting ResourceMetricsMonitor %q: %w", klog.KRef(namespace, name), err)
	}

	if errors.IsNotFound(err) {
		// An add or update for a monitor that is already gone: its delete event tears it down.
		logger.V(4).Info("Skipping event for a deleted ResourceMetricsMonitor", "key", key, "event", event)

		return nil
	}

	return c.handleObject(ctx, resource, event)
}

func (c *Controller) handleObject(ctx context.Context, objectI interface{}, event string) error {
	logger := klog.FromContext(ctx)
	if objectI == nil {
		logger.Error(stderrors.New("received nil object for handling, skipping"), "error handling object")

		return nil
	}

	var object metav1.Object

	var ok bool
	if object, ok = objectI.(metav1.Object); !ok {
		tombstone, ok := objectI.(cache.DeletedFinalStateUnknown)
		if !ok {
			logger.Error(stderrors.New("error decoding object, invalid type"), "error handling object")

			return nil
		}

		object, ok = tombstone.Obj.(metav1.Object)
		if !ok {
			logger.Error(stderrors.New("error decoding object tombstone, invalid type"), "error handling object")

			return nil
		}

		logger.V(1).Info("Recovered", "key", klog.KObj(object))
	}

	logger = klog.LoggerWithValues(klog.FromContext(ctx), "key", klog.KObj(object), "event", event)
	logger.V(1).Info("Processing object")

	switch o := object.(type) {
	case *v1alpha1.ResourceMetricsMonitor:
		return c.handleEvent(ctx, event, o)
	default:
		logger.Error(stderrors.New("unknown object type"), "cannot handle object")

		return nil
	}
}
