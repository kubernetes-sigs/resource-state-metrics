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
	"testing"
)

func TestCardinalityTracker_UpdateDeleteAndTotals(t *testing.T) {
	t.Parallel()

	tracker := NewCardinalityTracker(100, 0.8)
	tracker.SetFamilyThreshold("foo", 50)

	if got := tracker.GetStoreThreshold(); got != 100 {
		t.Fatalf("GetStoreThreshold() = %d, want 100", got)
	}

	if got := tracker.GetFamilyThreshold("foo"); got != 50 {
		t.Fatalf("GetFamilyThreshold(foo) = %d, want 50", got)
	}

	tracker.Update("uid-1", map[string]int64{"foo": 3, "bar": 2})
	tracker.Update("uid-2", map[string]int64{"foo": 1})

	if got := tracker.GetStoreTotal(); got != 6 {
		t.Fatalf("GetStoreTotal() = %d, want 6", got)
	}

	if got := tracker.GetFamilyCardinality("foo"); got != 4 {
		t.Fatalf("GetFamilyCardinality(foo) = %d, want 4", got)
	}

	all := tracker.GetAllFamilyCardinalities()
	if all["foo"] != 4 || all["bar"] != 2 {
		t.Fatalf("GetAllFamilyCardinalities() = %#v, want foo=4 bar=2", all)
	}

	// Update replaces prior counts for the same UID.
	tracker.Update("uid-1", map[string]int64{"foo": 1})

	if got := tracker.GetStoreTotal(); got != 2 {
		t.Fatalf("GetStoreTotal() after replace = %d, want 2", got)
	}

	tracker.Delete("uid-2")

	if got := tracker.GetStoreTotal(); got != 1 {
		t.Fatalf("GetStoreTotal() after delete = %d, want 1", got)
	}

	if got := tracker.GetFamilyCardinality("foo"); got != 1 {
		t.Fatalf("GetFamilyCardinality(foo) after delete = %d, want 1", got)
	}

	tracker.Reset()

	if got := tracker.GetStoreTotal(); got != 0 {
		t.Fatalf("GetStoreTotal() after reset = %d, want 0", got)
	}
}

func TestCardinalityTracker_CheckThresholds(t *testing.T) {
	t.Parallel()

	// High store threshold so family-only cases do not also trip store warnings.
	tracker := NewCardinalityTracker(1000, 0.8)
	tracker.SetFamilyThreshold("foo", 10)

	// Below warning ratio: no violations.
	tracker.Update("uid-1", map[string]int64{"foo": 7})

	if violations := tracker.CheckThresholds(); len(violations) != 0 {
		t.Fatalf("CheckThresholds() below warning = %#v, want none", violations)
	}

	// Warning band for family (>= 0.8, <= 1.0).
	tracker.Update("uid-1", map[string]int64{"foo": 8})

	violations := tracker.CheckThresholds()
	if len(violations) != 1 || violations[0].Severity != SeverityWarning || violations[0].Level != ThresholdLevelFamily {
		t.Fatalf("CheckThresholds() warning = %#v", violations)
	}

	if tracker.IsFamilyCutoff("foo") {
		t.Fatal("family should not be cut off in warning band")
	}

	// Family cutoff (> 100%).
	tracker.Update("uid-1", map[string]int64{"foo": 11})

	violations = tracker.CheckThresholds()
	if len(violations) != 1 || violations[0].Severity != SeverityCutoff {
		t.Fatalf("CheckThresholds() family cutoff = %#v", violations)
	}

	if !tracker.IsFamilyCutoff("foo") {
		t.Fatal("family should be cut off after exceeding threshold")
	}

	cutoffs := tracker.GetCutoffFamilies()
	if len(cutoffs) != 1 || cutoffs[0] != "foo" {
		t.Fatalf("GetCutoffFamilies() = %#v, want [foo]", cutoffs)
	}

	// Store-level cutoff marks all families.
	tracker = NewCardinalityTracker(10, 0.8)
	tracker.SetFamilyThreshold("foo", 1000)
	tracker.Update("uid-1", map[string]int64{"foo": 5, "bar": 6})

	violations = tracker.CheckThresholds()
	if len(violations) != 1 || violations[0].Level != ThresholdLevelStore || violations[0].Severity != SeverityCutoff {
		t.Fatalf("CheckThresholds() store cutoff = %#v", violations)
	}

	if !tracker.IsFamilyCutoff("foo") || !tracker.IsFamilyCutoff("bar") {
		t.Fatal("store cutoff should mark all families")
	}

	tracker.SetFamilyCutoff("foo", false)

	if tracker.IsFamilyCutoff("foo") {
		t.Fatal("SetFamilyCutoff(false) should clear cutoff")
	}

	thresholds := tracker.GetAllFamilyThresholds()
	if thresholds["foo"] != 1000 {
		t.Fatalf("GetAllFamilyThresholds() = %#v", thresholds)
	}
}
