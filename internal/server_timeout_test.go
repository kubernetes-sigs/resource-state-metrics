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
	"bufio"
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

// TestServers_Timeouts checks that both servers apply the configured timeouts.
func TestServers_Timeouts(t *testing.T) {
	t.Parallel()

	self := newSelfServer("127.0.0.1:0", testTimeouts).build(context.Background(), fake.NewSimpleClientset(), prometheus.NewRegistry())
	if self == nil {
		t.Fatal("selfServer.build returned nil")
	}

	for name, srv := range map[string]*http.Server{"main": newTestMainServer(&sync.Map{}), "self": self} {
		got := serverTimeouts{read: srv.ReadTimeout, write: srv.WriteTimeout, idle: srv.IdleTimeout}
		if got != testTimeouts {
			t.Errorf("%s server timeouts = %+v, want %+v", name, got, testTimeouts)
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

	srv := newTestMainServer(&stores)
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

	// Request the metrics and read the response header, which the server sends only once the handler writes the body
	// under the store's read lock. Then stop reading, so the rest of the write blocks with the lock held.
	if _, err := conn.Write([]byte("GET /metrics HTTP/1.1\r\nHost: test\r\nAccept: text/plain\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("the scrape never started its response: %v", err)
	}

	// Closing the body drains it, so close the connection first; reading the body here would end the stall.
	t.Cleanup(func() {
		_ = conn.Close()
		_ = response.Body.Close()
	})

	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want %d", response.StatusCode, http.StatusOK)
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
