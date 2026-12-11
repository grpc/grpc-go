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
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	estats "google.golang.org/grpc/experimental/stats"
	"google.golang.org/grpc/internal/envconfig"
	"google.golang.org/grpc/internal/grpctest"
	"google.golang.org/grpc/internal/resolver"
	"google.golang.org/grpc/internal/testutils"
	"google.golang.org/grpc/internal/xds/bootstrap"
	"google.golang.org/grpc/internal/xds/grpcservice"
	"google.golang.org/grpc/internal/xds/httpfilter"
	"google.golang.org/grpc/internal/xds/matcher"
	"google.golang.org/grpc/internal/xds/xdsclient/xdsresource"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	xdscreds "google.golang.org/grpc/internal/xds/credentials"
	iextauthz "google.golang.org/grpc/internal/xds/httpfilter/ext_authz/internal"

	mutationpb "github.com/envoyproxy/go-control-plane/envoy/config/common/mutation_rules/v3"
	corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3extauthzpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_authz/v3"
	matcherpb "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	v3typepb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

// allowlistInsecureCreds carries the identity of the insecure channel
// credentials configured for allowlisted targets by testParseOptions; want
// configs compare against it by identity. It carries a real insecure bundle
// so that configs built from it can be dialed.
var allowlistInsecureCreds = xdscreds.NewBorrowedChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "insecure"})

// testPerRPCCreds is a no-op PerRPCCredentials for fixtures whose configs are
// dialed for real.
type testPerRPCCreds struct{}

func (testPerRPCCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return nil, nil
}

func (testPerRPCCreds) RequireTransportSecurity() bool { return false }

// testParseOptions returns ParseOptions whose bootstrap
// configuration allowlists the given side-channel targets with insecure
// channel credentials. The returned options carry a ServerConfig without the
// trusted_xds_server feature, so the delivering server is untrusted and
// GrpcService parsing takes the allowed_grpc_services path.
func testParseOptions(t *testing.T, targets ...string) httpfilter.ParseOptions {
	t.Helper()

	testutils.SetEnvConfig(t, &envconfig.XDSClientExtAuthzEnabled, true)

	allowed := make(map[string]json.RawMessage, len(targets))
	for _, target := range targets {
		allowed[target] = json.RawMessage(`{"channel_creds": [{"type": "insecure"}]}`)
	}
	allowedJSON, err := json.Marshal(allowed)
	if err != nil {
		t.Fatalf("Failed to marshal allowed_grpc_services: %v", err)
	}
	contents, err := bootstrap.NewContentsForTesting(bootstrap.ConfigOptionsForTesting{
		Servers:             []byte(`[{"server_uri": "passthrough:///unused", "channel_creds": [{"type": "insecure"}]}]`),
		Node:                []byte(`{"id": "test-node"}`),
		AllowedGRPCServices: allowedJSON,
	})
	if err != nil {
		t.Fatalf("Failed to create bootstrap contents: %v", err)
	}
	config, err := bootstrap.NewConfigFromContents(contents)
	if err != nil {
		t.Fatalf("Failed to parse bootstrap contents: %v", err)
	}
	untrustedServer, err := bootstrap.ServerConfigForTesting(bootstrap.ServerConfigTestingOptions{URI: "untrusted-server:1234"})
	if err != nil {
		t.Fatalf("ServerConfigForTesting() failed: %v", err)
	}
	return httpfilter.ParseOptions{BootstrapConfig: config, ServerConfig: untrustedServer}
}

var cmpOpts = []cmp.Option{
	cmp.AllowUnexported(config{}),
	cmp.Transformer("RegexpToString", func(r *regexp.Regexp) string {
		if r == nil {
			return ""
		}
		return r.String()
	}),
	cmp.Comparer(func(x, y matcher.StringMatcher) bool {
		return x.Equal(y)
	}),
}

// Test verifies that ParseFilterConfig successfully parses valid external
// authorization filter configurations into their internal representation.
func (s) TestParseFilterConfig_Success(t *testing.T) {
	opts := testParseOptions(t, "localhost:1234", "localhost:5678")

	tests := []struct {
		name    string
		desc    string
		cfg     proto.Message
		wantCfg httpfilter.FilterConfig
	}{
		{
			name: "DefaultConfig",
			desc: "verifies default fallback values when only grpc_service is provided",
			cfg: testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{
				Services: &v3extauthzpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						TargetSpecifier: &corepb.GrpcService_GoogleGrpc_{
							GoogleGrpc: &corepb.GrpcService_GoogleGrpc{
								TargetUri: "localhost:1234",
							},
						},
					},
				},
			}),
			wantCfg: config{
				grpcService: &grpcservice.Config{
					TargetURI:          "localhost:1234",
					ChannelCredentials: allowlistInsecureCreds,
				},
				filterEnabled: xdsresource.FractionalPercent{
					Numerator:   100,
					Denominator: 100,
					PPM:         1000000,
				},
				statusOnError: codes.PermissionDenied,
			},
		},
		{
			name: "FullConfig",
			desc: "verifies all config fields are parsed and mapped correctly when explicitly configured",
			cfg: testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{
				Services: &v3extauthzpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						TargetSpecifier: &corepb.GrpcService_GoogleGrpc_{
							GoogleGrpc: &corepb.GrpcService_GoogleGrpc{
								TargetUri: "localhost:5678",
							},
						},
					},
				},
				FilterEnabled: &corepb.RuntimeFractionalPercent{
					DefaultValue: &v3typepb.FractionalPercent{
						Numerator:   50,
						Denominator: v3typepb.FractionalPercent_TEN_THOUSAND,
					},
				},
				DenyAtDisable: &corepb.RuntimeFeatureFlag{
					DefaultValue: wrapperspb.Bool(true),
				},
				FailureModeAllow:          true,
				FailureModeAllowHeaderAdd: true,
				StatusOnError: &v3typepb.HttpStatus{
					Code: v3typepb.StatusCode_Unauthorized,
				},
				DecoderHeaderMutationRules: &mutationpb.HeaderMutationRules{
					AllowExpression:    &matcherpb.RegexMatcher{Regex: ".*"},
					DisallowExpression: &matcherpb.RegexMatcher{Regex: "a"},
				},
				AllowedHeaders: &matcherpb.ListStringMatcher{
					Patterns: []*matcherpb.StringMatcher{{
						MatchPattern: &matcherpb.StringMatcher_Exact{Exact: "allow-header"},
					}},
				},
				DisallowedHeaders: &matcherpb.ListStringMatcher{
					Patterns: []*matcherpb.StringMatcher{
						{
							MatchPattern: &matcherpb.StringMatcher_Exact{Exact: "disallow-header"},
						},
					},
				},
				IncludePeerCertificate: true,
			}),
			wantCfg: config{
				grpcService: &grpcservice.Config{
					TargetURI:          "localhost:5678",
					ChannelCredentials: allowlistInsecureCreds,
				},
				filterEnabled: xdsresource.FractionalPercent{
					Numerator:   50,
					Denominator: 10000,
					PPM:         5000,
				},
				denyAtDisable:             true,
				failureModeAllow:          true,
				failureModeAllowHeaderAdd: true,
				statusOnError:             codes.Unauthenticated,
				decoderHeaderMutationRules: httpfilter.HeaderMutationRules{
					AllowExpr:    regexp.MustCompile("^(?:.*)$"),
					DisallowExpr: regexp.MustCompile("^(?:a)$"),
				},
				allowedHeaders: []matcher.StringMatcher{
					matcher.NewExactStringMatcher("allow-header", false),
				},
				disallowedHeaders: []matcher.StringMatcher{
					matcher.NewExactStringMatcher("disallow-header", false),
				},
				includePeerCertificate: true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Log(tt.desc)
			b := builder{}
			got, err := b.ParseFilterConfig(tt.cfg, opts)
			if err != nil {
				t.Fatalf("ParseFilterConfig() failed with unexpected error: %v", err)
			}
			if diff := cmp.Diff(tt.wantCfg, got, cmpOpts...); diff != "" {
				t.Fatalf("ParseFilterConfig() returned unexpected config (-want, +got):\n%s", diff)
			}
		})
	}
}

// Test verifies that ParseFilterConfig returns an error when provided with
// invalid or unsupported configurations.
func (s) TestParseFilterConfig_Failure(t *testing.T) {
	opts := testParseOptions(t, "localhost:1234")

	tests := []struct {
		name    string
		desc    string
		cfg     proto.Message
		wantErr string
	}{
		{
			name:    "InvalidConfigType",
			desc:    "verifies error when input message is not a valid proto message",
			cfg:     &v3extauthzpb.ExtAuthz{},
			wantErr: "extauthz: error parsing config",
		},
		{
			name: "Config_Unmarshaling_Failed",
			desc: "verifies error when input proto message cannot be unmarshaled into an ExtAuthz message",
			cfg: &anypb.Any{
				TypeUrl: "type.googleapis.com/invalid",
				Value:   []byte("invalid"),
			},
			wantErr: "extauthz: failed to unmarshal config",
		},
		{
			name:    "MissingGrpcService",
			desc:    "verifies error when required grpc_service is missing",
			cfg:     testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{}),
			wantErr: "extauthz: empty grpc_service provided",
		},
		{
			name: "UnsupportedGrpcService_EnvoyGrpc",
			desc: "verifies error when unsupported envoy_grpc service is used",
			cfg: testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{
				Services: &v3extauthzpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						TargetSpecifier: &corepb.GrpcService_EnvoyGrpc_{
							EnvoyGrpc: &corepb.GrpcService_EnvoyGrpc{
								ClusterName: "cluster",
							},
						},
					},
				},
			}),
			wantErr: "extauthz: failed to parse grpc_service: grpcservice: only google_grpc GrpcService config is supported",
		},
		{
			name: "InvalidServerConfig_EmptyTargetURI",
			desc: "verifies error when google_grpc has empty target URI",
			cfg: testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{
				Services: &v3extauthzpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						TargetSpecifier: &corepb.GrpcService_GoogleGrpc_{
							GoogleGrpc: &corepb.GrpcService_GoogleGrpc{
								TargetUri: "",
							},
						},
					},
				},
			}),
			wantErr: "extauthz: failed to parse grpc_service: grpcservice: target_uri must be non-empty",
		},
		{
			name: "MissingDefaultValueInFilterEnabled",
			desc: "verifies error when filter_enabled lacks default value",
			cfg: testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{
				Services: &v3extauthzpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						TargetSpecifier: &corepb.GrpcService_GoogleGrpc_{
							GoogleGrpc: &corepb.GrpcService_GoogleGrpc{
								TargetUri: "localhost:1234",
							},
						},
					},
				},
				FilterEnabled: &corepb.RuntimeFractionalPercent{},
			}),
			wantErr: "extauthz: missing default_value in filter_enabled",
		},
		{
			name: "MissingDefaultValueInDenyAtDisable",
			desc: "verifies error when deny_at_disable lacks default value",
			cfg: testutils.MarshalAny(t, &v3extauthzpb.ExtAuthz{
				Services: &v3extauthzpb.ExtAuthz_GrpcService{
					GrpcService: &corepb.GrpcService{
						TargetSpecifier: &corepb.GrpcService_GoogleGrpc_{
							GoogleGrpc: &corepb.GrpcService_GoogleGrpc{
								TargetUri: "localhost:1234",
							},
						},
					},
				},
				DenyAtDisable: &corepb.RuntimeFeatureFlag{},
			}),
			wantErr: "extauthz: missing default_value in deny_at_disable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Log(tt.desc)
			b := builder{}
			if _, err := b.ParseFilterConfig(tt.cfg, opts); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ParseFilterConfig() returned error = %v, wantErr containing %v", err, tt.wantErr)
			}
		})
	}
}

// Test verifies that ParseFilterConfigOverride successfully unmarshals valid
// per-route override configurations, ignores all of their fields, and returns a
// non-nil empty override config so that the override is still considered
// present (and does not disable the filter).
func (s) TestParseFilterConfigOverride_Success(t *testing.T) {
	tests := []struct {
		name     string
		override *v3extauthzpb.ExtAuthzPerRoute
	}{
		{
			name:     "Empty",
			override: &v3extauthzpb.ExtAuthzPerRoute{},
		},
		{
			name: "DisabledFieldIgnored",
			override: &v3extauthzpb.ExtAuthzPerRoute{
				Override: &v3extauthzpb.ExtAuthzPerRoute_Disabled{
					Disabled: true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := builder{}
			got, err := b.ParseFilterConfigOverride(testutils.MarshalAny(t, tt.override), httpfilter.ParseOptions{})
			if err != nil {
				t.Fatalf("ParseFilterConfigOverride() failed with unexpected error: %v", err)
			}
			if _, ok := got.(overrideConfig); !ok {
				t.Fatalf("ParseFilterConfigOverride() = %v, want %T", got, overrideConfig{})
			}
		})
	}
}

// Test verifies that ParseFilterConfigOverride returns an error when provided
// with an invalid proto message type or a malformed Any message.
func (s) TestParseFilterConfigOverride_Failure(t *testing.T) {
	tests := []struct {
		name     string
		desc     string
		override proto.Message
		wantErr  string
	}{
		{
			name:     "InvalidOverrideType",
			desc:     "verifies error when input override is not an Any message",
			override: &v3extauthzpb.ExtAuthzPerRoute{},
			wantErr:  "extauthz: error parsing override config",
		},
		{
			name: "Unmarshal_Failed",
			desc: "verifies error when Any message unmarshal to ExtAuthzPerRoute fails",
			override: &anypb.Any{
				TypeUrl: "type.googleapis.com/invalid",
				Value:   []byte("invalid"),
			},
			wantErr: "extauthz: failed to unmarshal override config",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Log(tt.desc)
			b := builder{}
			if _, err := b.ParseFilterConfigOverride(tt.override, httpfilter.ParseOptions{}); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ParseFilterConfigOverride() returned error = %v, wantErr containing %v", err, tt.wantErr)
			}
		})
	}
}

// Test verifies that parseFilterEnabled correctly parses the
// RuntimeFractionalPercent configuration into its internal representation.
func (s) TestParseFilterEnabled(t *testing.T) {
	tests := []struct {
		name    string
		fp      *corepb.RuntimeFractionalPercent
		want    xdsresource.FractionalPercent
		wantErr string
	}{
		{
			name: "NilFraction",
			fp:   nil,
			want: xdsresource.FractionalPercent{Numerator: 100, Denominator: 100, PPM: 1000000},
		},
		{
			name: "DenominatorHundred",
			fp: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator:   10,
					Denominator: v3typepb.FractionalPercent_HUNDRED,
				},
			},
			want: xdsresource.FractionalPercent{Numerator: 10, Denominator: 100, PPM: 100000},
		},
		{
			name: "DenominatorMillion",
			fp: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator:   5,
					Denominator: v3typepb.FractionalPercent_MILLION,
				},
			},
			want: xdsresource.FractionalPercent{Numerator: 5, Denominator: 1000000, PPM: 5},
		},
		{
			name: "DefaultDenominator",
			fp: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator: 25,
				},
			},
			want: xdsresource.FractionalPercent{Numerator: 25, Denominator: 100, PPM: 250000},
		},
		{
			name: "CappedToHundredPercent",
			fp: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator:   200,
					Denominator: v3typepb.FractionalPercent_HUNDRED,
				},
			},
			want: xdsresource.FractionalPercent{Numerator: 100, Denominator: 100, PPM: 1000000},
		},
		{
			name: "UnsupportedDenominator",
			fp: &corepb.RuntimeFractionalPercent{
				DefaultValue: &v3typepb.FractionalPercent{
					Numerator:   1,
					Denominator: v3typepb.FractionalPercent_DenominatorType(7),
				},
			},
			wantErr: "extauthz: filter_enabled contains unsupported denominator",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFilterEnabled(tt.fp)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseFilterEnabled(%v) returned err %v, want error containing %q", tt.fp, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseFilterEnabled(%v) returned unexpected err: %v", tt.fp, err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("parseFilterEnabled(%v) returned unexpected fraction (-want, +got):\n%s", tt.fp, diff)
			}
		})
	}
}

// Test verifies that when filter_enabled is set to less than 100%, external
// authorization is enabled for an RPC only if the random number drawn for it,
// in the range [0, denominator), is less than the numerator.
func (s) TestIsExtAuthzFilterEnabled(t *testing.T) {
	tests := []struct {
		name          string
		filterEnabled xdsresource.FractionalPercent
		randNum       uint32 // Random number returned by the overridden randUint32N.
		wantEnabled   bool
	}{
		{
			name:          "DenominatorHundred_RandomNumberBelowNumerator",
			filterEnabled: xdsresource.FractionalPercent{Numerator: 25, Denominator: 100, PPM: 250000},
			randNum:       24,
			wantEnabled:   true,
		},
		{
			name:          "DenominatorHundred_RandomNumberAtNumerator",
			filterEnabled: xdsresource.FractionalPercent{Numerator: 25, Denominator: 100, PPM: 250000},
			randNum:       25,
			wantEnabled:   false,
		},
		{
			name:          "DenominatorMillion_RandomNumberBelowNumerator",
			filterEnabled: xdsresource.FractionalPercent{Numerator: 5, Denominator: 1000000, PPM: 5},
			randNum:       4,
			wantEnabled:   true,
		},
		{
			name:          "DenominatorMillion_RandomNumberAtNumerator",
			filterEnabled: xdsresource.FractionalPercent{Numerator: 5, Denominator: 1000000, PPM: 5},
			randNum:       5,
			wantEnabled:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origRandUint32N := randUint32N
			defer func() { randUint32N = origRandUint32N }()
			randUint32N = func(uint32) uint32 {
				return tt.randNum
			}

			i := &clientInterceptor{config: config{filterEnabled: tt.filterEnabled}}
			if got := i.isExtAuthzEnabled(); got != tt.wantEnabled {
				t.Errorf("isExtAuthzEnabled() got = %v, want %v", got, tt.wantEnabled)
			}
		})
	}
}

// Test verifies that BuildClientInterceptor returns appropriate errors for
// invalid inputs or failures.
func (s) TestBuildClientInterceptor_Failure(t *testing.T) {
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

			cf := builder{}.BuildClientFilter(httpfilter.ClientFilterOptions{})
			defer cf.Close()

			if _, err := cf.BuildClientInterceptor(tt.cfg, nil); err == nil || !strings.Contains(err.Error(), tt.wantErrStr) {
				t.Fatalf("BuildClientInterceptor() returned error = %v, want error containing %q", err, tt.wantErrStr)
			}
		})
	}
}

func buildInterceptor(t *testing.T, cf httpfilter.ClientFilter, cfg httpfilter.FilterConfig) httpfilter.ClientInterceptor {
	t.Helper()
	intptr, err := cf.BuildClientInterceptor(cfg, nil)
	if err != nil {
		t.Fatalf("BuildClientInterceptor() failed: %v", err)
	}
	return intptr
}

// Test verifies that channels are shared when configurations have identical
// service config (matching TargetURI, ChannelCredentials, and CallCredentials)
// and isolated when any of these three fields differ.
func (s) TestBuildClientInterceptor_ChannelSharingAndIsolation(t *testing.T) {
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

	cf := builder{}.BuildClientFilter(httpfilter.ClientFilterOptions{})
	defer cf.Close()

	creds1 := xdscreds.NewBorrowedChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "creds1"})
	creds2 := xdscreds.NewBorrowedChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "creds2"})
	callCreds1 := xdscreds.NewBorrowedCallCreds(testPerRPCCreds{}, xdscreds.Identity{Type: "callCreds1"})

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
	interceptor1 := buildInterceptor(t, cf, cfg1)
	defer interceptor1.Close()
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Build an interceptor with cfg2, which has the exact same service config
	// as cfg1. The client filter should share the existing gRPC channel
	// instead of creating a new one, so dialCount should remain 1.
	interceptor2 := buildInterceptor(t, cf, cfg2)
	defer interceptor2.Close()
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Build an interceptor with cfg3, which has a different TargetURI.
	// Since no cached channel exists for this new key, a new gRPC channel
	// must be created, incrementing the dialCount to 2.
	interceptor3 := buildInterceptor(t, cf, cfg3)
	defer interceptor3.Close()
	if dialCount != 2 {
		t.Fatalf("Unexpected dialCount: got %d, want 2", dialCount)
	}

	// Build an interceptor with cfg4, which has different ChannelCredentials.
	// Since the channel key includes ChannelCredentials, a new gRPC channel
	// must be created, incrementing dialCount to 3.
	interceptor4 := buildInterceptor(t, cf, cfg4)
	defer interceptor4.Close()
	if dialCount != 3 {
		t.Fatalf("Unexpected dialCount: got %d, want 3", dialCount)
	}
}

// Test verifies that channels are cleaned up when reference count reaches
// zero.
func (s) TestBuildClientInterceptor_ChannelCleanup(t *testing.T) {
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

	cf := builder{}.BuildClientFilter(httpfilter.ClientFilterOptions{})
	defer cf.Close()

	cfg := config{
		grpcService: &grpcservice.Config{
			TargetURI:          "localhost:1234",
			ChannelCredentials: xdscreds.NewBorrowedChannelCreds(insecure.NewBundle(), xdscreds.Identity{Type: "creds1"}),
			CallCredentials:    []*xdscreds.CallCreds{xdscreds.NewBorrowedCallCreds(testPerRPCCreds{}, xdscreds.Identity{Type: "callCreds1"})},
		},
	}

	// Build the first interceptor with cfg. Since this is the initial request
	// for this configuration key, a new channel is created.
	intptr1 := buildInterceptor(t, cf, cfg)
	if dialCount != 1 {
		t.Fatalf("Unexpected dialCount: got %d, want 1", dialCount)
	}

	// Build a second interceptor with the exact same config key. The existing
	// gRPC channel should be shared and its reference count incremented to 2.
	intptr2 := buildInterceptor(t, cf, cfg)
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
	intptr3 := buildInterceptor(t, cf, cfg)
	defer intptr3.Close()
	if dialCount != 2 {
		t.Fatalf("Unexpected dialCount: got %d, want 2", dialCount)
	}
}

// Test verifies that NewStream fails the RPC with UNAVAILABLE, without
// creating the data plane stream, when the authz client is already closed
// (its refcount has reached zero).
func (s) TestClientInterceptor_AuthzClientClosed(t *testing.T) {
	origCreateExtAuthzChannel := iextauthz.CreateExtAuthzChannel
	iextauthz.CreateExtAuthzChannel = func(cfg *grpcservice.Config) (grpc.ClientConnInterface, func(), error) {
		conn, err := grpc.NewClient(cfg.TargetURI, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return conn, func() { conn.Close() }, nil
	}
	defer func() { iextauthz.CreateExtAuthzChannel = origCreateExtAuthzChannel }()

	cf := builder{}.BuildClientFilter(httpfilter.ClientFilterOptions{})
	defer cf.Close()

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
	intptr := buildInterceptor(t, cf, cfg)
	intptr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newStream := func(context.Context, ...grpc.CallOption) (grpc.ClientStream, error) {
		t.Error("newStream() called, want the RPC to fail before the data plane stream is created")
		return nil, nil
	}
	const wantErr = "extauthz: authz client is closed"
	if _, err := intptr.NewStream(ctx, resolver.RPCInfo{}, newStream); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("NewStream() returned unexpected results, got %v, want error containing %q", err, wantErr)
	}
}

type channelLifecycleCreds struct {
	builds      atomic.Int32
	releases    atomic.Int32
	beforeBuild func()
}

func (*channelLifecycleCreds) Identity() xdscreds.Identity {
	return xdscreds.Identity{Type: "lifecycle-test"}
}

func (c *channelLifecycleCreds) Build() (credentials.Bundle, func(), error) {
	c.builds.Add(1)
	if c.beforeBuild != nil {
		c.beforeBuild()
	}
	return insecure.NewBundle(), func() { c.releases.Add(1) }, nil
}

func (s) TestChannelReuseDoesNotBuildCredentials(t *testing.T) {
	first, second := &channelLifecycleCreds{}, &channelLifecycleCreds{}
	filter := &clientFilter{}
	a, err := filter.BuildClientInterceptor(config{grpcService: &grpcservice.Config{TargetURI: "dns:///authz.test:443", ChannelCredentials: xdscreds.NewChannelCreds(first.Identity(), first.Build)}}, nil)
	if err != nil {
		t.Fatalf("BuildClientInterceptor() failed: %v", err)
	}
	closeA := sync.OnceFunc(a.Close)
	t.Cleanup(closeA)
	b, err := filter.BuildClientInterceptor(config{grpcService: &grpcservice.Config{TargetURI: "dns:///authz.test:443", ChannelCredentials: xdscreds.NewChannelCreds(second.Identity(), second.Build), Timeout: time.Second}}, nil)
	if err != nil {
		t.Fatalf("BuildClientInterceptor() failed: %v", err)
	}
	closeB := sync.OnceFunc(b.Close)
	t.Cleanup(closeB)
	if a.(*clientInterceptor).authzClient != b.(*clientInterceptor).authzClient {
		t.Fatal("Equivalent configurations did not share a channel")
	}
	if first.builds.Load() != 1 || second.builds.Load() != 0 {
		t.Fatal("Channel reuse built credentials for the unused config")
	}
	closeA()
	if first.releases.Load() != 0 {
		t.Fatal("Credentials released before the last channel user closed")
	}
	closeB()
	if first.releases.Load() != 1 || second.releases.Load() != 0 {
		t.Fatal("Shared channel credentials were not released exactly once")
	}
}

func (s) TestConcurrentChannelCreationReleasesLosingCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := make(chan struct{}, 2)
	unblock := make(chan struct{})
	unblockOnce := sync.OnceFunc(func() { close(unblock) })
	defer unblockOnce()
	creds := &channelLifecycleCreds{beforeBuild: func() {
		started <- struct{}{}
		select {
		case <-unblock:
		case <-ctx.Done():
		}
	}}
	filter := &clientFilter{}
	cfg := config{grpcService: &grpcservice.Config{TargetURI: "dns:///authz.test:443", ChannelCredentials: xdscreds.NewChannelCreds(creds.Identity(), creds.Build)}}
	type result struct {
		interceptor httpfilter.ClientInterceptor
		err         error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			interceptor, err := filter.BuildClientInterceptor(cfg, nil)
			results <- result{interceptor, err}
		}()
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("Both channel creations did not reach credential Build")
		}
	}
	unblockOnce()
	interceptors := make([]httpfilter.ClientInterceptor, 0, 2)
	for range 2 {
		select {
		case res := <-results:
			if res.err != nil {
				t.Fatalf("BuildClientInterceptor() failed: %v", res.err)
			}
			interceptors = append(interceptors, res.interceptor)
		case <-ctx.Done():
			t.Fatal("Channel creation did not complete")
		}
	}
	closeAll := sync.OnceFunc(func() {
		for _, interceptor := range interceptors {
			interceptor.Close()
		}
	})
	defer closeAll()
	if creds.builds.Load() != 2 || creds.releases.Load() != 1 {
		t.Fatalf("After the race: builds=%d releases=%d, want 2 and 1", creds.builds.Load(), creds.releases.Load())
	}
	if interceptors[0].(*clientInterceptor).authzClient != interceptors[1].(*clientInterceptor).authzClient {
		t.Fatal("Concurrent requests retained separate channels")
	}
	closeAll()
	if creds.releases.Load() != 2 {
		t.Fatalf("Final cleanup released %d acquisitions, want 2", creds.releases.Load())
	}
}

func (s) TestCredentialBuildFailureUsesFilterPolicy(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow=%t", allow), func(t *testing.T) {
			filter := &clientFilter{metricsRecorder: estats.UnimplementedMetricsRecorder{}}
			server := &grpcservice.Config{
				TargetURI: "dns:///external.test:443",
				ChannelCredentials: xdscreds.NewChannelCreds(xdscreds.Identity{Type: "failing"}, func() (credentials.Bundle, func(), error) {
					return nil, nil, fmt.Errorf("credential build failed")
				}),
			}
			interceptor, err := filter.BuildClientInterceptor(config{grpcService: server, failureModeAllow: allow, statusOnError: codes.PermissionDenied, filterEnabled: xdsresource.FractionalPercent{PPM: 1000000}}, nil)
			if err != nil {
				t.Fatalf("BuildClientInterceptor() failed: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			called := false
			_, err = interceptor.NewStream(ctx, resolver.RPCInfo{Method: "/test.Service/Method"}, func(context.Context, ...grpc.CallOption) (grpc.ClientStream, error) {
				called = true
				return nil, nil
			})
			interceptor.Close()
			if called != allow {
				t.Errorf("Dataplane stream called = %t, want %t", called, allow)
			}
			if allow {
				if err != nil {
					t.Errorf("NewStream() failed in failure_mode_allow: %v", err)
				}
			} else if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "credential build failed") {
				t.Errorf("NewStream() error = %v, want the credential build failure", err)
			}
			if got := len(filter.externalServices); got != 0 {
				t.Errorf("Filter retained %d channel entries after closing the interceptor, want zero", got)
			}
		})
	}
}
