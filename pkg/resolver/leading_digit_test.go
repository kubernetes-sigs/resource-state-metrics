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
	"fmt"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"k8s.io/klog/v2"
)

// TestLeadingDigitLabelPrefix catches digit loss before the wrapper sees keys.
func TestLeadingDigitLabelPrefix(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"", "label_"} {
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()

			obj := map[string]any{"labels": map[string]any{"9invalid": "x", "123foo": "y", "9": "z", "envType": "prod"}}
			want := map[string]string{prefix + "_9invalid": "x", prefix + "_123foo": "y", prefix + "_9": "z", prefix + "envType": "prod"}
			cel := NewCELResolver(klog.NewKlogr(), 100000, time.Second, nil, "ns", "rmm", "family")

			gotCEL := cel.Resolve(fmt.Sprintf("labelPrefix(o.labels, %q)", prefix), obj)
			if diff := cmp.Diff(want, gotCEL); diff != "" {
				t.Errorf("CEL labels (-want +got):\n%s", diff)
			}

			script := fmt.Sprintf(`families = [family(name="test", help="test", kind="gauge", samples=[metric(labels=label_prefix(obj["labels"], %q), value=1.0)])]`, prefix)
			star := NewStarlarkResolver(klog.NewKlogr(), script, time.Second, 100000)

			families, err := star.Resolve(obj)
			if err != nil {
				t.Fatal(err)
			}

			if len(families) != 1 || len(families[0].Samples) != 1 {
				t.Fatalf("expected one sample, got %+v", families)
			}

			if diff := cmp.Diff(want, families[0].Samples[0].Labels); diff != "" {
				t.Errorf("Starlark labels (-want +got):\n%s", diff)
			}
		})
	}
}
