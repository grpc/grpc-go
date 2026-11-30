/*
 *
 * Copyright 2025 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package xdsclient_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/internal/xds/clients"
	"google.golang.org/grpc/internal/xds/clients/xdsclient/internal/xdsresource"
	"google.golang.org/grpc/status"
)

// fakeUnimplementedStream is a clients.Stream whose first Recv fails with
// UNIMPLEMENTED, simulating a server that accepts the stream and then rejects
// the ADS service on first read (grpc/grpc-go #9663, Recv variant). Send is a
// no-op so the sender goroutine can push the initial discovery request.
type fakeUnimplementedStream struct{}

func (fakeUnimplementedStream) Send([]byte) error { return nil }

func (fakeUnimplementedStream) Recv() ([]byte, error) {
	return nil, status.Error(codes.Unimplemented, "unknown service envoy.service.discovery.v3.AggregatedDiscoveryService")
}

// fakeUnimplementedTransport is a clients.Transport that fails every ADS
// stream creation with UNIMPLEMENTED, simulating a client that landed on a
// server which does not implement the AggregatedDiscoveryService at all
// (grpc/grpc-go #9663: the impostor server case). It never delivers a
// message, so every stream failure happens with zero messages received.
//
// When failOnRecv is set, NewStream instead returns a stream whose first
// Recv fails with UNIMPLEMENTED, covering the case where the server accepts
// the stream and rejects the service on first read.
type fakeUnimplementedTransport struct {
	mu             sync.Mutex
	newStreamCalls int
	closeCalls     int
	failOnRecv     bool
}

func (t *fakeUnimplementedTransport) NewStream(context.Context, string) (clients.Stream, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.newStreamCalls++
	if t.failOnRecv {
		return fakeUnimplementedStream{}, nil
	}
	return nil, status.Error(codes.Unimplemented, "unknown service envoy.service.discovery.v3.AggregatedDiscoveryService")
}

func (t *fakeUnimplementedTransport) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeCalls++
}

func (t *fakeUnimplementedTransport) stats() (newStreamCalls, closeCalls int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.newStreamCalls, t.closeCalls
}

// fakeUnimplementedTransportBuilder is a clients.TransportBuilder that hands
// out a fresh fakeUnimplementedTransport on every Build, and counts builds.
// A Build here stands in for what the real grpctransport.Builder does when
// the channel is torn down and recreated: a new transport (and, once the
// old ClientConn's refcount reaches zero, a new ClientConn whose resolver
// re-runs DNS on the next RPC).
type fakeUnimplementedTransportBuilder struct {
	mu         sync.Mutex
	builds     int
	transports []*fakeUnimplementedTransport
	// failOnRecv, when true, makes each transport fail on first Recv instead
	// of failing NewStream.
	failOnRecv bool
}

func newFakeUnimplementedTransportBuilder() *fakeUnimplementedTransportBuilder {
	return &fakeUnimplementedTransportBuilder{}
}

func newFakeUnimplementedTransportBuilderWithRecvFailure() *fakeUnimplementedTransportBuilder {
	return &fakeUnimplementedTransportBuilder{failOnRecv: true}
}

func (b *fakeUnimplementedTransportBuilder) Build(clients.ServerIdentifier) (clients.Transport, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.builds++
	tr := &fakeUnimplementedTransport{failOnRecv: b.failOnRecv}
	b.transports = append(b.transports, tr)
	return tr, nil
}

func (b *fakeUnimplementedTransportBuilder) buildCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.builds
}

func (b *fakeUnimplementedTransportBuilder) totalNewStreamCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := 0
	for _, tr := range b.transports {
		calls, _ := tr.stats()
		total += calls
	}
	return total
}

func (b *fakeUnimplementedTransportBuilder) totalCloseCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := 0
	for _, tr := range b.transports {
		_, closes := tr.stats()
		total += closes
	}
	return total
}

func (b *fakeUnimplementedTransportBuilder) waitForNewStreamCalls(ctx context.Context, want int) error {
	for {
		if got := b.totalNewStreamCalls(); got >= want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %d ADS stream attempts (got %d, transport builds: %d)", want, b.totalNewStreamCalls(), b.buildCount())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (b *fakeUnimplementedTransportBuilder) waitForBuilds(ctx context.Context, want int) error {
	for {
		if got := b.buildCount(); got >= want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %d transport builds (got %d, ADS stream attempts: %d, transport closes: %d)", want, b.buildCount(), b.totalNewStreamCalls(), b.totalCloseCalls())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestADS_UnimplementedNoMessages_RebuildsTransport is a regression test for
// grpc/grpc-go #9663: when every ADS stream fails with UNIMPLEMENTED and zero
// messages are ever received, the client is talking to a server that does not
// implement ADS at all, and retrying streams on the same connection can never
// make progress. The client must give up on that transport and rebuild the
// channel, so the name is re-resolved and the client can land on a real
// management server.
//
// The test fails on unfixed code: the ADS runner keeps retrying NewStream on
// the very same transport forever, and the transport builder is never asked
// for a replacement.
func (s) TestADS_UnimplementedNoMessages_RebuildsTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Speed up the ADS stream retry loop so the test does not have to wait
	// for the default exponential backoff (base delay 1s).
	overrideStreamBackOff(t, func(int) time.Duration { return 10 * time.Millisecond })

	tb := newFakeUnimplementedTransportBuilder()
	nodeID := uuid.New().String()
	client := createXDSClient(t, "fake-management-server", nodeID, tb)

	// Register a watch for a listener resource, which creates the xdsChannel
	// and starts the ADS stream runner.
	lw := newListenerWatcher()
	ldsCancel := client.WatchResource(xdsresource.V3ListenerURL, "listener", lw)
	defer ldsCancel()

	// Wait until the ADS stream has failed at least 3 times on the same
	// transport. This proves the runner is actually retrying (and failing)
	// instead of the test tripping over a setup problem.
	if err := tb.waitForNewStreamCalls(ctx, 3); err != nil {
		t.Fatalf("Test setup failed, ADS stream was not retried: %v", err)
	}
	t.Logf("ADS stream failed 3 times with UNIMPLEMENTED on the same transport (zero messages received)")

	// The client should now give up on the impostor server and rebuild the
	// transport, so the management server address is re-resolved.
	if err := tb.waitForBuilds(ctx, 2); err != nil {
		t.Fatalf("BUG (grpc/grpc-go #9663): xDS channel never re-resolves when every ADS stream fails with UNIMPLEMENTED and zero messages are received: %v", err)
	}
	t.Logf("Transport rebuilt after repeated UNIMPLEMENTED ADS stream failures (builds: %d, stream attempts: %d, closes: %d)", tb.buildCount(), tb.totalNewStreamCalls(), tb.totalCloseCalls())
}

// TestADS_UnimplementedOnRecv_RebuildsTransport is the Recv variant of
// TestADS_UnimplementedNoMessages_RebuildsTransport: the stream is created
// successfully, but the first Recv fails with UNIMPLEMENTED and zero messages
// are received. The same rebuild must happen, since this failure goes through
// the same onError(err, false) path.
func (s) TestADS_UnimplementedOnRecv_RebuildsTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	overrideStreamBackOff(t, func(int) time.Duration { return 10 * time.Millisecond })

	tb := newFakeUnimplementedTransportBuilderWithRecvFailure()
	nodeID := uuid.New().String()
	client := createXDSClient(t, "fake-management-server", nodeID, tb)

	lw := newListenerWatcher()
	ldsCancel := client.WatchResource(xdsresource.V3ListenerURL, "listener", lw)
	defer ldsCancel()

	if err := tb.waitForNewStreamCalls(ctx, 3); err != nil {
		t.Fatalf("Test setup failed, ADS stream was not retried: %v", err)
	}
	t.Logf("ADS stream failed 3 times with UNIMPLEMENTED on first Recv (zero messages received)")

	if err := tb.waitForBuilds(ctx, 2); err != nil {
		t.Fatalf("BUG (grpc/grpc-go #9663): xDS channel never re-resolves when every ADS stream fails with UNIMPLEMENTED on first Recv and zero messages are received: %v", err)
	}
	t.Logf("Transport rebuilt after repeated UNIMPLEMENTED ADS stream failures on Recv (builds: %d, stream attempts: %d, closes: %d)", tb.buildCount(), tb.totalNewStreamCalls(), tb.totalCloseCalls())
}
