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
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/resolver"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
)

// monitorBuilder constructs a monitor's stores using the lifetime supplied by the controller.
// The controller decides whether to install the build and when to cancel that lifetime.
type monitorBuilder interface {
	build(ctx context.Context, monitor *v1alpha1.ResourceMetricsMonitor, evaluations *evaluationCounters) *builtMonitor
}

type monitorBuilderFunc func(context.Context, *v1alpha1.ResourceMetricsMonitor, *evaluationCounters) *builtMonitor

func (build monitorBuilderFunc) build(ctx context.Context, monitor *v1alpha1.ResourceMetricsMonitor, evaluations *evaluationCounters) *builtMonitor {
	return build(ctx, monitor, evaluations)
}

func (c *Controller) buildMonitorFromConfig(ctx context.Context, resource *v1alpha1.ResourceMetricsMonitor, evaluations *evaluationCounters) *builtMonitor {
	return newConfigurer(
		c.dynamicClientset,
		c.resourceDiscovery,
		resource,
		*c.options.CELCostLimit,
		time.Duration(*c.options.CELTimeout)*time.Second,
		evaluations,
		*c.options.ResourceCardinalityDefault,
		*c.options.CardinalityWarningRatio,
		time.Duration(*c.options.StarlarkTimeout)*time.Second,
		*c.options.StarlarkMaxSteps,
	).build(ctx)
}

// builtMonitor is the result of a build: the stores to install, and the duplicate counts the duplicate_stores and
// duplicate_families gauges report. The controller installs it only if the monitor still owns its series.
type builtMonitor struct {
	// specGeneration is the spec generation the build was made from. A build is never installed over one made from a
	// newer spec.
	specGeneration    int64
	stores            []*StoreType
	duplicateStores   map[string]int // store key -> stores beyond the first with that key
	duplicateFamilies map[string]int // family name -> stores beyond the first with that family
	// stop stops the build's reflectors.
	stop context.CancelFunc
}

// stopReflectors stops the build's reflectors, if it started any.
func (b *builtMonitor) stopReflectors() {
	if b.stop != nil {
		b.stop()
	}
}

// configurer knows how to work with RMM configurations.
type configurer struct {
	configuration              v1alpha1.Configuration
	dynamicClientset           dynamic.Interface
	resourceDiscovery          ResourceDiscovery
	resource                   *v1alpha1.ResourceMetricsMonitor
	celCostLimit               uint64
	celTimeout                 time.Duration
	evaluations                *evaluationCounters
	resourceCardinalityDefault int64
	cardinalityWarningRatio    float64
	starlarkTimeout            time.Duration
	starlarkMaxSteps           int
}

// newConfigurer returns a new configurer.
func newConfigurer(
	dynamicClientset dynamic.Interface,
	resourceDiscovery ResourceDiscovery,
	resource *v1alpha1.ResourceMetricsMonitor,
	celCostLimit uint64,
	celTimeout time.Duration,
	evaluations *evaluationCounters,
	resourceCardinalityDefault int64,
	cardinalityWarningRatio float64,
	starlarkTimeout time.Duration,
	starlarkMaxSteps int,
) *configurer {
	return &configurer{
		configuration:              resource.Spec.Configuration,
		dynamicClientset:           dynamicClientset,
		resourceDiscovery:          resourceDiscovery,
		resource:                   resource,
		celCostLimit:               celCostLimit,
		celTimeout:                 celTimeout,
		evaluations:                evaluations,
		resourceCardinalityDefault: resourceCardinalityDefault,
		cardinalityWarningRatio:    cardinalityWarningRatio,
		starlarkTimeout:            starlarkTimeout,
		starlarkMaxSteps:           starlarkMaxSteps,
	}
}

// storeKey returns a unique key for a store based on its GVK.
func storeKey(store *v1alpha1.Store) string {
	return store.Group + "/" + store.Version + "/" + store.Kind
}

// build constructs the metric stores from the parsed configuration.
func (c *configurer) build(ctx context.Context) *builtMonitor {
	logger := klog.FromContext(ctx)

	// First pass: expand all wildcards and collect store configs
	var allExpandedStores []v1alpha1.Store

	for i := range c.configuration.Stores {
		storeConfig := &c.configuration.Stores[i]

		// Expand wildcards using discovery
		expandedStores, err := c.resourceDiscovery.ExpandWildcards(storeConfig)
		if err != nil {
			logger.Error(err, "Failed to expand wildcard store config",
				"group", storeConfig.Group,
				"version", storeConfig.Version,
				"kind", storeConfig.Kind)

			continue
		}

		allExpandedStores = append(allExpandedStores, expandedStores...)
	}

	// Second pass: detect and handle duplicates
	seenStores := make(map[string]int)        // storeKey -> count
	seenFamilies := make(map[string][]string) // familyName -> []storeKeys
	deduplicatedStores := make([]v1alpha1.Store, 0, len(allExpandedStores))

	namespace := c.resource.GetNamespace()
	name := c.resource.GetName()

	for i := range allExpandedStores {
		store := &allExpandedStores[i]
		key := storeKey(store)

		if count, exists := seenStores[key]; exists {
			// Duplicate store detected
			logger.V(1).Info("Duplicate store detected, skipping",
				"store", key,
				"occurrence", count+1,
				"namespace", namespace,
				"name", name)
			seenStores[key] = count + 1

			continue
		}

		seenStores[key] = 1

		// Track family names for cross-store duplicate detection
		for _, family := range store.Families {
			seenFamilies[family.Name] = append(seenFamilies[family.Name], key)
		}

		deduplicatedStores = append(deduplicatedStores, *store)
	}

	built := &builtMonitor{
		specGeneration:    c.resource.GetGeneration(),
		stores:            make([]*StoreType, 0, len(deduplicatedStores)),
		duplicateStores:   make(map[string]int, len(seenStores)),
		duplicateFamilies: make(map[string]int, len(seenFamilies)),
	}

	// Every store key and family is reported, so the count goes back to 0 when a duplicate is fixed.
	for key, count := range seenStores {
		built.duplicateStores[key] = count - 1
	}

	for familyName, storeKeys := range seenFamilies {
		if len(storeKeys) > 1 {
			logger.V(1).Info("Family name used in multiple stores - metrics will have duplicate HELP/TYPE lines",
				"family", familyName,
				"stores", storeKeys,
				"namespace", namespace,
				"name", name)
		}

		built.duplicateFamilies[familyName] = len(storeKeys) - 1
	}

	// Third pass: build the deduplicated stores
	for i := range deduplicatedStores {
		built.stores = append(built.stores, c.buildStoreFromConfig(ctx, &deduplicatedStores[i]))
	}

	return built
}

func (c *configurer) buildStoreFromConfig(ctx context.Context, store *v1alpha1.Store) *StoreType {
	gvkWithR := buildGVKR(store)

	storeCardinalityLimit := store.CardinalityLimit
	if storeCardinalityLimit <= 0 {
		storeCardinalityLimit = c.resourceCardinalityDefault
	}

	// Build FamilyType slice directly from v1alpha1.Family (no conversion middleware)
	logger := klog.Background()

	families := make([]*FamilyType, len(store.Families))
	for idx := range store.Families {
		families[idx] = &FamilyType{Family: store.Families[idx]}

		// Validate and instantiate StarlarkResolver
		if store.Families[idx].Resolver == v1alpha1.ResolverTypeStarlark {
			if store.Families[idx].Starlark == nil {
				logger.Error(errors.New("resolver is starlark but starlark config is missing"), "invalid family configuration", "family", store.Families[idx].Name)

				continue
			}

			starlarkCfg := store.Families[idx].Starlark
			timeout := c.starlarkTimeout
			maxSteps := c.starlarkMaxSteps

			// Allow per-family overrides
			if starlarkCfg.Timeout > 0 {
				timeout = time.Duration(starlarkCfg.Timeout) * time.Second
			}

			if starlarkCfg.MaxSteps > 0 {
				maxSteps = starlarkCfg.MaxSteps
			}

			families[idx].starlarkResolver = resolver.NewStarlarkResolver(
				logger.WithValues("family", store.Families[idx].Name),
				starlarkCfg.Script,
				timeout,
				maxSteps,
			)
		}
	}

	return buildStore(
		ctx,
		c.dynamicClientset,
		gvkWithR,
		families,
		store.Selectors.Label, store.Selectors.Field,
		store.Resolver,
		store.Labels,
		c.celCostLimit,
		c.celTimeout,
		c.evaluations,
		c.resource.GetNamespace(),
		c.resource.GetName(),
		storeCardinalityLimit,
		c.cardinalityWarningRatio,
	)
}

func buildGVKR(store *v1alpha1.Store) gvkr {
	return gvkr{
		GroupVersionKind: schema.GroupVersionKind{
			Group:   store.Group,
			Version: store.Version,
			Kind:    store.Kind,
		},
		GroupVersionResource: schema.GroupVersionResource{
			Group:    store.Group,
			Version:  store.Version,
			Resource: store.Resource,
		},
	}
}
