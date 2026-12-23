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

package extauthz_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/internal/envconfig"
	"google.golang.org/grpc/internal/stubserver"
	"google.golang.org/grpc/internal/testutils"
	"google.golang.org/grpc/internal/testutils/xds/e2e"
	"google.golang.org/grpc/internal/testutils/xds/e2e/setup"
	"google.golang.org/grpc/internal/xds/bootstrap"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/testdata"
	"google.golang.org/grpc/xds"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	xdscreds "google.golang.org/grpc/credentials/xds"
	estats "google.golang.org/grpc/experimental/stats"
	grpcinternal "google.golang.org/grpc/internal"
	teststats "google.golang.org/grpc/internal/testutils/stats"

	mutationpb "github.com/envoyproxy/go-control-plane/envoy/config/common/mutation_rules/v3"
	corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3listenerpb "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	v3rbacpb "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	v3routepb "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	v3extauthzfilterpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_authz/v3"
	v3rbacfilterpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	v3httppb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	v3authpb "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	matcherpb "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	v3typepb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	testpb "google.golang.org/grpc/interop/grpc_testing"
)

// startServerSideTestAuthzServer is like startTestAuthzServer, but enables the
// ext_authz filter through the server-side environment variable only.
func startServerSideTestAuthzServer(t *testing.T, checkFunc func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error)) string {
	t.Helper()
	return startTestAuthzServerWithEnv(t, &envconfig.XDSServerExtAuthzEnabled, checkFunc)
}

// testServerListener returns an xDS Listener resource for an xDS-enabled
// server listening on host:port, with the given HTTP filters configured, in
// order, ahead of the router filter. If vhs is non-empty, it replaces the
// default virtual host of the listener, which routes all RPCs.
func testServerListener(t *testing.T, host string, port uint32, secLevel e2e.SecurityLevel, filters []*v3httppb.HttpFilter, vhs []*v3routepb.VirtualHost) *v3listenerpb.Listener {
	t.Helper()

	lis := e2e.DefaultServerListener(host, port, secLevel, "routeName")
	for _, fc := range lis.GetFilterChains() {
		for _, f := range fc.GetFilters() {
			hcm := new(v3httppb.HttpConnectionManager)
			if err := f.GetTypedConfig().UnmarshalTo(hcm); err != nil {
				t.Fatalf("Failed to unmarshal HttpConnectionManager: %v", err)
			}
			hcm.HttpFilters = slices.Concat(filters, hcm.HttpFilters)
			if len(vhs) > 0 {
				hcm.GetRouteConfig().VirtualHosts = vhs
			}
			f.ConfigType = &v3listenerpb.Filter_TypedConfig{TypedConfig: testutils.MarshalAny(t, hcm)}
		}
	}
	return lis
}

// testServerParams wraps the arguments to be passed to
// setupTestServerWithParams.
type testServerParams struct {
	// mgmtServer is the xDS management server to configure with the xDS
	// resources for the server and the client.
	mgmtServer *e2e.ManagementServer
	// nodeID is the node ID used by the server and the client when talking to
	// the management server.
	nodeID string
	// bootstrapContents is the bootstrap configuration of the server.
	bootstrapContents []byte
	// resolverBuilder is the xDS resolver of the client.
	resolverBuilder resolver.Builder
	// secLevel is the security configuration of the connections between the
	// client and the server.
	secLevel e2e.SecurityLevel
	// filters are the HTTP filters to configure on the server-side listener,
	// in order, ahead of the router filter.
	filters []*v3httppb.HttpFilter
	// virtualHosts are the virtual hosts to configure on the server-side
	// listener. If empty, a virtual host that routes all RPCs is configured.
	virtualHosts []*v3routepb.VirtualHost
	// backend is the test service backend to start as an xDS-enabled server.
	// It must not have been started.
	backend *stubserver.StubServer
	// serverOpts are additional server options for the xDS-enabled server.
	serverOpts []grpc.ServerOption
}

// setupTestServer starts the given test service backend as an xDS-enabled
// server, configures the management server with xDS resources that include
// the ext_authz filter on the server-side listener, and creates a new gRPC
// client for the server that is closed when the test completes. It returns
// once the server is serving, and fails the test on any error.
func setupTestServer(t *testing.T, authServerAddr string, extAuthzConfig *v3extauthzfilterpb.ExtAuthz, backend *stubserver.StubServer, opts ...grpc.ServerOption) *grpc.ClientConn {
	t.Helper()
	return setupTestServerWithFilters(t, []*v3httppb.HttpFilter{extAuthzHTTPFilter(authServerAddr, extAuthzConfig)}, backend, opts...)
}

// setupTestServerWithFilters is like setupTestServer, but configures the given
// HTTP filters, in order, ahead of the router filter.
func setupTestServerWithFilters(t *testing.T, filters []*v3httppb.HttpFilter, backend *stubserver.StubServer, opts ...grpc.ServerOption) *grpc.ClientConn {
	t.Helper()
	mgmtServer, nodeID, bootstrapContents, resolverBuilder := setup.ManagementServerAndResolver(t)
	return setupTestServerWithParams(t, testServerParams{
		mgmtServer:        mgmtServer,
		nodeID:            nodeID,
		bootstrapContents: bootstrapContents,
		resolverBuilder:   resolverBuilder,
		filters:           filters,
		backend:           backend,
		serverOpts:        opts,
	})
}

// setupTestServerWithParams is like setupTestServerWithFilters, but lets the
// caller choose the management server and the bootstrap configuration, as well
// as the security configuration and the virtual hosts of the server-side
// listener.
func setupTestServerWithParams(t *testing.T, p testServerParams) *grpc.ClientConn {
	t.Helper()

	// The server closes the connections that it accepts until it enters
	// SERVING mode, so RPCs must not be made before then.
	servingCh := make(chan struct{})
	var servingOnce sync.Once
	cc := startTestServerWithParams(t, p, func(args xds.ServingModeChangeArgs) {
		if args.Mode == connectivity.ServingModeServing {
			servingOnce.Do(func() { close(servingCh) })
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	select {
	case <-servingCh:
	case <-ctx.Done():
		t.Fatalf("Timeout when waiting for the server to enter SERVING mode")
	}
	return cc
}

// startTestServerWithParams is like setupTestServerWithParams, but returns
// without waiting for the server to be serving. It invokes modeCallback for
// every serving mode change reported by the server.
func startTestServerWithParams(t *testing.T, p testServerParams, modeCallback func(xds.ServingModeChangeArgs)) *grpc.ClientConn {
	t.Helper()

	servingModeOpt := xds.ServingModeCallback(func(_ net.Addr, args xds.ServingModeChangeArgs) {
		modeCallback(args)
	})

	// Configure xDS credentials to be used on the server side.
	creds, err := xdscreds.NewServerCredentials(xdscreds.ServerOptions{FallbackCreds: insecure.NewCredentials()})
	if err != nil {
		t.Fatalf("Failed to create server-side xDS credentials: %v", err)
	}
	sopts := append([]grpc.ServerOption{grpc.Creds(creds), servingModeOpt, xds.BootstrapContentsForTesting(p.bootstrapContents)}, p.serverOpts...)
	server, err := xds.NewGRPCServer(sopts...)
	if err != nil {
		t.Fatalf("Failed to create an xDS-enabled gRPC server: %v", err)
	}
	lis, err := testutils.LocalTCPListener()
	if err != nil {
		t.Fatalf("LocalTCPListener() failed: %v", err)
	}
	p.backend.S = server
	p.backend.Listener = lis
	stubserver.StartTestService(t, p.backend)
	t.Cleanup(p.backend.Stop)

	host, _, err := net.SplitHostPort(lis.Addr().String())
	if err != nil {
		t.Fatalf("Failed to parse the address %q of the server: %v", lis.Addr(), err)
	}
	port := testutils.ParsePort(t, lis.Addr().String())

	const serviceName = "service-name"
	resources := e2e.DefaultClientResources(e2e.ResourceParams{
		DialTarget: serviceName,
		NodeID:     p.nodeID,
		Host:       host,
		Port:       port,
		SecLevel:   p.secLevel,
	})
	resources.Listeners = append(resources.Listeners, testServerListener(t, host, port, p.secLevel, p.filters, p.virtualHosts))

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	if err := p.mgmtServer.Update(ctx, resources); err != nil {
		t.Fatalf("Failed to update management server with resources: %v", err)
	}

	// Configure xDS credentials to be used on the client side.
	clientCreds, err := xdscreds.NewClientCredentials(xdscreds.ClientOptions{FallbackCreds: insecure.NewCredentials()})
	if err != nil {
		t.Fatalf("Failed to create client-side xDS credentials: %v", err)
	}
	cc, err := grpc.NewClient("xds:///"+serviceName, grpc.WithTransportCredentials(clientCreds), grpc.WithResolvers(p.resolverBuilder))
	if err != nil {
		t.Fatalf("Failed to create a gRPC client: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

// tcpSocketAddress returns the socket address proto expected in a CheckRequest
// for the given address, which must be a TCP address.
func tcpSocketAddress(t *testing.T, addr net.Addr) *corepb.Address {
	t.Helper()
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		t.Fatalf("Address %v is of type %T, want *net.TCPAddr", addr, addr)
	}
	return &corepb.Address{Address: &corepb.Address_SocketAddress{SocketAddress: &corepb.SocketAddress{
		Address:       tcpAddr.IP.String(),
		PortSpecifier: &corepb.SocketAddress_PortValue{PortValue: uint32(tcpAddr.Port)},
	}}}
}

// Test verifies the scenarios where external authorization is not enabled on
// the server.
func (s) TestServerExtAuthz_FilterNotEnabled(t *testing.T) {
	tests := []struct {
		name          string
		denyAtDisable bool
		statusOnError int32
		wantCode      codes.Code
	}{
		{
			name:          "DenyAtDisable_False",
			denyAtDisable: false,
			wantCode:      codes.OK,
		},
		{
			name:          "DenyAtDisable_True_StatusCodeOnError_Default",
			denyAtDisable: true,
			statusOnError: 0, // Use default status code (403 Forbidden).
			wantCode:      codes.PermissionDenied,
		},
		{
			name:          "DenyAtDisable_True_StatusCodeOnError_Unauthorized",
			denyAtDisable: true,
			statusOnError: http.StatusUnauthorized, // Unauthorized (401) translates to codes.Unauthenticated.
			wantCode:      codes.Unauthenticated,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend, _, _ := newTestServiceBackend(t, nil)
			var checkCount atomic.Int32
			authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				checkCount.Add(1)
				return &v3authpb.CheckResponse{Status: &statuspb.Status{Code: int32(codes.OK)}}, nil
			})

			extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
				FilterEnabled: &corepb.RuntimeFractionalPercent{
					DefaultValue: &v3typepb.FractionalPercent{
						Numerator:   0,
						Denominator: v3typepb.FractionalPercent_HUNDRED,
					},
				},
				DenyAtDisable: &corepb.RuntimeFeatureFlag{
					DefaultValue: wrapperspb.Bool(tt.denyAtDisable),
				},
			}
			if tt.statusOnError != 0 {
				extAuthzCfg.StatusOnError = &v3typepb.HttpStatus{
					Code: v3typepb.StatusCode(tt.statusOnError),
				}
			}

			cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			verifyUnaryRPC(ctx, t, cc, tt.wantCode, nil, nil, nil, nil)
			makeStreamingRPC(ctx, t, cc, tt.wantCode, nil, nil, nil, nil)

			if got := checkCount.Load(); got != 0 {
				t.Fatalf("External authorization server received %d Check RPCs when the filter is not enabled, want 0", got)
			}
		})
	}
}

// Test verifies the scenarios where the call to the external authorization
// server fails, either because the server returns an error or because the
// call exceeds the configured timeout. If failure_mode_allow is false, the
// data plane RPC fails with the status derived from status_on_error.
// Otherwise, the data plane RPC is allowed, and the
// x-envoy-auth-failure-mode-allowed header is added if
// failure_mode_allow_header_add is true.
func (s) TestServerExtAuthz_AuthzRPC_Failure(t *testing.T) {
	authzFailures := []struct {
		name               string
		checkFunc          func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error)
		grpcServiceTimeout *durationpb.Duration
	}{
		{
			name: "AuthzServer_Error",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return nil, status.Error(codes.Internal, "internal server error")
			},
		},
		{
			name: "AuthzServer_Timeout",
			checkFunc: func(ctx context.Context, _ *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				// Wait until context is done to simulate a timeout on the ext_authz RPC.
				<-ctx.Done()
				return nil, ctx.Err()
			},
			grpcServiceTimeout: durationpb.New(defaultTestShortTimeout),
		},
	}
	tests := []struct {
		name                      string
		failureModeAllow          bool
		failureModeAllowHeaderAdd bool
		statusOnError             int32
		wantCode                  codes.Code
		wantHeaders               metadata.MD
	}{
		{
			name:             "FailureModeAllow_False_StatusCodeOnError_Default",
			failureModeAllow: false,
			statusOnError:    0, // Use default status code (403 Forbidden -> codes.PermissionDenied).
			wantCode:         codes.PermissionDenied,
		},
		{
			name:             "FailureModeAllow_False_StatusCodeOnError_Unauthorized",
			failureModeAllow: false,
			statusOnError:    http.StatusUnauthorized, // Unauthorized (401) translates to codes.Unauthenticated.
			wantCode:         codes.Unauthenticated,
		},
		{
			name:             "FailureModeAllow_True",
			failureModeAllow: true,
			wantCode:         codes.OK,
			wantHeaders:      metadata.Pairs(":authority", "service-name"),
		},
		{
			name:                      "FailureModeAllow_True_HeaderAdd",
			failureModeAllow:          true,
			failureModeAllowHeaderAdd: true,
			wantCode:                  codes.OK,
			wantHeaders:               metadata.Pairs(":authority", "service-name", "x-envoy-auth-failure-mode-allowed", "true"),
		},
	}
	for _, failure := range authzFailures {
		t.Run(failure.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)
					authAddr := startServerSideTestAuthzServer(t, failure.checkFunc)

					extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
						Services: &v3extauthzfilterpb.ExtAuthz_GrpcService{
							GrpcService: &corepb.GrpcService{Timeout: failure.grpcServiceTimeout},
						},
						FailureModeAllow:          tt.failureModeAllow,
						FailureModeAllowHeaderAdd: tt.failureModeAllowHeaderAdd,
					}
					if tt.statusOnError != 0 {
						extAuthzCfg.StatusOnError = &v3typepb.HttpStatus{
							Code: v3typepb.StatusCode(tt.statusOnError),
						}
					}

					cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

					ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
					defer cancel()

					verifyUnaryRPC(ctx, t, cc, tt.wantCode, nil, nil, gotUnaryMD, tt.wantHeaders)
					makeStreamingRPC(ctx, t, cc, tt.wantCode, nil, nil, gotStreamingMD, tt.wantHeaders)
				})
			}
		})
	}
}

// Test verifies cases where the external authorization server denies a data
// plane RPC on the server.
func (s) TestServerExtAuthz_DeniedResponse(t *testing.T) {
	tests := []struct {
		name                       string
		checkFunc                  func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error)
		decoderHeaderMutationRules *mutationpb.HeaderMutationRules
		failureModeAllow           bool
		failureModeAllowHeaderAdd  bool
		wantStatus                 codes.Code
		wantTrailer                metadata.MD
		wantHeaders                metadata.MD
	}{
		{
			name: "NoDeniedResponse",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
				}, nil
			},
			wantStatus: codes.PermissionDenied,
		},
		{
			name: "WithDeniedResponse",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							// Unauthorized (401) translates to codes.Unauthenticated.
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Unauthorized},
						},
					},
				}, nil
			},
			wantStatus: codes.Unauthenticated,
		},
		{
			name: "WithDeniedResponse_NoStatusCode",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							// Status is nil, should default to codes.PermissionDenied.
						},
					},
				}, nil
			},
			wantStatus: codes.PermissionDenied,
		},
		{
			name: "WithDeniedResponse_Headers",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "custom-denied-header", Value: "custom-val"}},
							},
						},
					},
				}, nil
			},
			wantStatus:  codes.PermissionDenied,
			wantTrailer: metadata.Pairs("custom-denied-header", "custom-val"),
		},
		{
			name: "WithDeniedResponse_HeaderMutationFails_FailureModeAllow_False",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "disallowed-header", Value: "val"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^disallowed-header$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			wantStatus: codes.PermissionDenied,
		},
		{
			name: "WithDeniedResponse_HeaderMutationFails_FailureModeAllow_True_NoHeaderAdd",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "disallowed-header", Value: "val"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^disallowed-header$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			failureModeAllow:          true,
			failureModeAllowHeaderAdd: false,
			wantStatus:                codes.OK,
			wantHeaders:               metadata.Pairs(":authority", "service-name"),
		},
		{
			name: "WithDeniedResponse_HeaderMutationFails_FailureModeAllow_True_HeaderAdd",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "disallowed-header", Value: "val"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^disallowed-header$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			failureModeAllow:          true,
			failureModeAllowHeaderAdd: true,
			wantStatus:                codes.OK,
			wantHeaders:               metadata.Pairs(":authority", "service-name", "x-envoy-auth-failure-mode-allowed", "true"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)
			authAddr := startServerSideTestAuthzServer(t, tt.checkFunc)

			extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
				DecoderHeaderMutationRules: tt.decoderHeaderMutationRules,
				FailureModeAllow:           tt.failureModeAllow,
				FailureModeAllowHeaderAdd:  tt.failureModeAllowHeaderAdd,
			}

			cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			verifyUnaryRPC(ctx, t, cc, tt.wantStatus, nil, tt.wantTrailer, gotUnaryMD, tt.wantHeaders)
			makeStreamingRPC(ctx, t, cc, tt.wantStatus, nil, tt.wantTrailer, gotStreamingMD, tt.wantHeaders)
		})
	}
}

// Test verifies that when the external authorization server denies a data
// plane RPC with a status message in its CheckResponse, the message is
// included in the status returned to the client.
func (s) TestServerExtAuthz_DeniedResponse_CustomMessage(t *testing.T) {
	const customMsg = "custom denial reason"
	backend, _, _ := newTestServiceBackend(t, nil)
	authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		return &v3authpb.CheckResponse{
			Status: &statuspb.Status{
				Code:    int32(codes.PermissionDenied),
				Message: customMsg,
			},
			HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
				DeniedResponse: &v3authpb.DeniedHttpResponse{
					Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
				},
			},
		}, nil
	})
	cc := setupTestServer(t, authAddr, &v3extauthzfilterpb.ExtAuthz{}, backend)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	err := verifyUnaryRPC(ctx, t, cc, codes.PermissionDenied, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), customMsg) {
		t.Errorf("EmptyCall RPC returned error %v, want its status message to contain %q", err, customMsg)
	}
	err = makeStreamingRPC(ctx, t, cc, codes.PermissionDenied, nil, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), customMsg) {
		t.Errorf("FullDuplexCall RPC returned error %v, want its status message to contain %q", err, customMsg)
	}
}

// Tests verifies the cases where the ext_authz server allows the data plane
// RPC, but does not specify any headers or response headers to add. Verifies
// that the RPC is passed to the handler without modification and that it
// eventually succeeds.
func (s) TestServerExtAuthz_Allowed_NoHTTPResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	initialMetadata := metadata.Pairs("key1", "value1")
	authAddr := startServerSideTestAuthzServer(t, func(ctx context.Context, _ *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return nil, status.Errorf(codes.Internal, "metadata not found in incoming context")
		}
		if len(md["key1"]) == 0 || md["key1"][0] != "value1" {
			return nil, status.Errorf(codes.Internal, "initial metadata not found in CheckRequest, got: %v, want: %v", md, initialMetadata)
		}
		st := &statuspb.Status{Code: int32(codes.OK)}
		return &v3authpb.CheckResponse{Status: st}, nil
	})

	backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)

	extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
		Services: &v3extauthzfilterpb.ExtAuthz_GrpcService{
			GrpcService: &corepb.GrpcService{
				InitialMetadata: []*corepb.HeaderValue{
					{Key: "key1", Value: "value1"},
				},
			},
		},
	}

	cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

	outgoingCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("test-key", "test-value"))
	wantHeaders := metadata.Pairs(":authority", "service-name", "test-key", "test-value")

	verifyUnaryRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotUnaryMD, wantHeaders)
	makeStreamingRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotStreamingMD, wantHeaders)
}

// Tests verifies the case where the ext_authz server allows the data plane RPC
// and specifies headers to be added and removed from the data plane RPC.
// Verifies that the RPC is passed to the handler with the expected headers and
// that it eventually succeeds.
func (s) TestServerExtAuthz_Allowed_WithHeaders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Start a test ext_authz server that allows the data plane RPC.
	authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		st := &statuspb.Status{Code: int32(codes.OK)}
		return &v3authpb.CheckResponse{
			Status: st,
			HttpResponse: &v3authpb.CheckResponse_OkResponse{
				OkResponse: &v3authpb.OkHttpResponse{
					Headers: []*corepb.HeaderValueOption{
						{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},                                   // Allowed.
						{Header: &corepb.HeaderValue{Key: "k2-bin", Value: "v2", RawValue: []byte{0, 1, 2, 3}}}, // Allowed binary header.
						{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}},                                   // Disallowed.
					},
					HeadersToRemove: []string{"k-test-header-to-be-removed"},
				},
			},
		}, nil
	})

	backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)

	extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
		DecoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
			AllowExpression:    &matcherpb.RegexMatcher{Regex: "^k.*"},
			DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
			DisallowIsError:    wrapperspb.Bool(false), // Disallowed header mutations are silently ignored.
		},
	}

	cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

	outgoingCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("k-test-header-to-be-removed", "true"))
	wantHeaders := metadata.Pairs(":authority", "service-name", "k1", "v1", "k2-bin", "\x00\x01\x02\x03")

	verifyUnaryRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotUnaryMD, wantHeaders)
	makeStreamingRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotStreamingMD, wantHeaders)
}

// Test verifies the case where the ext_authz server allows the data plane RPC
// and specifies headers to be added and removed from the data plane RPC. One
// of the specified header mutations is not allowed by the configuration.
// Verifies that the RPC is failed with the status derived from
// status_on_error.
func (s) TestServerExtAuthz_Allowed_WithHeaders_MutationFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Start a test ext_authz server that allows the data plane RPC.
	authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		st := &statuspb.Status{Code: int32(codes.OK)}
		return &v3authpb.CheckResponse{
			Status: st,
			HttpResponse: &v3authpb.CheckResponse_OkResponse{
				OkResponse: &v3authpb.OkHttpResponse{
					Headers: []*corepb.HeaderValueOption{
						{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},                                   // Allowed.
						{Header: &corepb.HeaderValue{Key: "k2-bin", Value: "v2", RawValue: []byte{0, 1, 2, 3}}}, // Allowed binary header.
						{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}},                                   // Disallowed.
					},
					HeadersToRemove: []string{"k-test-header-to-be-removed"},
				},
			},
		}, nil
	})

	backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)

	extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
		StatusOnError: &v3typepb.HttpStatus{
			Code: v3typepb.StatusCode_Unauthorized, // Unauthorized (401) translates to codes.Unauthenticated.
		},
		DecoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
			AllowExpression:    &matcherpb.RegexMatcher{Regex: "^k.*"},
			DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
			DisallowIsError:    wrapperspb.Bool(true), // Disallowed header mutations result in RPC failures.
		},
	}

	cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

	outgoingCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("k-test-header-to-be-removed", "true"))

	verifyUnaryRPC(outgoingCtx, t, cc, codes.Unauthenticated, nil, nil, gotUnaryMD, nil)
	makeStreamingRPC(outgoingCtx, t, cc, codes.Unauthenticated, nil, nil, gotStreamingMD, nil)
}

// Test verifies the case where the ext_authz server allows the data plane RPC
// and specifies headers to be added and removed from the data plane RPC. One
// of the specified header mutations is not allowed by the configuration, but
// failure_mode_allow is set to true. Verifies that the header mutation error is
// ignored, no partial header mutations are applied, and that the data plane
// RPC succeeds with unmutated headers.
func (s) TestServerExtAuthz_Allowed_WithHeaders_MutationFails_FailureModeAllow(t *testing.T) {
	allowedHeaders := []*corepb.HeaderValueOption{
		{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},
		{Header: &corepb.HeaderValue{Key: "k2-bin", Value: "v2", RawValue: []byte{0, 1, 2, 3}}},
	}
	disallowedHeader := &corepb.HeaderValueOption{
		Header: &corepb.HeaderValue{Key: "a1", Value: "v1"},
	}

	tests := []struct {
		name                      string
		failureModeAllowHeaderAdd bool
		headersToAdd              []*corepb.HeaderValueOption
		headersToRemove           []string
		responseHeadersToAdd      []*corepb.HeaderValueOption
		outgoingHeaders           metadata.MD
		wantHeaders               metadata.MD
	}{
		{
			name:                      "OnlyHeaderAddFails_HeaderAdd_False",
			failureModeAllowHeaderAdd: false,
			headersToAdd:              append(allowedHeaders, disallowedHeader),
			headersToRemove:           []string{"k-test-header-to-be-removed"},
			outgoingHeaders:           metadata.Pairs("k-test-header-to-be-removed", "true"),
			wantHeaders:               metadata.Pairs(":authority", "service-name", "k-test-header-to-be-removed", "true"),
		},
		{
			name:                      "OnlyHeaderAddFails_HeaderAdd_True",
			failureModeAllowHeaderAdd: true,
			headersToAdd:              append(allowedHeaders, disallowedHeader),
			headersToRemove:           []string{"k-test-header-to-be-removed"},
			outgoingHeaders:           metadata.Pairs("k-test-header-to-be-removed", "true"),
			wantHeaders:               metadata.Pairs(":authority", "service-name", "k-test-header-to-be-removed", "true", "x-envoy-auth-failure-mode-allowed", "true"),
		},
		{
			name:                      "OnlyHeaderRemoveFails_HeaderAdd_True",
			failureModeAllowHeaderAdd: true,
			headersToAdd:              allowedHeaders,
			headersToRemove:           []string{"a2-header-to-be-removed"},
			outgoingHeaders:           metadata.Pairs("a2-header-to-be-removed", "true"),
			wantHeaders:               metadata.Pairs(":authority", "service-name", "a2-header-to-be-removed", "true", "x-envoy-auth-failure-mode-allowed", "true"),
		},
		{
			name:                      "BothMutationsFail_HeaderAdd_True",
			failureModeAllowHeaderAdd: true,
			headersToAdd:              append(allowedHeaders, disallowedHeader),
			headersToRemove:           []string{"a2-header-to-be-removed"},
			outgoingHeaders:           metadata.Pairs("a2-header-to-be-removed", "true"),
			wantHeaders:               metadata.Pairs(":authority", "service-name", "a2-header-to-be-removed", "true", "x-envoy-auth-failure-mode-allowed", "true"),
		},
		{
			name:                      "OnlyResponseHeaderAddFails_HeaderAdd_True",
			failureModeAllowHeaderAdd: true,
			headersToAdd:              allowedHeaders,
			headersToRemove:           []string{"k-test-header-to-be-removed"},
			responseHeadersToAdd:      []*corepb.HeaderValueOption{disallowedHeader},
			outgoingHeaders:           metadata.Pairs("k-test-header-to-be-removed", "true"),
			wantHeaders:               metadata.Pairs(":authority", "service-name", "k-test-header-to-be-removed", "true", "x-envoy-auth-failure-mode-allowed", "true"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			// Start a test ext_authz server that allows the data plane RPC.
			authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				st := &statuspb.Status{Code: int32(codes.OK)}
				return &v3authpb.CheckResponse{
					Status: st,
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							Headers:              tt.headersToAdd,
							HeadersToRemove:      tt.headersToRemove,
							ResponseHeadersToAdd: tt.responseHeadersToAdd,
						},
					},
				}, nil
			})

			backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)

			extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
				FailureModeAllow:          true,
				FailureModeAllowHeaderAdd: tt.failureModeAllowHeaderAdd,
				DecoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
					AllowExpression:    &matcherpb.RegexMatcher{Regex: "^k.*"},
					DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a[0-9].*"},
					DisallowIsError:    wrapperspb.Bool(true), // Disallowed header mutations result in RPC failures.
				},
			}

			cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

			outgoingCtx := metadata.NewOutgoingContext(ctx, tt.outgoingHeaders)
			verifyUnaryRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotUnaryMD, tt.wantHeaders)
			makeStreamingRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotStreamingMD, tt.wantHeaders)
		})
	}
}

// Test verifies the cases where the ext_authz server allows the data plane RPC
// and specifies response headers to be added to it. Verifies the status of the
// data plane RPCs, the request headers received by the handler, and the
// response headers received by the client.
func (s) TestServerExtAuthz_Allowed_WithResponseHeaders(t *testing.T) {
	allowedHeader := &corepb.HeaderValueOption{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}}
	allowedBinaryHeader := &corepb.HeaderValueOption{Header: &corepb.HeaderValue{Key: "k2-bin", Value: "v2", RawValue: []byte{0, 1, 2, 3}}}
	disallowedHeader := &corepb.HeaderValueOption{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}}

	tests := []struct {
		name                      string
		headersToAdd              []*corepb.HeaderValueOption
		headersToRemove           []string
		responseHeadersToAdd      []*corepb.HeaderValueOption
		disallowIsError           bool
		failureModeAllow          bool
		failureModeAllowHeaderAdd bool
		outgoingHeaders           metadata.MD
		backendRespHeaders        metadata.MD
		wantStatus                codes.Code
		wantHeaders               metadata.MD
		wantRespHeaders           metadata.MD
	}{
		{
			// Allowed response headers are appended to the response headers
			// sent by the handler, and the disallowed one is silently ignored.
			name:                 "MutationFails_IsDisallowedHeader_False",
			headersToRemove:      []string{"k-test-header-to-be-removed"},
			responseHeadersToAdd: []*corepb.HeaderValueOption{allowedHeader, allowedBinaryHeader, disallowedHeader},
			disallowIsError:      false, // Disallowed header mutations are silently ignored.
			outgoingHeaders:      metadata.Pairs("k-test-header-to-be-removed", "true"),
			backendRespHeaders:   metadata.Pairs("test-trailer-key", "test-trailer-value", "k1", "test-trailer-v1"),
			wantStatus:           codes.OK,
			wantHeaders:          metadata.Pairs(":authority", "service-name"),
			wantRespHeaders: metadata.Pairs(
				"test-trailer-key", "test-trailer-value",
				"k1", "test-trailer-v1",
				"k1", "v1",
				"k2-bin", "\x00\x01\x02\x03",
			),
		},
		{
			// One of the response header mutations is not allowed by the
			// configuration, and the data plane RPC fails with
			// PermissionDenied.
			name:                 "MutationFails",
			headersToRemove:      []string{"k-test-header-to-be-removed"},
			responseHeadersToAdd: []*corepb.HeaderValueOption{allowedHeader, allowedBinaryHeader, disallowedHeader},
			disallowIsError:      true, // Disallowed header mutations result in RPC failures.
			outgoingHeaders:      metadata.Pairs("k-test-header-to-be-removed", "true"),
			backendRespHeaders:   metadata.Pairs("test-trailer-key", "test-trailer-value"),
			wantStatus:           codes.PermissionDenied,
		},
		{
			// The response header mutation fails validation, but
			// failure_mode_allow is true. The data plane RPC succeeds with the
			// failure mode header added to the request headers, and the
			// invalid response header is not added.
			name:                      "MutationFails_FailureModeAllow",
			responseHeadersToAdd:      []*corepb.HeaderValueOption{disallowedHeader},
			disallowIsError:           true,
			failureModeAllow:          true,
			failureModeAllowHeaderAdd: true,
			backendRespHeaders:        metadata.Pairs("test-header-key", "test-header-value"),
			wantStatus:                codes.OK,
			wantHeaders:               metadata.Pairs(":authority", "service-name", "x-envoy-auth-failure-mode-allowed", "true"),
			wantRespHeaders:           metadata.Pairs("test-header-key", "test-header-value"),
		},
		{
			// Both request and response header mutations are allowed and
			// applied to the data plane RPC.
			name:                 "MutationsSucceed",
			headersToAdd:         []*corepb.HeaderValueOption{allowedHeader},
			headersToRemove:      []string{"k-test-header-to-be-removed"},
			responseHeadersToAdd: []*corepb.HeaderValueOption{allowedBinaryHeader},
			disallowIsError:      true, // Disallowed header mutations result in RPC failures.
			outgoingHeaders:      metadata.Pairs("k-test-header-to-be-removed", "true"),
			backendRespHeaders:   metadata.Pairs("test-trailer-key", "test-trailer-value"),
			wantStatus:           codes.OK,
			wantHeaders:          metadata.Pairs(":authority", "service-name", "k1", "v1"),
			wantRespHeaders: metadata.Pairs(
				"test-trailer-key", "test-trailer-value",
				"k2-bin", "\x00\x01\x02\x03",
			),
		},
		{
			// The append actions are evaluated against the response headers
			// sent by the handler, as opposed to an empty set of headers.
			name: "MutationsSucceed_AppendActions",
			responseHeadersToAdd: []*corepb.HeaderValueOption{
				{Header: &corepb.HeaderValue{Key: "k-append", Value: "authz"}, AppendAction: corepb.HeaderValueOption_APPEND_IF_EXISTS_OR_ADD},
				{Header: &corepb.HeaderValue{Key: "k-add-if-absent", Value: "authz"}, AppendAction: corepb.HeaderValueOption_ADD_IF_ABSENT},
				{Header: &corepb.HeaderValue{Key: "k-overwrite-or-add", Value: "authz"}, AppendAction: corepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD},
				{Header: &corepb.HeaderValue{Key: "k-overwrite-if-exists", Value: "authz"}, AppendAction: corepb.HeaderValueOption_OVERWRITE_IF_EXISTS},
			},
			disallowIsError: true, // Disallowed header mutations result in RPC failures.
			backendRespHeaders: metadata.Pairs(
				"k-append", "handler",
				"k-add-if-absent", "handler",
				"k-overwrite-or-add", "handler",
				"k-overwrite-if-exists", "handler",
			),
			wantStatus:  codes.OK,
			wantHeaders: metadata.Pairs(":authority", "service-name"),
			wantRespHeaders: metadata.MD{
				"k-append":              {"handler", "authz"},
				"k-add-if-absent":       {"handler"},
				"k-overwrite-or-add":    {"authz"},
				"k-overwrite-if-exists": {"authz"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			// Start a test ext_authz server that allows the data plane RPC.
			authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							Headers:              tt.headersToAdd,
							HeadersToRemove:      tt.headersToRemove,
							ResponseHeadersToAdd: tt.responseHeadersToAdd,
						},
					},
				}, nil
			})

			backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, tt.backendRespHeaders)

			extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
				FailureModeAllow:          tt.failureModeAllow,
				FailureModeAllowHeaderAdd: tt.failureModeAllowHeaderAdd,
				DecoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
					AllowExpression:    &matcherpb.RegexMatcher{Regex: "^k.*"},
					DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
					DisallowIsError:    wrapperspb.Bool(tt.disallowIsError),
				},
			}

			cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

			outgoingCtx := metadata.NewOutgoingContext(ctx, tt.outgoingHeaders)
			verifyUnaryRPC(outgoingCtx, t, cc, tt.wantStatus, tt.wantRespHeaders, nil, gotUnaryMD, tt.wantHeaders)
			makeStreamingRPC(outgoingCtx, t, cc, tt.wantStatus, tt.wantRespHeaders, nil, gotStreamingMD, tt.wantHeaders)
		})
	}
}

// Test verifies the cases where the ext_authz server allows the data plane RPC
// and specifies response headers to add. Verifies that they are applied to the
// response headers of the handler, no matter how the handler provides them and
// what causes them to be sent, or, if the response is Trailers-Only (no
// response headers), to the trailers set by the handler instead, and never to
// both.
func (s) TestServerExtAuthz_Allowed_WithResponseHeaders_AppliedToHeadersOrTrailers(t *testing.T) {
	// The response headers of the handler, in two parts so that the handler
	// can set one and send the other.
	handlerHeaders1 := metadata.Pairs("handler-key", "handler-value", "k2", "handler-v2")
	handlerHeaders2 := metadata.Pairs("k1", "handler-v1")
	handlerHeaders := metadata.Join(handlerHeaders1, handlerHeaders2)
	handlerTrailers := metadata.Pairs("handler-trailer-key", "handler-trailer-value")
	// The appended header value is added after the one set by the handler,
	// and the overwritten one replaces it.
	wantRespHeaders := metadata.Pairs("handler-key", "handler-value", "k1", "handler-v1", "k1", "v1", "k2", "v2")

	tests := []struct {
		name            string
		handlerResp     backendResponse
		wantStatus      codes.Code
		wantRespHeaders metadata.MD
		wantTrailers    metadata.MD
	}{
		{
			// The handler sets some of its response headers, and then sends
			// the others explicitly.
			name:            "HeadersSet_OthersSentExplicitly",
			handlerResp:     backendResponse{setHeaders: handlerHeaders1, sendHeaders: handlerHeaders2, trailers: handlerTrailers},
			wantStatus:      codes.OK,
			wantRespHeaders: wantRespHeaders,
			wantTrailers:    handlerTrailers,
		},
		{
			// The handler sets its response headers, which are sent along
			// with its first message.
			name:            "HeadersSet_SentWithFirstMessage",
			handlerResp:     backendResponse{setHeaders: handlerHeaders, trailers: handlerTrailers, sendMessage: true},
			wantStatus:      codes.OK,
			wantRespHeaders: wantRespHeaders,
			wantTrailers:    handlerTrailers,
		},
		{
			// The handler does not set response headers, which is how most
			// handlers behave. Response headers are still sent along with its
			// first message.
			name:            "NoHeadersSet_SentWithFirstMessage",
			handlerResp:     backendResponse{trailers: handlerTrailers, sendMessage: true},
			wantStatus:      codes.OK,
			wantRespHeaders: metadata.Pairs("k1", "v1", "k2", "v2"),
			wantTrailers:    handlerTrailers,
		},
		{
			// The handler sets its response headers and fails the RPC without
			// sending a message. The response headers are sent along with the
			// status of the RPC, in a response that is not Trailers-Only.
			name:            "HeadersSet_SentWithStatus",
			handlerResp:     backendResponse{setHeaders: handlerHeaders, trailers: handlerTrailers, err: status.Error(codes.Aborted, "handler error")},
			wantStatus:      codes.Aborted,
			wantRespHeaders: wantRespHeaders,
			wantTrailers:    handlerTrailers,
		},
		{
			// Trailers-Only: the handler fails the RPC after setting
			// trailers, without setting or sending response headers.
			name: "TrailersOnly_HandlerFails",
			handlerResp: backendResponse{
				trailers: metadata.Pairs("handler-key", "handler-value", "k1", "handler-v1", "k2", "handler-v2"),
				err:      status.Error(codes.Aborted, "handler error"),
			},
			wantStatus:   codes.Aborted,
			wantTrailers: metadata.Pairs("handler-key", "handler-value", "k1", "handler-v1", "k1", "v1", "k2", "v2"),
		},
		{
			// Trailers-Only: the handler completes the RPC successfully
			// without setting or sending anything, which only a streaming
			// handler can do. The response headers to add end up being the
			// only trailers.
			name:         "TrailersOnly_HandlerSucceeds",
			handlerResp:  backendResponse{},
			wantStatus:   codes.OK,
			wantTrailers: metadata.Pairs("k1", "v1", "k2", "v2"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							ResponseHeadersToAdd: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},
								{
									Header:       &corepb.HeaderValue{Key: "k2", Value: "v2"},
									AppendAction: corepb.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
								},
							},
						},
					},
				}, nil
			})

			cc := setupTestServer(t, authAddr, &v3extauthzfilterpb.ExtAuthz{}, newBackendWithResponse(tt.handlerResp))

			// A unary RPC that succeeds carries a response message, so its
			// response is never Trailers-Only.
			if tt.wantRespHeaders != nil || tt.handlerResp.err != nil {
				verifyUnaryRPC(ctx, t, cc, tt.wantStatus, tt.wantRespHeaders, tt.wantTrailers, nil, nil)
			}
			makeStreamingRPC(ctx, t, cc, tt.wantStatus, tt.wantRespHeaders, tt.wantTrailers, nil, nil)
		})
	}
}

// Test verifies the case where the ext_authz server allows the data plane RPC
// and specifies response headers to add, but a filter that comes after
// ext_authz rejects the RPC. Verifies that the response is Trailers-Only, and
// that the response headers specified by the ext_authz server are added to
// its trailers.
func (s) TestServerExtAuthz_Allowed_WithResponseHeaders_LaterFilterRejects(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		return &v3authpb.CheckResponse{
			Status: &statuspb.Status{Code: int32(codes.OK)},
			HttpResponse: &v3authpb.CheckResponse_OkResponse{
				OkResponse: &v3authpb.OkHttpResponse{
					ResponseHeadersToAdd: []*corepb.HeaderValueOption{
						{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},
					},
				},
			},
		}, nil
	})

	// An RBAC filter that denies every RPC.
	rbacFilter := e2e.HTTPFilter("rbac", &v3rbacfilterpb.RBAC{
		Rules: &v3rbacpb.RBAC{
			Action: v3rbacpb.RBAC_DENY,
			Policies: map[string]*v3rbacpb.Policy{
				"anyone": {
					Permissions: []*v3rbacpb.Permission{{Rule: &v3rbacpb.Permission_Any{Any: true}}},
					Principals:  []*v3rbacpb.Principal{{Identifier: &v3rbacpb.Principal_Any{Any: true}}},
				},
			},
		},
	})
	backend, _, _ := newTestServiceBackend(t, nil)
	filters := []*v3httppb.HttpFilter{extAuthzHTTPFilter(authAddr, &v3extauthzfilterpb.ExtAuthz{}), rbacFilter}
	cc := setupTestServerWithFilters(t, filters, backend)

	wantTrailers := metadata.Pairs("k1", "v1")
	verifyUnaryRPC(ctx, t, cc, codes.PermissionDenied, nil, wantTrailers, nil, nil)
	makeStreamingRPC(ctx, t, cc, codes.PermissionDenied, nil, wantTrailers, nil, nil)
}

// Test verifies the cases where the ext_authz server does not specify response
// headers to add, but the stream of the data plane RPC is still wrapped by the
// filter to provide mutated request headers to the handler. Verifies that the
// handler can still use the APIs that require the ServerTransportStream of the
// RPC itself to be in its context, such as grpc.ClientSupportedCompressors.
func (s) TestServerExtAuthz_Allowed_NoResponseHeaders_ServerTransportStreamNotWrapped(t *testing.T) {
	tests := []struct {
		name                      string
		checkFunc                 func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error)
		failureModeAllow          bool
		failureModeAllowHeaderAdd bool
		wantHeaders               metadata.MD
	}{
		{
			name: "RequestHeaderMutation",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},
							},
						},
					},
				}, nil
			},
			wantHeaders: metadata.Pairs(":authority", "service-name", "k1", "v1"),
		},
		{
			name: "FailureModeAllow_HeaderAdd",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return nil, status.Error(codes.Internal, "internal server error")
			},
			failureModeAllow:          true,
			failureModeAllowHeaderAdd: true,
			wantHeaders:               metadata.Pairs(":authority", "service-name", "x-envoy-auth-failure-mode-allowed", "true"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authAddr := startServerSideTestAuthzServer(t, tt.checkFunc)

			backend := &stubserver.StubServer{
				EmptyCallF: func(ctx context.Context, _ *testpb.Empty) (*testpb.Empty, error) {
					// Verify that the handler runs with the stream wrapped by
					// the filter, by checking the mutated request headers.
					md, _ := metadata.FromIncomingContext(ctx)
					if err := compareMetadata(md, tt.wantHeaders); err != nil {
						return nil, status.Errorf(codes.Internal, "Unexpected header metadata received by the server handler: %v", err)
					}
					if _, err := grpc.ClientSupportedCompressors(ctx); err != nil {
						return nil, status.Errorf(codes.Internal, "grpc.ClientSupportedCompressors() failed: %v", err)
					}
					return &testpb.Empty{}, nil
				},
			}

			extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
				FailureModeAllow:          tt.failureModeAllow,
				FailureModeAllowHeaderAdd: tt.failureModeAllowHeaderAdd,
			}
			cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			client := testgrpc.NewTestServiceClient(cc)
			if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
				t.Fatalf("EmptyCall() failed: %v", err)
			}
		})
	}
}

// Test verifies the scenario where allowed_headers and disallowed_headers are
// configured on the server filter. Verifies that the CheckRequest sent to the
// authorization server only includes headers matching allowed_headers and
// excludes headers matching disallowed_headers.
func (s) TestServerExtAuthz_RequestHeaderFiltering(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	authAddr := startServerSideTestAuthzServer(t, func(_ context.Context, req *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		gotCheckMD := metadata.MD{}
		for _, h := range req.GetAttributes().GetRequest().GetHttp().GetHeaderMap().GetHeaders() {
			gotCheckMD.Append(h.GetKey(), string(h.GetRawValue()))
		}
		wantCheckHeaders := metadata.Pairs(
			"allow-header-1", "val1",
			"exact-header", "val2",
		)
		if err := compareMetadata(gotCheckMD, wantCheckHeaders); err != nil {
			return nil, status.Errorf(codes.Internal, "Unexpected headers in CheckRequest: %v", err)
		}
		return &v3authpb.CheckResponse{Status: &statuspb.Status{Code: int32(codes.OK)}}, nil
	})

	backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)

	extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
		AllowedHeaders: &matcherpb.ListStringMatcher{
			Patterns: []*matcherpb.StringMatcher{
				{MatchPattern: &matcherpb.StringMatcher_Prefix{Prefix: "allow-"}},
				{MatchPattern: &matcherpb.StringMatcher_Exact{Exact: "exact-header"}},
			},
		},
		DisallowedHeaders: &matcherpb.ListStringMatcher{
			Patterns: []*matcherpb.StringMatcher{
				{MatchPattern: &matcherpb.StringMatcher_Prefix{Prefix: "allow-disallowed-"}},
			},
		},
	}

	cc := setupTestServer(t, authAddr, extAuthzCfg, backend)

	outgoingCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(
		"allow-header-1", "val1",
		"exact-header", "val2",
		"allow-disallowed-header", "val3",
		"random-header", "val4",
	))
	wantHeaders := metadata.Pairs(
		":authority", "service-name",
		"allow-header-1", "val1",
		"exact-header", "val2",
		"allow-disallowed-header", "val3",
		"random-header", "val4",
	)

	verifyUnaryRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotUnaryMD, wantHeaders)
	makeStreamingRPC(outgoingCtx, t, cc, codes.OK, nil, nil, gotStreamingMD, wantHeaders)
}

// Test verifies that the CheckRequest sent to the authorization server contains
// the expected attributes (HTTP method, path, protocol, size, time, headers)
// for both Unary and Streaming RPCs, and that the server-side source and
// destination peers carry the addresses of the two ends of the connection that
// the RPC came in on, with the IP address and the port in separate fields, per
// gRFC A92. It also verifies that the grpc_service initial_metadata is sent
// only as Check RPC metadata (and not in the header_map), and that data plane
// headers are sent only in the header_map (and not as Check RPC metadata).
func (s) TestServerExtAuthz_CheckRequestAttributes(t *testing.T) {
	for _, tc := range []struct {
		rpcType  string
		wantPath string
		makeRPC  func(ctx context.Context, client testgrpc.TestServiceClient) error
	}{
		{
			rpcType:  "Unary",
			wantPath: "/grpc.testing.TestService/EmptyCall",
			makeRPC: func(ctx context.Context, client testgrpc.TestServiceClient) error {
				_, err := client.EmptyCall(ctx, &testpb.Empty{}, grpc.WaitForReady(true))
				return err
			},
		},
		{
			rpcType:  "Streaming",
			wantPath: "/grpc.testing.TestService/FullDuplexCall",
			makeRPC: func(ctx context.Context, client testgrpc.TestServiceClient) error {
				stream, err := client.FullDuplexCall(ctx)
				if err != nil {
					return err
				}
				stream.Send(&testpb.StreamingOutputCallRequest{})
				stream.CloseSend()
				_, err = stream.Recv()
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			},
		},
	} {
		t.Run(tc.rpcType, func(t *testing.T) {
			var capturedReq atomic.Pointer[v3authpb.CheckRequest]
			var capturedCheckMD atomic.Pointer[metadata.MD]

			authServerAddr := startServerSideTestAuthzServer(t, func(ctx context.Context, req *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				md, _ := metadata.FromIncomingContext(ctx)
				capturedCheckMD.Store(&md)
				capturedReq.Store(req)
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{},
					},
				}, nil
			})

			// The handlers capture the peer of the data plane RPC, whose
			// address is that of the client as seen by the server.
			var capturedPeer atomic.Pointer[peer.Peer]
			backend := &stubserver.StubServer{
				EmptyCallF: func(ctx context.Context, _ *testpb.Empty) (*testpb.Empty, error) {
					p, _ := peer.FromContext(ctx)
					capturedPeer.Store(p)
					return &testpb.Empty{}, nil
				},
				FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
					p, _ := peer.FromContext(stream.Context())
					capturedPeer.Store(p)
					for {
						_, err := stream.Recv()
						if errors.Is(err, io.EOF) {
							return nil
						}
						if err != nil {
							return err
						}
					}
				},
			}

			const initialMDKey, initialMDValue = "initial-md-key", "initial-md-value"
			extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
				Services: &v3extauthzfilterpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						InitialMetadata: []*corepb.HeaderValue{
							{Key: initialMDKey, Value: initialMDValue},
						},
					},
				},
				// The peers of the connection have no certificates to include,
				// since the connection is not secured.
				IncludePeerCertificate: true,
			}
			cc := setupTestServer(t, authServerAddr, extAuthzCfg, backend)

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			callCtx := metadata.AppendToOutgoingContext(ctx, "custom-client-header", "client-header-value")
			client := testgrpc.NewTestServiceClient(cc)
			if err := tc.makeRPC(callCtx, client); err != nil {
				t.Fatalf("%s RPC failed: %v", tc.rpcType, err)
			}

			req := capturedReq.Load()
			if req == nil {
				t.Fatal("ExtAuthz CheckRPC was not invoked")
			}

			attrs := req.GetAttributes()
			if attrs == nil {
				t.Fatal("ExtAuthz CheckRPC attributes is nil")
			}

			// Verify Request HTTP fields.
			reqHTTP := attrs.GetRequest().GetHttp()
			if reqHTTP == nil {
				t.Fatal("Request.Http is nil")
			}
			if reqHTTP.GetMethod() != "POST" {
				t.Errorf("Method = %v, want POST", reqHTTP.GetMethod())
			}
			if reqHTTP.GetPath() != tc.wantPath {
				t.Errorf("Path = %v, want %v", reqHTTP.GetPath(), tc.wantPath)
			}
			if reqHTTP.GetProtocol() != "HTTP/2" {
				t.Errorf("Protocol = %v, want HTTP/2", reqHTTP.GetProtocol())
			}
			if reqHTTP.GetSize() != -1 {
				t.Errorf("Size = %v, want -1", reqHTTP.GetSize())
			}
			if attrs.GetRequest().GetTime() == nil {
				t.Error("Request.Time is nil, want non-nil")
			}

			gotCheckHeaders := metadata.MD{}
			for _, h := range reqHTTP.GetHeaderMap().GetHeaders() {
				gotCheckHeaders.Append(h.GetKey(), string(h.GetRawValue()))
			}
			// The grpc_service initial_metadata is metadata for the Check RPC
			// itself and must not leak into the data plane header_map.
			if v := gotCheckHeaders.Get(initialMDKey); len(v) != 0 {
				t.Errorf("CheckRequest header_map contains grpc_service initial_metadata %q: %v", initialMDKey, v)
			}
			wantCheckHeaders := metadata.Pairs(
				":authority", "service-name",
				"custom-client-header", "client-header-value",
			)
			if err := compareMetadata(gotCheckHeaders, wantCheckHeaders); err != nil {
				t.Errorf("Unexpected headers in CheckRequest: %v", err)
			}

			// Verify the metadata of the Check RPC itself: it must carry the
			// grpc_service initial_metadata, but not the data plane headers
			// (which belong only in the header_map).
			checkMD := *capturedCheckMD.Load()
			if got := checkMD.Get(initialMDKey); len(got) != 1 || got[0] != initialMDValue {
				t.Errorf("Check RPC metadata %q = %v, want [%q]", initialMDKey, got, initialMDValue)
			}
			if got := checkMD.Get("custom-client-header"); len(got) != 0 {
				t.Errorf("Check RPC metadata contains data plane header %q: %v", "custom-client-header", got)
			}

			// Per gRFC A92, on the server side the source and the destination
			// are the two ends of the connection that the RPC came in on: the
			// source address is the address of the client, and the destination
			// address is the address that the server is listening on. The
			// principals and the certificate are unset, since the connection
			// is not secured.
			p := capturedPeer.Load()
			if p == nil {
				t.Fatal("The handler did not capture the peer of the data plane RPC")
			}
			serverAddr, err := net.ResolveTCPAddr("tcp", backend.Address)
			if err != nil {
				t.Fatalf("Failed to parse the address %q of the server: %v", backend.Address, err)
			}
			wantSource := &v3authpb.AttributeContext_Peer{Address: tcpSocketAddress(t, p.Addr)}
			if diff := cmp.Diff(wantSource, attrs.GetSource(), protocmp.Transform()); diff != "" {
				t.Errorf("Unexpected source in CheckRequest (-want, +got):\n%s", diff)
			}
			wantDestination := &v3authpb.AttributeContext_Peer{Address: tcpSocketAddress(t, serverAddr)}
			if diff := cmp.Diff(wantDestination, attrs.GetDestination(), protocmp.Transform()); diff != "" {
				t.Errorf("Unexpected destination in CheckRequest (-want, +got):\n%s", diff)
			}
		})
	}
}

// Test verifies the source and destination peers in the CheckRequest sent to
// the authorization server when the connection that the data plane RPC came
// in on is secured with mTLS. Per gRFC A92:
//   - The source principal is derived from the certificate of the client, and
//     that certificate is included since include_peer_certificate is set.
//   - The destination principal is derived from the certificate of the server,
//     whose certificate is never included.
func (s) TestServerExtAuthz_CheckRequestAttributes_MTLS(t *testing.T) {
	var capturedReq atomic.Pointer[v3authpb.CheckRequest]
	authServerAddr := startServerSideTestAuthzServer(t, func(_ context.Context, req *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		capturedReq.Store(req)
		return &v3authpb.CheckResponse{Status: &statuspb.Status{Code: int32(codes.OK)}}, nil
	})

	backend, _, _ := newTestServiceBackend(t, nil)

	// The default bootstrap configuration contains the certificate providers
	// needed for mTLS: the client presents x509/client1_cert.pem and the
	// server presents x509/server1_cert.pem.
	mgmtServer, nodeID, bootstrapContents, resolverBuilder := setup.ManagementServerAndResolver(t)
	cc := setupTestServerWithParams(t, testServerParams{
		mgmtServer:        mgmtServer,
		nodeID:            nodeID,
		bootstrapContents: bootstrapContents,
		resolverBuilder:   resolverBuilder,
		secLevel:          e2e.SecurityLevelMTLS,
		filters:           []*v3httppb.HttpFilter{extAuthzHTTPFilter(authServerAddr, &v3extauthzfilterpb.ExtAuthz{IncludePeerCertificate: true})},
		backend:           backend,
	})

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	verifyUnaryRPC(ctx, t, cc, codes.OK, nil, nil, nil, nil)

	req := capturedReq.Load()
	if req == nil {
		t.Fatal("ExtAuthz CheckRPC was not invoked")
	}
	source, destination := req.GetAttributes().GetSource(), req.GetAttributes().GetDestination()

	// The certificate of the client has no SAN, so the principal is its
	// subject in RFC 2253 format.
	if got, want := source.GetPrincipal(), "CN=test-client1,O=gRPC,L=SVL,ST=CA,C=US"; got != want {
		t.Errorf("Source principal in CheckRequest = %q, want %q", got, want)
	}

	// The certificate of the client is PEM encoded and then URL encoded. It is
	// decoded here with a decoder that, unlike a query string decoder, does
	// not treat "+" as an encoded space, which is how the external
	// authorization server may decode it.
	clientCertPEM, err := os.ReadFile(testdata.Path("x509/client1_cert.pem"))
	if err != nil {
		t.Fatalf("Failed to read the certificate of the client: %v", err)
	}
	wantCert, _ := pem.Decode(clientCertPEM)
	if wantCert == nil {
		t.Fatal("Failed to decode the PEM block of the certificate of the client")
	}
	decoded, err := url.PathUnescape(source.GetCertificate())
	if err != nil {
		t.Fatalf("Failed to URL decode the source certificate %q in CheckRequest: %v", source.GetCertificate(), err)
	}
	gotCert, _ := pem.Decode([]byte(decoded))
	if gotCert == nil {
		t.Fatalf("Failed to decode the PEM block of the source certificate in CheckRequest: %q", decoded)
	}
	if gotCert.Type != "CERTIFICATE" || !bytes.Equal(gotCert.Bytes, wantCert.Bytes) {
		t.Errorf("Source certificate in CheckRequest is a %q block that does not match the certificate of the client", gotCert.Type)
	}

	// The certificate of the server has a DNS SAN and no URI SAN, so the
	// principal is its DNS SAN. The certificate presented by the server is
	// available only on Go versions where tls.ConnectionState has a
	// LocalCertificate field (Go 1.27+); the principal is unset otherwise.
	wantDestinationPrincipal := ""
	if _, ok := reflect.TypeOf(tls.ConnectionState{}).FieldByName("LocalCertificate"); ok {
		wantDestinationPrincipal = "*.test.example.com"
	}
	if got := destination.GetPrincipal(); got != wantDestinationPrincipal {
		t.Errorf("Destination principal in CheckRequest = %q, want %q", got, wantDestinationPrincipal)
	}
	if got := destination.GetCertificate(); got != "" {
		t.Errorf("Destination certificate in CheckRequest = %q, want it to be unset", got)
	}
}

// Test verifies that a per-route configuration can disable the ExtAuthz filter
// on a specific route on the server side while other routes remain protected.
func (s) TestServerExtAuthz_PerRouteOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	// Authz server denies all requests
	authServerAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		return &v3authpb.CheckResponse{
			Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
			HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
				DeniedResponse: &v3authpb.DeniedHttpResponse{
					Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
				},
			},
		}, nil
	})

	backend, _, _ := newTestServiceBackend(t, nil)

	// Configure Routes on the server-side Listener.
	vhs := []*v3routepb.VirtualHost{
		{
			Domains: []string{"*"},
			Routes: []*v3routepb.Route{
				// Route 1: EmptyCall with header - ExtAuthz disabled via TypedPerFilterConfig override
				{
					Match: &v3routepb.RouteMatch{
						PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/EmptyCall"},
						Headers: []*v3routepb.HeaderMatcher{
							{
								Name:                 "x-disable-ext-authz",
								HeaderMatchSpecifier: &v3routepb.HeaderMatcher_ExactMatch{ExactMatch: "true"},
							},
						},
					},
					Action: &v3routepb.Route_NonForwardingAction{},
					TypedPerFilterConfig: map[string]*anypb.Any{
						"com.google.grpc.ext_authz": testutils.MarshalAny(t, &v3routepb.FilterConfig{
							Disabled: true,
						}),
					},
				},
				// Route 2: FullDuplexCall with header - ExtAuthz disabled via TypedPerFilterConfig override
				{
					Match: &v3routepb.RouteMatch{
						PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/FullDuplexCall"},
						Headers: []*v3routepb.HeaderMatcher{
							{
								Name:                 "x-disable-ext-authz",
								HeaderMatchSpecifier: &v3routepb.HeaderMatcher_ExactMatch{ExactMatch: "true"},
							},
						},
					},
					Action: &v3routepb.Route_NonForwardingAction{},
					TypedPerFilterConfig: map[string]*anypb.Any{
						"com.google.grpc.ext_authz": testutils.MarshalAny(t, &v3routepb.FilterConfig{
							Disabled: true,
						}),
					},
				},
				// Route 3: EmptyCall without header - protected by ExtAuthz (will be denied)
				{
					Match: &v3routepb.RouteMatch{
						PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/EmptyCall"},
					},
					Action: &v3routepb.Route_NonForwardingAction{},
				},
				// Route 4: FullDuplexCall without header - protected by ExtAuthz (will be denied)
				{
					Match: &v3routepb.RouteMatch{
						PathSpecifier: &v3routepb.RouteMatch_Prefix{Prefix: "/grpc.testing.TestService/FullDuplexCall"},
					},
					Action: &v3routepb.Route_NonForwardingAction{},
				},
			},
		},
	}

	mgmtServer, nodeID, bootstrapContents, resolverBuilder := setup.ManagementServerAndResolver(t)
	cc := setupTestServerWithParams(t, testServerParams{
		mgmtServer:        mgmtServer,
		nodeID:            nodeID,
		bootstrapContents: bootstrapContents,
		resolverBuilder:   resolverBuilder,
		filters:           []*v3httppb.HttpFilter{extAuthzHTTPFilter(authServerAddr, &v3extauthzfilterpb.ExtAuthz{})},
		virtualHosts:      vhs,
		backend:           backend,
	})

	// Protected routes: EmptyCall and FullDuplexCall hit Routes 3 & 4 -> Denied by ExtAuthz
	verifyUnaryRPC(ctx, t, cc, codes.PermissionDenied, nil, nil, nil, nil)
	makeStreamingRPC(ctx, t, cc, codes.PermissionDenied, nil, nil, nil, nil)

	// Disabled routes: EmptyCall and FullDuplexCall with header hit Routes 1 & 2 -> Filter disabled on route -> Succeeded
	disabledCtx := metadata.AppendToOutgoingContext(ctx, "x-disable-ext-authz", "true")
	verifyUnaryRPC(disabledCtx, t, cc, codes.OK, nil, nil, nil, nil)
	makeStreamingRPC(disabledCtx, t, cc, codes.OK, nil, nil, nil, nil)
}

// Test verifies that server-side metrics are emitted correctly during RPC
// execution across different authorization outcomes. Each subtest makes a
// single RPC, so every expected metric is checked to have been recorded
// exactly once, with a value of 1.
func (s) TestServerExtAuthz_ServerMetrics(t *testing.T) {
	const (
		allowedRPCs        = "grpc.server_ext_authz.allowed_rpcs"
		deniedRPCs         = "grpc.server_ext_authz.denied_rpcs"
		filterDisabledRPCs = "grpc.server_ext_authz.filter_disabled_rpcs"
		failedRPCs         = "grpc.server_ext_authz.failed_rpcs"
	)
	tests := []struct {
		name                       string
		checkFunc                  func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error)
		filterEnabled              *corepb.RuntimeFractionalPercent
		denyAtDisable              *corepb.RuntimeFeatureFlag
		decoderHeaderMutationRules *mutationpb.HeaderMutationRules
		failureModeAllow           bool
		wantCode                   codes.Code
		// wantMetrics lists the ext_authz metrics expected to be recorded for
		// the RPC. None of the other ext_authz metrics may be recorded.
		wantMetrics []string
	}{
		{
			name: "Allowed_RPCs",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
				}, nil
			},
			wantCode:    codes.OK,
			wantMetrics: []string{allowedRPCs},
		},
		{
			name: "Allowed_RPCs_WithHeaderMutations",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "k1", Value: "v1"}},
							},
							HeadersToRemove: []string{"k2"},
							ResponseHeadersToAdd: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "k3", Value: "v3"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				AllowExpression:    &matcherpb.RegexMatcher{Regex: "^k.*"},
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			wantCode:    codes.OK,
			wantMetrics: []string{allowedRPCs},
		},
		{
			name: "Denied_RPCs",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
				}, nil
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs},
		},
		{
			name: "Denied_RPCs_WithDeniedResponse",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
						},
					},
				}, nil
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs},
		},
		{
			name: "Denied_RPCs_WithDeniedResponseHeaders",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "custom-denied-header", Value: "custom-val"}},
							},
						},
					},
				}, nil
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs},
		},
		{
			name: "Failed_RPCs_DeniedHeaderMutationFailed",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "disallowed-header", Value: "val"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^disallowed-header$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs, failedRPCs},
		},
		{
			name: "Failed_RPCs_DeniedHeaderMutationFailed_FailureModeAllow",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.PermissionDenied)},
					HttpResponse: &v3authpb.CheckResponse_DeniedResponse{
						DeniedResponse: &v3authpb.DeniedHttpResponse{
							Status: &v3typepb.HttpStatus{Code: v3typepb.StatusCode_Forbidden},
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "disallowed-header", Value: "val"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^disallowed-header$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			failureModeAllow: true,
			wantCode:         codes.OK,
			wantMetrics:      []string{failedRPCs, allowedRPCs},
		},
		{
			name: "FilterDisabled_RPCs",
			filterEnabled: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator:   0,
					Denominator: v3typepb.FractionalPercent_HUNDRED,
				},
			},
			wantCode:    codes.OK,
			wantMetrics: []string{allowedRPCs, filterDisabledRPCs},
		},
		{
			name: "FilterDisabled_RPCs_DenyAtDisable",
			filterEnabled: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator:   0,
					Denominator: v3typepb.FractionalPercent_HUNDRED,
				},
			},
			denyAtDisable: &corepb.RuntimeFeatureFlag{DefaultValue: wrapperspb.Bool(true)},
			wantCode:      codes.PermissionDenied,
			wantMetrics:   []string{deniedRPCs, filterDisabledRPCs},
		},
		{
			name: "Failed_RPCs",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return nil, status.Error(codes.Internal, "internal server error")
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs, failedRPCs},
		},
		{
			name: "Failed_RPCs_FailureModeAllow",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return nil, status.Error(codes.Internal, "internal server error")
			},
			failureModeAllow: true,
			wantCode:         codes.OK,
			wantMetrics:      []string{failedRPCs, allowedRPCs},
		},
		{
			name: "Failed_RPCs_HeaderMutationFailed",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs, failedRPCs},
		},
		{
			name: "Failed_RPCs_HeaderMutationFailed_FailureModeAllow",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							Headers: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			failureModeAllow: true,
			wantCode:         codes.OK,
			wantMetrics:      []string{failedRPCs, allowedRPCs},
		},
		{
			name: "Failed_RPCs_HeadersToRemoveFailed",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							HeadersToRemove: []string{"a1"},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs, failedRPCs},
		},
		{
			name: "Failed_RPCs_HeadersToRemoveFailed_FailureModeAllow",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							HeadersToRemove: []string{"a1"},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			failureModeAllow: true,
			wantCode:         codes.OK,
			wantMetrics:      []string{failedRPCs, allowedRPCs},
		},
		{
			name: "Failed_RPCs_ResponseHeaderMutationFailed",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							ResponseHeadersToAdd: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			wantCode:    codes.PermissionDenied,
			wantMetrics: []string{deniedRPCs, failedRPCs},
		},
		{
			name: "Failed_RPCs_ResponseHeaderMutationFailed_FailureModeAllow",
			checkFunc: func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
				return &v3authpb.CheckResponse{
					Status: &statuspb.Status{Code: int32(codes.OK)},
					HttpResponse: &v3authpb.CheckResponse_OkResponse{
						OkResponse: &v3authpb.OkHttpResponse{
							ResponseHeadersToAdd: []*corepb.HeaderValueOption{
								{Header: &corepb.HeaderValue{Key: "a1", Value: "v1"}},
							},
						},
					},
				}, nil
			},
			decoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
				DisallowExpression: &matcherpb.RegexMatcher{Regex: "^a1$"},
				DisallowIsError:    wrapperspb.Bool(true),
			},
			failureModeAllow: true,
			wantCode:         codes.OK,
			wantMetrics:      []string{failedRPCs, allowedRPCs},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, rpcType := range []string{"Unary", "Streaming"} {
				t.Run(rpcType, func(t *testing.T) {
					authAddr := startServerSideTestAuthzServer(t, test.checkFunc)

					backend, _, _ := newTestServiceBackend(t, nil)

					extAuthzCfg := &v3extauthzfilterpb.ExtAuthz{
						FilterEnabled:              test.filterEnabled,
						DenyAtDisable:              test.denyAtDisable,
						DecoderHeaderMutationRules: test.decoderHeaderMutationRules,
						FailureModeAllow:           test.failureModeAllow,
					}

					tmr := teststats.NewTestMetricsRecorder()
					cc := setupTestServer(t, authAddr, extAuthzCfg, backend, grpc.StatsHandler(tmr))

					client := testgrpc.NewTestServiceClient(cc)
					ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
					defer cancel()

					if rpcType == "Unary" {
						if _, err := client.EmptyCall(ctx, &testpb.Empty{}); status.Code(err) != test.wantCode {
							t.Fatalf("EmptyCall RPC returned status code %v, want %v", status.Code(err), test.wantCode)
						}
					} else {
						stream, err := client.FullDuplexCall(ctx)
						if err == nil {
							// Send one empty message and close the sending
							// side. Ignore the errors from the send and close,
							// and rely on the error returned from recv.
							stream.Send(&testpb.StreamingOutputCallRequest{})
							stream.CloseSend()
							if _, err = stream.Recv(); errors.Is(err, io.EOF) {
								err = nil
							}
						}
						if status.Code(err) != test.wantCode {
							t.Fatalf("FullDuplexCall RPC returned status code %v, want %v", status.Code(err), test.wantCode)
						}
					}

					// The interceptor records metrics before the RPC is passed
					// to the handler or failed, so they are all recorded by
					// the time the client receives the status of the RPC
					// above. Per gRFC A92, server-side metrics have no labels.
					for _, name := range []string{allowedRPCs, deniedRPCs, filterDisabledRPCs, failedRPCs} {
						got := tmr.MetricsData(name)
						if !slices.Contains(test.wantMetrics, name) {
							if got != nil {
								t.Errorf("Unexpected metric %q recorded", name)
							}
							continue
						}
						want := &teststats.MetricsData{
							Handle:      estats.DescriptorForMetric(name),
							IntIncr:     1,
							RecordCount: 1,
						}
						if diff := cmp.Diff(want, got); diff != "" {
							t.Errorf("Metric %q mismatch (-want, +got):\n%s", name, diff)
						}
					}
				})
			}
		})
	}
}

// Test verifies the ext_authz filter on the server side when the xDS server is
// not configured with the trusted_xds_server feature. On this path the
// credentials in the GrpcService proto are ignored, and the filter config is
// accepted only because the external authorization server's target is present
// in the bootstrap allowed_grpc_services map, whose credentials are used for
// the side channel (gRFC A102). Verifies that a data-plane RPC flows through
// the external authorization server end-to-end.
func (s) TestServerExtAuthz_UntrustedServerAllowedGRPCServices(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	const mutatedHeader = "request-mutated"
	authAddr := startServerSideTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		return &v3authpb.CheckResponse{
			Status: &statuspb.Status{Code: int32(codes.OK)},
			HttpResponse: &v3authpb.CheckResponse_OkResponse{
				OkResponse: &v3authpb.OkHttpResponse{
					Headers: []*corepb.HeaderValueOption{
						{Header: &corepb.HeaderValue{Key: mutatedHeader, Value: "true"}},
					},
				},
			},
		}, nil
	})

	backend, gotUnaryMD, gotStreamingMD := newTestServiceBackend(t, nil)

	managementServer := e2e.StartManagementServer(t, e2e.ManagementServerOptions{AllowResourceSubset: true})
	nodeID := uuid.New().String()
	bc, err := bootstrap.NewContentsForTesting(bootstrap.ConfigOptionsForTesting{
		Servers:                            fmt.Appendf(nil, `[{"server_uri": "passthrough:///%s", "channel_creds": [{"type": "insecure"}]}]`, managementServer.Address),
		Node:                               fmt.Appendf(nil, `{"id": %q}`, nodeID),
		ServerListenerResourceNameTemplate: e2e.ServerListenerResourceNameTemplate,
		AllowedGRPCServices:                fmt.Appendf(nil, `{%q: {"channel_creds": [{"type": "insecure"}]}}`, authAddr),
	})
	if err != nil {
		t.Fatalf("Failed to create bootstrap contents: %v", err)
	}
	xdsResolver, err := grpcinternal.NewXDSResolverWithConfigForTesting.(func([]byte) (resolver.Builder, error))(bc)
	if err != nil {
		t.Fatalf("Failed to create xDS resolver: %v", err)
	}

	extAuthzConfig := &v3extauthzfilterpb.ExtAuthz{
		Services: &v3extauthzfilterpb.ExtAuthz_GrpcService{
			GrpcService: &corepb.GrpcService{
				TargetSpecifier: &corepb.GrpcService_GoogleGrpc_{
					GoogleGrpc: &corepb.GrpcService_GoogleGrpc{
						TargetUri: authAddr,
					},
				},
			},
		},
		DecoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
			AllowExpression: &matcherpb.RegexMatcher{Regex: ".*"},
		},
	}

	cc := setupTestServerWithParams(t, testServerParams{
		mgmtServer:        managementServer,
		nodeID:            nodeID,
		bootstrapContents: bc,
		resolverBuilder:   xdsResolver,
		filters:           []*v3httppb.HttpFilter{e2e.HTTPFilter("com.google.grpc.ext_authz", extAuthzConfig)},
		backend:           backend,
	})

	wantHeaders := metadata.Pairs(":authority", "service-name", mutatedHeader, "true")
	verifyUnaryRPC(ctx, t, cc, codes.OK, nil, nil, gotUnaryMD, wantHeaders)
	makeStreamingRPC(ctx, t, cc, codes.OK, nil, nil, gotStreamingMD, wantHeaders)
}

// Test verifies that the filter is not supported on the server side when it is
// enabled only on the client side, since gRFC A92 guards each side with its
// own environment variable. Verifies that the server rejects a Listener
// resource that configures the filter, and reports that it is not serving
// with that error.
func (s) TestServerExtAuthz_EnabledOnClientOnly_ListenerRejected(t *testing.T) {
	// Enable the filter on the client side only.
	testutils.SetEnvConfig(t, &envconfig.XDSServerExtAuthzEnabled, false)
	authAddr := startTestAuthzServer(t, func(context.Context, *v3authpb.CheckRequest) (*v3authpb.CheckResponse, error) {
		return &v3authpb.CheckResponse{Status: &statuspb.Status{Code: int32(codes.OK)}}, nil
	})

	backend, _, _ := newTestServiceBackend(t, nil)

	// The server reports the first change of its serving mode on modeCh, and
	// drops the subsequent ones.
	modeCh := make(chan xds.ServingModeChangeArgs, 1)
	mgmtServer, nodeID, bootstrapContents, resolverBuilder := setup.ManagementServerAndResolver(t)
	startTestServerWithParams(t, testServerParams{
		mgmtServer:        mgmtServer,
		nodeID:            nodeID,
		bootstrapContents: bootstrapContents,
		resolverBuilder:   resolverBuilder,
		filters:           []*v3httppb.HttpFilter{extAuthzHTTPFilter(authAddr, &v3extauthzfilterpb.ExtAuthz{})},
		backend:           backend,
	}, func(args xds.ServingModeChangeArgs) {
		select {
		case modeCh <- args:
		default:
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	const wantErr = `HTTP filter "com.google.grpc.ext_authz" not supported server-side`
	select {
	case args := <-modeCh:
		if args.Mode != connectivity.ServingModeNotServing || args.Err == nil || !strings.Contains(args.Err.Error(), wantErr) {
			t.Fatalf("Server reported serving mode %q with error: %v, want serving mode %q with an error containing %q", args.Mode, args.Err, connectivity.ServingModeNotServing, wantErr)
		}
	case <-ctx.Done():
		t.Fatalf("Timeout when waiting for the server to report its serving mode")
	}
}
