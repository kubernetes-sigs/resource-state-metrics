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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// deletedMonitorTTL is how long a deleted monitor is remembered, so that a build that was still running when the
// delete was processed can't install its stores afterwards.
const deletedMonitorTTL = 10 * time.Minute

// storeInstalls decides which build of a monitor's stores is served. An add and an update of the same monitor are
// different workqueue items and can be built on two workers at once, so the build that finishes last is not
// necessarily the newest one. Builds are ordered by metadata.generation, which only changes with the spec.
type storeInstalls struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[types.UID]storeInstall
}

// storeInstall is the installed build of one monitor, or a deleted monitor.
type storeInstall struct {
	generation int64
	// cancel stops the reflectors of the installed stores.
	cancel    context.CancelFunc
	deletedAt time.Time
}

func newStoreInstalls() *storeInstalls {
	return &storeInstalls{now: time.Now, entries: map[types.UID]storeInstall{}}
}

// install serves built for the monitor with this UID, unless a newer generation is already installed or the monitor
// was deleted. The replaced build's reflectors are stopped. A build that is not installed has its own reflectors
// stopped through cancel. Equal generations have the same spec, so the later build replaces the earlier one.
func (si *storeInstalls) install(stores *sync.Map, uid types.UID, generation int64, built []*StoreType, cancel context.CancelFunc) bool {
	si.mu.Lock()
	defer si.mu.Unlock()

	si.pruneLocked()

	current, ok := si.entries[uid]
	if ok && (!current.deletedAt.IsZero() || generation < current.generation) {
		cancel()

		return false
	}

	if ok && current.cancel != nil {
		current.cancel()
	}

	si.entries[uid] = storeInstall{generation: generation, cancel: cancel}
	stores.Store(uid, built)

	return true
}

// remove stops the installed build of the monitor with this UID and stops serving its stores.
func (si *storeInstalls) remove(stores *sync.Map, uid types.UID) {
	si.mu.Lock()
	defer si.mu.Unlock()

	si.pruneLocked()

	if current, ok := si.entries[uid]; ok && current.cancel != nil {
		current.cancel()
	}

	si.entries[uid] = storeInstall{deletedAt: si.now()}
	stores.Delete(uid)
}

// pruneLocked forgets deleted monitors once no build that started before the delete can still be running.
func (si *storeInstalls) pruneLocked() {
	now := si.now()

	for uid, entry := range si.entries {
		if !entry.deletedAt.IsZero() && now.Sub(entry.deletedAt) > deletedMonitorTTL {
			delete(si.entries, uid)
		}
	}
}
