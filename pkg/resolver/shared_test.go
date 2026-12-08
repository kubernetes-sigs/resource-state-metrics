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
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"k8s.io/klog/v2"
)

// sharedObject is the object every shared case runs against.
var sharedObject = map[string]any{
	"metadata": map[string]any{
		"labels": map[string]any{"foo": "1", "bar": "2"},
	},
	"spec": map[string]any{
		"name": "bar",
		// int64, as Kubernetes decodes whole numbers into unstructured objects.
		"replicas": int64(3),
		"ratio":    1.5,
		"ready":    true,
		"owner":    nil,
		"cpu":      "500m",
		"tags":     []any{"a", "b"},
		"props":    map[string]any{"k": "v"},
	},
}

// sharedCase is one row of the shared resolver table. Each resolver gets its own expression for the row, an empty one
// means the row does not apply to that resolver. For CEL and unstructured, a row that needs lists or maps is skipped,
// and reported as skipped, for a resolver whose traits do not declare them. Starlark has no such traits: there needs
// only picks the shape of the script, a KindMap row becomes the sample's labels (see runStarlark).
type sharedCase struct {
	name         string
	cel          string
	unstructured string
	starlark     string
	needs        Kind
	want         Value
	wantFound    bool
	wantErr      error
	// starlarkWant overrides want for Starlark, whose str() spells booleans and None its own way.
	starlarkWant string
	// starlarkErr marks a row where Starlark fails while the expression resolvers do not. It is a part of the
	// expected Eval error, so a row cannot pass on an unrelated failure.
	starlarkErr string
}

var sharedCases = []sharedCase{
	{
		name: "string", cel: "o.spec.name", unstructured: "spec.name", starlark: `obj["spec"]["name"]`,
		want: scalarOf("bar"), wantFound: true,
	},
	{
		name: "int", cel: "o.spec.replicas", unstructured: "spec.replicas", starlark: `obj["spec"]["replicas"]`,
		want: scalarOf("3"), wantFound: true,
	},
	{
		name: "float", cel: "o.spec.ratio", unstructured: "spec.ratio", starlark: `obj["spec"]["ratio"]`,
		want: scalarOf("1.5"), wantFound: true,
	},
	{
		name: "bool", cel: "o.spec.ready", unstructured: "spec.ready", starlark: `obj["spec"]["ready"]`,
		want: scalarOf("true"), wantFound: true, starlarkWant: "True",
	},
	{
		name: "null", cel: "o.spec.owner", unstructured: "spec.owner", starlark: `obj["spec"]["owner"]`,
		want: scalarOf("<nil>"), wantFound: true, starlarkWant: "None",
	},
	{
		name: "missing field", cel: "o.spec.missing", unstructured: "spec.missing", starlark: `obj["spec"]["missing"]`,
		starlarkErr: `key "missing" not in dict`,
	},
	{
		name: "list", cel: "o.spec.tags", needs: KindList,
		want: Value{Kind: KindList, List: []Value{scalarOf("a"), scalarOf("b")}}, wantFound: true,
	},
	{
		name: "map", cel: "o.spec.props", needs: KindMap,
		want: Value{Kind: KindMap, Map: map[string]Value{"k": scalarOf("v")}}, wantFound: true,
	},
	{
		name: "label prefix", cel: "labelPrefix(o.metadata.labels, 'l_')", starlark: `label_prefix(obj["metadata"]["labels"], "l_")`, needs: KindMap,
		want: Value{Kind: KindMap, Map: map[string]Value{"l_foo": scalarOf("1"), "l_bar": scalarOf("2")}}, wantFound: true,
	},
	{
		name: "label prefix keeps a leading digit", cel: "labelPrefix({'9x': '1', 'envType': '2'}, '')",
		starlark: `label_prefix({"9x": "1", "envType": "2"}, "")`, needs: KindMap,
		want: Value{Kind: KindMap, Map: map[string]Value{"_9x": scalarOf("1"), "envType": scalarOf("2")}}, wantFound: true,
	},
	{
		name: "label prefix makes a leading digit valid", cel: "labelPrefix({'9x': '1'}, 'l_')",
		starlark: `label_prefix({"9x": "1"}, "l_")`, needs: KindMap,
		want: Value{Kind: KindMap, Map: map[string]Value{"l_9x": scalarOf("1")}}, wantFound: true,
	},
	{
		// Both keys sanitize to _9x. CEL keeps the last key in sorted order and Starlark the last in dict order.
		name: "label prefix collision has a fixed winner", cel: "labelPrefix({'9x': 'a', '_9x': 'b'}, '')",
		starlark: `label_prefix({"9x": "a", "_9x": "b"}, "")`, needs: KindMap,
		want: Value{Kind: KindMap, Map: map[string]Value{"_9x": scalarOf("b")}}, wantFound: true,
	},
	{
		name: "quantity", cel: "quantity(o.spec.cpu)", starlark: `quantity_to_float(obj["spec"]["cpu"])`,
		want: scalarOf("0.5"), wantFound: true,
	},
	{
		// The resolvers differ here today: CEL's quantity() returns 0 for an empty string, while Starlark's
		// quantity_to_float has no such guard and fails the script. The row pins the difference until they agree.
		name: "empty quantity", cel: "quantity('')", starlark: `quantity_to_float("")`,
		want: scalarOf("0"), wantFound: true, starlarkErr: `invalid quantity ""`,
	},
}

func scalarOf(s string) Value {
	return Value{Kind: KindScalar, Scalar: s}
}

func TestSharedCases_CEL(t *testing.T) {
	t.Parallel()

	cr := NewCELResolver(klog.NewKlogr(), 10e5, time.Second, nil, "ns", "rmm", "family")
	traits := cr.Traits()

	for _, row := range sharedCases {
		if row.cel == "" {
			continue
		}

		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			if !declares(traits, row.needs) {
				t.Skipf("CEL traits do not declare the kind %v this row needs", row.needs)
			}

			expr, err := cr.Compile(row.cel)
			if err != nil {
				t.Fatalf("Compile(%q) unexpected error: %v", row.cel, err)
			}

			checkExpression(t, expr, row)
		})
	}
}

func TestSharedCases_Unstructured(t *testing.T) {
	t.Parallel()

	ur := NewUnstructuredResolver(klog.NewKlogr())
	traits := ur.Traits()

	for _, row := range sharedCases {
		if row.unstructured == "" {
			continue
		}

		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			if !declares(traits, row.needs) {
				t.Skipf("unstructured traits do not declare the kind %v this row needs", row.needs)
			}

			expr, err := ur.Compile(row.unstructured)
			if err != nil {
				t.Fatalf("Compile(%q) unexpected error: %v", row.unstructured, err)
			}

			checkExpression(t, expr, row)
		})
	}
}

func TestSharedCases_Starlark(t *testing.T) {
	t.Parallel()

	sr := NewStarlarkResolver(klog.NewKlogr(), "", time.Second, 100000)

	for _, row := range sharedCases {
		if row.starlark == "" {
			continue
		}

		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			got, err := runStarlark(t, sr, row)
			if row.starlarkErr != "" {
				if err == nil || !strings.Contains(err.Error(), row.starlarkErr) {
					t.Fatalf("Eval of %q = %v, %v, want an error containing %q", row.starlark, got, err, row.starlarkErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("Eval of %q unexpected error: %v", row.starlark, err)
			}

			want := starlarkWant(row)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("Starlark %q mismatch (-want +got):\n%s", row.starlark, diff)
			}
		})
	}
}

// checkExpression compares one Eval against the row.
func checkExpression(t *testing.T, expr Expression, row sharedCase) {
	t.Helper()

	got, found, err := expr.Eval(t.Context(), sharedObject)
	if !errors.Is(err, row.wantErr) {
		t.Fatalf("Eval error = %v, want %v", err, row.wantErr)
	}

	if found != row.wantFound {
		t.Errorf("Eval found = %v, want %v", found, row.wantFound)
	}

	if diff := cmp.Diff(row.want, got); diff != "" {
		t.Errorf("Eval mismatch (-want +got):\n%s", diff)
	}
}

// runStarlark puts the row's expression into a script. A map row becomes the sample's labels, anything else becomes
// the text of the single label "v". A script that does not compile or does not give one sample fails the test, so the
// returned error is always the row's own Eval error.
func runStarlark(t *testing.T, sr *StarlarkResolver, row sharedCase) (map[string]string, error) {
	t.Helper()

	labels := fmt.Sprintf(`{"v": str(%s)}`, row.starlark)
	if row.needs == KindMap {
		labels = row.starlark
	}

	script := fmt.Sprintf(`
families = [
    family(name="f", help="h", kind="gauge", samples=[metric(labels=%s, value=1.0)]),
]
`, labels)

	compiled, err := sr.Compile(script)
	if err != nil {
		t.Fatalf("Compile of the script for %q unexpected error: %v", row.starlark, err)
	}

	families, err := compiled.Eval(t.Context(), sharedObject)
	if err != nil {
		return nil, err
	}

	if len(families) != 1 || len(families[0].Samples) != 1 {
		t.Fatalf("Eval of %q gave %v, want one family with one sample", row.starlark, families)
	}

	return families[0].Samples[0].Labels, nil
}

// starlarkWant is the labels map a row expects from Starlark.
func starlarkWant(row sharedCase) map[string]string {
	if row.needs == KindMap {
		want := make(map[string]string, len(row.want.Map))
		for k, v := range row.want.Map {
			want[k] = v.Scalar
		}

		return want
	}

	if row.starlarkWant != "" {
		return map[string]string{"v": row.starlarkWant}
	}

	return map[string]string{"v": row.want.Scalar}
}

// The rows a resolver runs depend on its traits, so a change to them must show up here rather than silently
// dropping rows from the table.
func TestSharedCases_traits(t *testing.T) {
	t.Parallel()

	cel := NewCELResolver(klog.NewKlogr(), 10e5, time.Second, nil, "ns", "rmm", "family").Traits()
	if !cel.Lists || !cel.Maps {
		t.Errorf("CEL traits Lists=%v Maps=%v, want both true", cel.Lists, cel.Maps)
	}

	unstructured := NewUnstructuredResolver(klog.NewKlogr()).Traits()
	if unstructured.Lists || unstructured.Maps {
		t.Errorf("unstructured traits Lists=%v Maps=%v, want both false", unstructured.Lists, unstructured.Maps)
	}
}

// declares reports whether the traits allow the kind a row needs.
func declares(traits ExpressionTraits, needs Kind) bool {
	switch needs {
	case KindList:
		return traits.Lists
	case KindMap:
		return traits.Maps
	case KindScalar, KindInvalid:
		return true
	}

	return true
}

func TestSharedLimits(t *testing.T) {
	t.Parallel()

	t.Run("cel timeout", func(t *testing.T) {
		t.Parallel()

		cr := NewCELResolver(klog.NewKlogr(), math.MaxUint64, time.Minute, nil, "ns", "rmm", "family")

		expr, err := cr.Compile("o.items.all(a, o.items.all(b, o.items.all(c, c >= 0)))")
		if err != nil {
			t.Fatalf("Compile unexpected error: %v", err)
		}

		items := make([]any, 1000)
		for i := range items {
			items[i] = int64(i)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		if _, _, err := expr.Eval(ctx, map[string]any{"items": items}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Eval error = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("cel cost limit", func(t *testing.T) {
		t.Parallel()

		// A plain select costs 3 and the nested comprehension 126, so only the comprehension's loop iterations can
		// exceed this limit.
		cr := NewCELResolver(klog.NewKlogr(), 10, time.Second, nil, "ns", "rmm", "family")

		simple, err := cr.Compile("o.spec.tags")
		if err != nil {
			t.Fatalf("Compile unexpected error: %v", err)
		}

		if _, _, err := simple.Eval(t.Context(), sharedObject); err != nil {
			t.Fatalf("Eval of a plain select under the limit unexpected error: %v", err)
		}

		expr, err := cr.Compile("o.spec.tags.map(a, o.spec.tags.map(b, a + b))")
		if err != nil {
			t.Fatalf("Compile unexpected error: %v", err)
		}

		if _, _, err := expr.Eval(t.Context(), sharedObject); !errors.Is(err, ErrBudgetExceeded) {
			t.Errorf("Eval error = %v, want ErrBudgetExceeded", err)
		}
	})

	t.Run("starlark step limit", func(t *testing.T) {
		t.Parallel()

		sr := NewStarlarkResolver(klog.NewKlogr(), "", time.Second, 100)

		compiled, err := sr.Compile("x = 0\nfor i in range(10000):\n    x = x + 1\nfamilies = []\n")
		if err != nil {
			t.Fatalf("Compile unexpected error: %v", err)
		}

		if _, err := compiled.Eval(t.Context(), sharedObject); !errors.Is(err, ErrBudgetExceeded) {
			t.Errorf("Eval error = %v, want ErrBudgetExceeded", err)
		}
	})

	t.Run("invalid expressions", func(t *testing.T) {
		t.Parallel()

		cr := NewCELResolver(klog.NewKlogr(), 10e5, time.Second, nil, "ns", "rmm", "family")
		if _, err := cr.Compile("o.spec.replicas +"); !errors.Is(err, ErrInvalidExpression) {
			t.Errorf("CEL Compile error = %v, want ErrInvalidExpression", err)
		}

		if _, err := NewUnstructuredResolver(klog.NewKlogr()).Compile("spec..name"); !errors.Is(err, ErrInvalidExpression) {
			t.Errorf("unstructured Compile error = %v, want ErrInvalidExpression", err)
		}

		if _, err := NewStarlarkResolver(klog.NewKlogr(), "", time.Second, 100).Compile("families = ["); !errors.Is(err, ErrInvalidExpression) {
			t.Errorf("Starlark Compile error = %v, want ErrInvalidExpression", err)
		}
	})
}
