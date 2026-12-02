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
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/resolver"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
)

func TestFamilyType_rawFrom(t *testing.T) {
	t.Parallel()

	unstructuredWrapper := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      "test-pod",
				"namespace": "test-namespace",
			},
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{
						"type":   "Ready",
						"status": "False",
					},
					map[string]interface{}{
						"type":   "ContainersReady",
						"status": "False",
					},
					map[string]interface{}{
						"status": "True",
						"type":   "PodReadyToStartContainers",
					},
					map[string]interface{}{
						"status": "False",
						"type":   "PodScheduled",
					},
					map[string]interface{}{
						"status": "True",
						"type":   "Initialized",
					},
				},
			},
		},
	}
	tests := []struct {
		name     string
		family   *FamilyType
		expected string
	}{
		{
			name:     "empty family",
			family:   &FamilyType{},
			expected: ``,
		},
		{
			// name and namespace labels are auto-injected
			name: "non-empty family with CEL resolver",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "test_family",
					Help: "test_help",
					Metrics: []v1alpha1.Metric{
						{
							Labels:   []v1alpha1.Label{},
							Value:    "42",
							Resolver: v1alpha1.ResolverTypeCEL,
						},
					},
				},
			},
			expected: "kube_customresource_test_family{group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 42.000000\n",
		},
		{
			// A label whose expression fails to resolve is left out of the sample.
			name: "CEL label on a missing field",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "test_family",
					Help: "test_help",
					Metrics: []v1alpha1.Metric{
						{
							Labels:   []v1alpha1.Label{{Name: "missing", Value: "o.spec.doesNotExist"}},
							Value:    "42",
							Resolver: v1alpha1.ResolverTypeCEL,
						},
					},
				},
			},
			expected: "kube_customresource_test_family{group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 42.000000\n",
		},
		{
			// An item the resolver skips (here a null) must not shift the later labels onto the wrong values.
			// Like main, only the items before the skipped one are written; without the placeholder,
			// type="Initialized" was written with the value of the skipped ContainersReady condition.
			name: "CEL label list with a skipped item",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "test_family",
					Help: "test_help",
					Metrics: []v1alpha1.Metric{
						{
							Labels:   []v1alpha1.Label{{Name: "type", Value: "o.status.conditions.map(c, c.type == 'ContainersReady' ? null : c.type)"}},
							Value:    "o.status.conditions.map(c, c.status == 'True' ? 1 : 0)",
							Resolver: v1alpha1.ResolverTypeCEL,
						},
					},
				},
			},
			expected: "kube_customresource_test_family{type=\"Ready\",group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 0.000000\n",
		},
		{
			// A label that resolves to an empty list emits no samples for the object.
			name: "CEL label on an empty list",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "test_family",
					Help: "test_help",
					Metrics: []v1alpha1.Metric{
						{
							Labels:   []v1alpha1.Label{{Name: "type", Value: "o.status.conditions.filter(c, c.type == 'DoesNotExist').map(c, c.type)"}},
							Value:    "42",
							Resolver: v1alpha1.ResolverTypeCEL,
						},
					},
				},
			},
			expected: "",
		},
		{
			// name and namespace labels are auto-injected
			name: "non-empty family with unstructured resolver",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "test_family",
					Help: "test_help",
					Metrics: []v1alpha1.Metric{
						{
							Labels:   []v1alpha1.Label{},
							Value:    "42",
							Resolver: v1alpha1.ResolverTypeUnstructured,
						},
					},
				},
			},
			expected: "kube_customresource_test_family{group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 42.000000\n",
		},
		{
			name: "non-empty family with no resolver (should error)",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "test_family",
					Help: "test_help",
					Metrics: []v1alpha1.Metric{
						{
							Labels:   []v1alpha1.Label{},
							Value:    "42",
							Resolver: v1alpha1.ResolverTypeNone,
						},
					},
				},
			},
			expected: "", // No resolver specified, should produce no metrics
		},
		{
			name: "extended Pod status conditions with CEL resolver",
			family: &FamilyType{
				Family: v1alpha1.Family{
					Name: "pod_status_conditions",
					Help: "Condition status for each pod instance",
					Metrics: []v1alpha1.Metric{
						{
							Labels: []v1alpha1.Label{
								{
									Name:  "type",
									Value: "o.status.conditions.map(c, c.type)",
								},
							},
							Value:    "o.status.conditions.map(c, int(c.status == 'True' ? 1 : 0))",
							Resolver: v1alpha1.ResolverTypeCEL,
						},
					},
				},
			},
			expected: strings.Join([]string{
				"kube_customresource_pod_status_conditions{type=\"ContainersReady\",group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 0.000000",
				"kube_customresource_pod_status_conditions{type=\"Initialized\",group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 1.000000",
				"kube_customresource_pod_status_conditions{type=\"PodReadyToStartContainers\",group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 1.000000",
				"kube_customresource_pod_status_conditions{type=\"PodScheduled\",group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 0.000000",
				"kube_customresource_pod_status_conditions{type=\"Ready\",group=\"\",version=\"v1\",kind=\"Pod\",name=\"test-pod\",namespace=\"test-namespace\"} 0.000000",
			}, "\n") + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual, sampleCount := tt.family.buildMetricString(unstructuredWrapper)
			if actual != tt.expected {
				t.Errorf("%s\n%s", actual, cmp.Diff(actual, tt.expected))
			}
			// Verify sample count is reasonable (should be at least 1 for non-empty results)
			if tt.expected != "" && sampleCount == 0 {
				t.Errorf("expected non-zero sample count for non-empty metric string")
			}
		})
	}
}

func Test_extractAndSortExpandedMetricValues(t *testing.T) {
	t.Parallel()

	logger := klog.Background()

	tests := []struct {
		name              string
		expanded          map[string][]string
		wantValues        []string
		wantExpandedAfter map[string][]string // expected state of expanded map after call
	}{
		{
			name:              "empty map returns nil",
			expanded:          map[string][]string{},
			wantValues:        nil,
			wantExpandedAfter: map[string][]string{},
		},
		{
			name: "sentinel only, no labels",
			expanded: map[string][]string{
				expandedValueSentinel: {"10", "20", "30"},
			},
			wantValues:        []string{"10", "20", "30"},
			wantExpandedAfter: map[string][]string{},
		},
		{
			name: "labels only, no sentinel",
			expanded: map[string][]string{
				"type": {"Ready", "Initialized"},
			},
			wantValues: nil,
			wantExpandedAfter: map[string][]string{
				"type": {"Ready", "Initialized"},
			},
		},
		{
			name: "co-sorts labels and values by anchor key",
			expanded: map[string][]string{
				expandedValueSentinel: {"1", "0"},
				"type":                {"Ready", "Initialized"},
			},
			wantValues: []string{"0", "1"},
			wantExpandedAfter: map[string][]string{
				"type": {"Initialized", "Ready"},
			},
		},
		{
			name: "multiple label keys co-sorted together",
			expanded: map[string][]string{
				expandedValueSentinel: {"100", "200", "300"},
				"node":                {"compute-2", "control-plane-1", "compute-1"},
				"zone":                {"us-east", "eu-west", "ap-south"},
			},
			wantValues: []string{"300", "100", "200"},
			wantExpandedAfter: map[string][]string{
				"node": {"compute-1", "compute-2", "control-plane-1"},
				"zone": {"ap-south", "us-east", "eu-west"},
			},
		},
		{
			name: "anchor key is the lexicographically smallest label key",
			expanded: map[string][]string{
				expandedValueSentinel: {"500", "100", "300"},
				// "app" < "node" < "zone" lexicographically, so "app" is the anchor.
				// Sorting by "app" values: ["beta", "alpha", "gamma"] -> indices [1,0,2]
				// produces: app=["alpha","beta","gamma"], node=["n2","n1","n3"], zone=["z2","z1","z3"], values=["100","500","300"]
				"zone": {"z1", "z2", "z3"},
				"node": {"n1", "n2", "n3"},
				"app":  {"beta", "alpha", "gamma"},
			},
			wantValues: []string{"100", "500", "300"},
			wantExpandedAfter: map[string][]string{
				"app":  {"alpha", "beta", "gamma"},
				"node": {"n2", "n1", "n3"},
				"zone": {"z2", "z1", "z3"},
			},
		},
		{
			name: "mismatched value and label counts logs warning",
			expanded: map[string][]string{
				expandedValueSentinel: {"1", "2"},
				"type":                {"Ready", "Initialized", "PodScheduled"},
			},
			// Values are NOT appended to parallel slices due to length mismatch
			wantValues: []string{"1", "2"},
			wantExpandedAfter: map[string][]string{
				"type": {"Ready", "Initialized", "PodScheduled"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := extractAndSortExpandedMetricValues(tt.expanded, logger)

			if diff := cmp.Diff(tt.wantValues, got); diff != "" {
				t.Errorf("returned values mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tt.wantExpandedAfter, tt.expanded); diff != "" {
				t.Errorf("expanded map state mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// fakeExpression returns a fixed result for every object.
type fakeExpression struct {
	value resolver.Value
	found bool
	err   error
}

func (fe fakeExpression) Eval(_ context.Context, _ map[string]any) (resolver.Value, bool, error) {
	return fe.value, fe.found, fe.err
}

func scalarValue(s string) resolver.Value {
	return resolver.Value{Kind: resolver.KindScalar, Scalar: s}
}

func listValue(items ...resolver.Value) resolver.Value {
	return resolver.Value{Kind: resolver.KindList, List: append([]resolver.Value{}, items...)}
}

func mapValue(entries map[string]resolver.Value) resolver.Value {
	return resolver.Value{Kind: resolver.KindMap, Map: entries}
}

// labelSetCase is one labelSet.addValue case: a label and its value, and the flat, expanded and ignored labels that
// value adds.
type labelSetCase struct {
	name         string
	label        string
	value        resolver.Value
	wantKeys     []string
	wantValues   []string
	wantExpanded map[string][]string
	wantIgnored  []string
}

// runLabelSetCases adds each case's value to an empty labelSet and compares what it added.
func runLabelSetCases(t *testing.T, tests []labelSetCase) {
	t.Helper()

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			set := labelSet{expanded: map[string][]string{}}
			set.addValue(test.label, test.value)
			sortLabels(set.keys, set.values)

			if diff := cmp.Diff(test.wantKeys, set.keys, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("keys mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantValues, set.values, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("values mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantExpanded, set.expanded, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("expanded mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantIgnored, set.ignoredMapLists, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("ignored map lists mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func Test_labelSet_addValue(t *testing.T) {
	t.Parallel()

	runLabelSetCases(t, []labelSetCase{
		{
			name:       "scalar is one label",
			label:      "app",
			value:      scalarValue("web"),
			wantKeys:   []string{"app"},
			wantValues: []string{"web"},
		},
		{
			name:         "list expands under the label name",
			label:        "tag",
			value:        listValue(scalarValue("a"), scalarValue("b")),
			wantExpanded: map[string][]string{"tag": {"a", "b"}},
		},
		{
			name:         "list stops at the first skipped item",
			label:        "tag",
			value:        listValue(scalarValue("a"), resolver.Value{}, scalarValue("c")),
			wantExpanded: map[string][]string{"tag": {"a"}},
		},
		{
			name:         "list stops at a map item and keeps the map's labels",
			label:        "tag",
			value:        listValue(scalarValue("a"), mapValue(map[string]resolver.Value{"k": scalarValue("v")}), scalarValue("c")),
			wantKeys:     []string{"tagk"},
			wantValues:   []string{"v"},
			wantExpanded: map[string][]string{"tag": {"a"}},
		},
		{
			// As the old CEL flattening did: every map of a list lands in one label map, later keys overwrite.
			name:  "a list of maps adds every map, a later map overwriting an earlier one",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"type": scalarValue("Ready"), "status": scalarValue("True")}),
				mapValue(map[string]resolver.Value{"type": scalarValue("Synced"), "status": scalarValue("False"), "reason": scalarValue("Err")}),
			),
			wantKeys:   []string{"reason", "status", "type"},
			wantValues: []string{"Err", "False", "Synced"},
		},
		{
			// Not empty, so no zero samples: the label has no items, as for a missing field.
			name:  "a list with no item before its first skipped item adds no items",
			label: "tag",
			value: listValue(resolver.Value{}, scalarValue("a")),
		},
		{
			name:         "a map after the stop still adds its labels, but no more items",
			label:        "tag",
			value:        listValue(scalarValue("a"), mapValue(map[string]resolver.Value{"k": scalarValue("v")}), scalarValue("c"), mapValue(map[string]resolver.Value{"k": scalarValue("w")})),
			wantKeys:     []string{"tagk"},
			wantValues:   []string{"w"},
			wantExpanded: map[string][]string{"tag": {"a"}},
		},
		{
			// The old CEL flattening kept each nested list's own indices, so [[1,2],[3]] collided at #0 and gave 3, 2.
			name:         "nested lists flatten in order",
			label:        "tag",
			value:        listValue(listValue(scalarValue("1"), scalarValue("2")), listValue(scalarValue("3"))),
			wantExpanded: map[string][]string{"tag": {"1", "2", "3"}},
		},
		{
			name:         "stop in a nested list stops the outer list",
			label:        "tag",
			value:        listValue(listValue(scalarValue("a"), resolver.Value{}, scalarValue("c")), listValue(scalarValue("d"))),
			wantExpanded: map[string][]string{"tag": {"a"}},
		},
		{
			name:  "nested maps sharing a key give one label, the last value wins",
			label: "res",
			value: mapValue(map[string]resolver.Value{
				"limits":   mapValue(map[string]resolver.Value{"cpu": scalarValue("1")}),
				"requests": mapValue(map[string]resolver.Value{"cpu": scalarValue("500m")}),
			}),
			wantKeys:   []string{"rescpu"},
			wantValues: []string{"500m"},
		},
		{
			name:       "reserved map keys are dropped and leading digits are preserved",
			label:      "_",
			value:      mapValue(map[string]resolver.Value{"app": scalarValue("web"), "version": scalarValue("v2"), "name": scalarValue("x"), "1password": scalarValue("y")}),
			wantKeys:   []string{"_1_password", "app"},
			wantValues: []string{"y", "web"},
		},
		{
			name:  "a reserved list label is dropped",
			label: "namespace",
			value: listValue(scalarValue("a")),
		},
		{
			name:         "empty list keeps the key with no values",
			label:        "tag",
			value:        listValue(),
			wantExpanded: map[string][]string{"tag": nil},
		},
		{
			name:       "underscore map uses the entries as labels",
			label:      "_",
			value:      mapValue(map[string]resolver.Value{"foo": scalarValue("1"), "bar": scalarValue("2")}),
			wantKeys:   []string{"bar", "foo"},
			wantValues: []string{"2", "1"},
		},
		{
			name:       "named map prefixes the entries with the label name",
			label:      "meta",
			value:      mapValue(map[string]resolver.Value{"foo": scalarValue("1")}),
			wantKeys:   []string{"metafoo"},
			wantValues: []string{"1"},
		},
		{
			name:         "empty map keeps the key with no values",
			label:        "_",
			value:        mapValue(map[string]resolver.Value{}),
			wantExpanded: map[string][]string{"_": nil},
		},
		{
			name:  "nested map is flattened and a nested list expands under the label name",
			label: "_",
			value: mapValue(map[string]resolver.Value{
				"plain": scalarValue("x"),
				"inner": mapValue(map[string]resolver.Value{"k": scalarValue("v")}),
				"items": listValue(scalarValue("1"), scalarValue("2")),
			}),
			wantKeys:     []string{"k", "plain"},
			wantValues:   []string{"v", "x"},
			wantExpanded: map[string][]string{"_": {"1", "2"}},
		},
	})
}

// Only one list expands per label name. A label's own list wins, else the first list with items in its maps, in key
// order. A later list with items under the same key replaces the list taken so far.
func Test_labelSet_mapLists(t *testing.T) {
	t.Parallel()

	runLabelSetCases(t, []labelSetCase{
		{
			// The old CEL flattening let a#0 and b#0 collide, so the output depended on map order.
			name:  "only the first list of a map expands, in key order",
			label: "_",
			value: mapValue(map[string]resolver.Value{
				"b": listValue(scalarValue("3")),
				"a": listValue(scalarValue("1"), scalarValue("2")),
			}),
			wantExpanded: map[string][]string{"_": {"1", "2"}},
			wantIgnored:  []string{"b"},
		},
		{
			name:  "an empty list does not count as the first list of a map",
			label: "_",
			value: mapValue(map[string]resolver.Value{
				"a": listValue(),
				"b": listValue(scalarValue("3")),
			}),
			wantExpanded: map[string][]string{"_": {"3"}},
		},
		{
			// A map with entries is not empty, so it does not take the object's samples away.
			name:  "empty lists in a map add nothing",
			label: "_",
			value: mapValue(map[string]resolver.Value{
				"a": listValue(),
				"b": listValue(),
			}),
		},
		{
			name:  "an empty list in a map keeps the map's other labels",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"x": scalarValue("1"),
				"e": listValue(),
			}),
			wantKeys:   []string{"metax"},
			wantValues: []string{"1"},
		},
		{
			// The list under "a" comes first and contains the map with the list under "t", so its own item wins.
			name:  "a list in a map wins over a list in a map inside it",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"a": listValue(scalarValue("p"), mapValue(map[string]resolver.Value{"t": listValue(scalarValue("x"), scalarValue("y"))})),
			}),
			wantExpanded: map[string][]string{"meta": {"p"}},
			wantIgnored:  []string{"t"},
		},
		{
			// The inner args list is inside the outer one, so it does not replace p the way a later map's args list would.
			name:  "a list in a map wins over a list under the same key in a map inside it",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"args": listValue(scalarValue("p"), mapValue(map[string]resolver.Value{"args": listValue(scalarValue("x"), scalarValue("y"))})),
			}),
			wantExpanded: map[string][]string{"meta": {"p"}},
			wantIgnored:  []string{"args"},
		},
		{
			name:  "a list in a map with no items of its own keeps the list inside it",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"a": listValue(mapValue(map[string]resolver.Value{"t": listValue(scalarValue("x"))})),
			}),
			wantExpanded: map[string][]string{"meta": {"x"}},
		},
		{
			// "a" takes the list slot first, so both the item list under "b" and the list in the map inside it are ignored.
			name:  "a later list in a map stays ignored together with the list inside it",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"a": listValue(scalarValue("1")),
				"b": listValue(scalarValue("p"), mapValue(map[string]resolver.Value{"t": listValue(scalarValue("x"))})),
			}),
			wantExpanded: map[string][]string{"meta": {"1"}},
			wantIgnored:  []string{"t", "b"},
		},
		{
			// The later map's keys win, so its list under the same key wins too. The old CEL flattening also gave y.
			name:  "a later map's list under the same key wins across the maps of a list",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("x"))}),
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("y"))}),
			),
			wantExpanded: map[string][]string{"_": {"y"}},
		},
		{
			// The old CEL flattening merged the lists item by item, so it kept the earlier map's z as a second item after y.
			name:  "a shorter later list replaces the whole earlier list",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("x"), scalarValue("z"))}),
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("y"))}),
			),
			wantExpanded: map[string][]string{"_": {"y"}},
		},
		{
			// The old CEL flattening merged the lists item by item and wrote b twice, two copies of one series.
			name:  "a later list that repeats an earlier item gives it once",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("a"), scalarValue("b"))}),
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("b"))}),
			),
			wantExpanded: map[string][]string{"_": {"b"}},
		},
		{
			// Keys are read in sorted order, so "nested" comes after "args" and its list wins, as a scalar key would.
			name:  "a nested map's list under the same key wins over an earlier one",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"args":   listValue(scalarValue("a")),
				"nested": mapValue(map[string]resolver.Value{"args": listValue(scalarValue("b"))}),
			}),
			wantExpanded: map[string][]string{"meta": {"b"}},
		},
		{
			name:  "a later map's list under another key stays ignored",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("x"))}),
				mapValue(map[string]resolver.Value{"zones": listValue(scalarValue("y"))}),
			),
			wantExpanded: map[string][]string{"_": {"x"}},
			wantIgnored:  []string{"zones"},
		},
		{
			// A reserved label name, such as "name", is dropped, and a later map's list must not bring it back.
			name:  "a later map's list does not bring back a dropped label name",
			label: "name",
			value: listValue(
				mapValue(map[string]resolver.Value{"args": listValue(scalarValue("a"))}),
				mapValue(map[string]resolver.Value{"args": listValue(scalarValue("b"))}),
			),
		},
		{
			// The flat label "_" from the middle map replaced the list, and a later map's list must not bring it back.
			name:  "a later map's list does not bring back a key that a flat label replaced",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"args": listValue(scalarValue("a"))}),
				mapValue(map[string]resolver.Value{"_": scalarValue("flat")}),
				mapValue(map[string]resolver.Value{"args": listValue(scalarValue("b"))}),
			),
			wantKeys:   []string{"_"},
			wantValues: []string{"flat"},
		},
		{
			name:  "a later map's empty list under the same key keeps the earlier list",
			label: "_",
			value: listValue(
				mapValue(map[string]resolver.Value{"reasons": listValue(scalarValue("x"))}),
				mapValue(map[string]resolver.Value{"reasons": listValue()}),
			),
			wantExpanded: map[string][]string{"_": {"x"}},
		},
		{
			// The maps do not all have the same keys, so they mix. The first entry's secretName pairs with the second
			// entry's hosts. This is the lossy case the proposal leaves open. Main gave the first entry's a and b.
			name:  "a later map's list pairs with an earlier map's key that the later map lacks",
			label: "t",
			value: listValue(
				mapValue(map[string]resolver.Value{
					"hosts":      listValue(scalarValue("a"), scalarValue("b")),
					"secretName": scalarValue("s1"),
				}),
				mapValue(map[string]resolver.Value{"hosts": listValue(scalarValue("c"))}),
			),
			wantKeys:     []string{"tsecret_name"},
			wantValues:   []string{"s1"},
			wantExpanded: map[string][]string{"t": {"c"}},
		},
		{
			name:         "the label's own list wins over a list in one of its maps",
			label:        "mix",
			value:        listValue(scalarValue("p"), mapValue(map[string]resolver.Value{"t": listValue(scalarValue("x"), scalarValue("y"))})),
			wantExpanded: map[string][]string{"mix": {"p"}},
			wantIgnored:  []string{"t"},
		},
		{
			name:         "a list of maps without items of its own keeps the first map list",
			label:        "mix",
			value:        listValue(mapValue(map[string]resolver.Value{"t": listValue(scalarValue("x"), scalarValue("y"))})),
			wantExpanded: map[string][]string{"mix": {"x", "y"}},
		},
		{
			name:         "a map entry and a nested list with the same name keep only the later one",
			label:        "_",
			value:        mapValue(map[string]resolver.Value{"_": scalarValue("flat"), "z": listValue(scalarValue("a"))}),
			wantExpanded: map[string][]string{"_": {"a"}},
		},
		{
			name:  "a named map's first list expands under the label name",
			label: "meta",
			value: mapValue(map[string]resolver.Value{
				"tags":  listValue(scalarValue("a")),
				"zones": listValue(scalarValue("z")),
			}),
			wantExpanded: map[string][]string{"meta": {"a"}},
			wantIgnored:  []string{"zones"},
		},
	})
}

func TestFamilyType_evalValue(t *testing.T) {
	t.Parallel()

	expanding := resolver.ExpressionTraits{Lists: true, Maps: true}
	tests := []struct {
		name         string
		expr         fakeExpression
		traits       resolver.ExpressionTraits
		wantValue    string
		wantExpanded []string
		wantOK       bool
		wantErr      bool
	}{
		{name: "scalar", expr: fakeExpression{value: scalarValue("4"), found: true}, traits: expanding, wantValue: "4", wantOK: true},
		{name: "list expands", expr: fakeExpression{value: listValue(scalarValue("1"), scalarValue("2")), found: true}, traits: expanding, wantExpanded: []string{"1", "2"}, wantOK: true},
		{name: "empty list has no sample", expr: fakeExpression{value: listValue(), found: true}, traits: expanding},
		{name: "list stops at the first skipped item", expr: fakeExpression{value: listValue(scalarValue("1"), resolver.Value{}, scalarValue("3")), found: true}, traits: expanding, wantExpanded: []string{"1"}, wantOK: true},
		// As on main: a non-empty list that gives no value is an error, not a silent skip
		{name: "list starting with a skipped item is an error", expr: fakeExpression{value: listValue(resolver.Value{}, scalarValue("2")), found: true}, traits: expanding, wantErr: true},
		{name: "list of maps is an error", expr: fakeExpression{value: listValue(mapValue(map[string]resolver.Value{"a": scalarValue("1")})), found: true}, traits: expanding, wantErr: true},
		{name: "list stops at a map item", expr: fakeExpression{value: listValue(scalarValue("1"), mapValue(map[string]resolver.Value{"a": scalarValue("x")}), scalarValue("3")), found: true}, traits: expanding, wantExpanded: []string{"1"}, wantOK: true},
		{name: "nested lists flatten in order", expr: fakeExpression{value: listValue(listValue(scalarValue("1"), scalarValue("2")), listValue(scalarValue("3"))), found: true}, traits: expanding, wantExpanded: []string{"1", "2", "3"}, wantOK: true},
		{name: "stop in a nested list stops the outer list", expr: fakeExpression{value: listValue(listValue(scalarValue("1"), resolver.Value{}), scalarValue("3")), found: true}, traits: expanding, wantExpanded: []string{"1"}, wantOK: true},
		{name: "missing field has no sample", expr: fakeExpression{}, traits: expanding},
		{name: "evaluation error", expr: fakeExpression{err: errors.New("boom")}, traits: expanding, wantErr: true},
		{name: "empty map has no sample and no error", expr: fakeExpression{value: mapValue(map[string]resolver.Value{}), found: true}, traits: expanding},
		{name: "map is an error", expr: fakeExpression{value: mapValue(map[string]resolver.Value{"a": scalarValue("1")}), found: true}, traits: expanding, wantErr: true},
		{name: "undeclared list is an error", expr: fakeExpression{value: listValue(scalarValue("1")), found: true}, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			family := &FamilyType{}
			metric := compiledMetric{resolver: v1alpha1.ResolverTypeCEL, traits: test.traits, value: test.expr}

			value, expanded, ok, err := family.evalValue(t.Context(), metric, nil, klog.NewKlogr())
			if (err != nil) != test.wantErr {
				t.Fatalf("evalValue() error = %v, wantErr %v", err, test.wantErr)
			}

			if value != test.wantValue || ok != test.wantOK {
				t.Errorf("evalValue() = %q, %v, want %q, %v", value, ok, test.wantValue, test.wantOK)
			}

			if diff := cmp.Diff(test.wantExpanded, expanded, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("expanded mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestFamilyType_compile(t *testing.T) {
	t.Parallel()

	family := &FamilyType{Family: v1alpha1.Family{
		Name:     "bars",
		Resolver: v1alpha1.ResolverTypeCEL,
		Metrics: []v1alpha1.Metric{
			{Value: "o.spec.replicas +"},
			{Value: "o.spec.replicas", Labels: []v1alpha1.Label{{Name: "app", Value: "o.spec.appId"}}},
		},
	}}
	family.compile()

	// A metric whose value does not compile is kept, and fails on every object instead of disappearing at load.
	if len(family.compiledMetrics) != 2 || len(family.compiledMetrics[1].labels) != 1 {
		t.Fatalf("compile() kept %d metrics, want 2, the second with 1 label", len(family.compiledMetrics))
	}

	if _, _, err := family.compiledMetrics[0].value.Eval(t.Context(), nil); !errors.Is(err, resolver.ErrInvalidExpression) {
		t.Errorf("Eval of a value that does not compile error = %v, want ErrInvalidExpression", err)
	}

	script := &FamilyType{
		Family:           v1alpha1.Family{Name: "bars", Resolver: v1alpha1.ResolverTypeStarlark, Starlark: &v1alpha1.StarlarkConfig{Script: "families = ["}},
		starlarkResolver: resolver.NewStarlarkResolver(klog.NewKlogr(), "", time.Second, 1000),
	}
	script.compile()

	if script.script != nil {
		t.Error("compile() kept a script that does not parse")
	}
}

// A CEL expression that fails on an object, e.g. because a field is missing, must skip the metric silently instead of
// returning the text of the expression as the value.
func TestFamilyType_evalValueSkipsFailedCELExpression(t *testing.T) {
	t.Parallel()

	family := &FamilyType{Family: v1alpha1.Family{Name: "bars", Resolver: v1alpha1.ResolverTypeCEL}}

	metric, err := family.compileMetric(&v1alpha1.Metric{Value: "o.status.conditions.exists(c, c.type == 'Ready' && c.status == 'True') ? 1 : 0"})
	if err != nil {
		t.Fatalf("compileMetric unexpected error: %v", err)
	}

	objWithoutConditions := map[string]any{"metadata": map[string]any{"name": "foo"}}

	value, expanded, ok, err := family.evalValue(t.Context(), metric, objWithoutConditions, klog.NewKlogr())
	if err != nil || ok || value != "" || expanded != nil {
		t.Errorf("evalValue = (%q, %v, %v, %v), want to skip without a value or an error", value, expanded, ok, err)
	}
}

// A later label with the same name replaces an earlier one, whatever kind either is, so a sample never repeats a
// label name and the most specific level wins. Labels are added from the least to the most specific level.
func Test_labelSet_laterLabelReplacesEarlier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		first, later resolver.Value
		wantKeys     []string
		wantValues   []string
		wantExpanded map[string][]string
	}{
		{
			name:       "scalar over scalar",
			first:      scalarValue("store"),
			later:      scalarValue("metric"),
			wantKeys:   []string{"tag"},
			wantValues: []string{"metric"},
		},
		{
			name:         "list over scalar",
			first:        scalarValue("store"),
			later:        listValue(scalarValue("a"), scalarValue("b")),
			wantExpanded: map[string][]string{"tag": {"a", "b"}},
		},
		{
			name:       "scalar over list",
			first:      listValue(scalarValue("a"), scalarValue("b")),
			later:      scalarValue("metric"),
			wantKeys:   []string{"tag"},
			wantValues: []string{"metric"},
		},
		{
			name:         "list over list, not joined",
			first:        listValue(scalarValue("a"), scalarValue("b")),
			later:        listValue(scalarValue("c"), scalarValue("d")),
			wantExpanded: map[string][]string{"tag": {"c", "d"}},
		},
		{
			name:         "an empty map gives zero samples over a list",
			first:        listValue(scalarValue("a"), scalarValue("b")),
			later:        mapValue(map[string]resolver.Value{}),
			wantExpanded: map[string][]string{"tag": nil},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			set := labelSet{expanded: map[string][]string{}}
			set.addValue("tag", test.first)
			set.addValue("tag", test.later)

			if diff := cmp.Diff(test.wantKeys, set.keys, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("keys mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantValues, set.values, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("values mismatch (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(test.wantExpanded, set.expanded, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("expanded mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Label names that would make Prometheus reject the scrape must never reach the output, and a label that does not
// compile must only drop that label, as on main. The later cases check how list and map labels pair with the metric
// value, and when a metric writes no samples.
func TestFamilyType_buildMetricStringLabelNames(t *testing.T) {
	t.Parallel()

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]interface{}{
			"name":      "p",
			"namespace": "n",
			"labels":    map[string]interface{}{"app": "web", "version": "v2", "1password": "x"},
		},
		"spec": map[string]interface{}{
			"resources": map[string]interface{}{
				"limits":   map[string]interface{}{"cpu": "1"},
				"requests": map[string]interface{}{"cpu": "500m"},
			},
			"names":  []interface{}{"x", map[string]interface{}{"k": "v"}, "y"},
			"values": []interface{}{int64(1), int64(2), int64(3)},
			"containers": []interface{}{
				map[string]interface{}{"name": "app", "args": []interface{}{"--a"}},
				map[string]interface{}{"name": "sidecar", "args": []interface{}{"--b"}},
			},
		},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "True"},
				map[string]interface{}{"type": "Synced", "status": "False", "reason": "Err"},
			},
			"tags": []interface{}{"a", "b"},
		},
	}}
	auto := `group="",version="v1",kind="Pod",name="p",namespace="n"`
	tests := []struct {
		name   string
		labels []v1alpha1.Label
		value  string
		want   string
	}{
		{
			name:   "map keys that clash with the automatic labels are dropped, leading digits survive",
			labels: []v1alpha1.Label{{Name: "_", Value: "o.metadata.labels"}},
			value:  "1",
			want:   `kube_customresource_f{_1_password="x",app="web",` + auto + "} 1.000000\n",
		},
		{
			name:   "nested maps sharing a key give one label",
			labels: []v1alpha1.Label{{Name: "res", Value: "o.spec.resources"}},
			value:  "1",
			want:   `kube_customresource_f{rescpu="500m",` + auto + "} 1.000000\n",
		},
		{
			name:   "a label that does not compile only drops that label",
			labels: []v1alpha1.Label{{Name: "ok", Value: "o.metadata.name"}, {Name: "bad", Value: "o.spec.("}},
			value:  "1",
			want:   `kube_customresource_f{ok="p",` + auto + "} 1.000000\n",
		},
		{
			// Main gave no sample: the list had no scalar items, so the label's key was kept with none.
			name:   "a list of maps label keeps the sample with the last map's keys",
			labels: []v1alpha1.Label{{Name: "_", Value: "o.status.conditions"}},
			value:  "1",
			want:   `kube_customresource_f{reason="Err",status="False",type="Synced",` + auto + "} 1.000000\n",
		},
		{
			// Main gives the same output: the last condition's keys win, the tags list expands alongside.
			name:   "a list of maps keeps the last map's keys, as on main",
			labels: []v1alpha1.Label{{Name: "_", Value: "o.status"}},
			value:  "1",
			want: `kube_customresource_f{reason="Err",status="False",type="Synced",_="a",` + auto + "} 1.000000\n" +
				`kube_customresource_f{reason="Err",status="False",type="Synced",_="b",` + auto + "} 1.000000\n",
		},
		{
			// Main gives the same output: the map item leaves a gap, so only x is paired with a value.
			name:   "a map item in a label list stops the list",
			labels: []v1alpha1.Label{{Name: "n", Value: "o.spec.names"}},
			value:  "o.spec.values",
			want:   `kube_customresource_f{nk="v",n="x",` + auto + "} 1.000000\n",
		},
		{
			// The old CEL flattening gave the same output, because the last container's args replaced the first one's.
			name:   "a list of maps label pairs the last map's keys with its own list",
			labels: []v1alpha1.Label{{Name: "c", Value: "o.spec.containers"}},
			value:  "1",
			want:   `kube_customresource_f{cname="sidecar",c="--b",` + auto + "} 1.000000\n",
		},
		{
			// Every sample would have Synced's labels. Before #160 this also gave no samples.
			name:   "a list of maps label with no lists inside gives no samples for a list metric value",
			labels: []v1alpha1.Label{{Name: "c", Value: "o.status.conditions"}},
			value:  "o.status.conditions.map(x, x.status == 'True' ? 1 : 0)",
		},
		{
			name:   "a map label with no lists inside gives no samples for a list metric value",
			labels: []v1alpha1.Label{{Name: "_", Value: "o.metadata.labels"}},
			value:  "o.spec.values",
		},
		{
			name:   "a scalar label next to a map label gives no samples for a list metric value",
			labels: []v1alpha1.Label{{Name: "_", Value: "o.metadata.labels"}, {Name: "n", Value: "o.metadata.name"}},
			value:  "o.spec.values",
		},
		{
			name:   "a list of maps label keeps its sample for a one item metric value",
			labels: []v1alpha1.Label{{Name: "c", Value: "o.status.conditions"}},
			value:  "o.spec.values.filter(v, v == 2)",
			want:   `kube_customresource_f{creason="Err",cstatus="False",ctype="Synced",` + auto + "} 2.000000\n",
		},
		{
			// Before #160 this also wrote one sample per item, and that output is kept.
			name:   "a scalar label alone keeps one sample per item of a list metric value",
			labels: []v1alpha1.Label{{Name: "n", Value: "o.metadata.name"}},
			value:  "o.spec.values",
			want: `kube_customresource_f{n="p",` + auto + "} 1.000000\n" +
				`kube_customresource_f{n="p",` + auto + "} 2.000000\n" +
				`kube_customresource_f{n="p",` + auto + "} 3.000000\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			family := &FamilyType{Family: v1alpha1.Family{Name: "f", Help: "h", Metrics: []v1alpha1.Metric{
				{Labels: test.labels, Value: test.value, Resolver: v1alpha1.ResolverTypeCEL},
			}}}

			got, _ := family.buildMetricString(obj)
			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("buildMetricString mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// The CEL counter counts a missing field and an expression that does not compile as errors on every evaluation,
// as the old Resolve did, so the error-rate alert still fires.
func TestFamilyType_countsCELErrors(t *testing.T) {
	t.Parallel()

	evaluations := newEvaluationCounters(prometheus.NewRegistry(), "")
	counter := evaluations.cel
	family := &FamilyType{
		Family:              v1alpha1.Family{Name: "f", Resolver: v1alpha1.ResolverTypeCEL},
		evaluations:         evaluations,
		managedRMMNamespace: "ns",
		managedRMMName:      "rmm",
	}

	missing, err := family.compileMetric(&v1alpha1.Metric{Value: "o.spec.missing"})
	if err != nil {
		t.Fatalf("compileMetric unexpected error: %v", err)
	}

	broken, err := family.compileMetric(&v1alpha1.Metric{Value: "o.spec.replicas +"})
	if err != nil {
		t.Fatalf("compileMetric unexpected error: %v", err)
	}

	obj := map[string]any{"spec": map[string]any{}}

	for range 2 {
		_, _, _, _ = family.evalValue(t.Context(), missing, obj, klog.NewKlogr())
		_, _, _, _ = family.evalValue(t.Context(), broken, obj, klog.NewKlogr())
	}

	if got := testutil.ToFloat64(counter.WithLabelValues("ns", "rmm", "f", "error")); got != 4 {
		t.Errorf("error count = %v, want 4", got)
	}

	if got := testutil.ToFloat64(counter.WithLabelValues("ns", "rmm", "f", "success")); got != 0 {
		t.Errorf("success count = %v, want 0", got)
	}
}

// Store labels are inherited once in buildStore; handling an object must not append them to the family again.
func TestStoreType_generateMetricsKeepsFamilyLabels(t *testing.T) {
	t.Parallel()

	family := &FamilyType{Family: v1alpha1.Family{
		Name:     "f",
		Help:     "h",
		Resolver: v1alpha1.ResolverTypeCEL,
		Labels:   []v1alpha1.Label{{Name: "team", Value: "o.metadata.name"}},
		Metrics:  []v1alpha1.Metric{{Value: "1"}},
	}}
	store := newStore(klog.NewKlogr(), nil, []*FamilyType{family}, v1alpha1.ResolverTypeCEL, []v1alpha1.Label{{Name: "team", Value: "o.metadata.name"}}, 0, 0)
	obj := &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "p"}}}

	for range 3 {
		store.generateMetricsForObject(obj)
	}

	if got := len(family.Labels); got != 1 {
		t.Errorf("len(family.Labels) = %d after 3 objects, want 1", got)
	}
}

// Every evaluation counts toward resolver_evaluations_total, a failed one also toward
// resolver_evaluation_failures_total, a missing field toward neither failure counter except the deprecated CEL one,
// and a caller cancellation toward nothing.
func TestFamilyType_countEvaluation(t *testing.T) {
	t.Parallel()

	registry := prometheus.NewRegistry()
	family := &FamilyType{Family: v1alpha1.Family{Name: "bars"}, evaluations: newEvaluationCounters(registry, ""), managedRMMNamespace: "ns", managedRMMName: "rmm"}

	family.countEvaluation(v1alpha1.ResolverTypeCEL, true, nil)
	// The second success goes through the cached children.
	family.countEvaluation(v1alpha1.ResolverTypeCEL, true, nil)
	family.countEvaluation(v1alpha1.ResolverTypeCEL, false, nil)
	family.countEvaluation(v1alpha1.ResolverTypeCEL, false, context.DeadlineExceeded)
	family.countEvaluation(v1alpha1.ResolverTypeCEL, false, context.Canceled)
	family.countEvaluation(v1alpha1.ResolverTypeStarlark, false, errors.New("boom"))
	family.countEvaluation(v1alpha1.ResolverTypeStarlark, false, context.Canceled)
	family.countEvaluation(v1alpha1.ResolverTypeUnstructured, true, nil)
	family.countEvaluation(v1alpha1.ResolverTypeUnstructured, false, nil)

	want := `
# HELP cel_evaluations_total Total number of CEL expression evaluations by result. Deprecated, use resolver_evaluations_total and resolver_evaluation_failures_total, removed in the next release.
# TYPE cel_evaluations_total counter
cel_evaluations_total{family="bars",name="rmm",namespace="ns",result="error"} 1
cel_evaluations_total{family="bars",name="rmm",namespace="ns",result="success"} 2
cel_evaluations_total{family="bars",name="rmm",namespace="ns",result="timeout"} 1
# HELP resolver_evaluation_failures_total Total number of expression evaluations that failed, by resolver and reason.
# TYPE resolver_evaluation_failures_total counter
resolver_evaluation_failures_total{family="bars",name="rmm",namespace="ns",reason="error",resolver="starlark"} 1
resolver_evaluation_failures_total{family="bars",name="rmm",namespace="ns",reason="timeout",resolver="cel"} 1
# HELP resolver_evaluations_total Total number of expression evaluations by resolver, failed ones included.
# TYPE resolver_evaluations_total counter
resolver_evaluations_total{family="bars",name="rmm",namespace="ns",resolver="cel"} 4
resolver_evaluations_total{family="bars",name="rmm",namespace="ns",resolver="starlark"} 1
resolver_evaluations_total{family="bars",name="rmm",namespace="ns",resolver="unstructured"} 2
`
	if err := testutil.GatherAndCompare(registry, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

// A deleted monitor's evaluation series go away, and other monitors' stay.
func TestEvaluationCounters_forget(t *testing.T) {
	t.Parallel()

	registry := prometheus.NewRegistry()
	evaluations := newEvaluationCounters(registry, "")
	evaluations.inc(&evaluationCache{}, "ns", "gone", "f", v1alpha1.ResolverTypeCEL, false, reasonError)
	evaluations.inc(&evaluationCache{}, "ns", "kept", "f", v1alpha1.ResolverTypeCEL, true, "")
	evaluations.forget("ns", "gone")

	// kept's total and deprecated CEL success remain; every series of gone is removed.
	if got := testutil.CollectAndCount(registry); got != 2 {
		t.Errorf("series after forget = %d, want 2", got)
	}

	// A nil value, as in tests and benchmarks, counts and forgets nothing.
	var none *evaluationCounters
	none.inc(&evaluationCache{}, "ns", "rmm", "f", v1alpha1.ResolverTypeCEL, true, "")
	none.forget("ns", "rmm")
}

// After the first evaluation, counting one that does not fail allocates nothing and skips the label lookup.
func BenchmarkFamilyType_countEvaluation(b *testing.B) {
	family := &FamilyType{Family: v1alpha1.Family{Name: "bars"}, evaluations: newEvaluationCounters(prometheus.NewRegistry(), ""), managedRMMNamespace: "ns", managedRMMName: "rmm"}

	for _, kind := range []v1alpha1.ResolverType{v1alpha1.ResolverTypeUnstructured, v1alpha1.ResolverTypeCEL} {
		b.Run(string(kind), func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				family.countEvaluation(kind, true, nil)
			}
		})
	}
}

func TestValueEscaper(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain text unchanged", in: "Number of replicas.", want: "Number of replicas."},
		{name: "newline escaped", in: "line1\nline2", want: `line1\nline2`},
		{name: "backslash escaped", in: `regex \d+`, want: `regex \\d+`},
		{name: "backslash followed by newline", in: "a\\\nb", want: `a\\\nb`},
		{name: "double quotes escaped", in: `ready "condition" count`, want: `ready \"condition\" count`},
		{name: "tab is left as-is", in: "a\tb", want: "a\tb"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := valueEscaper.Replace(tt.in); got != tt.want {
				t.Errorf("valueEscaper.Replace(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// A newline in a family's help would end the HELP line early and break the scrape.
func TestFamilyType_buildHeaders_escapesHelp(t *testing.T) {
	t.Parallel()

	f := &FamilyType{Family: v1alpha1.Family{Name: "example", Help: "line1\nline2"}}

	want := "# HELP kube_customresource_example line1\\nline2\n# TYPE kube_customresource_example gauge"
	if got := f.buildHeaders(); got != want {
		t.Errorf("buildHeaders() = %q, want %q", got, want)
	}
}
