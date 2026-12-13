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
	"crypto/x509"

	"google.golang.org/grpc/credentials"
)

// localPrincipalFromAuthInfo extracts the principal from the local (server)
// certificate presented during the TLS handshake, available in Go 1.27+.
//
// The local certificate is only available for connections whose TLS session
// was not resumed, so an empty string is returned for resumed sessions.
func localPrincipalFromAuthInfo(authInfo credentials.AuthInfo) string {
	tlsInfo, ok := authInfo.(credentials.TLSInfo)
	if !ok {
		return ""
	}
	if len(tlsInfo.State.LocalCertificate) > 0 {
		cert, err := x509.ParseCertificate(tlsInfo.State.LocalCertificate[0])
		if err == nil {
			return principalFromCert(cert)
		}
	}
	return ""
}
