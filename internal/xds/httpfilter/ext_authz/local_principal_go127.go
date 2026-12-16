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
	"bytes"
	"crypto/x509"
	"sync/atomic"

	"google.golang.org/grpc/credentials"
)

// localPrincipalCache derives the principal of the server from the certificate
// that it presented during the TLS handshake, available in Go 1.27+.
//
// The certificate of the server is the same for all the RPCs on a connection,
// and usually for all the connections until it is rotated. Parsing it is
// expensive, so the principal derived from the last certificate seen is
// remembered, and the certificate is parsed again only when it changes.
type localPrincipalCache struct {
	entry atomic.Pointer[localPrincipalEntry]
}

// localPrincipalEntry is the principal derived from a server certificate.
type localPrincipalEntry struct {
	der       []byte // DER encoding of the certificate.
	principal string // Empty if the certificate could not be parsed.
}

// principal returns the principal from the local (server) certificate
// presented during the TLS handshake, or an empty string if TLS is not used.
//
// The local certificate is only available for connections whose TLS session
// was not resumed, so an empty string is returned for resumed sessions.
func (c *localPrincipalCache) principal(authInfo credentials.AuthInfo) string {
	tlsInfo, ok := authInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.LocalCertificate) == 0 {
		return ""
	}
	der := tlsInfo.State.LocalCertificate[0]
	if e := c.entry.Load(); e != nil && bytes.Equal(e.der, der) {
		return e.principal
	}

	e := &localPrincipalEntry{der: der}
	if cert, err := x509.ParseCertificate(der); err == nil {
		e.principal = principalFromCert(cert)
	}
	c.entry.Store(e)
	return e.principal
}
