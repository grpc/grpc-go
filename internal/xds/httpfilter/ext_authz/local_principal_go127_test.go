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
	"testing"

	"google.golang.org/grpc/credentials"
)

// nonTLSAuthInfo is the AuthInfo of a connection that is not secured by TLS.
type nonTLSAuthInfo struct {
	credentials.CommonAuthInfo
}

func (nonTLSAuthInfo) AuthType() string { return "non-tls" }

// Test verifies that the principal of the server is derived from the
// certificate that it presented to the client, and is empty if TLS is not
// used or if that certificate is not available.
func (s) TestLocalPrincipalFromAuthInfo(t *testing.T) {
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
			authInfo: credentials.TLSInfo{State: tls.ConnectionState{LocalCertificate: [][]byte{serverCert.Raw}}},
			want:     "*.test.example.com",
		},
		{
			// Only the certificate of the server itself is used, and not the
			// rest of the chain that it presented.
			name:     "TLS_Subject",
			authInfo: credentials.TLSInfo{State: tls.ConnectionState{LocalCertificate: [][]byte{clientCert.Raw, serverCert.Raw}}},
			want:     "CN=test-client1,O=gRPC,L=SVL,ST=CA,C=US",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := localPrincipalFromAuthInfo(tt.authInfo); got != tt.want {
				t.Errorf("localPrincipalFromAuthInfo() = %q, want %q", got, tt.want)
			}
		})
	}
}
