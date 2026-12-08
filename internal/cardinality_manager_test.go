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

import "testing"

func TestGlobalCardinalityManager_UpdateDeleteAndGetters(t *testing.T) {
	t.Parallel()

	manager := NewGlobalCardinalityManager(100, 50, 0.8)

	assertEqual(t, "GetGlobalThreshold()", manager.GetGlobalThreshold(), int64(100))
	assertEqual(t, "GetResourceDefaultThreshold()", manager.GetResourceDefaultThreshold(), int64(50))
	assertEqual(t, "GetWarningRatio()", manager.GetWarningRatio(), 0.8)

	manager.UpdateResource("rmm-1", 10)
	manager.UpdateResource("rmm-2", 15)

	assertEqual(t, "GetGlobalTotal()", manager.GetGlobalTotal(), int64(25))
	assertEqual(t, "GetResourceCardinality(rmm-1)", manager.GetResourceCardinality("rmm-1"), int64(10))

	manager.UpdateResource("rmm-1", 20)

	assertEqual(t, "GetGlobalTotal() after replace", manager.GetGlobalTotal(), int64(35))

	all := manager.GetAllResourceCardinalities()
	assertEqual(t, "GetAllResourceCardinalities()[rmm-1]", all["rmm-1"], int64(20))
	assertEqual(t, "GetAllResourceCardinalities()[rmm-2]", all["rmm-2"], int64(15))

	manager.SetResourceCutoff("rmm-2", true)
	manager.DeleteResource("rmm-2")

	assertEqual(t, "GetGlobalTotal() after delete", manager.GetGlobalTotal(), int64(20))
	_, ok := manager.GetAllResourceCardinalities()["rmm-2"]
	assertEqual(t, "deleted resource still present", ok, false)
	assertEqual(t, "IsResourceCutoff(rmm-2) after delete", manager.IsResourceCutoff("rmm-2"), false)
}

// resourceViolation is the violation CheckThresholds reports for one resource.
func resourceViolation(current, threshold int64, severity ViolationSeverity) ThresholdViolation {
	return ThresholdViolation{Level: ThresholdLevelResource, Name: "resource", Current: current, Threshold: threshold, Severity: severity}
}

// globalViolation is the violation CheckThresholds reports for the global total.
func globalViolation(current, threshold int64, severity ViolationSeverity) ThresholdViolation {
	return ThresholdViolation{Level: ThresholdLevelGlobal, Name: "global", Current: current, Threshold: threshold, Severity: severity}
}

func TestGlobalCardinalityManager_CheckThresholds(t *testing.T) {
	t.Parallel()

	// High global threshold so resource-only cases stay isolated.
	manager := NewGlobalCardinalityManager(1000, 10, 0.8)

	manager.UpdateResource("rmm-1", 7)
	assertEqual(t, "len(CheckThresholds()) below warning", len(manager.CheckThresholds("rmm-1", 0)), 0)

	manager.UpdateResource("rmm-1", 8)
	wantViolation(t, manager.CheckThresholds("rmm-1", 0), resourceViolation(8, 10, SeverityWarning))
	assertEqual(t, "IsResourceCutoff(rmm-1)", manager.IsResourceCutoff("rmm-1"), false)

	// Exactly 100% is still a warning. Cutoff starts only above the threshold.
	manager.UpdateResource("rmm-1", 10)
	wantViolation(t, manager.CheckThresholds("rmm-1", 0), resourceViolation(10, 10, SeverityWarning))
	assertEqual(t, "IsResourceCutoff(rmm-1) at threshold", manager.IsResourceCutoff("rmm-1"), false)

	manager.UpdateResource("rmm-1", 11)
	wantViolation(t, manager.CheckThresholds("rmm-1", 0), resourceViolation(11, 10, SeverityCutoff))
	assertEqual(t, "IsResourceCutoff(rmm-1)", manager.IsResourceCutoff("rmm-1"), true)

	// Per-resource override threshold.
	manager.UpdateResource("rmm-1", 5)
	wantViolation(t, manager.CheckThresholds("rmm-1", 4), resourceViolation(5, 4, SeverityCutoff))
}

func TestGlobalCardinalityManager_GlobalWarning(t *testing.T) {
	t.Parallel()

	manager := NewGlobalCardinalityManager(10, 100, 0.8)

	for _, total := range []int64{8, 10} {
		manager.UpdateResource("rmm-1", total)

		wantViolation(t, manager.CheckThresholds("rmm-1", 0), globalViolation(total, 10, SeverityWarning))
		assertEqual(t, "IsResourceCutoff(rmm-1)", manager.IsResourceCutoff("rmm-1"), false)
	}
}

func TestGlobalCardinalityManager_GlobalCutoffMarksAllResources(t *testing.T) {
	t.Parallel()

	manager := NewGlobalCardinalityManager(10, 1000, 0.8)
	manager.UpdateResource("rmm-1", 6)
	manager.UpdateResource("rmm-2", 5)

	wantViolation(t, manager.CheckThresholds("rmm-1", 0), globalViolation(11, 10, SeverityCutoff))
	assertEqual(t, "IsResourceCutoff(rmm-1)", manager.IsResourceCutoff("rmm-1"), true)
	assertEqual(t, "IsResourceCutoff(rmm-2)", manager.IsResourceCutoff("rmm-2"), true)

	manager.SetResourceCutoff("rmm-1", false)
	assertEqual(t, "IsResourceCutoff(rmm-1)", manager.IsResourceCutoff("rmm-1"), false)
}
