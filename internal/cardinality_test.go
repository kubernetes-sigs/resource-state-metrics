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

func TestCardinalityTracker_UpdateDeleteAndTotals(t *testing.T) {
	t.Parallel()

	tracker := NewCardinalityTracker(100, 0.8)
	tracker.SetFamilyThreshold("foo", 50)

	assertEqual(t, "GetStoreThreshold()", tracker.GetStoreThreshold(), int64(100))
	assertEqual(t, "GetFamilyThreshold(foo)", tracker.GetFamilyThreshold("foo"), int64(50))

	tracker.Update("uid-1", map[string]int64{"foo": 3, "bar": 2})
	tracker.Update("uid-2", map[string]int64{"foo": 1})

	assertEqual(t, "GetStoreTotal()", tracker.GetStoreTotal(), int64(6))
	assertEqual(t, "GetFamilyCardinality(foo)", tracker.GetFamilyCardinality("foo"), int64(4))

	all := tracker.GetAllFamilyCardinalities()
	assertEqual(t, "GetAllFamilyCardinalities()[foo]", all["foo"], int64(4))
	assertEqual(t, "GetAllFamilyCardinalities()[bar]", all["bar"], int64(2))

	// Update replaces prior counts for the same UID.
	tracker.Update("uid-1", map[string]int64{"foo": 1})

	assertEqual(t, "GetStoreTotal() after replace", tracker.GetStoreTotal(), int64(2))

	tracker.Delete("uid-2")

	assertEqual(t, "GetStoreTotal() after delete", tracker.GetStoreTotal(), int64(1))
	assertEqual(t, "GetFamilyCardinality(foo) after delete", tracker.GetFamilyCardinality("foo"), int64(1))

	tracker.Reset()

	assertEqual(t, "GetStoreTotal() after reset", tracker.GetStoreTotal(), int64(0))
}

func TestCardinalityTracker_CheckThresholds(t *testing.T) {
	t.Parallel()

	// High store threshold so family-only cases do not also trip store warnings.
	tracker := NewCardinalityTracker(1000, 0.8)
	tracker.SetFamilyThreshold("foo", 10)

	// Below warning ratio: no violations.
	tracker.Update("uid-1", map[string]int64{"foo": 7})
	assertEqual(t, "len(CheckThresholds()) below warning", len(tracker.CheckThresholds()), 0)

	// Warning band for family (>= 0.8, <= 1.0).
	tracker.Update("uid-1", map[string]int64{"foo": 8})
	wantViolation(t, tracker.CheckThresholds(), ThresholdLevelFamily, SeverityWarning)
	assertEqual(t, "IsFamilyCutoff(foo)", tracker.IsFamilyCutoff("foo"), false)

	// Exactly 100% is still a warning. Cutoff starts only above the threshold.
	tracker.Update("uid-1", map[string]int64{"foo": 10})
	wantViolation(t, tracker.CheckThresholds(), ThresholdLevelFamily, SeverityWarning)
	assertEqual(t, "IsFamilyCutoff(foo) at threshold", tracker.IsFamilyCutoff("foo"), false)

	// Family cutoff (> 100%).
	tracker.Update("uid-1", map[string]int64{"foo": 11})
	wantViolation(t, tracker.CheckThresholds(), ThresholdLevelFamily, SeverityCutoff)
	assertEqual(t, "IsFamilyCutoff(foo)", tracker.IsFamilyCutoff("foo"), true)

	cutoffs := tracker.GetCutoffFamilies()
	assertEqual(t, "len(GetCutoffFamilies())", len(cutoffs), 1)
	assertEqual(t, "GetCutoffFamilies()[0]", cutoffs[0], "foo")
}

func TestCardinalityTracker_StoreWarning(t *testing.T) {
	t.Parallel()

	tracker := NewCardinalityTracker(10, 0.8)
	tracker.SetFamilyThreshold("foo", 100)

	for _, total := range []int64{8, 10} {
		tracker.Update("uid-1", map[string]int64{"foo": total})

		wantViolation(t, tracker.CheckThresholds(), ThresholdLevelStore, SeverityWarning)
		assertEqual(t, "IsFamilyCutoff(foo)", tracker.IsFamilyCutoff("foo"), false)
	}
}

func TestCardinalityTracker_StoreCutoffMarksAllFamilies(t *testing.T) {
	t.Parallel()

	tracker := NewCardinalityTracker(10, 0.8)
	tracker.SetFamilyThreshold("foo", 1000)
	// empty has no samples of its own. The store total still comes from foo and bar.
	tracker.Update("uid-1", map[string]int64{"foo": 5, "bar": 6, "empty": 0})

	wantViolation(t, tracker.CheckThresholds(), ThresholdLevelStore, SeverityCutoff)
	assertEqual(t, "IsFamilyCutoff(foo)", tracker.IsFamilyCutoff("foo"), true)
	assertEqual(t, "IsFamilyCutoff(bar)", tracker.IsFamilyCutoff("bar"), true)
	assertEqual(t, "IsFamilyCutoff(empty)", tracker.IsFamilyCutoff("empty"), true)

	tracker.SetFamilyCutoff("foo", false)
	assertEqual(t, "IsFamilyCutoff(foo)", tracker.IsFamilyCutoff("foo"), false)

	thresholds := tracker.GetAllFamilyThresholds()
	assertEqual(t, "GetAllFamilyThresholds()[foo]", thresholds["foo"], int64(1000))
}

func assertEqual[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()

	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// wantViolation fails unless violations holds exactly one violation at level with severity, and returns it.
func wantViolation(t *testing.T, violations []ThresholdViolation, level ThresholdLevel, severity ViolationSeverity) ThresholdViolation {
	t.Helper()

	if len(violations) != 1 || violations[0].Level != level || violations[0].Severity != severity {
		t.Fatalf("violations = %#v, want one %s %s violation", violations, level, severity)
	}

	return violations[0]
}
