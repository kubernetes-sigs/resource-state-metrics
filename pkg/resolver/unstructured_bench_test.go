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
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
)

// BenchmarkUnstructuredEval measures evaluating a field path that is compiled
// once, on a representative resource object, including a missing field.
func BenchmarkUnstructuredEval(b *testing.B) {
	ctx := context.Background()
	obj := celBenchObject(0)
	resolver := NewUnstructuredResolver(logr.Discard())

	for _, testCase := range []struct {
		name      string
		expr      string
		want      Value
		wantFound bool
	}{
		{name: "field", expr: "spec.replicas", want: Value{Kind: KindScalar, Scalar: "3"}, wantFound: true},
		{name: "missing", expr: "status.unavailableReplicas", want: Value{}, wantFound: false},
	} {
		b.Run(testCase.name, func(b *testing.B) {
			expr, err := resolver.Compile(testCase.expr)
			if err != nil {
				b.Fatalf("Compile(%q) error = %v", testCase.expr, err)
			}

			got, found, err := expr.Eval(ctx, obj)
			if err != nil || found != testCase.wantFound || !cmp.Equal(got, testCase.want) {
				b.Fatalf("Eval(%q) = %#v, %t, %v; want %#v, %t, nil", testCase.expr, got, found, err, testCase.want, testCase.wantFound)
			}

			b.ReportAllocs()

			for b.Loop() {
				got, found, err = expr.Eval(ctx, obj)
			}

			if err != nil || found != testCase.wantFound || !cmp.Equal(got, testCase.want) {
				b.Fatalf("Eval(%q) = %#v, %t, %v; want %#v, %t, nil", testCase.expr, got, found, err, testCase.want, testCase.wantFound)
			}
		})
	}
}
