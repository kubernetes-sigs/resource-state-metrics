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
	"strings"
	"testing"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// TestStarlarkLabels_neverRepeatALabelName checks that the labels a Starlark script gives a sample cannot repeat a
// label name: Prometheus rejects such a sample, and the expression resolvers already avoid it.
func TestStarlarkLabels_neverRepeatALabelName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels string
		want   string
	}{
		{
			name:   "names that writeMetricTo adds are left out",
			labels: `{"name": "x", "namespace": "y", "kind": "z", "app": "a"}`,
			want:   `kube_customresource_test_family{app="a",group="g",version="v1",kind="K",name="o",namespace="ns"} 1`,
		},
		{
			name:   "names that sanitize to the same one: the last unsanitized name wins",
			labels: `{"a-b": "1", "a_b": "2"}`,
			want:   `kube_customresource_test_family{a_b="2",group="g",version="v1",kind="K",name="o",namespace="ns"} 1`,
		},
		{
			name:   "an empty name is left out",
			labels: `{"": "1", "x": "2"}`,
			want:   `kube_customresource_test_family{x="2",group="g",version="v1",kind="K",name="o",namespace="ns"} 1`,
		},
		{
			name:   "a reserved name after sanitizing is left out too",
			labels: `{"Name": "1", "x": "2"}`,
			want:   `kube_customresource_test_family{x="2",group="g",version="v1",kind="K",name="o",namespace="ns"} 1`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Map iteration order is random: repeat, to catch a result that depends on it.
			for range 50 {
				got := exposition(t, starlarkFamily(tt.labels), map[string]any{})

				if !strings.Contains(got, tt.want+"\n") {
					t.Fatalf("exposition = %q, want it to contain %q", got, tt.want)
				}

				parser := expfmt.NewTextParser(model.LegacyValidation)
				if _, err := parser.TextToMetricFamilies(strings.NewReader(got)); err != nil {
					t.Fatalf("Prometheus' text parser rejects the exposition: %v\n%s", err, got)
				}
			}
		})
	}
}
