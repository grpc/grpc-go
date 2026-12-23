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

package xds_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/internal/stubserver"
	"google.golang.org/grpc/internal/testutils"
	"google.golang.org/grpc/internal/testutils/xds/e2e"
	"google.golang.org/grpc/internal/testutils/xds/e2e/setup"
	"google.golang.org/grpc/internal/xds/httpfilter"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/xds"

	v3corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3listenerpb "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	v3routepb "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	v3routerpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	v3httppb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	testpb "google.golang.org/grpc/interop/grpc_testing"
)

func makeUnaryRPC(ctx context.Context, client testgrpc.TestServiceClient) error {
	if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
		return fmt.Errorf("EmptyCall() failed: %w", err)
	}
	return nil
}

func makeStreamingRPC(ctx context.Context, client testgrpc.TestServiceClient) error {
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		return fmt.Errorf("FullDuplexCall() failed: %w", err)
	}
	// If the server terminates the stream early, Send returns io.EOF and the
	// actual RPC status must be retrieved via Recv.
	if err := stream.Send(&testpb.StreamingOutputCallRequest{}); err == nil {
		if err := stream.CloseSend(); err != nil {
			return fmt.Errorf("stream.CloseSend() failed: %w", err)
		}
	} else if err != io.EOF {
		return fmt.Errorf("stream.Send() failed: %w", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		return err
	}
	return nil
}

// setupXDSListenerAndClient starts an xDS management server and a gRPC server,
// configures the management server with an inbound listener containing the
// specified httpFilters, dials the server using xDS, waits for the server to
// enter SERVING mode, and returns a TestServiceClient.
func setupXDSListenerAndClient(t *testing.T, httpFilters ...*v3httppb.HttpFilter) testgrpc.TestServiceClient {
	t.Helper()
	return setupXDSListenerAndClientWithStub(t, defaultStubServer(), httpFilters...)
}

// setupXDSListenerAndClientWithStub is like setupXDSListenerAndClient, but the
// gRPC server uses the test service implementation from the provided stub
// server instead of the default one.
func setupXDSListenerAndClientWithStub(t *testing.T, stub *stubserver.StubServer, httpFilters ...*v3httppb.HttpFilter) testgrpc.TestServiceClient {
	t.Helper()
	const serviceName = "my-service"
	managementServer, nodeID, bootstrapContents, xdsResolver := setup.ManagementServerAndResolver(t)

	// Wait for the server to enter SERVING mode before making RPCs to avoid
	// flakes due to the server closing connections.
	servingCh := make(chan struct{})
	opt := xds.ServingModeCallback(func(_ net.Addr, args xds.ServingModeChangeArgs) {
		if args.Mode == connectivity.ServingModeServing {
			close(servingCh)
		}
	})
	lis, stopServer := setupGRPCServerWithStub(t, bootstrapContents, stub, opt)
	t.Cleanup(stopServer)

	host, port, err := hostPortFromListener(lis)
	if err != nil {
		t.Fatalf("Failed to retrieve host and port of server: %v", err)
	}

	resources := e2e.DefaultClientResources(e2e.ResourceParams{
		DialTarget: serviceName,
		NodeID:     nodeID,
		Host:       host,
		Port:       port,
		SecLevel:   e2e.SecurityLevelNone,
	})

	vhs := []*v3routepb.VirtualHost{{
		Domains: []string{"*"},
		Routes: []*v3routepb.Route{{
			Match: &v3routepb.RouteMatch{
				PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/"},
			},
			Action: &v3routepb.Route_NonForwardingAction{},
		}},
	}}

	filters := append([]*v3httppb.HttpFilter{}, httpFilters...)
	filters = append(filters, e2e.HTTPFilter("router", &v3routerpb.Router{}))

	networkFilters := []*v3listenerpb.Filter{{
		Name: "hcm",
		ConfigType: &v3listenerpb.Filter_TypedConfig{
			TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
				HttpFilters: filters,
				RouteSpecifier: &v3httppb.HttpConnectionManager_RouteConfig{
					RouteConfig: &v3routepb.RouteConfiguration{
						Name:         "routeName",
						VirtualHosts: vhs,
					},
				},
			}),
		},
	}}

	inboundLis := &v3listenerpb.Listener{
		Name: fmt.Sprintf(e2e.ServerListenerResourceNameTemplate, net.JoinHostPort(host, strconv.Itoa(int(port)))),
		Address: &v3corepb.Address{
			Address: &v3corepb.Address_SocketAddress{
				SocketAddress: &v3corepb.SocketAddress{
					Address: host,
					PortSpecifier: &v3corepb.SocketAddress_PortValue{
						PortValue: port,
					},
				},
			},
		},
		DefaultFilterChain: &v3listenerpb.FilterChain{Filters: networkFilters},
	}
	resources.Listeners = append(resources.Listeners, inboundLis)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatalf("managementServer.Update() failed: %v", err)
	}

	cc, err := grpc.NewClient(fmt.Sprintf("xds:///%s", serviceName), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	t.Cleanup(func() { cc.Close() })

	select {
	case <-servingCh:
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for server to enter SERVING mode")
	}

	return testgrpc.NewTestServiceClient(cc)
}

// Test verifies that the xDS server-side HTTP filter chain correctly executes
// InterceptRPC and wraps grpc.ServerStream for both Unary and Streaming RPCs.
func (s) TestServerSideXDSHTTPFilter_InterceptRPC(t *testing.T) {
	dummyTypeURL := t.Name()
	fb := newTrackingHTTPFilterBuilder(dummyTypeURL)
	httpfilter.Register(fb)
	defer httpfilter.UnregisterForTesting(fb.typeURL)

	dummyFilter := newHTTPFilter(t, "dummy-filter", dummyTypeURL, "")
	client := setupXDSListenerAndClient(t, dummyFilter)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Verify Unary RPC execution.
	if err := makeUnaryRPC(ctx, client); err != nil {
		t.Fatalf("makeUnaryRPC() failed: %v", err)
	}
	if got := fb.interceptRPCCount.Load(); got != 1 {
		t.Fatalf("Unexpected interceptRPCCount for unary RPC, got %d, want 1", got)
	}
	if got := fb.recvMsgCount.Load(); got != 1 {
		t.Fatalf("Unexpected recvMsgCount for unary RPC, got %d, want 1", got)
	}
	if got := fb.sendMsgCount.Load(); got != 1 {
		t.Fatalf("Unexpected sendMsgCount for unary RPC, got %d, want 1", got)
	}

	// Verify Streaming RPC execution.
	if err := makeStreamingRPC(ctx, client); err != nil {
		t.Fatalf("makeStreamingRPC() failed: %v", err)
	}
	if got := fb.interceptRPCCount.Load(); got != 2 {
		t.Fatalf("Unexpected interceptRPCCount for streaming RPC, got %d, want 2", got)
	}
	if got := fb.recvMsgCount.Load(); got != 2 {
		t.Fatalf("Unexpected recvMsgCount for streaming RPC, got %d, want 2", got)
	}
	// Since the server handler did not call SendMsg for the streaming RPC, the
	// sendMsg count for this RPC is zero, so the total count remains 1.
	if got := fb.sendMsgCount.Load(); got != 1 {
		t.Fatalf("Unexpected sendMsgCount for streaming RPC, got %d, want 1", got)
	}
}

// Test verifies that when a server-side xDS HTTP filter returns an error from
// InterceptRPC, the RPC is rejected early with the expected error code and
// message for both Unary and Streaming RPCs.
func (s) TestServerSideXDSHTTPFilter_InterceptRPCEarlyRejection(t *testing.T) {
	tests := []struct {
		name       string
		errToRet   error
		wantCode   codes.Code
		wantErrMsg string
	}{
		{
			name:       "InterceptRPC_FailsWithStatusError",
			errToRet:   status.Error(codes.PermissionDenied, "access denied by xDS server filter"),
			wantCode:   codes.PermissionDenied,
			wantErrMsg: "access denied by xDS server filter",
		},
		{
			name:       "InterceptRPC_FailsWithNonStatusError",
			errToRet:   errors.New("non-status error from xDS filter"),
			wantCode:   codes.Unknown,
			wantErrMsg: "non-status error from xDS filter",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			typeURL := t.Name()
			fb := newTrackingHTTPFilterBuilder(typeURL)
			fb.interceptRPCFunc = func(grpc.ServerStream, func(grpc.ServerStream) error) error {
				return test.errToRet
			}
			httpfilter.Register(fb)
			defer httpfilter.UnregisterForTesting(fb.typeURL)

			rejectFilter := newHTTPFilter(t, "reject-filter", typeURL, "")
			client := setupXDSListenerAndClient(t, rejectFilter)

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			// Verify Unary RPC rejection.
			if err := makeUnaryRPC(ctx, client); status.Code(err) != test.wantCode || !strings.Contains(err.Error(), test.wantErrMsg) {
				t.Fatalf("makeUnaryRPC() returned err = %v (code: %v), want code %v and msg %q", err, status.Code(err), test.wantCode, test.wantErrMsg)
			}
			if got := fb.interceptRPCCount.Load(); got != 1 {
				t.Fatalf("Unexpected interceptRPCCount for unary RPC, got %d, want 1", got)
			}

			// Verify Streaming RPC rejection.
			if err := makeStreamingRPC(ctx, client); status.Code(err) != test.wantCode || !strings.Contains(err.Error(), test.wantErrMsg) {
				t.Fatalf("makeStreamingRPC() returned err = %v (code: %v), want code %v and msg %q", err, status.Code(err), test.wantCode, test.wantErrMsg)
			}
			if got := fb.interceptRPCCount.Load(); got != 2 {
				t.Fatalf("Unexpected interceptRPCCount for streaming RPC, got %d, want 2", got)
			}
		})
	}
}

// Test verifies that multiple server-side xDS HTTP filters in a chain execute
// their InterceptRPC methods in nested order (filter 1 before -> filter 2
// before -> handler -> filter 2 after -> filter 1 after) for both Unary and
// Streaming RPCs.
func (s) TestServerSideXDS_InterceptRPCMultiFilterChaining(t *testing.T) {
	typeURL1, typeURL2 := fmt.Sprintf("%s-1", t.Name()), fmt.Sprintf("%s-2", t.Name())
	wantOrder := []string{"filter-1-before", "filter-2-before", "handler", "filter-2-after", "filter-1-after"}
	eventsCh := make(chan string, len(wantOrder))

	fb1 := newTrackingHTTPFilterBuilder(typeURL1)
	fb1.interceptRPCFunc = func(ss grpc.ServerStream, handler func(grpc.ServerStream) error) error {
		eventsCh <- "filter-1-before"
		err := handler(ss)
		eventsCh <- "filter-1-after"
		return err
	}
	fb2 := newTrackingHTTPFilterBuilder(typeURL2)
	fb2.interceptRPCFunc = func(ss grpc.ServerStream, handler func(grpc.ServerStream) error) error {
		eventsCh <- "filter-2-before"
		err := handler(ss)
		eventsCh <- "filter-2-after"
		return err
	}

	// The stub server's handlers record the "handler" event right before they
	// return, so the event marks the completion of the handler.
	stub := &stubserver.StubServer{
		EmptyCallF: func(context.Context, *testpb.Empty) (*testpb.Empty, error) {
			eventsCh <- "handler"
			return &testpb.Empty{}, nil
		},
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			defer func() { eventsCh <- "handler" }()
			for {
				if _, err := stream.Recv(); err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}
			}
		},
	}

	httpfilter.Register(fb1)
	defer httpfilter.UnregisterForTesting(fb1.typeURL)
	httpfilter.Register(fb2)
	defer httpfilter.UnregisterForTesting(fb2.typeURL)

	f1 := newHTTPFilter(t, "filter-1", typeURL1, "")
	f2 := newHTTPFilter(t, "filter-2", typeURL2, "")

	client := setupXDSListenerAndClientWithStub(t, stub, f1, f2)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	readEvents := func(t *testing.T) []string {
		t.Helper()
		got := make([]string, 0, len(wantOrder))
		for range len(wantOrder) {
			select {
			case e := <-eventsCh:
				got = append(got, e)
			case <-ctx.Done():
				t.Fatalf("Timeout waiting for intercept events; got %v, want %v", got, wantOrder)
			}
		}
		return got
	}

	// Verify Unary RPC filter chaining.
	if err := makeUnaryRPC(ctx, client); err != nil {
		t.Fatalf("makeUnaryRPC() failed: %v", err)
	}
	if diff := cmp.Diff(wantOrder, readEvents(t)); diff != "" {
		t.Fatalf("Unexpected unary filter execution order (-want +got):\n%s", diff)
	}

	// Verify Streaming RPC filter chaining.
	if err := makeStreamingRPC(ctx, client); err != nil {
		t.Fatalf("makeStreamingRPC() failed: %v", err)
	}
	if diff := cmp.Diff(wantOrder, readEvents(t)); diff != "" {
		t.Fatalf("Unexpected streaming filter execution order (-want +got):\n%s", diff)
	}
}

type errorWrappedStream struct {
	grpc.ServerStream
	recvErr string
}

func (w *errorWrappedStream) RecvMsg(m any) error {
	if w.recvErr != "" {
		return status.Error(codes.Internal, w.recvErr)
	}
	return w.ServerStream.RecvMsg(m)
}

// Test verifies that when multiple filters wrap the server stream and a
// filter's overridden RecvMsg returns an error, that error is properly
// propagated back to the client for both Unary and Streaming RPCs.
func (s) TestServerSideXDS_InterceptRPCMultiFilterErrorPropagation(t *testing.T) {
	typeURL1, typeURL2 := fmt.Sprintf("%s-1", t.Name()), fmt.Sprintf("%s-2", t.Name())

	fb1 := newTrackingHTTPFilterBuilder(typeURL1)

	const wantErr = "recvMsg failed in filter 2"
	fb2 := newTrackingHTTPFilterBuilder(typeURL2)
	fb2.interceptRPCFunc = func(ss grpc.ServerStream, handler func(grpc.ServerStream) error) error {
		return handler(&errorWrappedStream{ServerStream: ss, recvErr: wantErr})
	}

	httpfilter.Register(fb1)
	defer httpfilter.UnregisterForTesting(fb1.typeURL)
	httpfilter.Register(fb2)
	defer httpfilter.UnregisterForTesting(fb2.typeURL)

	filter1 := newHTTPFilter(t, "filter-1", typeURL1, "")
	filter2 := newHTTPFilter(t, "filter-2", typeURL2, "")

	client := setupXDSListenerAndClient(t, filter1, filter2)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Verify Unary RPC error propagation.
	if err := makeUnaryRPC(ctx, client); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("makeUnaryRPC() returned error = %v, want error containing %q", err, wantErr)
	}

	// Verify Streaming RPC error propagation.
	if err := makeStreamingRPC(ctx, client); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("makeStreamingRPC() returned error = %v, want error containing %q", err, wantErr)
	}
}
