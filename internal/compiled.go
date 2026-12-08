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
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/resolver"
	"k8s.io/klog/v2"
)

// compiledLabel is a label whose expression was compiled once at load.
type compiledLabel struct {
	name string
	expr resolver.Expression
}

// compiledMetric is a metric whose label and value expressions were compiled once at load.
type compiledMetric struct {
	resolver v1alpha1.ResolverType
	traits   resolver.ExpressionTraits
	labels   []compiledLabel
	value    resolver.Expression
	// valueExpr is the value's source text, so a failure log says which metric failed.
	valueExpr string
}

// brokenExpression stands in for an expression that did not compile. Every Eval returns the compile error, so
// the label or metric is skipped per object and the failure is counted per object, as the old Resolve did,
// instead of the whole metric disappearing at load.
type brokenExpression struct {
	err error
}

// Eval returns the compile error.
func (be brokenExpression) Eval(_ context.Context, _ map[string]any) (resolver.Value, bool, error) {
	return resolver.Value{}, false, be.err
}

// reservedLabels are the labels writeMetricTo adds to every sample. A label with one of these names would
// repeat it, and Prometheus rejects a sample with a repeated label name.
var reservedLabels = map[string]struct{}{
	"group":     {},
	"version":   {},
	"kind":      {},
	"name":      {},
	"namespace": {},
}

// compile compiles the family's script or every metric expression once, logging and skipping what does not compile.
func (f *FamilyType) compile() {
	f.compileOnce.Do(func() {
		// buildStore already put the family name on f.logger.
		logger := f.logger

		if f.starlarkResolver != nil {
			script, err := f.starlarkResolver.Compile(f.Starlark.Script)
			if err != nil {
				logger.Error(err, "skipping family, the starlark script does not compile")

				return
			}

			f.script = script

			return
		}

		for i := range f.Metrics {
			metric := &f.Metrics[i]

			compiled, err := f.compileMetric(metric)
			if err != nil {
				logger.Error(err, "skipping metric", "value", metric.Value)

				continue
			}

			f.compiledMetrics = append(f.compiledMetrics, compiled)
		}
	})
}

// compileMetric compiles one metric's labels and value with the resolver the metric, the family or the store selected.
// An expression that does not compile is logged once here and kept as a brokenExpression: a bad label is then left
// off each sample and a bad value skips the metric per object, both counted as errors, as before compile-once.
// Only a metric whose resolver cannot be chosen is dropped at load.
func (f *FamilyType) compileMetric(metric *v1alpha1.Metric) (compiledMetric, error) {
	kind, exprResolver, err := f.expressionResolver(metric.Resolver)
	if err != nil {
		return compiledMetric{}, err
	}

	compiled := compiledMetric{resolver: kind, traits: exprResolver.Traits(), valueExpr: metric.Value}

	for _, label := range inheritMetricLabels(f, metric) {
		compiled.labels = append(compiled.labels, compiledLabel{
			name: label.Name,
			expr: f.compileExpression(exprResolver, label.Value, "label", label.Name),
		})
	}

	compiled.value = f.compileExpression(exprResolver, metric.Value, "value", metric.Value)

	return compiled, nil
}

// compileExpression compiles one expression, or logs the error and returns a brokenExpression that reports it.
func (f *FamilyType) compileExpression(exprResolver resolver.ExpressionResolver, expr, what, name string) resolver.Expression {
	compiled, err := exprResolver.Compile(expr)
	if err != nil {
		f.logger.Error(err, "expression does not compile, it will fail on every object", what, name)

		return brokenExpression{err: err}
	}

	return compiled
}

// expressionResolver returns the resolver for a metric, the metric's own choice first, then the family's.
func (f *FamilyType) expressionResolver(metricResolver v1alpha1.ResolverType) (v1alpha1.ResolverType, resolver.ExpressionResolver, error) {
	kind := metricResolver
	if kind == v1alpha1.ResolverTypeNone {
		kind = f.Resolver
	}

	switch kind {
	case v1alpha1.ResolverTypeNone:
		return kind, nil, fmt.Errorf("no resolver specified for family %q: must set resolver at store, family, or metric level", f.Name)
	case v1alpha1.ResolverTypeUnstructured:
		return kind, resolver.NewUnstructuredResolver(f.logger), nil
	case v1alpha1.ResolverTypeCEL:
		costLimit := f.celCostLimit
		if costLimit == 0 {
			costLimit = uint64(resolver.CELDefaultCostLimit)
		}

		timeout := f.celTimeout
		if timeout == 0 {
			timeout = time.Duration(resolver.CELDefaultTimeout) * time.Second
		}

		// The resolver's own counter is only for its old Resolve, which isn't called here: Compile's evaluations are
		// counted through f.evaluations, whose gate a raw counter would bypass.
		return kind, resolver.NewCELResolver(f.logger, costLimit, timeout, nil, f.managedRMMNamespace, f.managedRMMName, f.Name), nil
	case v1alpha1.ResolverTypeStarlark:
		return kind, nil, fmt.Errorf("starlark resolver requires starlark config in family %q", f.Name)
	default:
		return kind, nil, fmt.Errorf("error resolving metric: unknown resolver %q", kind)
	}
}

// labelSet collects the flat labels and the expanded label sets of one metric evaluation.
type labelSet struct {
	keys     []string
	values   []string
	expanded map[string][]string
	// dropped lists the label keys left out because they are reserved or empty.
	dropped []string
	// mapListTaken is set once a list inside the current label's map value has been expanded, from mapListKey.
	mapListTaken bool
	mapListKey   string
	// ignoredMapLists lists the map keys of further lists in a label's map value, which are not expanded.
	ignoredMapLists []string
	// nonScalar is true once any label's value is a list or a map, even when a later label replaces it or its name is
	// dropped.
	nonScalar bool
	// label counts the labels added so far, and owner records which of them last wrote each key, flat or expanded.
	label int
	owner map[string]int
}

// add sets one flat label. A key added again keeps its last value, as the old flat map did, and replaces an expanded
// label of the same name, so a sample never repeats a label name. A reserved or empty key is dropped, since
// Prometheus would reject the whole scrape.
func (ls *labelSet) add(name, value string) {
	key := sanitizeKey(name)
	if !ls.allowed(key) {
		return
	}

	ls.claim(key)
	delete(ls.expanded, key)

	if i := slices.Index(ls.keys, key); i >= 0 {
		ls.values[i] = value

		return
	}

	ls.keys = append(ls.keys, key)
	ls.values = append(ls.values, value)
}

// expand appends items to an expanded label, keeping the key with no items for an empty list. It replaces a flat
// label of the same name. Items gathered from one label's value accumulate, a later label starts the key afresh.
func (ls *labelSet) expand(key string, items []string) {
	if !ls.allowed(key) {
		return
	}

	ls.claim(key)
	ls.removeFlat(key)
	ls.expanded[key] = append(ls.expanded[key], items...)
}

// claim hands key to the label being added. When an earlier label wrote key, flat or expanded, its value is dropped:
// labels are added from the least to the most specific level, so the later label wins, whatever kind either is.
func (ls *labelSet) claim(key string) {
	if ls.owner == nil {
		ls.owner = make(map[string]int)
	}

	if owner, ok := ls.owner[key]; ok && owner != ls.label {
		ls.removeFlat(key)
		delete(ls.expanded, key)
	}

	ls.owner[key] = ls.label
}

// removeFlat removes the flat label key, if there is one.
func (ls *labelSet) removeFlat(key string) {
	if i := slices.Index(ls.keys, key); i >= 0 {
		ls.keys = slices.Delete(ls.keys, i, i+1)
		ls.values = slices.Delete(ls.values, i, i+1)
	}
}

// allowed reports whether key can be written as a label name, recording it as dropped when it cannot.
// writeMetricTo adds the reserved labels to every sample, and sanitizeKey has already replaced every character
// that isn't allowed and any leading digit.
func (ls *labelSet) allowed(key string) bool {
	_, reserved := reservedLabels[key]
	if reserved || key == "" {
		ls.dropped = append(ls.dropped, key)

		return false
	}

	return true
}

// addValue flattens one label's value. A scalar is one label. A list expands into one sample per item under the label
// name, and an empty list or map into zero samples. A map adds one label per entry, keyed by the entry alone when the
// label name starts with "_" and by the label name plus the entry otherwise, nested maps are flattened the same way
// and one nested list with items expands under the label name (see expandMapList).
//
// Each call is one label. A label replaces what earlier labels put under the same key (see claim).
func (ls *labelSet) addValue(name string, value resolver.Value) {
	key := sanitizeKey(name)
	ls.label++
	ls.mapListTaken = false
	ls.mapListKey = ""

	switch value.Kind {
	case resolver.KindScalar:
		ls.add(name, value.Scalar)
	case resolver.KindList:
		ls.nonScalar = true
		// Flatten first: flattenList can itself expand under this key, through a map that holds a list.
		items, _ := ls.flattenList(name, value.List)
		ls.preferOwnList(key, items, false)

		switch {
		case len(items) > 0:
			ls.expand(key, items)
		case len(value.List) == 0:
			// Zero samples, replacing what an earlier label put under this key.
			ls.expand(key, nil)
		}
		// A list that is not empty but has no item before its first map or skipped item, such as a list of maps,
		// adds the labels of its maps and no items, so the object keeps its sample. Only an empty value gives zero
		// samples here. Even so, buildMetricString skips the samples when no label expands and the metric value is a
		// list of more than one item.
	case resolver.KindMap:
		ls.nonScalar = true

		if len(value.Map) == 0 {
			// Zero samples, replacing what an earlier label put under this key.
			ls.expand(key, nil)

			return
		}

		ls.addMap(name, strings.HasPrefix(name, "_"), value.Map)
	case resolver.KindInvalid:
	}
}

// flattenList returns the scalar items of a list in order, flattening nested lists and adding nested maps as labels.
// Collecting items stops at the first item that has no scalar of its own at that position: a KindInvalid
// placeholder, a map, or a stop inside a nested list. stopped tells the caller to stop too, so a skipped item can
// never shift later items onto the wrong sample. This keeps only the leading run, as collectIndexedResolvedValues
// stopped at the first gap in the #N keys.
//
// The walk itself goes on to the end, so every map in the list still adds its entries as labels, a later map
// overwriting an earlier one's keys, exactly as the old CEL flattening put every map of a list into one label map.
// The proposal asks the wrapper to reproduce that for a list of maps.
func (ls *labelSet) flattenList(name string, list []resolver.Value) ([]string, bool) {
	var (
		items   []string
		stopped bool
	)

	for _, item := range list {
		switch item.Kind {
		case resolver.KindScalar:
			if !stopped {
				items = append(items, item.Scalar)
			}
		case resolver.KindList:
			nested, nestedStopped := ls.flattenList(name, item.List)
			if !stopped {
				items = append(items, nested...)
			}

			stopped = stopped || nestedStopped
		case resolver.KindMap:
			ls.addMap(name, strings.HasPrefix(name, "_"), item.Map)

			stopped = true
		case resolver.KindInvalid:
			stopped = true
		}
	}

	return items, stopped
}

// addMap adds the scalar entries of a map as labels in key order, and expandMapList decides which of its nested lists
// expands under the label name.
func (ls *labelSet) addMap(name string, expand bool, entries map[string]resolver.Value) {
	key := sanitizeKey(name)

	for _, k := range slices.Sorted(maps.Keys(entries)) {
		item := entries[k]

		switch item.Kind {
		case resolver.KindScalar:
			if expand {
				ls.add(k, item.Scalar)
			} else {
				ls.add(name+k, item.Scalar)
			}
		case resolver.KindList:
			takenBefore := ls.mapListTaken
			items, _ := ls.flattenList(name, item.List)
			ls.preferOwnList(key, items, takenBefore)
			ls.expandMapList(key, k, items)
		case resolver.KindMap:
			ls.addMap(name, expand, item.Map)
		case resolver.KindInvalid:
		}
	}
}

// expandMapList expands a list found inside a label's map value under the label name. Only the first list with items,
// in key order, is expanded: the items of several lists under one label name could not be told apart, and their
// positions would pair with the wrong metric values. The old CEL flattening let them collide by index, so the output
// depended on map order. The one exception to taking only the first list is a later list under the same key, such as
// the args of the next container in a list of containers. That list replaces the list taken so far, the same way a
// later scalar key replaces an earlier one. Lists under other keys are recorded in ignoredMapLists. An empty list in a
// map adds nothing.
func (ls *labelSet) expandMapList(key, mapKey string, items []string) {
	if len(items) == 0 {
		// A map with entries is not empty: an empty list in it adds no label, it does not drop the object's samples.
		// Only a label whose own value is an empty list or map gives zero samples.
		return
	}

	if ls.mapListTaken && mapKey == ls.mapListKey {
		// With [{name: app, args: [--a]}, {name: sidecar, args: [--b]}] this pairs name="sidecar" with its own
		// args, --b, not with app's --a. The old CEL flattening merged the two lists item by item, which could keep
		// some of app's args or repeat an arg. A key that was dropped, or replaced by a flat label, stays that way.
		if _, ok := ls.expanded[key]; ok {
			ls.expanded[key] = items
		}

		return
	}

	if ls.mapListTaken {
		ls.ignoredMapLists = append(ls.ignoredMapLists, mapKey)

		return
	}

	ls.mapListTaken = true
	ls.mapListKey = mapKey
	ls.expand(key, items)
}

// preferOwnList keeps one list per label name when a list holds a map that holds a list. Flattening the outer list
// may have expanded the inner one and taken the label's list slot; when the outer list has items of its own, it comes
// first and contains the inner one, so its items win and the inner list is recorded as ignored. takenBefore says
// whether the slot was already taken before the outer list was flattened, in which case nothing was taken by it.
func (ls *labelSet) preferOwnList(key string, items []string, takenBefore bool) {
	if len(items) == 0 || takenBefore || !ls.mapListTaken {
		return
	}

	delete(ls.expanded, key)
	ls.ignoredMapLists = append(ls.ignoredMapLists, ls.mapListKey)
	ls.mapListTaken = false
}

// scalarItems returns the scalar items of a value list in order, flattening nested lists.
// Like flattenList, it stops at the first map, placeholder or nested stop, so values stay paired with their labels.
func scalarItems(list []resolver.Value) ([]string, bool) {
	var items []string

	for _, item := range list {
		switch item.Kind {
		case resolver.KindScalar:
			items = append(items, item.Scalar)
		case resolver.KindList:
			nested, stopped := scalarItems(item.List)

			items = append(items, nested...)
			if stopped {
				return items, true
			}
		case resolver.KindMap, resolver.KindInvalid:
			return items, true
		}
	}

	return items, false
}

// evalLabels evaluates every label of a metric against one object. A failed or missing label is dropped and logged.
func (f *FamilyType) evalLabels(ctx context.Context, metric compiledMetric, obj map[string]any, logger klog.Logger) labelSet {
	set := labelSet{expanded: make(map[string][]string)}

	for _, label := range metric.labels {
		value, found, err := label.expr.Eval(ctx, obj)
		f.countEvaluation(metric.resolver, found, err)

		if err != nil {
			logger.V(1).Info("ignoring label, evaluation failed", "label", label.name, "info", err)

			continue
		}

		if !found {
			logger.V(2).Info("ignoring label, field not found", "label", label.name)

			continue
		}

		if !metric.declared(value.Kind) {
			logger.Error(fmt.Errorf("resolver %q returned a %s it did not declare", metric.resolver, value.Kind), "ignoring label", "label", label.name)

			continue
		}

		set.addValue(label.name, value)
	}

	if len(set.dropped) > 0 {
		logger.V(1).Info("ignoring labels that are reserved or empty", "labels", set.dropped)
	}

	if len(set.ignoredMapLists) > 0 {
		logger.V(1).Info("ignoring lists after the first in a label's map value", "keys", set.ignoredMapLists)
	}

	sortLabels(set.keys, set.values)

	return set
}

// evalValue evaluates the metric value and returns the scalar, or the expanded values for a list, with ok false when
// there is no sample to write.
func (f *FamilyType) evalValue(ctx context.Context, metric compiledMetric, obj map[string]any, logger klog.Logger) (string, []string, bool, error) {
	value, found, err := metric.value.Eval(ctx, obj)
	f.countEvaluation(metric.resolver, found, err)

	if err != nil {
		return "", nil, false, err
	}

	if !found {
		// V(1), as the proposal specifies for a missing metric value.
		logger.V(1).Info("skipping sample, value field not found", "value", metric.valueExpr)

		return "", nil, false, nil
	}

	if !metric.declared(value.Kind) {
		return "", nil, false, fmt.Errorf("resolver %q returned a %s it did not declare", metric.resolver, value.Kind)
	}

	switch value.Kind {
	case resolver.KindScalar:
		return value.Scalar, nil, true, nil
	case resolver.KindList:
		items, _ := scalarItems(value.List)
		if len(items) == 0 && len(value.List) > 0 {
			// As before compile-once: a non-empty list that gives no value, such as a list of maps, is an error.
			return "", nil, false, errors.New("metric value resolved to a list with no scalar values")
		}

		return "", items, len(items) > 0, nil
	case resolver.KindMap:
		if len(value.Map) == 0 {
			// An empty map gives zero samples like an empty list, not an error, as the proposal says.
			return "", nil, false, nil
		}
	case resolver.KindInvalid:
	}

	return "", nil, false, fmt.Errorf("metric value resolved to a %s, a scalar or a list is needed", value.Kind)
}

// declared reports whether the metric's resolver said it can return this kind.
func (m compiledMetric) declared(kind resolver.Kind) bool {
	switch kind {
	case resolver.KindScalar:
		return true
	case resolver.KindList:
		return m.traits.Lists
	case resolver.KindMap:
		return m.traits.Maps
	case resolver.KindInvalid:
	}

	return false
}

// countEvaluation counts an evaluation in resolver_evaluations_total, and a failed one in
// resolver_evaluation_failures_total as an error or a timeout. A missing field is not a failure. An expression that
// did not compile counts as an error on every evaluation through its brokenExpression.
func (f *FamilyType) countEvaluation(kind v1alpha1.ResolverType, found bool, err error) {
	// A cancellation from the caller, such as the controller shutting down, is neither a failure nor a timeout,
	// and the proposal keeps it out of every counter so a shutdown does not show up as a burst of errors.
	if errors.Is(err, context.Canceled) {
		return
	}

	var reason string

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = reasonTimeout
	case err != nil:
		reason = reasonError
	}

	f.evaluations.inc(&f.evaluationCache, f.managedRMMNamespace, f.managedRMMName, f.Name, kind, found, reason)
}
