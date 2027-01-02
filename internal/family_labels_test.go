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
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/pkg/resolver"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
)

// labelNameCases are label keys and the names each resolver path exports for them.
var labelNameCases = []struct {
	key  string
	want string
	// wantPrefixed is the name after labelPrefix or label_prefix with "label_".
	wantPrefixed string
}{
	{key: "envType", want: "env_type", wantPrefixed: "label_env_type"},
	{key: "env_type", want: "env_type", wantPrefixed: "label_env_type"},
	{key: "app.kubernetes.io/name", want: "app_kubernetes_io_name", wantPrefixed: "label_app_kubernetes_io_name"},
	{key: "foo-bar", want: "foo_bar", wantPrefixed: "label_foo_bar"},
	{key: "key1", want: "key_1", wantPrefixed: "label_key_1"},
	{key: "9invalid", want: "_9_invalid", wantPrefixed: "label_9_invalid"},
	{key: "123foo", want: "_123_foo", wantPrefixed: "label_123_foo"},
	{key: "9", want: "_9", wantPrefixed: "label_9"},
	{key: "123", want: "_123", wantPrefixed: "label_123"},
	{key: "_9invalid", want: "_9_invalid", wantPrefixed: "label__9_invalid"},
	{key: "é9", want: "_9", wantPrefixed: "label__9"},
	{key: "9éX", want: "_9_x", wantPrefixed: "label_9_x"},
	{key: "９foo", want: "_foo", wantPrefixed: "label__foo"},
}

// TestExportedLabelNames checks the label names each resolver path exports, and that the exposition parses.
func TestExportedLabelNames(t *testing.T) {
	t.Parallel()

	const autoLabels = `group="g",version="v1",kind="K",name="o",namespace="ns"`

	for _, test := range labelNameCases {
		families := map[string]struct {
			family v1alpha1.Family
			want   string
		}{
			"unstructured label name": {
				family: expressionFamily(v1alpha1.ResolverTypeUnstructured, v1alpha1.Label{Name: test.key, Value: "spec.v"}),
				want:   test.want + `="x",` + autoLabels,
			},
			"cel label name": {
				family: expressionFamily(v1alpha1.ResolverTypeCEL, v1alpha1.Label{Name: test.key, Value: "o.spec.v"}),
				want:   test.want + `="x",` + autoLabels,
			},
			"cel map expansion": {
				family: expressionFamily(v1alpha1.ResolverTypeCEL,
					v1alpha1.Label{Name: "_", Value: "o.spec.labels"}, v1alpha1.Label{Name: "item", Value: "o.spec.list"}),
				want: test.want + `="x",`,
			},
			"cel labelPrefix": {
				family: expressionFamily(v1alpha1.ResolverTypeCEL,
					v1alpha1.Label{Name: "_", Value: "labelPrefix(o.spec.labels, 'label_')"}, v1alpha1.Label{Name: "item", Value: "o.spec.list"}),
				want: test.wantPrefixed + `="x",`,
			},
			"starlark labels": {
				family: starlarkFamily(`obj["spec"]["labels"]`),
				want:   test.want + `="x",` + autoLabels,
			},
			"starlark label_prefix": {
				family: starlarkFamily(`label_prefix(obj["spec"]["labels"], "label_")`),
				want:   test.wantPrefixed + `="x",` + autoLabels,
			},
		}

		for name, tc := range families {
			t.Run(fmt.Sprintf("%s/%q", name, test.key), func(t *testing.T) {
				t.Parallel()

				got := exposition(t, tc.family, map[string]any{
					"v":      "x",
					"list":   []any{"y"},
					"labels": map[string]any{test.key: "x"},
				})

				if want := "kube_customresource_" + tc.family.Name + "{" + tc.want; !strings.Contains(got, want) {
					t.Errorf("exposition does not contain %s\n%s", want, got)
				}

				parser := expfmt.NewTextParser(model.LegacyValidation)
				if _, err := parser.TextToMetricFamilies(strings.NewReader(got)); err != nil {
					t.Errorf("exposition does not parse: %v\n%s", err, got)
				}
			})
		}
	}
}

// TestStarlarkLabelSetMatchesCEL checks that Starlark sample labels follow the CEL rules: reserved auto-label
// names are dropped, keys that sanitize to the same name keep one value, and the exposition always parses.
func TestStarlarkLabelSetMatchesCEL(t *testing.T) {
	t.Parallel()

	autoLabels := map[string]string{
		"group":     "g",
		"version":   "v1",
		"kind":      "K",
		"name":      "o",
		"namespace": "ns",
	}

	tests := []struct {
		name   string
		labels string
		want   map[string]string
	}{
		{
			name:   "reserved auto-label names are dropped",
			labels: `{"name": "x", "namespace": "y", "group": "g2", "version": "v2", "kind": "K2"}`,
			want:   autoLabels,
		},
		{
			name:   "an empty label name is dropped",
			labels: `{"": "1", "x": "2"}`,
			want:   map[string]string{"group": "g", "version": "v1", "kind": "K", "name": "o", "namespace": "ns", "x": "2"},
		},
		{
			name:   "keys that sanitize to the same name keep one value",
			labels: `{"a-b": "1", "a_b": "2"}`,
			want:   map[string]string{"group": "g", "version": "v1", "kind": "K", "name": "o", "namespace": "ns", "a_b": "2"},
		},
		{
			name:   "camelCase and snake_case keys keep one value",
			labels: `{"envType": "1", "env_type": "2"}`,
			want:   map[string]string{"group": "g", "version": "v1", "kind": "K", "name": "o", "namespace": "ns", "env_type": "2"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			family := starlarkFamily(testCase.labels)

			var first string

			for i := range 20 {
				got := exposition(t, family, map[string]any{})
				if i == 0 {
					first = got

					continue
				}

				if got != first {
					t.Fatalf("exposition changed between runs:\nfirst:\n%s\nlater:\n%s", first, got)
				}
			}

			parser := expfmt.NewTextParser(model.LegacyValidation)

			parsed, err := parser.TextToMetricFamilies(strings.NewReader(first))
			if err != nil {
				t.Fatalf("exposition does not parse: %v\n%s", err, first)
			}

			metrics := parsed["kube_customresource_test_family"].GetMetric()
			if len(metrics) != 1 {
				t.Fatalf("got %d samples, want 1\n%s", len(metrics), first)
			}

			got := make(map[string]string, len(metrics[0].Label))
			for _, label := range metrics[0].Label {
				got[label.GetName()] = label.GetValue()
			}

			if !maps.Equal(got, testCase.want) {
				t.Errorf("labels = %v, want %v\n%s", got, testCase.want, first)
			}
		})
	}
}

func TestSanitizeKeyIdempotence(t *testing.T) {
	t.Parallel()

	keys := make([]string, 0, 2+len(labelNameCases))
	keys = append(keys, "", "___")

	for _, test := range labelNameCases {
		keys = append(keys, test.key)
	}

	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			t.Parallel()

			once := sanitizeKey(key)
			if twice := sanitizeKey(once); twice != once {
				t.Errorf("sanitizeKey is not idempotent: %q became %q", once, twice)
			}
		})
	}
}

func expressionFamily(resolverType v1alpha1.ResolverType, labels ...v1alpha1.Label) v1alpha1.Family {
	return v1alpha1.Family{
		Name:    "test_family",
		Help:    "test_help",
		Metrics: []v1alpha1.Metric{{Labels: labels, Value: "1", Resolver: resolverType}},
	}
}

func starlarkFamily(labels string) v1alpha1.Family {
	return v1alpha1.Family{
		Name: "test_family",
		Help: "test_help",
		Starlark: &v1alpha1.StarlarkConfig{
			Script: `families = [family(name="test_family", help="test_help", kind="gauge", samples=[metric(labels=` + labels + `, value=1.0)])]`,
		},
	}
}

// exposition returns what the metrics endpoint writes for one object with the given spec.
func exposition(t *testing.T, family v1alpha1.Family, spec map[string]any) string {
	t.Helper()

	f := &FamilyType{Family: family}
	if family.Starlark != nil {
		f.starlarkResolver = resolver.NewStarlarkResolver(klog.NewKlogr(), family.Starlark.Script, time.Second, 100000)
	}

	families := []*FamilyType{f}
	store := newStore(klog.NewKlogr(), buildMetricHeaders(families), families, v1alpha1.ResolverTypeNone, nil, 0, 0)

	if err := store.Add(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "g/v1",
		"kind":       "K",
		"metadata":   map[string]any{"name": "o", "namespace": "ns", "uid": "u"},
		"spec":       spec,
	}}); err != nil {
		t.Fatal(err)
	}

	var builder strings.Builder
	if err := newMetricsWriter(store).writeStores(&builder); err != nil {
		t.Fatal(err)
	}

	return builder.String()
}

// TestStarlarkInvalidSampleLeavesNoPartialLine checks that a sample rejected while it is written (here a negative
// counter value) is dropped whole, so the other samples still form a valid exposition.
func TestStarlarkInvalidSampleLeavesNoPartialLine(t *testing.T) {
	t.Parallel()

	family := v1alpha1.Family{
		Name:     "test_total",
		Help:     "test_help",
		Resolver: v1alpha1.ResolverTypeStarlark,
		Starlark: &v1alpha1.StarlarkConfig{
			Script: `families = [family(name="test_total", help="test_help", kind="counter", samples=[` +
				`metric(labels={"a": "1"}, value=-1.0), metric(labels={"a": "2"}, value=1.0)])]`,
		},
	}

	got := exposition(t, family, map[string]any{})

	parser := expfmt.NewTextParser(model.LegacyValidation)

	parsed, err := parser.TextToMetricFamilies(strings.NewReader(got))
	if err != nil {
		t.Fatalf("exposition does not parse: %v\n%s", err, got)
	}

	metrics := parsed["kube_customresource_test_total"].GetMetric()
	if len(metrics) != 1 {
		t.Fatalf("got %d samples, want only the valid one\n%s", len(metrics), got)
	}

	if !strings.Contains(got, `{a="2",`) {
		t.Errorf("exposition is missing the valid sample\n%s", got)
	}
}
