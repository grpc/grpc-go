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
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	iresolver "google.golang.org/grpc/internal/resolver"
	"google.golang.org/grpc/internal/testutils"
	"google.golang.org/grpc/internal/testutils/xds/e2e"
	"google.golang.org/grpc/internal/testutils/xds/e2e/setup"
	"google.golang.org/grpc/internal/xds/httpfilter"
	"google.golang.org/grpc/xds"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	v3xdsxdstypepb "github.com/cncf/xds/go/xds/type/v3"
	v3corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3listenerpb "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	v3routepb "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	v3routerpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	v3httppb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	testpb "google.golang.org/grpc/interop/grpc_testing"
)

const filterCfgPathFieldName = "path"

// testFilterCfg is the internal representation of the filter config proto. It
// is returned by filter's config parsing methods.
type testFilterCfg struct {
	httpfilter.FilterConfig
	path string
}

// filterConfigFromProto parses filter config specified as a v3.TypedStruct into
// a testFilterCfg.
func filterConfigFromProto(cfg proto.Message) (httpfilter.FilterConfig, error) {
	ts, ok := cfg.(*v3xdsxdstypepb.TypedStruct)
	if !ok {
		return nil, fmt.Errorf("unsupported filter config type: %T, want %T", cfg, &v3xdsxdstypepb.TypedStruct{})
	}

	if ts.GetValue() == nil {
		return testFilterCfg{}, nil
	}
	ret := testFilterCfg{}
	if v := ts.GetValue().GetFields()[filterCfgPathFieldName]; v != nil {
		ret.path = v.GetStringValue()
	}
	return ret, nil
}

// trackingHTTPFilterBuilder is a test filter that allows counting and tracking
// the lifecycle and execution of filter and interceptor instances.
type trackingHTTPFilterBuilder struct {
	httpfilter.Builder
	filtersCreated           atomic.Int32
	filtersDestroyed         atomic.Int32
	interceptorsCreated      atomic.Int32
	interceptorsDestroyed    atomic.Int32
	interceptRPCCount        atomic.Int32
	interceptAfterCloseCount atomic.Int32
	recvMsgCount             atomic.Int32
	sendMsgCount             atomic.Int32
	closeSendCount           atomic.Int32
	typeURL                  string
	pathCh                   chan string
	interceptRPCFunc         func(ss grpc.ServerStream) (grpc.ServerStream, error)
}

func newTrackingHTTPFilterBuilder(typeURL string) *trackingHTTPFilterBuilder {
	return &trackingHTTPFilterBuilder{typeURL: typeURL}
}

func (t *trackingHTTPFilterBuilder) IsTerminal() bool { return false }

func (t *trackingHTTPFilterBuilder) TypeURLs() []string { return []string{t.typeURL} }

func (*trackingHTTPFilterBuilder) ParseFilterConfig(cfg proto.Message, _ httpfilter.ParseOptions) (httpfilter.FilterConfig, error) {
	return filterConfigFromProto(cfg)
}

func (*trackingHTTPFilterBuilder) ParseFilterConfigOverride(cfg proto.Message, _ httpfilter.ParseOptions) (httpfilter.FilterConfig, error) {
	return filterConfigFromProto(cfg)
}

func (t *trackingHTTPFilterBuilder) BuildServerFilter() httpfilter.ServerFilter {
	t.filtersCreated.Add(1)
	return t
}

func (t *trackingHTTPFilterBuilder) Close() {
	t.filtersDestroyed.Add(1)
}

var _ httpfilter.ClientFilterBuilder = &trackingHTTPFilterBuilder{}
var _ httpfilter.ServerFilterBuilder = &trackingHTTPFilterBuilder{}

func (t *trackingHTTPFilterBuilder) BuildServerInterceptor(config, override httpfilter.FilterConfig) (httpfilter.ServerInterceptor, error) {
	t.interceptorsCreated.Add(1)

	var effectiveCfg testFilterCfg
	if override != nil {
		effectiveCfg = override.(testFilterCfg)
	} else if config != nil {
		effectiveCfg = config.(testFilterCfg)
	} else {
		return nil, fmt.Errorf("unexpected missing config")
	}

	interceptor := &trackingServerInterceptor{
		parent:   t,
		pathCh:   t.pathCh,
		basePath: effectiveCfg.path,
	}
	return interceptor, nil
}

type trackingServerInterceptor struct {
	parent   *trackingHTTPFilterBuilder
	pathCh   chan string
	basePath string
	closed   atomic.Bool
}

func (i *trackingServerInterceptor) InterceptRPC(ss grpc.ServerStream) (grpc.ServerStream, error) {
	if i.closed.Load() {
		i.parent.interceptAfterCloseCount.Add(1)
	}
	i.parent.interceptRPCCount.Add(1)
	if i.pathCh != nil {
		i.pathCh <- i.basePath
	}
	if i.parent.interceptRPCFunc != nil {
		return i.parent.interceptRPCFunc(ss)
	}
	return &wrappedServerStream{
		ServerStream: ss,
		parent:       i.parent,
	}, nil
}

func (i *trackingServerInterceptor) Close() {
	i.closed.Store(true)
	i.parent.interceptorsDestroyed.Add(1)
}

// wrappedServerStream wraps grpc.ServerStream to intercept and count
// RecvMsg and SendMsg invocations for testing.
type wrappedServerStream struct {
	grpc.ServerStream
	parent *trackingHTTPFilterBuilder
}

func (w *wrappedServerStream) RecvMsg(m any) error {
	if err := w.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	w.parent.recvMsgCount.Add(1)
	return nil
}

func (w *wrappedServerStream) SendMsg(m any) error {
	if err := w.ServerStream.SendMsg(m); err != nil {
		return err
	}
	w.parent.sendMsgCount.Add(1)
	return nil
}

func newHTTPFilter(t *testing.T, name, typeURL, path string) *v3httppb.HttpFilter {
	return &v3httppb.HttpFilter{
		Name: name,
		ConfigType: &v3httppb.HttpFilter_TypedConfig{
			TypedConfig: testutils.MarshalAny(t, &v3xdsxdstypepb.TypedStruct{
				TypeUrl: typeURL,
				Value: &structpb.Struct{
					Fields: map[string]*structpb.Value{
						filterCfgPathFieldName: {Kind: &structpb.Value_StringValue{StringValue: path}},
					},
				},
			}),
		},
	}
}

func (t *trackingHTTPFilterBuilder) BuildClientFilter(httpfilter.ClientFilterOptions) httpfilter.ClientFilter {
	t.filtersCreated.Add(1)
	return t
}

func (t *trackingHTTPFilterBuilder) BuildClientInterceptor(_, _ httpfilter.FilterConfig) (httpfilter.ClientInterceptor, error) {
	t.interceptorsCreated.Add(1)
	return &trackingClientInterceptor{parent: t}, nil
}

type trackingClientInterceptor struct {
	parent *trackingHTTPFilterBuilder
}

func (i *trackingClientInterceptor) NewStream(ctx context.Context, _ iresolver.RPCInfo, newStream func(ctx context.Context, opts ...grpc.CallOption) (grpc.ClientStream, error), opts ...grpc.CallOption) (grpc.ClientStream, error) {
	s, err := newStream(ctx, opts...)
	if err != nil {
		return nil, err
	}

	return &wrappedClientStream{
		ClientStream: s,
		parent:       i.parent,
	}, nil
}

func (i *trackingClientInterceptor) Close() {
	i.parent.interceptorsDestroyed.Add(1)
}

type wrappedClientStream struct {
	grpc.ClientStream
	parent *trackingHTTPFilterBuilder
}

func (w *wrappedClientStream) RecvMsg(m any) error {
	w.parent.recvMsgCount.Add(1)
	return w.ClientStream.RecvMsg(m)
}

func (w *wrappedClientStream) SendMsg(m any) error {
	w.parent.sendMsgCount.Add(1)
	return w.ClientStream.SendMsg(m)
}

func (w *wrappedClientStream) CloseSend() error {
	w.parent.closeSendCount.Add(1)
	return w.ClientStream.CloseSend()
}

// Tests the filter state retention behavior when filter configs in the existing
// filter chain are updated, but there are no changes to the filter names. In
// this case, the existing filter instance should be retained, while new
// interceptor instances should be created with the updated config.
func (s) TestServerSideXDS_FilterStateRetention_AcrossUpdates_FilterConfigChange(t *testing.T) {
	// Register a custom httpFilter builder for the test.
	pathCh := make(chan string, 1)
	testFilterTypeURL := t.Name()
	fb := newTrackingHTTPFilterBuilder(testFilterTypeURL)
	fb.pathCh = pathCh
	httpfilter.Register(fb)
	defer httpfilter.UnregisterForTesting(fb.typeURL)

	managementServer, nodeID, bootstrapContents, xdsResolver := setup.ManagementServerAndResolver(t)

	// Wait for the server to enter SERVING mode before making RPCs to avoid
	// flakes due to the server closing connections.
	servingCh := make(chan struct{})
	opt := xds.ServingModeCallback(func(_ net.Addr, args xds.ServingModeChangeArgs) {
		if args.Mode == connectivity.ServingModeServing {
			close(servingCh)
		}
	})
	lis, stopServer := setupGRPCServer(t, bootstrapContents, opt)
	defer stopServer()

	host, port, err := hostPortFromListener(lis)
	if err != nil {
		t.Fatalf("failed to retrieve host and port of server: %v", err)
	}
	const serviceName = "my-service"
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
				PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/EmptyCall"},
			},
			Action: &v3routepb.Route_NonForwardingAction{},
		}},
	}}
	networkFilters := []*v3listenerpb.Filter{{
		Name: "filter-1",
		ConfigType: &v3listenerpb.Filter_TypedConfig{
			TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
				HttpFilters: []*v3httppb.HttpFilter{
					newHTTPFilter(t, "tracker", testFilterTypeURL, "initial-path"),
					e2e.HTTPFilter("router", &v3routerpb.Router{}),
				},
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
		FilterChains: []*v3listenerpb.FilterChain{
			{
				Name: "v4-wildcard",
				FilterChainMatch: &v3listenerpb.FilterChainMatch{
					PrefixRanges: []*v3corepb.CidrRange{{
						AddressPrefix: "0.0.0.0",
						PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
					}},
					SourceType: v3listenerpb.FilterChainMatch_SAME_IP_OR_LOOPBACK,
					SourcePrefixRanges: []*v3corepb.CidrRange{{
						AddressPrefix: "0.0.0.0",
						PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
					}},
				},
				Filters: networkFilters,
			},
			{
				Name: "v6-wildcard",
				FilterChainMatch: &v3listenerpb.FilterChainMatch{
					PrefixRanges: []*v3corepb.CidrRange{{
						AddressPrefix: "::",
						PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
					}},
					SourceType: v3listenerpb.FilterChainMatch_SAME_IP_OR_LOOPBACK,
					SourcePrefixRanges: []*v3corepb.CidrRange{{
						AddressPrefix: "::",
						PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
					}},
				},
				Filters: networkFilters,
			},
		},
	}
	resources.Listeners = append(resources.Listeners, inboundLis)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	// Setup the management server with client and server-side resources.
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	cc, err := grpc.NewClient(fmt.Sprintf("xds:///%s", serviceName), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	defer cc.Close()

	select {
	case <-servingCh:
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for server to enter SERVING mode")
	}

	// Make an RPC and verify that one filter and two interceptors are created
	// (one per filter chain).
	client := testgrpc.NewTestServiceClient(cc)
	if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
		t.Fatalf("EmptyCall() failed: %v", err)
	}

	select {
	case cfg := <-pathCh:
		if got, want := cfg, "initial-path"; got != want {
			t.Fatalf("Unexpected config sent to filter, got: %q, want: %q", got, want)
		}
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for interceptor to be invoked")
	}
	if got, want := fb.filtersCreated.Load(), int32(1); got != want {
		t.Fatalf("Created %d filter instances, want: %d", got, want)
	}
	if got, want := fb.interceptorsCreated.Load(), int32(2); got != want {
		t.Fatalf("Created %d interceptor instances, want: %d", got, want)
	}

	// Update the filter config in the listener resource.
	networkFilters = []*v3listenerpb.Filter{{
		Name: "filter-1",
		ConfigType: &v3listenerpb.Filter_TypedConfig{
			TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
				HttpFilters: []*v3httppb.HttpFilter{
					newHTTPFilter(t, "tracker", testFilterTypeURL, "final-path"),
					e2e.HTTPFilter("router", &v3routerpb.Router{}),
				},
				RouteSpecifier: &v3httppb.HttpConnectionManager_RouteConfig{
					RouteConfig: &v3routepb.RouteConfiguration{
						Name:         "routeName",
						VirtualHosts: vhs,
					},
				},
			}),
		},
	}}
	inboundLis.FilterChains[0].Filters = networkFilters
	inboundLis.FilterChains[1].Filters = networkFilters
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	// Wait for the updated config to be applied on the gRPC server.
WaitForUpdatedConfig:
	for ; ctx.Err() == nil; <-time.After(defaultTestShortTimeout) {
		if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
			t.Fatalf("EmptyCall() failed: %v", err)
		}
		select {
		case cfg := <-pathCh:
			if got, want := cfg, "final-path"; got == want {
				break WaitForUpdatedConfig
			}
		case <-ctx.Done():
			t.Fatalf("Timeout waiting for interceptor get updated config")
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("Timeout when waiting for updated config to be applied: %v", ctx.Err())
	}

	// Verify the filter instance is retained, while the interceptor instances
	// are replaced with the updated config. The old interceptors are destroyed
	// once the drained connection closes.
	if got, want := fb.filtersCreated.Load(), int32(1); got != want {
		t.Fatalf("Created %d filter instances, want: %d", got, want)
	}
	if got, want := fb.interceptorsCreated.Load(), int32(4); got != want {
		t.Fatalf("Created %d interceptor instances, want: %d", got, want)
	}
	for ; ctx.Err() == nil; <-time.After(defaultTestShortTimeout) {
		if fb.interceptorsDestroyed.Load() == 2 {
			break
		}
	}
	if got, want := fb.interceptorsDestroyed.Load(), int32(2); got != want {
		t.Fatalf("Destroyed %d interceptor instances, want: %d", got, want)
	}

	// Stop the server (which causes the listener to be closed) to trigger
	// cleanup of filters and interceptors, and verify that all instances are
	// cleaned up.
	stopServer()
	if got, want := fb.filtersDestroyed.Load(), int32(1); got != want {
		t.Fatalf("Destroyed %d filter instances, want: %d", got, want)
	}
	if got, want := fb.interceptorsDestroyed.Load(), int32(4); got != want {
		t.Fatalf("Destroyed %d interceptor instances, want: %d", got, want)
	}
}

// Tests the filter state retention behavior when a new filter chain with a
// filter of the existing type but different filter name is added to the
// listener resource. In this case, a filter instance should be created because
// the filter name is part of the key used to identify filter instances.
func (s) TestServerSideXDS_FilterStateRetention_AcrossUpdates_FilterChainsChange(t *testing.T) {
	// Register a custom httpFilter builder for the test.
	pathCh := make(chan string, 1)
	testFilterTypeURL := t.Name()
	fb := newTrackingHTTPFilterBuilder(testFilterTypeURL)
	fb.pathCh = pathCh
	httpfilter.Register(fb)
	defer httpfilter.UnregisterForTesting(fb.typeURL)

	managementServer, nodeID, bootstrapContents, xdsResolver := setup.ManagementServerAndResolver(t)

	// Wait for the server to enter SERVING mode before making RPCs to avoid
	// flakes due to the server closing connections.
	servingCh := make(chan struct{})
	opt := xds.ServingModeCallback(func(_ net.Addr, args xds.ServingModeChangeArgs) {
		if args.Mode == connectivity.ServingModeServing {
			close(servingCh)
		}
	})
	lis, stopServer := setupGRPCServer(t, bootstrapContents, opt)
	defer stopServer()

	host, port, err := hostPortFromListener(lis)
	if err != nil {
		t.Fatalf("failed to retrieve host and port of server: %v", err)
	}
	const serviceName = "my-service"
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
				PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/EmptyCall"},
			},
			Action: &v3routepb.Route_NonForwardingAction{},
		}},
	}}
	networkFilters := []*v3listenerpb.Filter{{
		Name: "hcm",
		ConfigType: &v3listenerpb.Filter_TypedConfig{
			TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
				HttpFilters: []*v3httppb.HttpFilter{
					newHTTPFilter(t, "tracker", testFilterTypeURL, "initial-path"),
					e2e.HTTPFilter("router", &v3routerpb.Router{}),
				},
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
	// Setup the management server with client and server-side resources.
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	cc, err := grpc.NewClient(fmt.Sprintf("xds:///%s", serviceName), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	defer cc.Close()

	select {
	case <-servingCh:
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for server to enter SERVING mode")
	}

	// Make an RPC and verify that one filter and one interceptor (for the
	// default filter chain) is created.
	client := testgrpc.NewTestServiceClient(cc)
	if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
		t.Fatalf("EmptyCall() failed: %v", err)
	}

	select {
	case cfg := <-pathCh:
		if got, want := cfg, "initial-path"; got != want {
			t.Fatalf("Unexpected config sent to filter, got: %q, want: %q", got, want)
		}
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for interceptor to be invoked")
	}
	if got, want := fb.filtersCreated.Load(), int32(1); got != want {
		t.Fatalf("Created %d filter instances, want: %d", got, want)
	}
	if got, want := fb.interceptorsCreated.Load(), int32(1); got != want {
		t.Fatalf("Created %d interceptor instances, want: %d", got, want)
	}

	// Add a new filter chain to the listener resource that contains HTTP
	// filters with a different filter name. This should result in a new filter
	// instance being created because the filter name is part of the key used to
	// identify filter instances.
	networkFilters = []*v3listenerpb.Filter{{
		Name: "hcm",
		ConfigType: &v3listenerpb.Filter_TypedConfig{
			TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
				HttpFilters: []*v3httppb.HttpFilter{
					newHTTPFilter(t, "tracker-new", testFilterTypeURL, "final-path"),
					e2e.HTTPFilter("router", &v3routerpb.Router{}),
				},
				RouteSpecifier: &v3httppb.HttpConnectionManager_RouteConfig{
					RouteConfig: &v3routepb.RouteConfiguration{
						Name:         "routeName",
						VirtualHosts: vhs,
					},
				},
			}),
		},
	}}
	inboundLis.FilterChains = []*v3listenerpb.FilterChain{
		{
			Name: "v4-wildcard",
			FilterChainMatch: &v3listenerpb.FilterChainMatch{
				PrefixRanges: []*v3corepb.CidrRange{{
					AddressPrefix: "0.0.0.0",
					PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
				}},
				SourceType: v3listenerpb.FilterChainMatch_SAME_IP_OR_LOOPBACK,
				SourcePrefixRanges: []*v3corepb.CidrRange{{
					AddressPrefix: "0.0.0.0",
					PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
				}},
			},
			Filters: networkFilters,
		},
		{
			Name: "v6-wildcard",
			FilterChainMatch: &v3listenerpb.FilterChainMatch{
				PrefixRanges: []*v3corepb.CidrRange{{
					AddressPrefix: "::",
					PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
				}},
				SourceType: v3listenerpb.FilterChainMatch_SAME_IP_OR_LOOPBACK,
				SourcePrefixRanges: []*v3corepb.CidrRange{{
					AddressPrefix: "::",
					PrefixLen:     &wrapperspb.UInt32Value{Value: uint32(0)},
				}},
			},
			Filters: networkFilters,
		},
	}
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	// Wait for the updated config to be applied on the gRPC server.
WaitForUpdatedConfig:
	for ; ctx.Err() == nil; <-time.After(defaultTestShortTimeout) {
		if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
			t.Fatalf("EmptyCall() failed: %v", err)
		}
		select {
		case cfg := <-pathCh:
			if got, want := cfg, "final-path"; got == want {
				break WaitForUpdatedConfig
			}
		case <-ctx.Done():
			t.Fatalf("Timeout waiting for interceptor get updated config")
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("Timeout when waiting for updated config to be applied: %v", ctx.Err())
	}

	// Verify that a new filter instance is created because of the new filter
	// name. Three new interceptor instances should also be created (one for the
	// default filter chain, and two for the newly added filter chains). The old
	// interceptor is destroyed once the drained connection closes.
	if got, want := fb.filtersCreated.Load(), int32(2); got != want {
		t.Fatalf("Created %d filter instances, want: %d", got, want)
	}
	if got, want := fb.interceptorsCreated.Load(), int32(4); got != want {
		t.Fatalf("Created %d interceptor instances, want: %d", got, want)
	}
	for ; ctx.Err() == nil; <-time.After(defaultTestShortTimeout) {
		if fb.interceptorsDestroyed.Load() == 1 {
			break
		}
	}
	if got, want := fb.interceptorsDestroyed.Load(), int32(1); got != want {
		t.Fatalf("Destroyed %d interceptor instances, want: %d", got, want)
	}

	// Stop the server (which causes the listener to be closed) to trigger
	// cleanup of filters and interceptors, and verify that all instances are
	// cleaned up.
	stopServer()
	if got, want := fb.filtersDestroyed.Load(), int32(2); got != want {
		t.Fatalf("Destroyed %d filter instances, want: %d", got, want)
	}
	if got, want := fb.interceptorsDestroyed.Load(), int32(4); got != want {
		t.Fatalf("Destroyed %d interceptor instances, want: %d", got, want)
	}
}

// Tests that server interceptors from a replaced Listener configuration are
// kept alive while connections accepted under that configuration are still
// open (e.g., holding a streaming RPC), and are closed once those connections
// finish draining and close.
func (s) TestServerSideXDS_InterceptorKeptAliveUntilDrainedConnCloses(t *testing.T) {
	pathCh := make(chan string, 10)
	testFilterTypeURL := t.Name()
	fb := newTrackingHTTPFilterBuilder(testFilterTypeURL)
	fb.pathCh = pathCh
	httpfilter.Register(fb)
	defer httpfilter.UnregisterForTesting(fb.typeURL)

	managementServer, nodeID, bootstrapContents, xdsResolver := setup.ManagementServerAndResolver(t)

	servingCh := make(chan struct{})
	opt := xds.ServingModeCallback(func(_ net.Addr, args xds.ServingModeChangeArgs) {
		if args.Mode == connectivity.ServingModeServing {
			close(servingCh)
		}
	})
	lis, stopServer := setupGRPCServer(t, bootstrapContents, opt)
	defer stopServer()

	host, port, err := hostPortFromListener(lis)
	if err != nil {
		t.Fatalf("failed to retrieve host and port of server: %v", err)
	}
	const serviceName = "my-service"
	resources := e2e.DefaultClientResources(e2e.ResourceParams{
		DialTarget: serviceName,
		NodeID:     nodeID,
		Host:       host,
		Port:       port,
		SecLevel:   e2e.SecurityLevelNone,
	})

	makeListener := func(cfgPath string) *v3listenerpb.Listener {
		vhs := []*v3routepb.VirtualHost{{
			Domains: []string{"*"},
			Routes: []*v3routepb.Route{{
				Match: &v3routepb.RouteMatch{
					PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/"},
				},
				Action: &v3routepb.Route_NonForwardingAction{},
			}},
		}}
		return &v3listenerpb.Listener{
			Name: fmt.Sprintf(e2e.ServerListenerResourceNameTemplate, net.JoinHostPort(host, strconv.Itoa(int(port)))),
			Address: &v3corepb.Address{
				Address: &v3corepb.Address_SocketAddress{
					SocketAddress: &v3corepb.SocketAddress{
						Address:       host,
						PortSpecifier: &v3corepb.SocketAddress_PortValue{PortValue: port},
					},
				},
			},
			DefaultFilterChain: &v3listenerpb.FilterChain{
				Name: "default",
				Filters: []*v3listenerpb.Filter{{
					Name: "filter-1",
					ConfigType: &v3listenerpb.Filter_TypedConfig{
						TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
							HttpFilters: []*v3httppb.HttpFilter{
								newHTTPFilter(t, "tracker", testFilterTypeURL, cfgPath),
								e2e.HTTPFilter("router", &v3routerpb.Router{}),
							},
							RouteSpecifier: &v3httppb.HttpConnectionManager_RouteConfig{
								RouteConfig: &v3routepb.RouteConfiguration{
									Name:         "routeName",
									VirtualHosts: vhs,
								},
							},
						}),
					},
				}},
			},
		}
	}

	resources.Listeners = append(resources.Listeners, makeListener("initial-path"))

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	cc, err := grpc.NewClient(fmt.Sprintf("xds:///%s", serviceName), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	defer cc.Close()

	select {
	case <-servingCh:
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for server to enter SERVING mode")
	}

	// Open a streaming RPC to keep the initial connection alive across the LDS
	// update.
	client := testgrpc.NewTestServiceClient(cc)
	stream, err := client.FullDuplexCall(ctx)
	if err != nil {
		t.Fatalf("FullDuplexCall() failed: %v", err)
	}
	if err := stream.Send(&testpb.StreamingOutputCallRequest{}); err != nil {
		t.Fatalf("stream.Send() failed: %v", err)
	}
	select {
	case cfg := <-pathCh:
		if got, want := cfg, "initial-path"; got != want {
			t.Fatalf("Unexpected config sent to filter, got: %q, want: %q", got, want)
		}
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for initial interceptor invocation")
	}

	// Push an LDS update with a new filter config.
	resources.Listeners[len(resources.Listeners)-1] = makeListener("final-path")
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	// Wait until a new unary RPC is served on a new connection with the updated
	// filter config.
WaitForUpdatedConfig:
	for ; ctx.Err() == nil; <-time.After(defaultTestShortTimeout) {
		if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
			t.Fatalf("EmptyCall() failed: %v", err)
		}
		select {
		case cfg := <-pathCh:
			if cfg == "final-path" {
				break WaitForUpdatedConfig
			}
		case <-ctx.Done():
			t.Fatalf("Timeout waiting for updated config")
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("Timeout waiting for updated config: %v", ctx.Err())
	}

	// Because the streaming RPC is still open on the old connection, the old
	// interceptor must not have been closed yet.
	if got := fb.interceptorsDestroyed.Load(); got != 0 {
		t.Fatalf("Destroyed %d interceptor instances while old connection is still open, want 0", got)
	}

	// Finish the streaming RPC so the drained connection can close.
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("stream.CloseSend() failed: %v", err)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream.Recv() = %v, want io.EOF", err)
	}

	// Wait for the old interceptor to be closed once the old connection closes.
	for ; ctx.Err() == nil; <-time.After(defaultTestShortTimeout) {
		if fb.interceptorsDestroyed.Load() == 1 {
			break
		}
	}
	if got, want := fb.interceptorsDestroyed.Load(), int32(1); got != want {
		t.Fatalf("Destroyed %d interceptor instances after old connection closed, want %d", got, want)
	}
	if got := fb.interceptAfterCloseCount.Load(); got != 0 {
		t.Fatalf("InterceptRPC called %d times after Close, want 0", got)
	}
}

// Tests that under concurrent RPC load and repeated LDS updates that change
// HTTP filter configuration, no RPC is ever dispatched to a closed server
// interceptor.
func (s) TestServerSideXDS_InterceptorNotClosedWhileConnsActive_ConcurrentUpdates(t *testing.T) {
	testFilterTypeURL := t.Name()
	fb := newTrackingHTTPFilterBuilder(testFilterTypeURL)
	httpfilter.Register(fb)
	defer httpfilter.UnregisterForTesting(fb.typeURL)

	managementServer, nodeID, bootstrapContents, xdsResolver := setup.ManagementServerAndResolver(t)

	servingCh := make(chan struct{})
	opt := xds.ServingModeCallback(func(_ net.Addr, args xds.ServingModeChangeArgs) {
		if args.Mode == connectivity.ServingModeServing {
			close(servingCh)
		}
	})
	lis, stopServer := setupGRPCServer(t, bootstrapContents, opt)
	defer stopServer()

	host, port, err := hostPortFromListener(lis)
	if err != nil {
		t.Fatalf("failed to retrieve host and port of server: %v", err)
	}
	const serviceName = "my-service"
	resources := e2e.DefaultClientResources(e2e.ResourceParams{
		DialTarget: serviceName,
		NodeID:     nodeID,
		Host:       host,
		Port:       port,
		SecLevel:   e2e.SecurityLevelNone,
	})

	makeListener := func(cfgPath string) *v3listenerpb.Listener {
		vhs := []*v3routepb.VirtualHost{{
			Domains: []string{"*"},
			Routes: []*v3routepb.Route{{
				Match: &v3routepb.RouteMatch{
					PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/EmptyCall"},
				},
				Action: &v3routepb.Route_NonForwardingAction{},
			}},
		}}
		return &v3listenerpb.Listener{
			Name: fmt.Sprintf(e2e.ServerListenerResourceNameTemplate, net.JoinHostPort(host, strconv.Itoa(int(port)))),
			Address: &v3corepb.Address{
				Address: &v3corepb.Address_SocketAddress{
					SocketAddress: &v3corepb.SocketAddress{
						Address:       host,
						PortSpecifier: &v3corepb.SocketAddress_PortValue{PortValue: port},
					},
				},
			},
			DefaultFilterChain: &v3listenerpb.FilterChain{
				Name: "default",
				Filters: []*v3listenerpb.Filter{{
					Name: "filter-1",
					ConfigType: &v3listenerpb.Filter_TypedConfig{
						TypedConfig: testutils.MarshalAny(t, &v3httppb.HttpConnectionManager{
							HttpFilters: []*v3httppb.HttpFilter{
								newHTTPFilter(t, "tracker", testFilterTypeURL, cfgPath),
								e2e.HTTPFilter("router", &v3routerpb.Router{}),
							},
							RouteSpecifier: &v3httppb.HttpConnectionManager_RouteConfig{
								RouteConfig: &v3routepb.RouteConfiguration{
									Name:         "routeName",
									VirtualHosts: vhs,
								},
							},
						}),
					},
				}},
			},
		}
	}

	resources.Listeners = append(resources.Listeners, makeListener("path-0"))

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	if err := managementServer.Update(ctx, resources); err != nil {
		t.Fatal(err)
	}

	cc, err := grpc.NewClient(fmt.Sprintf("xds:///%s", serviceName), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(xdsResolver))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	defer cc.Close()

	select {
	case <-servingCh:
	case <-ctx.Done():
		t.Fatalf("Timeout waiting for server to enter SERVING mode")
	}

	client := testgrpc.NewTestServiceClient(cc)
	if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
		t.Fatalf("Initial EmptyCall() failed: %v", err)
	}

	// Start concurrent callers issuing RPCs continuously while LDS updates are
	// pushed.
	rpcCtx, stopRPCs := context.WithCancel(ctx)
	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	const numCallers = 16
	for range numCallers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rpcCtx.Err() == nil {
				if _, err := client.EmptyCall(rpcCtx, &testpb.Empty{}); err != nil && rpcCtx.Err() == nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
			}
		}()
	}

	const numUpdates = 20
	for i := 1; i <= numUpdates; i++ {
		resources.Listeners[len(resources.Listeners)-1] = makeListener(fmt.Sprintf("path-%d", i))
		if err := managementServer.Update(ctx, resources); err != nil {
			stopRPCs()
			wg.Wait()
			t.Fatalf("managementServer.Update(%d) failed: %v", i, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	stopRPCs()
	wg.Wait()

	select {
	case err := <-errCh:
		t.Fatalf("EmptyCall() failed during LDS updates: %v", err)
	default:
	}
	if got := fb.interceptAfterCloseCount.Load(); got != 0 {
		t.Fatalf("InterceptRPC called %d times after Close, want 0", got)
	}
}
