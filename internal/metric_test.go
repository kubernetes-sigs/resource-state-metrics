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
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestWriteMetricTo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		resolvedLabelKeys   []string
		resolvedLabelValues []string
		expected            string
	}{
		{
			name:                "empty label keys and values",
			resolvedLabelKeys:   []string{},
			resolvedLabelValues: []string{},
			expected:            "{group=\"group\",version=\"version\",kind=\"kind\",name=\"test-name\",namespace=\"\"} 42\n",
		},
		{
			name:                "multiple label keys and values",
			resolvedLabelKeys:   []string{"key1", "key2"},
			resolvedLabelValues: []string{"value1", "value2"},
			expected:            "{key1=\"value1\",key2=\"value2\",group=\"group\",version=\"version\",kind=\"kind\",name=\"test-name\",namespace=\"\"} 42\n",
		},
		{
			name:                "escaped label values",
			resolvedLabelKeys:   []string{"key1"},
			resolvedLabelValues: []string{"value1\nvalue2"},
			expected:            "{key1=\"value1\\nvalue2\",group=\"group\",version=\"version\",kind=\"kind\",name=\"test-name\",namespace=\"\"} 42\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var writer strings.Builder
			if err := writeMetricTo(&writer, "group", "version", "kind", "", "test-name", "42", tt.resolvedLabelKeys, tt.resolvedLabelValues, MetricKindDefault); err != nil {
				t.Fatal(err)
			}

			if got := writer.String(); got != tt.expected {
				t.Errorf("%s", cmp.Diff(got, tt.expected))
			}
		})
	}
}

func TestWriteValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value    string
		expected string
	}{
		{value: "1", expected: " 1\n"},
		{value: "0", expected: " 0\n"},
		{value: "-1", expected: " -1\n"},
		{value: "0.5", expected: " 0.5\n"},
		// %f printed these two as 0.000000 and 3.141593.
		{value: "0.0000001", expected: " 1e-07\n"},
		{value: "3.14159265358979", expected: " 3.14159265358979\n"},
		{value: "1765269234.25", expected: " 1.76526923425e+09\n"},
		{value: "+Inf", expected: " +Inf\n"},
		{value: "-Inf", expected: " -Inf\n"},
		{value: "NaN", expected: " NaN\n"},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Parallel()

			var writer strings.Builder
			if err := writeValue(&writer, tt.value, MetricKindDefault); err != nil {
				t.Fatal(err)
			}

			if got := writer.String(); got != tt.expected {
				t.Errorf("writeValue(%q) = %q, want %q", tt.value, got, tt.expected)
			}

			// Every value must parse back to the same float.
			want, _ := strconv.ParseFloat(tt.value, 64)

			back, err := strconv.ParseFloat(strings.TrimSpace(writer.String()), 64)
			if err != nil || (back != want && !(math.IsNaN(back) && math.IsNaN(want))) {
				t.Errorf("writeValue(%q) = %q, does not round-trip: %v", tt.value, writer.String(), err)
			}
		})
	}
}

// TestCreatedSampleValue checks that the _created sample, which is written without writeValue, uses the same number
// format as every other sample. The golden-rule tests compare values numerically, so they would not notice.
func TestCreatedSampleValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		createdAt time.Time
		expected  string
	}{
		{createdAt: time.Unix(0, 0), expected: "kube_customresource_f_created 0"},
		{createdAt: time.Unix(1765269234, 250000000), expected: "kube_customresource_f_created 1.76526923425e+09"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			t.Parallel()

			var writer strings.Builder

			generatePeripheralMetric(&writer, "f_total", MetricKindCounter, tt.createdAt)

			if got := writer.String(); !strings.HasSuffix(got, "\n"+tt.expected) {
				t.Errorf("_created sample = %q, want it to end with %q", got, tt.expected)
			}
		})
	}
}
