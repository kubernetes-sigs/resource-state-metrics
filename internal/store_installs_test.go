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
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// build stands in for one configurer.build: its stores and whether its reflectors were stopped.
type build struct {
	stores    []*StoreType
	cancelled bool
}

func newBuild() *build {
	return &build{stores: []*StoreType{{}}}
}

func (b *build) cancel() {
	b.cancelled = true
}

// served returns the stores installed for uid.
func served(t *testing.T, stores *sync.Map, uid types.UID) []*StoreType {
	t.Helper()

	value, ok := stores.Load(uid)
	if !ok {
		return nil
	}

	list, ok := value.([]*StoreType)
	if !ok {
		t.Fatalf("stores for %s are a %T, want []*StoreType", uid, value)
	}

	return list
}

func TestStoreInstalls_olderGenerationFinishingLastIsDiscarded(t *testing.T) {
	t.Parallel()

	var stores sync.Map

	installs := newStoreInstalls()
	newer, older := newBuild(), newBuild()

	if !installs.install(&stores, "uid", 2, newer.stores, newer.cancel) {
		t.Fatal("install(generation 2) = false, want true")
	}

	if installs.install(&stores, "uid", 1, older.stores, older.cancel) {
		t.Error("install(generation 1) after generation 2 = true, want false")
	}

	if got := served(t, &stores, "uid"); len(got) != 1 || got[0] != newer.stores[0] {
		t.Error("served stores are not the generation 2 build")
	}

	if newer.cancelled {
		t.Error("the installed generation 2 build was stopped")
	}

	if !older.cancelled {
		t.Error("the discarded generation 1 build was not stopped")
	}
}

func TestStoreInstalls_newerGenerationReplacesAndStopsTheOlder(t *testing.T) {
	t.Parallel()

	var stores sync.Map

	installs := newStoreInstalls()
	older, newer := newBuild(), newBuild()

	installs.install(&stores, "uid", 1, older.stores, older.cancel)

	if !installs.install(&stores, "uid", 2, newer.stores, newer.cancel) {
		t.Fatal("install(generation 2) after generation 1 = false, want true")
	}

	if got := served(t, &stores, "uid"); len(got) != 1 || got[0] != newer.stores[0] {
		t.Error("served stores are not the generation 2 build")
	}

	if !older.cancelled || newer.cancelled {
		t.Errorf("stopped: generation 1 = %v, generation 2 = %v, want true, false", older.cancelled, newer.cancelled)
	}
}

func TestStoreInstalls_sameGenerationLaterBuildWins(t *testing.T) {
	t.Parallel()

	var stores sync.Map

	installs := newStoreInstalls()
	first, second := newBuild(), newBuild()

	installs.install(&stores, "uid", 1, first.stores, first.cancel)

	if !installs.install(&stores, "uid", 1, second.stores, second.cancel) {
		t.Fatal("second install(generation 1) = false, want true")
	}

	if got := served(t, &stores, "uid"); len(got) != 1 || got[0] != second.stores[0] {
		t.Error("served stores are not the second build")
	}

	if !first.cancelled || second.cancelled {
		t.Errorf("stopped: first = %v, second = %v, want true, false", first.cancelled, second.cancelled)
	}
}

func TestStoreInstalls_buildFinishingAfterDeleteIsDiscarded(t *testing.T) {
	t.Parallel()

	var stores sync.Map

	installs := newStoreInstalls()
	installed, late := newBuild(), newBuild()

	installs.install(&stores, "uid", 1, installed.stores, installed.cancel)
	installs.remove(&stores, "uid")

	if !installed.cancelled {
		t.Error("remove did not stop the installed build")
	}

	if installs.install(&stores, "uid", 2, late.stores, late.cancel) {
		t.Error("install after remove = true, want false")
	}

	if got := served(t, &stores, "uid"); got != nil {
		t.Error("stores are served for a deleted monitor")
	}

	if !late.cancelled {
		t.Error("the build that finished after the delete was not stopped")
	}
}

func TestStoreInstalls_deletedMonitorIsForgottenAfterTTL(t *testing.T) {
	t.Parallel()

	var stores sync.Map

	now := time.Now()
	installs := newStoreInstalls()
	installs.now = func() time.Time { return now }

	installs.remove(&stores, "uid")

	now = now.Add(deletedMonitorTTL + time.Second)

	installs.remove(&stores, "other")

	if _, ok := installs.entries["uid"]; ok {
		t.Error("deleted monitor is still remembered after deletedMonitorTTL")
	}
}

// A worker that built from an older spec and finishes last must not replace the stores of the newer spec.
func TestController_olderSpecFinishingLastIsNotServed(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	controller, watches := newTestController(t, newFooMonitor(1, "v1"))

	emitDone := make(chan struct{})
	close(emitDone)

	// The update (generation 2) is processed first, the add (generation 1) finishes after it.
	if err := controller.processAddOrUpdate(ctx, &controller.stores, "updateEvent", newFooMonitor(2, "v2"), emitDone); err != nil {
		t.Fatalf("processAddOrUpdate (generation 2): %v", err)
	}

	waitForWatches(t, watches, 1)

	if err := controller.processAddOrUpdate(ctx, &controller.stores, "addEvent", newFooMonitor(1, "v1"), emitDone); err != nil {
		t.Fatalf("processAddOrUpdate (generation 1): %v", err)
	}

	got := served(t, &controller.stores, "rmm-uid")
	if len(got) != 1 || len(got[0].Families) != 1 {
		t.Fatalf("served %d stores, want 1 store with 1 family", len(got))
	}

	if help := got[0].Families[0].Help; help != "v2" {
		t.Errorf("served stores were built from the spec with help %q, want %q", help, "v2")
	}

	if open := waitForOpenWatches(watches, 1); open != 1 {
		t.Errorf("%d open watches, want 1 (the discarded build must not keep watching)", open)
	}
}
