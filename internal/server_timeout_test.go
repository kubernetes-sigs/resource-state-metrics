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
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func newTimeoutTestMainServer(stores *sync.Map) *http.Server {
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "test_http_request_duration_seconds",
		Help: "Test histogram for main server request durations.",
	}, []string{"method", "code"})

	return newMainServer("127.0.0.1:0", "", stores, duration).build(
		context.Background(),
		fake.NewSimpleClientset(),
		prometheus.NewRegistry(),
	)
}

func TestServers_WriteTimeout(t *testing.T) {
	t.Parallel()

	self := newSelfServer("127.0.0.1:0").build(context.Background(), fake.NewSimpleClientset(), prometheus.NewRegistry())
	if self == nil {
		t.Fatal("selfServer.build returned nil")
	}

	for name, srv := range map[string]*http.Server{"main": newTimeoutTestMainServer(&sync.Map{}), "self": self} {
		if srv.WriteTimeout != writeTimeout {
			t.Errorf("%s server WriteTimeout = %v, want %v", name, srv.WriteTimeout, writeTimeout)
		}
	}
}

// TestMainServer_StalledClientReleasesStore checks that a client which stops reading a scrape cannot hold a store's
// read lock, and so block its updates, beyond the server's WriteTimeout.
func TestMainServer_StalledClientReleasesStore(t *testing.T) {
	t.Parallel()

	// Far more than the socket buffers hold, so writing the response blocks on the client.
	store := &StoreType{
		headers: []string{"# TYPE big gauge"},
		metrics: map[types.UID][]string{"u": {strings.Repeat("big 1\n", 4<<20)}},
	}

	var stores sync.Map

	stores.Store("stores", []*StoreType{store})

	srv := newTimeoutTestMainServer(&stores)
	srv.WriteTimeout = 200 * time.Millisecond

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = srv.Serve(listener) }()

	t.Cleanup(func() { _ = srv.Close() })

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	// Request the metrics, then never read the response.
	if _, err := conn.Write([]byte("GET /metrics HTTP/1.1\r\nHost: test\r\nAccept: text/plain\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	// Wait until the handler holds the store's read lock.
	for deadline := time.Now().Add(5 * time.Second); store.mutex.TryLock(); {
		store.mutex.Unlock()

		if time.Now().After(deadline) {
			t.Fatal("the scrape never took the store's read lock")
		}

		time.Sleep(10 * time.Millisecond)
	}

	locked := make(chan struct{})

	go func() {
		// Taking the write lock is what a store update does.
		store.mutex.Lock()
		defer store.mutex.Unlock()

		close(locked)
	}()

	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled client still blocks the store's updates long after the WriteTimeout")
	}
}
