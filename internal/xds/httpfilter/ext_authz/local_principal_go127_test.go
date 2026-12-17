//go:build go1.27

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
	"crypto/tls"
	"crypto/x509"
	"testing"

	"google.golang.org/grpc/credentials"
)

// nonTLSAuthInfo is the AuthInfo of a connection that is not secured by TLS.
type nonTLSAuthInfo struct {
	credentials.CommonAuthInfo
}

func (nonTLSAuthInfo) AuthType() string { return "non-tls" }

// tlsAuthInfoWithLocalCert returns the AuthInfo of a TLS connection on which
// the server presented the given certificate chain.
func tlsAuthInfoWithLocalCert(chain ...*x509.Certificate) credentials.AuthInfo {
	var ders [][]byte
	for _, cert := range chain {
		ders = append(ders, cert.Raw)
	}
	return credentials.TLSInfo{State: tls.ConnectionState{LocalCertificate: ders}}
}

// Test verifies that the principal of the server is derived from the
// certificate that it presented to the client, and is empty if TLS is not
// used or if that certificate is not available.
func (s) TestLocalPrincipalCache_Principal(t *testing.T) {
	// The server certificate has a DNS SAN, and no URI SAN.
	serverCert := parseTestCert(t, "x509/server1_cert.pem")
	// The client certificate has no SAN, so its subject is used.
	clientCert := parseTestCert(t, "x509/client1_cert.pem")

	tests := []struct {
		name     string
		authInfo credentials.AuthInfo
		want     string
	}{
		{
			name:     "NoAuthInfo",
			authInfo: nil,
			want:     "",
		},
		{
			name:     "NotTLS",
			authInfo: nonTLSAuthInfo{},
			want:     "",
		},
		{
			name:     "TLS_NoLocalCertificate",
			authInfo: credentials.TLSInfo{},
			want:     "",
		},
		{
			name:     "TLS_InvalidLocalCertificate",
			authInfo: credentials.TLSInfo{State: tls.ConnectionState{LocalCertificate: [][]byte{[]byte("invalid")}}},
			want:     "",
		},
		{
			name:     "TLS_DNSSAN",
			authInfo: tlsAuthInfoWithLocalCert(serverCert),
			want:     "*.test.example.com",
		},
		{
			// Only the certificate of the server itself is used, and not the
			// rest of the chain that it presented.
			name:     "TLS_Subject",
			authInfo: tlsAuthInfoWithLocalCert(clientCert, serverCert),
			want:     "CN=test-client1,O=gRPC,L=SVL,ST=CA,C=US",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache := &localPrincipalCache{}
			// The second lookup is served from the cache, and returns the
			// same principal as the first one.
			for i := 0; i < 2; i++ {
				if got := cache.principal(tt.authInfo); got != tt.want {
					t.Errorf("Lookup %d: principal() = %q, want %q", i, got, tt.want)
				}
			}
		})
	}
}

// Test verifies that the certificate of the server is parsed only when it is
// not the one that the cached principal was derived from, and that the
// principal follows the certificate when it is rotated.
func (s) TestLocalPrincipalCache_CertificateRotation(t *testing.T) {
	// The first certificate has a DNS SAN. The second one has no SAN, so its
	// subject is used.
	cert1, cert2 := parseTestCert(t, "x509/server1_cert.pem"), parseTestCert(t, "x509/client1_cert.pem")
	const principal1, principal2 = "*.test.example.com", "CN=test-client1,O=gRPC,L=SVL,ST=CA,C=US"

	cache := &localPrincipalCache{}
	if got := cache.principal(tlsAuthInfoWithLocalCert(cert1)); got != principal1 {
		t.Fatalf("principal() = %q, want %q", got, principal1)
	}
	entry := cache.entry.Load()
	if entry == nil {
		t.Fatal("No principal is cached after a lookup")
	}

	// The same certificate on another connection is served from the cache.
	if got := cache.principal(tlsAuthInfoWithLocalCert(cert1)); got != principal1 {
		t.Fatalf("principal() = %q, want %q", got, principal1)
	}
	if got := cache.entry.Load(); got != entry {
		t.Fatal("Cached principal was replaced by a lookup of the same certificate")
	}

	// A connection that does not use TLS does not affect the cache.
	if got := cache.principal(nonTLSAuthInfo{}); got != "" {
		t.Fatalf("principal() = %q for a connection that does not use TLS, want it to be empty", got)
	}
	if got := cache.entry.Load(); got != entry {
		t.Fatal("Cached principal was replaced by a lookup for a connection that does not use TLS")
	}

	// A new certificate replaces the cached principal.
	if got := cache.principal(tlsAuthInfoWithLocalCert(cert2)); got != principal2 {
		t.Fatalf("principal() = %q after the certificate is rotated, want %q", got, principal2)
	}
	if got := cache.entry.Load(); got == entry {
		t.Fatal("Cached principal was not replaced by a lookup of a new certificate")
	}

	// Connections that were established before the rotation still present the
	// old certificate.
	if got := cache.principal(tlsAuthInfoWithLocalCert(cert1)); got != principal1 {
		t.Fatalf("principal() = %q for the certificate used before the rotation, want %q", got, principal1)
	}
}
