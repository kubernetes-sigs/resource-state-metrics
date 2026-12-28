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
package resolver

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"k8s.io/klog/v2"
)

func TestNewCELResolver_Resolve(t *testing.T) {
	t.Parallel()

	unstructuredObjectMap := map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      "test-deployment",
			"namespace": "test-namespace",
		},
		"fields": map[string]interface{}{
			"nil":     nil,
			"integer": 1,
			"string":  "bar",
			"array":   [3]string{"a", "b", "c"},
			"slice":   []string{"a", "b", "c"},
			"map": map[string]interface{}{
				"foo": map[string]interface{}{
					"bar": "baz",
				},
			},
			"float":   1.1,
			"rune":    'a',
			"boolean": true,
		},
	}
	tests := []struct {
		name  string
		query string
		want  map[string]string
	}{
		{
			name:  "field exists and is a string",
			query: "o.fields.string",
			want: map[string]string{
				"o.fields.string": "bar",
			},
		},
		{
			name:  "field exists and is an integer",
			query: "o.fields.integer",
			want: map[string]string{
				"o.fields.integer": "1",
			},
		},
		{
			name:  "field exists and is a float",
			query: "o.fields.float",
			want: map[string]string{
				"o.fields.float": "1.1",
			},
		},
		{
			name:  "field exists and is a rune",
			query: "o.fields.rune",
			want: map[string]string{
				"o.fields.rune": "97",
			},
		},
		{
			name:  "field exists and is a boolean",
			query: "o.fields.boolean",
			want: map[string]string{
				"o.fields.boolean": "true",
			},
		},
		{
			name:  "field exists and is an array",
			query: "o.fields.array[1]",
			want: map[string]string{
				"o.fields.array[1]": "b",
			},
		},
		{
			name:  "field exists and is a slice",
			query: "o.fields.slice[1]",
			want: map[string]string{
				"o.fields.slice[1]": "b",
			},
		},
		{
			name:  "field exists and is a map",
			query: "o.fields.map.foo.bar",
			want: map[string]string{
				"o.fields.map.foo.bar": "baz",
			},
		},
		{
			name:  "field exists and is nil",
			query: "o.fields.nil",
			want: map[string]string{
				"o.fields.nil": "<nil>",
			},
		},
		{
			name:  "error traversing obj",
			query: "o.fields.string.bar",
			want:  nil,
		},
		{
			name:  "field does not exist",
			query: "o.fields.bar",
			want:  nil,
		},
		{
			name:  "intermediate field does not exist",
			query: "o.fields.fake.string",
			want:  nil,
		},
		{
			name:  "intermediate field is null", // happens easily in YAML
			query: "o.fields.nil.foo",
			want:  nil,
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := cr.Resolve(tt.query, unstructuredObjectMap); !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

func TestCELResolver_UnixSeconds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		obj   map[string]any
		query string
		want  map[string]string
	}{
		{
			name:  "parse RFC3339 timestamp",
			obj:   map[string]any{"timestamp": "2024-01-15T10:30:00Z"},
			query: `unixSeconds(o.timestamp)`,
			want:  map[string]string{`unixSeconds(o.timestamp)`: "1.7053146e+09"},
		},
		{
			name:  "parse RFC3339 with timezone",
			obj:   map[string]any{"timestamp": "2024-01-15T12:30:00+02:00"},
			query: `unixSeconds(o.timestamp)`,
			want:  map[string]string{`unixSeconds(o.timestamp)`: "1.7053146e+09"},
		},
		{
			name:  "empty string returns 0",
			obj:   map[string]any{"timestamp": ""},
			query: `unixSeconds(o.timestamp)`,
			want:  map[string]string{`unixSeconds(o.timestamp)`: "0"},
		},
		{
			name:  "invalid timestamp returns error",
			obj:   map[string]any{"timestamp": "not-a-timestamp"},
			query: `unixSeconds(o.timestamp)`,
			want:  nil,
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := cr.Resolve(tt.query, tt.obj); !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

func TestCELResolver_Quantity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		obj   map[string]any
		query string
		want  map[string]string
	}{
		{
			name:  "parse millicores",
			obj:   map[string]any{"cpu": "100m"},
			query: `quantity(o.cpu)`,
			want:  map[string]string{`quantity(o.cpu)`: "0.1"},
		},
		{
			name:  "parse cores",
			obj:   map[string]any{"cpu": "2"},
			query: `quantity(o.cpu)`,
			want:  map[string]string{`quantity(o.cpu)`: "2"},
		},
		{
			name:  "parse memory Ki",
			obj:   map[string]any{"memory": "128Ki"},
			query: `quantity(o.memory)`,
			want:  map[string]string{`quantity(o.memory)`: "131072"},
		},
		{
			name:  "parse memory Gi",
			obj:   map[string]any{"memory": "1Gi"},
			query: `quantity(o.memory)`,
			want:  map[string]string{`quantity(o.memory)`: "1.073741824e+09"},
		},
		{
			name:  "empty string returns 0",
			obj:   map[string]any{"cpu": ""},
			query: `quantity(o.cpu)`,
			want:  map[string]string{`quantity(o.cpu)`: "0"},
		},
		{
			name:  "invalid quantity returns error",
			obj:   map[string]any{"cpu": "not-a-quantity"},
			query: `quantity(o.cpu)`,
			want:  nil,
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := cr.Resolve(tt.query, tt.obj); !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

func TestCELResolver_Now(t *testing.T) {
	t.Parallel()

	resolver := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	t.Run("returns current unix seconds", func(t *testing.T) {
		t.Parallel()

		before := time.Now().Unix()
		got := resolver.Resolve(`now()`, map[string]any{})
		after := time.Now().Unix()

		if len(got) != 1 {
			t.Fatalf("expected 1 result, got %d", len(got))
		}

		for _, v := range got {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("expected numeric result, got %q: %v", v, err)
			}

			// Allow a 5-second slop around the call window — pinning to a
			// calendar date ages badly under clock skew or backdated runners.
			const delta = 5.0
			if f < float64(before)-delta || f > float64(after)+delta {
				t.Errorf("now() = %f, expected within [%d-%g, %d+%g]", f, before, delta, after, delta)
			}
		}
	})

	t.Run("compute duration since transition", func(t *testing.T) {
		t.Parallel()

		got := resolver.Resolve(`now() - unixSeconds(o.timestamp)`, map[string]any{"timestamp": "2024-01-15T10:30:00Z"})
		if len(got) != 1 {
			t.Fatalf("expected 1 result, got %d", len(got))
		}

		for _, v := range got {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatalf("expected numeric result, got %q: %v", v, err)
			}

			// Duration since 2024-01-15 should be positive
			if f <= 0 {
				t.Errorf("expected positive duration, got %f", f)
			}
		}
	})
}

func TestCELResolver_LabelPrefix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		obj   map[string]any
		query string
		want  map[string]string
	}{
		{
			name:  "prefix simple labels",
			obj:   map[string]any{"labels": map[string]any{"app": "test", "env": "prod"}},
			query: `labelPrefix(o.labels, "label_")`,
			want:  map[string]string{"label_app": "test", "label_env": "prod"},
		},
		{
			name:  "sanitize special characters",
			obj:   map[string]any{"labels": map[string]any{"app.kubernetes.io/name": "myapp", "env/type": "prod"}},
			query: `labelPrefix(o.labels, "label_")`,
			want:  map[string]string{"label_app_kubernetes_io_name": "myapp", "label_env_type": "prod"},
		},
		{
			name:  "empty map",
			obj:   map[string]any{"labels": map[string]any{}},
			query: `labelPrefix(o.labels, "label_")`,
			want:  map[string]string{},
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := cr.Resolve(tt.query, tt.obj); !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

// Whole numbers decoded by apimachinery are int64, and must resolve inside a
// map the same way they do inside a list or on their own.
func TestCELResolver_MapScalarTypes(t *testing.T) {
	t.Parallel()

	obj := map[string]interface{}{
		"spec": map[string]interface{}{
			"counts": map[string]interface{}{
				"replicas": int64(3),
				"ready":    uint64(2),
				"tier":     "web",
			},
			"list": []interface{}{int64(7), "x"},
		},
	}
	tests := []struct {
		name  string
		query string
		want  map[string]string
	}{
		{
			name:  "int64 and uint64 inside a map",
			query: "o.spec.counts",
			want: map[string]string{
				"replicas": "3",
				"ready":    "2",
				"tier":     "web",
			},
		},
		{
			name:  "int64 inside a list",
			query: "o.spec.list",
			want: map[string]string{
				"list#0": "7",
				"list#1": "x",
			},
		},
		{
			name:  "int64 on its own",
			query: "o.spec.counts.replicas",
			want: map[string]string{
				"o.spec.counts.replicas": "3",
			},
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := cr.Resolve(tt.query, obj); !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

func TestCELResolver_ListAndMapExpansion(t *testing.T) {
	t.Parallel()

	obj := map[string]interface{}{
		"spec": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "True"},
			},
			"vals":  []interface{}{nil, "a"},
			"holes": map[string]interface{}{"a": nil, "b": "y"},
			"bag": map[string]interface{}{
				"items": []interface{}{"p", "q"},
			},
		},
	}
	tests := []struct {
		name  string
		query string
		want  map[string]string
	}{
		{
			name:  "map call returns a CEL list",
			query: "o.spec.conditions.map(c, c.type)",
			want: map[string]string{
				"conditions#0": "Ready",
			},
		},
		{
			name:  "chained filter and map keep the iterated field as prefix",
			query: `o.spec.conditions.filter(c, c.status == "True").map(c, c.type)`,
			want: map[string]string{
				"conditions#0": "Ready",
			},
		},
		{
			name:  "nil inside a list is dropped by the unsupported arm",
			query: "o.spec.vals",
			want: map[string]string{
				"vals#1": "a",
			},
		},
		{
			name:  "nil inside a map is dropped by the unsupported arm",
			query: "o.spec.holes",
			want: map[string]string{
				"b": "y",
			},
		},
		{
			name:  "list inside a map",
			query: "o.spec.bag",
			want: map[string]string{
				"items#0": "p",
				"items#1": "q",
			},
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := cr.Resolve(tt.query, obj); !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

func TestCELResolver_CancelStopsEvaluation(t *testing.T) {
	t.Parallel()

	items := make([]interface{}, 1000)
	for i := range items {
		items[i] = int64(i)
	}

	obj := map[string]interface{}{"items": items}
	cr := NewCELResolver(klog.NewKlogr(), math.MaxUint64, time.Minute, nil, "test-ns", "test-rmm", "test-family")

	expr, err := cr.Compile("o.items.all(a, o.items.all(b, o.items.all(c, c >= 0)))")
	if err != nil {
		t.Fatalf("Compile unexpected error: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)

	go func() {
		_, _, evalErr := expr.Eval(ctx, obj)
		done <- evalErr
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected a deadline exceeded error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("evaluation kept running after the context was cancelled")
	}
}

func TestCELResolver_Compile(t *testing.T) {
	t.Parallel()

	cr := NewCELResolver(klog.NewKlogr(), 10e5, time.Second, nil, "test-ns", "test-rmm", "test-family")

	expr, err := cr.Compile("o.spec.replicas +")
	if !errors.Is(err, ErrInvalidExpression) {
		t.Errorf("Compile of a bad expression error = %v, want ErrInvalidExpression", err)
	}

	if err != nil && !strings.HasPrefix(err.Error(), "cel: ") {
		t.Errorf("Compile error = %q, want the cel: prefix", err)
	}

	// A nil *celExpression inside a non-nil interface would pass this check and panic in Eval.
	if expr != nil {
		t.Errorf("Compile of a bad expression returned a non-nil Expression %#v", expr)
	}

	if _, err := cr.Compile("o.spec.replicas"); err != nil {
		t.Errorf("Compile unexpected error: %v", err)
	}
}

func TestCELResolver_Traits(t *testing.T) {
	t.Parallel()

	want := ExpressionTraits{
		Traits: Traits{
			ObjectBinding: "o",
			Sanitization:  SanitizationSpec{LabelKeys: true},
			Bounds:        BoundsSpec{Timeout: true, CostLimit: true},
		},
		Lists: true,
		Maps:  true,
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, time.Second, nil, "test-ns", "test-rmm", "test-family")
	if diff := cmp.Diff(want, cr.Traits()); diff != "" {
		t.Errorf("Traits() mismatch (-want +got):\n%s", diff)
	}
}

func TestCELResolver_Eval(t *testing.T) {
	t.Parallel()

	obj := map[string]interface{}{
		"spec": map[string]interface{}{
			"name":     "bar",
			"replicas": 3,
			"ready":    true,
			"owner":    nil,
			"tags":     []interface{}{"a", "b"},
			"ratio":    1.5,
			"bad":      "no such key",
			"props": map[string]interface{}{
				"plain": "x",
				"inner": map[string]interface{}{"k": "v"},
				"items": []interface{}{"1", "2"},
			},
		},
	}
	scalar := func(s string) Value { return Value{Kind: KindScalar, Scalar: s} }
	tests := []struct {
		name      string
		query     string
		want      Value
		wantFound bool
		wantErr   error
		errText   string
	}{
		{name: "string", query: "o.spec.name", want: scalar("bar"), wantFound: true},
		{name: "int", query: "o.spec.replicas", want: scalar("3"), wantFound: true},
		{name: "bool", query: "o.spec.ready", want: scalar("true"), wantFound: true},
		{name: "null", query: "o.spec.owner", want: scalar("<nil>"), wantFound: true},
		{name: "list", query: "o.spec.tags", want: Value{Kind: KindList, List: []Value{scalar("a"), scalar("b")}}, wantFound: true},
		{name: "list from map call", query: "o.spec.tags.map(t, t + '!')", want: Value{Kind: KindList, List: []Value{scalar("a!"), scalar("b!")}}, wantFound: true},
		{
			name:  "nested map",
			query: "o.spec.props",
			want: Value{Kind: KindMap, Map: map[string]Value{
				"plain": scalar("x"),
				"inner": {Kind: KindMap, Map: map[string]Value{"k": scalar("v")}},
				"items": {Kind: KindList, List: []Value{scalar("1"), scalar("2")}},
			}},
			wantFound: true,
		},
		{name: "label prefix map", query: "labelPrefix({'a': 'b'}, 'p_')", want: Value{Kind: KindMap, Map: map[string]Value{"p_a": scalar("b")}}, wantFound: true},
		{name: "missing field", query: "o.spec.missing"},
		{name: "cost limit", query: "o.spec.tags.map(t, o.spec.tags.map(u, t + u))", wantErr: ErrBudgetExceeded},
		// Guards against the text match reaching too far
		{name: "unknown variable stays an error", query: "missing", errText: "no such attribute"},
		// Same error type in cel-go, must stay an error
		{name: "index out of range stays an error", query: "o.spec.tags[5]", errText: "index out of bounds"},
		// A missing map key gives the same "no such key" error, so it also counts as a missing field
		{name: "missing map key", query: "o.spec.props['missing']"},
		{name: "float", query: "o.spec.ratio", want: scalar("1.5"), wantFound: true},
		// has() must not be confused with a missing field
		{name: "has on missing field", query: "has(o.spec.missing)", want: scalar("false"), wantFound: true},
		// A custom function quoting input that contains the missing key text must stay an error
		{name: "custom function error quoting no such key", query: "quantity(o.spec.bad)", errText: "failed to parse quantity"},
		// Nested CEL lists and labelPrefix maps are skipped, as Resolve skips them, leaving a placeholder per item
		{name: "nested CEL list is skipped", query: "o.spec.tags.map(t, [t, t])", want: Value{Kind: KindList, List: []Value{{}, {}}}, wantFound: true},
		{name: "nested labelPrefix map is skipped", query: "o.spec.tags.map(t, labelPrefix({'a': t}, 'p_'))", want: Value{Kind: KindList, List: []Value{{}, {}}}, wantFound: true},
		// A skipped item keeps its position, so later items keep their index
		{name: "skipped item keeps its position", query: "o.spec.tags.map(t, t == 'a' ? null : t)", want: Value{Kind: KindList, List: []Value{{}, scalar("b")}}, wantFound: true},
		{name: "unsupported output type has the cel prefix", query: "bytes('a')", errText: "cel: unsupported output type"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			costLimit := uint64(10e5)
			if test.wantErr != nil {
				costLimit = 1
			}

			cr := NewCELResolver(klog.NewKlogr(), costLimit, time.Second, nil, "test-ns", "test-rmm", "test-family")

			expr, err := cr.Compile(test.query)
			if err != nil {
				t.Fatalf("Compile(%q) unexpected error: %v", test.query, err)
			}

			got, found, err := expr.Eval(t.Context(), obj)
			if test.errText != "" {
				if err == nil || !strings.Contains(err.Error(), test.errText) {
					t.Fatalf("Eval(%q) error = %v, want it to contain %q", test.query, err, test.errText)
				}

				return
			}

			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Eval(%q) error = %v, want %v", test.query, err, test.wantErr)
			}

			if found != test.wantFound {
				t.Errorf("Eval(%q) found = %v, want %v", test.query, found, test.wantFound)
			}

			if diff := cmp.Diff(test.want, got); diff != "" {
				t.Errorf("Eval(%q) mismatch (-want +got):\n%s", test.query, diff)
			}
		})
	}
}

// TestCELResolver_EvalMatchesResolve checks that the entries Eval skips are the ones Resolve skips.
func TestCELResolver_EvalMatchesResolve(t *testing.T) {
	t.Parallel()

	obj := map[string]interface{}{
		"spec": map[string]interface{}{
			"tags": []interface{}{"a", "b"},
		},
	}

	for _, query := range []string{
		"o.spec.tags.map(t, [t, t])",
		"o.spec.tags.map(t, labelPrefix({'a': t}, 'p_'))",
	} {
		cr := NewCELResolver(klog.NewKlogr(), 10e5, time.Second, nil, "test-ns", "test-rmm", "test-family")

		if got := cr.Resolve(query, obj); len(got) != 0 {
			t.Errorf("Resolve(%q) = %v, want no entries", query, got)
		}
	}
}

func TestCELResolver_OptionalTypes(t *testing.T) {
	t.Parallel()

	obj := map[string]any{
		"spec": map[string]any{
			"securityContext": map[string]any{"runAsNonRoot": true},
			"containers": []any{
				map[string]any{
					"name":            "app",
					"image":           "registry.example/team/app:1.2.3",
					"securityContext": map[string]any{"readOnlyRootFilesystem": true},
				},
				map[string]any{
					"name":  "sidecar",
					"image": "registry.example:5000/sidecar",
				},
				map[string]any{
					// Read-only, so only its image decides: the registry's
					// port is not a tag.
					"name":            "tool",
					"image":           "registry.example:5000/tool",
					"securityContext": map[string]any{"readOnlyRootFilesystem": true},
				},
			},
		},
	}

	scalar := func(s string) Value { return Value{Kind: KindScalar, Scalar: s} }

	tests := []struct {
		name  string
		query string
		want  Value
	}{
		{
			name:  "optional field present",
			query: `o.spec.?securityContext.?runAsNonRoot.orValue(false)`,
			want:  scalar("true"),
		},
		{
			name:  "optional field absent falls back",
			query: `o.spec.containers[1].?securityContext.?readOnlyRootFilesystem.orValue(false)`,
			want:  scalar("false"),
		},
		{
			name:  "optional container field falls back to the pod's",
			query: `o.spec.containers[0].?securityContext.?runAsNonRoot.orValue(o.spec.?securityContext.?runAsNonRoot.orValue(false))`,
			want:  scalar("true"),
		},
		{
			name: "admission-policy style rule over containers",
			query: `o.spec.containers.filter(c,
				!c.?securityContext.?readOnlyRootFilesystem.orValue(false) ||
				!c.image.matches(':[^/]+$')).map(c, c.name)`,
			want: Value{Kind: KindList, List: []Value{scalar("sidecar"), scalar("tool")}},
		},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			expr, err := cr.Compile(tt.query)
			if err != nil {
				t.Fatalf("Compile unexpected error: %v", err)
			}

			got, ok, err := expr.Eval(t.Context(), obj)
			if err != nil || !ok {
				t.Fatalf("Eval = %v, %v, %v", got, ok, err)
			}

			if !cmp.Equal(got, tt.want) {
				t.Errorf("%s", cmp.Diff(got, tt.want))
			}
		})
	}
}

func TestCELResolver_OptionalTypesLeftOut(t *testing.T) {
	t.Parallel()

	// The functions and macros of the optional library's later versions are
	// not available: each query fails without running the traversal, and the
	// error names the left-out operation, so an unrelated failure (a typo in
	// the query) does not pass for it. A macro that is not expanded leaves
	// its variable unbound.
	tests := []struct {
		query   string
		wantErr string
	}{
		{`[optional.of(1)].unwrapOpt()`, "no such overload: unwrapOpt"},
		{`optional.unwrap([optional.of(1)])`, "no such attribute(s): optional"},
		{`[1, 2].first().value()`, "no such overload: first"},
		{`[1, 2].last().value()`, "no such overload: last"},
		{`optional.of(1).optMap(x, x + 1).value()`, "no such attribute(s): x"},
		{`optional.of(o).optFlatMap(x, x.?a).orValue(0)`, "no such attribute(s): x"},
	}

	cr := NewCELResolver(klog.NewKlogr(), 10e5, 5*time.Second, nil, "test-ns", "test-rmm", "test-family")

	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()

			expr, err := cr.Compile(tt.query)
			if err != nil {
				t.Fatalf("Compile unexpected error: %v", err)
			}

			got, ok, err := expr.Eval(t.Context(), map[string]any{"a": int64(2)})
			if err == nil || ok {
				t.Fatalf("Eval = %v, %v, %v; want an error", got, ok, err)
			}

			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Eval error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}
