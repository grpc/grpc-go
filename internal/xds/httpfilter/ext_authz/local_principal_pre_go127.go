//go:build !go1.27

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

import "google.golang.org/grpc/credentials"

// localPrincipalCache is a no-op on Go versions prior to 1.27 where
// tls.ConnectionState does not expose local certificates.
type localPrincipalCache struct{}

// principal returns an empty string, as the certificate presented by the
// server is not available.
func (*localPrincipalCache) principal(credentials.AuthInfo) string {
	return ""
}
