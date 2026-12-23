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

package transport

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

type requestInfoTestAuthInfo struct {
	credentials.CommonAuthInfo
}

func (requestInfoTestAuthInfo) AuthType() string { return "request-info-test" }

type requestInfoTestCreds struct {
	headerName               string
	requireTransportSecurity bool
	gotRI                    credentials.RequestInfo
	gotOK                    bool
	called                   bool
}

func (c *requestInfoTestCreds) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	c.called = true
	c.gotRI, c.gotOK = credentials.RequestInfoFromContext(ctx)
	return map[string]string{c.headerName: "true"}, nil
}

func (c *requestInfoTestCreds) RequireTransportSecurity() bool {
	return c.requireTransportSecurity
}

// TestCreateHeaderFieldsRequestInfo verifies that RequestInfo is attached to the
// context passed to per-RPC credentials from both dial and call options, and
// that no credentials headers are produced when neither is configured.
func (s) TestCreateHeaderFieldsRequestInfo(t *testing.T) {
	authInfo := requestInfoTestAuthInfo{
		CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
	}
	const method = "/grpc.testing.TestService/EmptyCall"
	credHeaders := []string{"x-transport-creds", "x-call-creds"}

	for _, tc := range []struct {
		name           string
		transportCreds bool
		callCreds      bool
		wantHeaders    []string
	}{
		{name: "no creds"},
		{name: "transport creds", transportCreds: true, wantHeaders: []string{"x-transport-creds"}},
		{name: "call creds", callCreds: true, wantHeaders: []string{"x-call-creds"}},
		{name: "both", transportCreds: true, callCreds: true, wantHeaders: credHeaders},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trCreds := &requestInfoTestCreds{headerName: "x-transport-creds"}
			clCreds := &requestInfoTestCreds{headerName: "x-call-creds", requireTransportSecurity: true}
			ct := &http2Client{
				scheme:    "https",
				userAgent: "grpc-go/test",
				authInfo:  authInfo,
				isSecure:  true,
				md:        metadata.MD{},
			}
			callHdr := &CallHdr{Method: method, Host: "server:443"}
			if tc.transportCreds {
				ct.perRPCCreds = []credentials.PerRPCCredentials{trCreds}
			}
			if tc.callCreds {
				callHdr.Creds = clCreds
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			defer cancel()

			hf, err := ct.createHeaderFields(ctx, callHdr)
			if err != nil {
				t.Fatalf("createHeaderFields() failed: %v", err)
			}
			gotHeaders := make(map[string]string, len(hf))
			for _, f := range hf {
				gotHeaders[f.Name] = f.Value
			}
			for _, name := range credHeaders {
				_, got := gotHeaders[name]
				if want := slices.Contains(tc.wantHeaders, name); got != want {
					t.Errorf("header %q present = %v, want %v", name, got, want)
				}
			}
			wantRI := credentials.RequestInfo{Method: method, AuthInfo: authInfo}
			for _, creds := range []*requestInfoTestCreds{trCreds, clCreds} {
				if !creds.called {
					continue
				}
				if !creds.gotOK {
					t.Errorf("%s: RequestInfoFromContext() = false, want true", creds.headerName)
				}
				if creds.gotRI.Method != wantRI.Method || creds.gotRI.AuthInfo != wantRI.AuthInfo {
					t.Errorf("%s: RequestInfo = %+v, want %+v", creds.headerName, creds.gotRI, wantRI)
				}
			}
		})
	}
}
