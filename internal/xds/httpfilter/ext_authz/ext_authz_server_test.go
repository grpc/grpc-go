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

package extauthz

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/internal/xds/grpcservice"
	"google.golang.org/grpc/internal/xds/httpfilter"
	"google.golang.org/grpc/internal/xds/xdsclient/xdsresource"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/testdata"
	"google.golang.org/protobuf/testing/protocmp"

	xdscreds "google.golang.org/grpc/internal/xds/credentials"
	iextauthz "google.golang.org/grpc/internal/xds/httpfilter/ext_authz/internal"

	corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3authpb "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
)

type testServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *testServerStream) Context() context.Context {
	return s.ctx
}

// Test verifies that BuildServerInterceptor returns appropriate errors for
// invalid inputs or failures.
func (s) TestBuildServerInterceptor_Failure(t *testing.T) {
	tests := []struct {
		name       string
		cfg        httpfilter.FilterConfig
		wantErrStr string
	}{
		{
			name:       "InvalidConfigType",
			cfg:        httpfilter.DisabledFilterConfig{},
			wantErrStr: "extauthz: incorrect config type provided",
		},
		{
			name: "ChannelCreationFailure",
			cfg: config{
				grpcService: &grpcservice.Config{TargetURI: "localhost:1234"},
			},
			wantErrStr: "extauthz: failed to create channel to the external authorization server",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := iextauthz.CreateExtAuthzChannel
			iextauthz.CreateExtAuthzChannel = func(*grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
				return nil, nil, fmt.Errorf("injected error")
			}
			t.Cleanup(func() { iextauthz.CreateExtAuthzChannel = orig })

			sf := serverBuilder{}.BuildServerFilter(httpfilter.ServerFilterOptions{})
			defer sf.Close()

			if _, err := sf.BuildServerInterceptor(tt.cfg, nil); err == nil || !strings.Contains(err.Error(), tt.wantErrStr) {
				t.Fatalf("BuildServerInterceptor() returned error = %v, want error containing %q", err, tt.wantErrStr)
			}
		})
	}
}

func buildServerInterceptor(t *testing.T, sf httpfilter.ServerFilter, cfg httpfilter.FilterConfig) httpfilter.ServerInterceptor {
	t.Helper()
	intptr, err := sf.BuildServerInterceptor(cfg, nil)
	if err != nil {
		t.Fatalf("BuildServerInterceptor() failed: %v", err)
	}
	return intptr
}

// Test verifies that channels are shared when configurations have identical
// service config (matching TargetURI, ChannelCredentials, and CallCredentials)
// and isolated when any of these three fields differ.
func (s) TestBuildServerInterceptor_ChannelSharingAndIsolation(t *testing.T) {
	// Override createExtAuthzChannel for testing to track how many times a new
	// channel is dialed.
	origCreateExtAuthzChannel := iextauthz.CreateExtAuthzChannel
	var dialCount int
	iextauthz.CreateExtAuthzChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
		dialCount++
		conn, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return conn, func() { conn.Close() }, nil
	}
	defer func() { iextauthz.CreateExtAuthzChannel = origCreateExtAuthzChannel }()

	sf := serverBuilder{}.BuildServerFilter(httpfilter.ServerFilterOptions{})
	defer sf.Close()

	creds1 := xdscreds.NewChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "creds1"}, nil)
	creds2 := xdscreds.NewChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "creds2"}, nil)
	callCreds1 := xdscreds.NewCallCreds(testPerRPCCreds{}, xdscreds.Identity{Type: "callCreds1"}, nil)

	cfg1 := config{
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:1234",
			ChannelCredentials: creds1,
			CallCredentials:    []*xdscreds.CallCreds{callCreds1},
		},
	}
	cfg2 := cfg1

	// cfg3 has a different TargetURI than cfg1 and cfg2.
	cfg3 := config{
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:5678",
			ChannelCredentials: creds1,
			CallCredentials:    []*xdscreds.CallCreds{callCreds1},
		},
	}

	// cfg4 has a different ChannelCredentials than cfg1 and cfg2.
	cfg4 := config{
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:1234",
			ChannelCredentials: creds2,
			CallCredentials:    []*xdscreds.CallCreds{callCreds1},
		},
	}

	// Build the first interceptor with cfg1. Since this is the first request for
	// this configuration key, a new channel should be created, incrementing
	// dialCount to 1.
	interceptor1 := buildServerInterceptor(t, sf, cfg1)
	defer interceptor1.Close()
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Build an interceptor with cfg2, which has the exact same service config
	// as cfg1. The server filter should share the existing gRPC channel
	// instead of creating a new one, so dialCount should remain 1.
	interceptor2 := buildServerInterceptor(t, sf, cfg2)
	defer interceptor2.Close()
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Build an interceptor with cfg3, which has a different TargetURI.
	// Since no cached channel exists for this new key, a new gRPC channel
	// must be created, incrementing the dialCount to 2.
	interceptor3 := buildServerInterceptor(t, sf, cfg3)
	defer interceptor3.Close()
	if dialCount != 2 {
		t.Fatalf("Unexpected dialCount: got %d, want 2", dialCount)
	}

	// Build an interceptor with cfg4, which has different ChannelCredentials.
	// Since the channel key includes ChannelCredentials, a new gRPC channel
	// must be created, incrementing dialCount to 3.
	interceptor4 := buildServerInterceptor(t, sf, cfg4)
	defer interceptor4.Close()
	if dialCount != 3 {
		t.Fatalf("Unexpected dialCount: got %d, want 3", dialCount)
	}
}

// Test verifies that channels are cleaned up when reference count reaches
// zero.
func (s) TestBuildServerInterceptor_ChannelCleanup(t *testing.T) {
	// Override createExtAuthzChannel for testing to track how many times a new
	// channel is dialed and closed.
	origCreateExtAuthzChannel := iextauthz.CreateExtAuthzChannel
	defer func() { iextauthz.CreateExtAuthzChannel = origCreateExtAuthzChannel }()

	var dialCount int
	var closeCount int
	iextauthz.CreateExtAuthzChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
		dialCount++
		conn, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return conn, func() {
			closeCount++
			conn.Close()
		}, nil
	}

	sf := serverBuilder{}.BuildServerFilter(httpfilter.ServerFilterOptions{})
	defer sf.Close()

	cfg := config{
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:1234",
			ChannelCredentials: xdscreds.NewChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "creds1"}, nil),
			CallCredentials:    []*xdscreds.CallCreds{xdscreds.NewCallCreds(testPerRPCCreds{}, xdscreds.Identity{Type: "callCreds1"}, nil)},
		},
	}

	// Build the first interceptor with cfg. Since this is the initial request
	// for this configuration key, a new channel is created.
	intptr1 := buildServerInterceptor(t, sf, cfg)
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Build a second interceptor with the exact same config key. The existing
	// gRPC channel should be shared and its reference count incremented to 2.
	intptr2 := buildServerInterceptor(t, sf, cfg)
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Close the first interceptor, decrementing the reference count from 2 to 1.
	// Because the reference count is still greater than zero, the channel should
	// not be closed yet.
	intptr1.Close()
	if closeCount != 0 {
		t.Fatalf("Unexpected closeCount: got %d, want 0", closeCount)
	}

	// Close the second interceptor, decrementing the reference count to zero.
	// This should trigger the cleanup callback, deleting the channel from the
	// cache and closing the underlying gRPC connection.
	intptr2.Close()
	if closeCount != 1 {
		t.Fatalf("Unexpected closeCount: got %d, want 1", closeCount)
	}

	// Recreating an interceptor with the same config after the previous channel
	// was cleaned up and removed from the cache should trigger a new dial.
	intptr3 := buildServerInterceptor(t, sf, cfg)
	defer intptr3.Close()
	if dialCount != 2 {
		t.Fatalf("Unexpected dialCount: got %d, want 2", dialCount)
	}
}

// Test verifies that InterceptRPC fails the RPC with UNAVAILABLE when the authz
// client is already closed (its refcount has reached zero).
func (s) TestServerInterceptor_AuthzClientClosed(t *testing.T) {
	origCreateExtAuthzChannel := iextauthz.CreateExtAuthzChannel
	iextauthz.CreateExtAuthzChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
		conn, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return conn, func() { conn.Close() }, nil
	}
	defer func() { iextauthz.CreateExtAuthzChannel = origCreateExtAuthzChannel }()

	sf := serverBuilder{}.BuildServerFilter(httpfilter.ServerFilterOptions{})
	defer sf.Close()

	cfg := config{
		filterEnabled: xdsresource.FractionalPercent{Numerator: 100, Denominator: 100, PPM: 1000000},
		statusOnError: codes.PermissionDenied,
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:1234",
			ChannelCredentials: allowlistInsecureCreds,
		},
	}

	// Closing the only interceptor using the authz client drops the client's
	// refcount to zero, which closes it.
	intptr := buildServerInterceptor(t, sf, cfg)
	intptr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const wantErr = "extauthz: authz client is closed"
	ss := &testServerStream{ctx: ctx}
	if err := intptr.InterceptRPC(ss, func(grpc.ServerStream) error { t.Error("handler unexpectedly invoked"); return nil }); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("InterceptRPC() returned unexpected results, got %v, want error containing %q", err, wantErr)
	}
}

// Test verifies that InterceptRPC fails the RPC with INTERNAL, without calling
// the external authorization server, when the method name of the RPC is not
// available in its context. This holds even if failure_mode_allow is set,
// since an RPC cannot be authorized without its path.
func (s) TestServerInterceptor_MissingMethod(t *testing.T) {
	origCreateExtAuthzChannel := iextauthz.CreateExtAuthzChannel
	iextauthz.CreateExtAuthzChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
		conn, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return conn, func() { conn.Close() }, nil
	}
	defer func() { iextauthz.CreateExtAuthzChannel = origCreateExtAuthzChannel }()

	sf := serverBuilder{}.BuildServerFilter(httpfilter.ServerFilterOptions{})
	defer sf.Close()

	cfg := config{
		filterEnabled:    xdsresource.FractionalPercent{Numerator: 100, Denominator: 100, PPM: 1000000},
		statusOnError:    codes.PermissionDenied,
		failureModeAllow: true,
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:1234",
			ChannelCredentials: allowlistInsecureCreds,
		},
	}
	intptr := buildServerInterceptor(t, sf, cfg)
	defer intptr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The context of the stream does not contain a ServerTransportStream, which
	// is where the method name of an RPC comes from.
	const wantErr = "extauthz: missing method name in incoming context"
	ss := &testServerStream{ctx: ctx}
	if err := intptr.InterceptRPC(ss, func(grpc.ServerStream) error { t.Error("handler unexpectedly invoked"); return nil }); status.Code(err) != codes.Internal || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("InterceptRPC() returned unexpected results, got %v, want error containing %q", err, wantErr)
	}
}

// parseTestCert parses the PEM encoded certificate in the given file, whose
// path is relative to the testdata directory.
func parseTestCert(t *testing.T, file string) *x509.Certificate {
	t.Helper()
	pemBytes, err := os.ReadFile(testdata.Path(file))
	if err != nil {
		t.Fatalf("os.ReadFile(%q) failed: %v", file, err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatalf("Failed to decode the PEM block in %q", file)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("x509.ParseCertificate() failed for %q: %v", file, err)
	}
	return cert
}

// testAddr is a net.Addr whose string form is not of the form "host:port".
type testAddr string

func (testAddr) Network() string  { return "test" }
func (a testAddr) String() string { return string(a) }

// tcpSocketAddress returns the socket address proto for the given IP address
// and port.
func tcpSocketAddress(ip string, port uint32) *corepb.Address {
	return &corepb.Address{Address: &corepb.Address_SocketAddress{SocketAddress: &corepb.SocketAddress{
		Address:       ip,
		PortSpecifier: &corepb.SocketAddress_PortValue{PortValue: port},
	}}}
}

// Test verifies that socketAddress sets the IP address and the port of an
// address in separate fields.
func (s) TestSocketAddress(t *testing.T) {
	tests := []struct {
		name string
		addr net.Addr
		want *corepb.Address
	}{
		{
			name: "Nil",
			addr: nil,
			want: nil,
		},
		{
			name: "IPv4",
			addr: net.TCPAddrFromAddrPort(netip.MustParseAddrPort("192.168.1.2:8080")),
			want: tcpSocketAddress("192.168.1.2", 8080),
		},
		{
			name: "IPv6",
			addr: net.TCPAddrFromAddrPort(netip.MustParseAddrPort("[2001:db8::1]:443")),
			want: tcpSocketAddress("2001:db8::1", 443),
		},
		{
			name: "NotHostPort",
			addr: testAddr("/tmp/test.sock"),
			want: &corepb.Address{Address: &corepb.Address_SocketAddress{SocketAddress: &corepb.SocketAddress{Address: "/tmp/test.sock"}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, socketAddress(tt.addr), protocmp.Transform()); diff != "" {
				t.Fatalf("socketAddress(%v) returned unexpected address (-want, +got):\n%s", tt.addr, diff)
			}
		})
	}
}

// Test verifies the source and destination peers built for the CheckRequest
// from the peer information in the context of an RPC:
//   - the addresses are those of the connection, with the IP address and the
//     port in separate fields;
//   - the source principal is set only if TLS is used and the client presented
//     a certificate, to its first URI SAN if any, otherwise its first DNS SAN
//     if any, otherwise its subject;
//   - the certificate of the client is set only if include_peer_certificate is
//     set, PEM encoded and then URL encoded with spaces encoded as "%20".
//
// The destination principal is covered separately, since it is available only
// on Go 1.27 and later.
func (s) TestPeerAttributes(t *testing.T) {
	remoteAddr := net.TCPAddrFromAddrPort(netip.MustParseAddrPort("10.0.0.1:12345"))
	localAddr := net.TCPAddrFromAddrPort(netip.MustParseAddrPort("10.0.0.2:443"))
	wantSourceAddr := tcpSocketAddress("10.0.0.1", 12345)
	wantDestinationAddr := tcpSocketAddress("10.0.0.2", 443)

	uriSAN, err := url.Parse("spiffe://foo.bar.com/client/workload/1")
	if err != nil {
		t.Fatalf("url.Parse() failed: %v", err)
	}
	subject := pkix.Name{CommonName: "test-client", Organization: []string{"gRPC"}}

	// A certificate parsed from its encoded form is needed to verify how the
	// certificate of the client is encoded in the CheckRequest. The expected
	// encoding is spelled out for each character of a PEM block that needs it,
	// rather than derived from a URL encoding function.
	clientCert := parseTestCert(t, "x509/client1_cert.pem")
	clientCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Raw}))
	wantCertificate := strings.NewReplacer("\n", "%0A", " ", "%20", "+", "%2B", "/", "%2F", "=", "%3D").Replace(clientCertPEM)

	tests := []struct {
		name                   string
		peer                   *peer.Peer
		includePeerCertificate bool
		wantSource             *v3authpb.AttributeContext_Peer
		wantDestination        *v3authpb.AttributeContext_Peer
	}{
		{
			name:            "NoPeer",
			peer:            nil,
			wantSource:      &v3authpb.AttributeContext_Peer{},
			wantDestination: &v3authpb.AttributeContext_Peer{},
		},
		{
			name:            "NoTLS",
			peer:            &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr},
			wantSource:      &v3authpb.AttributeContext_Peer{Address: wantSourceAddr},
			wantDestination: &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			name:                   "NoTLS_IncludePeerCertificate",
			peer:                   &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr},
			includePeerCertificate: true,
			wantSource:             &v3authpb.AttributeContext_Peer{Address: wantSourceAddr},
			wantDestination:        &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			name:                   "TLS_NoPeerCertificate",
			peer:                   &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr, AuthInfo: credentials.TLSInfo{}},
			includePeerCertificate: true,
			wantSource:             &v3authpb.AttributeContext_Peer{Address: wantSourceAddr},
			wantDestination:        &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			name: "TLS_URISAN",
			peer: &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{{URIs: []*url.URL{uriSAN}, DNSNames: []string{"client.example.com"}, Subject: subject}},
			}}},
			wantSource:      &v3authpb.AttributeContext_Peer{Address: wantSourceAddr, Principal: "spiffe://foo.bar.com/client/workload/1"},
			wantDestination: &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			name: "TLS_DNSSAN",
			peer: &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{{DNSNames: []string{"client.example.com", "other.example.com"}, Subject: subject}},
			}}},
			wantSource:      &v3authpb.AttributeContext_Peer{Address: wantSourceAddr, Principal: "client.example.com"},
			wantDestination: &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			name: "TLS_Subject",
			peer: &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{{Subject: subject}},
			}}},
			wantSource:      &v3authpb.AttributeContext_Peer{Address: wantSourceAddr, Principal: "CN=test-client,O=gRPC"},
			wantDestination: &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			// Only the certificate of the client itself is used, and not the
			// rest of the chain that it presented.
			name: "TLS_IncludePeerCertificate",
			peer: &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{clientCert, {Subject: subject}},
			}}},
			includePeerCertificate: true,
			wantSource: &v3authpb.AttributeContext_Peer{
				Address:     wantSourceAddr,
				Principal:   "CN=test-client1,O=gRPC,L=SVL,ST=CA,C=US",
				Certificate: wantCertificate,
			},
			wantDestination: &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
		{
			name: "TLS_IncludePeerCertificate_False",
			peer: &peer.Peer{Addr: remoteAddr, LocalAddr: localAddr, AuthInfo: credentials.TLSInfo{State: tls.ConnectionState{
				PeerCertificates: []*x509.Certificate{clientCert},
			}}},
			wantSource: &v3authpb.AttributeContext_Peer{
				Address:   wantSourceAddr,
				Principal: "CN=test-client1,O=gRPC,L=SVL,ST=CA,C=US",
			},
			wantDestination: &v3authpb.AttributeContext_Peer{Address: wantDestinationAddr},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.peer != nil {
				ctx = peer.NewContext(ctx, tt.peer)
			}
			gotSource, gotDestination := peerAttributes(ctx, tt.includePeerCertificate, &localPrincipalCache{})
			if diff := cmp.Diff(tt.wantSource, gotSource, protocmp.Transform()); diff != "" {
				t.Errorf("peerAttributes() returned unexpected source peer (-want, +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantDestination, gotDestination, protocmp.Transform()); diff != "" {
				t.Errorf("peerAttributes() returned unexpected destination peer (-want, +got):\n%s", diff)
			}
		})
	}

	// Verify that the encoded certificate decodes back to the PEM encoding of
	// the certificate with a decoder that, unlike a query string decoder, does
	// not treat "+" as an encoded space.
	decoded, err := url.PathUnescape(urlEncodedCertificate(clientCert))
	if err != nil {
		t.Fatalf("url.PathUnescape() failed: %v", err)
	}
	if decoded != clientCertPEM {
		t.Errorf("urlEncodedCertificate() decodes to:\n%s\nwant:\n%s", decoded, clientCertPEM)
	}
}
