/*
 *
 * Copyright 2026 gRPC authors.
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

package server

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/internal/grpcsync"
	"google.golang.org/grpc/internal/transport"
	"google.golang.org/grpc/internal/xds/xdsclient/xdsresource"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type testServerTransportStream struct {
	method string
}

func (s *testServerTransportStream) Method() string               { return s.method }
func (s *testServerTransportStream) SetHeader(metadata.MD) error  { return nil }
func (s *testServerTransportStream) SendHeader(metadata.MD) error { return nil }
func (s *testServerTransportStream) SetTrailer(metadata.MD) error { return nil }

type testServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *testServerStream) Context() context.Context {
	return s.ctx
}

func (s) TestRouteAndProcess_MissingAuthority(t *testing.T) {
	var ptr atomic.Pointer[grpcsync.RefCounted[*usableRouteConfiguration]]
	urc := &usableRouteConfiguration{}
	ptr.Store(grpcsync.NewRefCounted(urc, urc.stop))
	cw := &connWrapper{urc: &ptr}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	ctx = transport.SetConnection(ctx, cw)
	ctx = grpc.NewContextWithServerTransportStream(ctx, &testServerTransportStream{method: "/test.Service/Method"})
	ctx = metadata.NewIncomingContext(ctx, metadata.MD{})

	ss := &testServerStream{ctx: ctx}
	err := RouteAndProcess(ss, func(grpc.ServerStream) error {
		t.Error("handler unexpectedly invoked")
		return nil
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("RouteAndProcess() returned error code %v, want %v", status.Code(err), codes.Internal)
	}
	if !strings.Contains(err.Error(), "no :authority header present") {
		t.Fatalf("RouteAndProcess() returned error message %q, want %q", err.Error(), "no :authority header present")
	}
}

// Tests that virtual host selection in RouteAndProcess matches the request
// authority against the configured domains case-insensitively. A mixed-case
// authority must select the virtual host with the matching exact domain rather
// than falling through to the "*" catch-all.
func (s) TestRouteAndProcess_MixedCaseAuthority(t *testing.T) {
	anyPath := xdsresource.RouteToMatcher(&xdsresource.Route{Prefix: newStringP("/")})
	vhosts := []*xdsresource.VirtualHost{
		{Domains: []string{"foo.bar.com"}},
		{Domains: []string{"*"}},
	}
	// The exact-match virtual host carries a non-forwarding route, which is
	// what the server expects, while the catch-all carries a route with an
	// action type that fails RPCs with UNAVAILABLE. This makes it observable
	// which virtual host was selected.
	vhs := []virtualHostWithInterceptors{
		{VirtualHost: vhosts[0], routes: []routeWithInterceptors{{matcher: anyPath, actionType: xdsresource.RouteActionNonForwardingAction}}},
		{VirtualHost: vhosts[1], routes: []routeWithInterceptors{{matcher: anyPath, actionType: xdsresource.RouteActionRoute}}},
	}
	var ptr atomic.Pointer[grpcsync.RefCounted[*usableRouteConfiguration]]
	urc := &usableRouteConfiguration{vhosts: vhosts, vhs: vhs}
	ptr.Store(grpcsync.NewRefCounted(urc, urc.stop))
	cw := &connWrapper{urc: &ptr}

	tests := []struct {
		authority string
		wantCode  codes.Code
	}{
		{authority: "foo.bar.com", wantCode: codes.OK},
		{authority: "FOO.BAR.COM", wantCode: codes.OK},
		{authority: "Foo.Bar.Com", wantCode: codes.OK},
		// Sanity check that an authority which only matches the catch-all is
		// rejected, so the cases above show the exact match was selected.
		{authority: "other.com", wantCode: codes.Unavailable},
	}
	for _, tt := range tests {
		t.Run(tt.authority, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()
			ctx = transport.SetConnection(ctx, cw)
			ctx = grpc.NewContextWithServerTransportStream(ctx, &testServerTransportStream{method: "/test.Service/Method"})
			ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(":authority", tt.authority))

			err := RouteAndProcess(&testServerStream{ctx: ctx}, func(grpc.ServerStream) error { return nil })
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("RouteAndProcess() with authority %q returned error %v with code %v, want code %v", tt.authority, err, got, tt.wantCode)
			}
		})
	}
}

type blockingInterceptor struct {
	entered    chan struct{}
	unblock    chan struct{}
	closeCount atomic.Int32
}

func (b *blockingInterceptor) InterceptRPC(ss grpc.ServerStream, handler func(grpc.ServerStream) error) error {
	close(b.entered)
	<-b.unblock
	return handler(ss)
}

func (b *blockingInterceptor) Close() {
	b.closeCount.Add(1)
}

// Tests that an RDS update swapping usableRouteConfiguration does not close
// the previous configuration's interceptors while an in-flight RouteAndProcess
// call is still executing on them.
func (s) TestRouteAndProcess_ConcurrentRDSUpdateDefersClose(t *testing.T) {
	anyPath := xdsresource.RouteToMatcher(&xdsresource.Route{Prefix: newStringP("/")})
	vhosts := []*xdsresource.VirtualHost{{Domains: []string{"*"}}}
	oldInterceptor := &blockingInterceptor{
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	oldURC := &usableRouteConfiguration{
		vhosts: vhosts,
		vhs: []virtualHostWithInterceptors{{
			VirtualHost: vhosts[0],
			routes: []routeWithInterceptors{{
				matcher:     anyPath,
				actionType:  xdsresource.RouteActionNonForwardingAction,
				interceptor: oldInterceptor,
			}},
		}},
	}
	fc := &filterChain{
		usableRouteConfiguration: &atomic.Pointer[grpcsync.RefCounted[*usableRouteConfiguration]]{},
	}
	fc.applyConfiguration(oldURC)
	cw := &connWrapper{urc: fc.usableRouteConfiguration}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	ctx = transport.SetConnection(ctx, cw)
	ctx = grpc.NewContextWithServerTransportStream(ctx, &testServerTransportStream{method: "/test.Service/Method"})
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(":authority", "example.com"))

	done := make(chan error, 1)
	go func() {
		err := RouteAndProcess(&testServerStream{ctx: ctx}, func(grpc.ServerStream) error {
			return nil
		})
		done <- err
	}()

	select {
	case <-oldInterceptor.entered:
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for InterceptRPC to start")
	}

	// Simulate an RDS update replacing the route configuration while the RPC
	// is inside oldInterceptor.InterceptRPC.
	newURC := &usableRouteConfiguration{
		vhosts: vhosts,
		vhs: []virtualHostWithInterceptors{{
			VirtualHost: vhosts[0],
			routes: []routeWithInterceptors{{
				matcher:    anyPath,
				actionType: xdsresource.RouteActionNonForwardingAction,
			}},
		}},
	}
	fc.applyConfiguration(newURC)

	if got := oldInterceptor.closeCount.Load(); got != 0 {
		t.Fatalf("oldInterceptor.closeCount = %d while InterceptRPC is in flight, want 0", got)
	}

	close(oldInterceptor.unblock)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RouteAndProcess() failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("Timed out waiting for RouteAndProcess to finish")
	}

	if got := oldInterceptor.closeCount.Load(); got != 1 {
		t.Fatalf("oldInterceptor.closeCount = %d after InterceptRPC finished, want 1", got)
	}
}
