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

/*
This test validates that deleting a ResourceMetricsMonitor tears down its
stores end-to-end: its series must stop being served on the main metrics
endpoint, and its resources_monitored_info telemetry gauge must be cleaned
up. This can't be expressed as a tests/golden/*.yaml rule, since golden rules
describe a single static input/output pair, not a create-then-delete
sequence.
*/

package tests

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubernetes-sigs/resource-state-metrics/pkg/apis/resourcestatemetrics/v1alpha1"
	"github.com/kubernetes-sigs/resource-state-metrics/tests/framework"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
)

// TestResourceMetricsMonitorDeletion verifies that deleting an RMM removes
// its series from the main metrics endpoint and cleans up its
// resources_monitored_info telemetry gauge.
func TestResourceMetricsMonitorDeletion(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	const (
		namespace  = "default"
		name       = "delete-teardown-test"
		familyName = "rmm_delete_teardown_test"
	)

	rmm := &v1alpha1.ResourceMetricsMonitor{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "resource-state-metrics.instrumentation.k8s-sigs.io/v1alpha1",
			Kind:       "ResourceMetricsMonitor",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       uuid.NewUUID(),
		},
		Spec: v1alpha1.ResourceMetricsMonitorSpec{
			Configuration: v1alpha1.Configuration{
				Stores: []v1alpha1.Store{
					{
						Group:    "samplecontroller.k8s.io",
						Version:  "v1beta1",
						Kind:     "Bar",
						Resource: "bars",
						Resolver: v1alpha1.ResolverTypeUnstructured,
						Families: []v1alpha1.Family{
							{
								Name: familyName,
								Help: "Test metric verifying store teardown on RMM deletion.",
								Metrics: []v1alpha1.Metric{
									{
										Labels: []v1alpha1.Label{
											{Name: "name", Value: "metadata.name"},
										},
										Value: "1",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	f := framework.NewInforming(ctx, rmm)

	if err := applyCRDManifests(ctx, t, f); err != nil {
		t.Fatalf("Failed to apply CRD manifests: %v", err)
	}

	gvrToKindListMap := make(map[schema.GroupVersionResource]string)
	indexedCRDs := f.GetIndexedCRDs()

	for _, crd := range indexedCRDs {
		for _, version := range crd.Spec.Versions {
			gv := schema.GroupVersion{Group: crd.Spec.Group, Version: version.Name}

			f.AddToScheme(func(scheme *runtime.Scheme) {
				scheme.AddKnownTypes(gv, &unstructured.Unstructured{}, &unstructured.UnstructuredList{})
			})

			gvr := schema.GroupVersionResource{
				Group:    crd.Spec.Group,
				Version:  version.Name,
				Resource: crd.Spec.Names.Plural,
			}
			gvrToKindListMap[gvr] = crd.Spec.Names.Kind + "List"
		}
	}

	f.WithDynamicClient(gvrToKindListMap)

	if err := applyCRManifests(ctx, t, f); err != nil {
		t.Fatalf("Failed to apply CR manifests: %v", err)
	}

	if err := f.Start(ctx, 1); err != nil {
		t.Fatalf("Failed to start controller: %v", err)
	}

	waitForMetrics(ctx, t, f.FetchMainMetrics, familyName, true)

	// Anchored on the metric name so it can't accidentally match an unrelated
	// series that happens to share the same namespace/name label values (e.g.
	// events_processed_total, which is a historical counter and is expected
	// to persist after deletion).
	resourcesMonitoredSeries := fmt.Sprintf("resource_state_metrics_resources_monitored_info{name=%q,namespace=%q}", name, namespace)

	waitForMetrics(ctx, t, f.FetchTelemetryMetrics, resourcesMonitoredSeries, true)

	// Through the RSM client, not f.DeleteRMM, which deletes through the dynamic client the RSM informer doesn't watch.
	if err := f.RSMClient.ResourceStateMetricsV1alpha1().ResourceMetricsMonitors(namespace).
		Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("Failed to delete RMM: %v", err)
	}

	waitForMetrics(ctx, t, f.FetchMainMetrics, familyName, false)
	waitForMetrics(ctx, t, f.FetchTelemetryMetrics, resourcesMonitoredSeries, false)
}

// waitForMetrics polls a metrics endpoint until it contains needle, or no longer does when present is false, and fails
// the test on timeout.
func waitForMetrics(ctx context.Context, t *testing.T, fetch func(context.Context) (string, error), needle string, present bool) {
	t.Helper()

	var lastOutput string

	err := wait.PollUntilContextTimeout(ctx, framework.ShortTimeInterval, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		output, err := fetch(ctx)
		if err != nil {
			return false, err
		}

		lastOutput = output

		return strings.Contains(output, needle) == present, nil
	})
	if err != nil {
		t.Fatalf("Waiting for %q to be present=%t in metrics: %v. Last output:\n%s", needle, present, err, lastOutput)
	}
}
