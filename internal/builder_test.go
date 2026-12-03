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
	"testing"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A label set at several levels takes the value of the most specific one: metric over family over store.
func TestBuildStore_labelPrecedence(t *testing.T) {
	t.Parallel()

	storeLabel := []v1alpha1.Label{{Name: "team", Value: "'store'"}}
	familyLabel := []v1alpha1.Label{{Name: "team", Value: "'family'"}}
	metricLabel := []v1alpha1.Label{{Name: "team", Value: "'metric'"}}

	tests := []struct {
		name         string
		familyLabels []v1alpha1.Label
		metricLabels []v1alpha1.Label
		want         string
	}{
		{name: "store only", want: `team="store"`},
		{name: "family over store", familyLabels: familyLabel, want: `team="family"`},
		{name: "metric over store", metricLabels: metricLabel, want: `team="metric"`},
		{name: "metric over family and store", familyLabels: familyLabel, metricLabels: metricLabel, want: `team="metric"`},
	}

	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			metricLabels := test.metricLabels
			family := &FamilyType{Family: v1alpha1.Family{
				Name:    "f",
				Help:    "h",
				Labels:  test.familyLabels,
				Metrics: []v1alpha1.Metric{{Value: "1", Labels: metricLabels}},
			}}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "PodList"})
			store := buildStore(ctx, client, gvkr{GroupVersionKind: schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, GroupVersionResource: gvr},
				[]*FamilyType{family}, "", "", v1alpha1.ResolverTypeCEL, storeLabel, 0, 0, nil, "ns", "rmm", 0, 0)

			obj := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "p", "namespace": "n"}}}
			got := store.generateMetricsForObject(obj).metrics[0]

			want := `kube_customresource_f{` + test.want + `,group="",version="",kind="",name="p",namespace="n"} 1.000000` + "\n"
			if got != want {
				t.Errorf("got  %q\nwant %q", got, want)
			}

			if len(family.Metrics[0].Labels) != len(metricLabels) {
				t.Errorf("metric labels in the spec changed to %v", family.Metrics[0].Labels)
			}
		})
	}
}
