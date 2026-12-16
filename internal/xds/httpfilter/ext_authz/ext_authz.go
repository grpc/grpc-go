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

// Package extauthz implements the xDS External Authorization HTTP filter.
package extauthz

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/internal/envconfig"
	"google.golang.org/grpc/internal/grpcsync"
	"google.golang.org/grpc/internal/resolver"
	"google.golang.org/grpc/internal/transport"
	"google.golang.org/grpc/internal/xds/grpcservice"
	"google.golang.org/grpc/internal/xds/httpfilter"
	"google.golang.org/grpc/internal/xds/matcher"
	"google.golang.org/grpc/internal/xds/xdsclient/xdsresource"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	estats "google.golang.org/grpc/experimental/stats"
	imetadata "google.golang.org/grpc/internal/metadata"
	iextauthz "google.golang.org/grpc/internal/xds/httpfilter/ext_authz/internal"

	v3corepb "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	v3extauthzpb "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_authz/v3"
	v3authgrpc "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	v3authpb "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
)

func init() {
	register()
	iextauthz.RegisterForTesting = register
	iextauthz.UnregisterForTesting = func() {
		for _, typeURL := range builder.TypeURLs(builder{}) {
			httpfilter.UnregisterForTesting(typeURL)
		}
	}
}

// register registers the filter for the sides on which it is enabled, if any.
//
// Per gRFC A92, support for the filter is guarded by a separate environment
// variable on each side. xDS resource validation determines whether a filter
// is supported on a side from the capabilities of its registered builder, so
// the builder registered here is capable of building filters only for the
// sides on which the filter is enabled.
func register() {
	switch {
	case envconfig.XDSClientExtAuthzEnabled && envconfig.XDSServerExtAuthzEnabled:
		httpfilter.Register(clientServerBuilder{})
	case envconfig.XDSClientExtAuthzEnabled:
		httpfilter.Register(clientBuilder{})
	case envconfig.XDSServerExtAuthzEnabled:
		httpfilter.Register(serverBuilder{})
	}
}

// builder implements the functionality of the filter that is common to the
// client and the server side, which is parsing its configuration. It is not
// capable of building filters: the builders registered for the filter combine
// it with clientFilterBuilder, serverFilterBuilder or both, based on the sides
// on which the filter is enabled.
type builder struct{}

func (builder) TypeURLs() []string {
	return []string{
		"type.googleapis.com/envoy.extensions.filters.http.ext_authz.v3.ExtAuthz",
		"type.googleapis.com/envoy.extensions.filters.http.ext_authz.v3.ExtAuthzPerRoute",
	}
}

func parseFilterEnabled(fp *v3corepb.RuntimeFractionalPercent) (xdsresource.FractionalPercent, error) {
	if fp == nil {
		// An unset filter_enabled means the filter applies to all requests.
		return xdsresource.FractionalPercent{Numerator: 100, Denominator: 100, PPM: 1000000}, nil
	}
	fracPercent := fp.GetDefaultValue()
	if fracPercent == nil {
		return xdsresource.FractionalPercent{}, fmt.Errorf("extauthz: missing default_value in filter_enabled")
	}
	f, err := xdsresource.NewFractionalPercent(fracPercent)
	if err != nil {
		return xdsresource.FractionalPercent{}, fmt.Errorf("extauthz: filter_enabled contains %v", err)
	}
	return f, nil
}

// ParseFilterConfig parses the provided filter configuration.
func (builder) ParseFilterConfig(cfg proto.Message, opts httpfilter.ParseOptions) (httpfilter.FilterConfig, error) {
	m, ok := cfg.(*anypb.Any)
	if !ok {
		return nil, fmt.Errorf("extauthz: error parsing config %v: unknown type %T, want *anypb.Any", cfg, cfg)
	}
	msg := new(v3extauthzpb.ExtAuthz)
	if err := m.UnmarshalTo(msg); err != nil {
		return nil, fmt.Errorf("extauthz: failed to unmarshal config: %v", err)
	}

	filterEnabled, err := parseFilterEnabled(msg.GetFilterEnabled())
	if err != nil {
		return nil, err
	}

	var denyAtDisable bool
	if denyAtDisableFlag := msg.GetDenyAtDisable(); denyAtDisableFlag != nil {
		if denyAtDisableFlag.GetDefaultValue() == nil {
			return nil, fmt.Errorf("extauthz: missing default_value in deny_at_disable")
		}
		denyAtDisable = denyAtDisableFlag.GetDefaultValue().GetValue()
	}

	httpStatus := int32(http.StatusForbidden)
	if st := msg.GetStatusOnError().GetCode(); st != 0 {
		httpStatus = int32(st)
	}
	statusOnError := grpcStatusCode(httpStatus)

	mutationRules, err := httpfilter.HeaderMutationRulesFromProto(msg.GetDecoderHeaderMutationRules())
	if err != nil {
		return nil, err
	}

	var allowedHeaders, disallowedHeaders []matcher.StringMatcher
	if allowed := msg.GetAllowedHeaders(); allowed != nil {
		allowedHeaders, err = httpfilter.ConvertStringMatchers(allowed.GetPatterns())
		if err != nil {
			return nil, err
		}
	}

	if disallowed := msg.GetDisallowedHeaders(); disallowed != nil {
		disallowedHeaders, err = httpfilter.ConvertStringMatchers(disallowed.GetPatterns())
		if err != nil {
			return nil, err
		}
	}

	// Parse the GrpcService last, so that no error path can drop the built
	// credentials: the caller owns them from here on.
	if msg.GetGrpcService() == nil {
		return nil, fmt.Errorf("extauthz: empty grpc_service provided in config %v", cfg)
	}
	server, err := grpcservice.Parse(msg.GetGrpcService(), opts.BootstrapConfig, opts.ServerConfig)
	if err != nil {
		return nil, fmt.Errorf("extauthz: failed to parse grpc_service: %v", err)
	}

	return config{
		grpcService:                server,
		filterEnabled:              filterEnabled,
		denyAtDisable:              denyAtDisable,
		failureModeAllow:           msg.GetFailureModeAllow(),
		failureModeAllowHeaderAdd:  msg.GetFailureModeAllowHeaderAdd(),
		statusOnError:              statusOnError,
		allowedHeaders:             allowedHeaders,
		disallowedHeaders:          disallowedHeaders,
		decoderHeaderMutationRules: mutationRules,
		includePeerCertificate:     msg.GetIncludePeerCertificate(),
	}, nil
}

// ParseFilterConfigOverride parses the provided override configuration.
//
// Note that ExtAuthzPerRoute is unmarshaled to verify its syntax during xDS
// resource validation, but all of its fields are ignored per gRFC A92.
// Per-route disabling is supported via the generic FilterConfig wrapper
// mechanism rather than the ExtAuthzPerRoute.disabled field directly.
func (builder) ParseFilterConfigOverride(overrideCfg proto.Message, _ httpfilter.ParseOptions) (httpfilter.FilterConfig, error) {
	m, ok := overrideCfg.(*anypb.Any)
	if !ok {
		return nil, fmt.Errorf("extauthz: error parsing override config %v: unknown type %T, want *anypb.Any", overrideCfg, overrideCfg)
	}
	msg := new(v3extauthzpb.ExtAuthzPerRoute)
	if err := m.UnmarshalTo(msg); err != nil {
		return nil, fmt.Errorf("extauthz: failed to unmarshal override config %v: %v", overrideCfg, err)
	}
	return overrideConfig{}, nil
}

func (builder) IsTerminal() bool {
	return false
}

// clientFilterBuilder builds the filter for the client side.
type clientFilterBuilder struct{}

func (clientFilterBuilder) BuildClientFilter(opts httpfilter.ClientFilterOptions) httpfilter.ClientFilter {
	return &clientFilter{
		metricsRecorder: opts.MetricsRecorder,
		target:          opts.Target,
	}
}

// serverFilterBuilder builds the filter for the server side.
type serverFilterBuilder struct{}

func (serverFilterBuilder) BuildServerFilter(opts httpfilter.ServerFilterOptions) httpfilter.ServerFilter {
	return &serverFilter{
		metricsRecorder: opts.MetricsRecorder,
	}
}

// clientBuilder is the builder registered when the filter is enabled on the
// client side only.
type clientBuilder struct {
	builder
	clientFilterBuilder
}

// serverBuilder is the builder registered when the filter is enabled on the
// server side only.
type serverBuilder struct {
	builder
	serverFilterBuilder
}

// clientServerBuilder is the builder registered when the filter is enabled on
// both the client and the server side.
type clientServerBuilder struct {
	builder
	clientFilterBuilder
	serverFilterBuilder
}

var (
	_ httpfilter.ClientFilterBuilder = clientBuilder{}
	_ httpfilter.ServerFilterBuilder = serverBuilder{}
	_ httpfilter.ClientFilterBuilder = clientServerBuilder{}
	_ httpfilter.ServerFilterBuilder = clientServerBuilder{}
)

// externalServiceEntry holds a refcounted client to an external authorization
// server along with the GrpcService config used to create it. The config is
// used to determine if the channel can be shared across interceptors.
type externalServiceEntry struct {
	config *grpcservice.Config
	client *grpcsync.RefCounted[v3authgrpc.AuthorizationClient]
}

// externalServicePool manages refcounted clients to external authorization
// servers, enabling connection sharing across the interceptors built by a
// filter. It is embedded in clientFilter and serverFilter.
type externalServicePool struct {
	// mu protects externalServices.
	mu sync.Mutex
	// externalServices holds refcounted clients to external authorization
	// servers, enabling connection sharing across interceptors.
	externalServices []*externalServiceEntry
}

// externalServiceClient returns an existing refcounted client for grpcService
// config if present and its refcount is incremented successfully.
func (p *externalServicePool) externalServiceClient(config *grpcservice.Config) *grpcsync.RefCounted[v3authgrpc.AuthorizationClient] {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.IndexFunc(p.externalServices, func(e *externalServiceEntry) bool {
		return httpfilter.SharesChannel(e.config, config) && e.client.TryIncrement()
	}); i != -1 {
		return p.externalServices[i].client
	}
	return nil
}

// storeExternalServiceEntry stores the created entry if no valid entry exists
// for the GrpcService config. If another goroutine already stored an entry
// while unlocked, it increments the existing client's refcount and returns it.
func (p *externalServicePool) storeExternalServiceEntry(entry *externalServiceEntry) *grpcsync.RefCounted[v3authgrpc.AuthorizationClient] {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.IndexFunc(p.externalServices, func(e *externalServiceEntry) bool {
		return httpfilter.SharesChannel(e.config, entry.config) && e.client.TryIncrement()
	}); i != -1 {
		return p.externalServices[i].client
	}
	p.externalServices = append(p.externalServices, entry)
	return entry.client
}

// removeExternalServiceEntry removes entry from externalServices. Pointer
// comparison ensures only this specific expiring instance is removed if a
// replacement entry for the same config was created concurrently.
func (p *externalServicePool) removeExternalServiceEntry(entry *externalServiceEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.externalServices = slices.DeleteFunc(p.externalServices, func(e *externalServiceEntry) bool { return e == entry })
}

// newExternalServiceEntry creates a channel to the external authorization
// server described by config, and returns an entry holding a refcounted client
// for it with a refcount of one.
func (p *externalServicePool) newExternalServiceEntry(config *grpcservice.Config) (*externalServiceEntry, error) {
	// Create the external authorization channel. The release function closes
	// the channel.
	cc, release, err := iextauthz.CreateExtAuthzChannel(config)
	if err != nil {
		return nil, fmt.Errorf("extauthz: failed to create channel to the external authorization server %q: %v", config.TargetURI, err)
	}

	client := v3authgrpc.NewAuthorizationClient(cc)
	// Create a new refcounted client. The onZero cleanup function removes the
	// entry from the list and closes the underlying channel. The credentials
	// of config are not released here: the pool does not own the config,
	// which may be used again later or by another filter instance.
	entry := &externalServiceEntry{config: config}
	entry.client = grpcsync.NewRefCounted(client, func() {
		p.removeExternalServiceEntry(entry)
		release()
	})
	return entry, nil
}

// getOrCreateExternalServiceClient retrieves an existing refcounted external
// authorization client for an equal server config and increases its refcount,
// or creates a new one if there is none.
func (p *externalServicePool) getOrCreateExternalServiceClient(config *grpcservice.Config) (*grpcsync.RefCounted[v3authgrpc.AuthorizationClient], error) {
	// If a channel for the GrpcService config is present and its refcount is
	// greater than 0, increment the refcount and return the channel.
	if rc := p.externalServiceClient(config); rc != nil {
		return rc, nil
	}

	// Create a new entry without holding the lock.
	entry, err := p.newExternalServiceEntry(config)
	if err != nil {
		return nil, err
	}

	// Double-check if another goroutine created and stored a channel for an
	// equal config while we were unlocked.
	if existing := p.storeExternalServiceEntry(entry); existing != entry.client {
		entry.client.Decrement()
		return existing, nil
	}
	return entry.client, nil
}

type clientFilter struct {
	// externalServicePool holds refcounted clients to external authorization
	// servers, enabling connection sharing across interceptors.
	externalServicePool

	// metricsRecorder is used to record client-side ext_authz metrics.
	metricsRecorder estats.MetricsRecorder
	// target is the target URI of the channel, used as a metric label.
	target string
}

func (*clientFilter) Close() {}

// BuildClientInterceptor builds a client interceptor for the external
// authorization filter.
func (cf *clientFilter) BuildClientInterceptor(cfg, _ httpfilter.FilterConfig) (httpfilter.ClientInterceptor, error) {
	c, ok := cfg.(config)
	if !ok {
		return nil, fmt.Errorf("extauthz: incorrect config type provided (%T): %v", cfg, cfg)
	}

	// Create or reuse a refcounted channel to the external authorization server.
	rc, err := cf.getOrCreateExternalServiceClient(c.grpcService)
	if err != nil {
		return nil, err
	}

	return &clientInterceptor{
		interceptor: interceptor{
			config:          c,
			authzClient:     rc,
			metricsRecorder: cf.metricsRecorder,
			metrics:         clientMetrics,
			metricLabels:    []string{cf.target},
		},
	}, nil
}

// interceptor holds the state and the logic shared by clientInterceptor and
// serverInterceptor.
type interceptor struct {
	config          config
	authzClient     *grpcsync.RefCounted[v3authgrpc.AuthorizationClient]
	metricsRecorder estats.MetricsRecorder
	metrics         *rpcMetrics
	metricLabels    []string
}

func (i *interceptor) Close() {
	i.authzClient.Decrement()
}

type clientInterceptor struct {
	interceptor
}

// randUint32N is overridden in tests.
var randUint32N = rand.Uint32N

// isExtAuthzEnabled checks if external authorization is enabled for this RPC.
func (i *interceptor) isExtAuthzEnabled() bool {
	fe := i.config.filterEnabled
	// Skip the random draw in the common case where the filter applies to all
	// RPCs, which is also the default when filter_enabled is unset.
	if fe.PPM == 1000000 {
		return true
	}
	return randUint32N(fe.Denominator) < fe.Numerator
}

// sendCheckRequest sends a CheckRequest to the external authorization server
// and returns the CheckResponse.
//
// It takes the ctx, method name and metadata of the data plane RPC as
// parameters, where md is the outgoing metadata on the client side and the
// incoming metadata on the server side. Per gRFC A92, the source and
// destination peers are set only on the server side, and are nil on the
// client side. It returns the response from the external authorization server
// containing the authorization decision (OK or Denied) and any header
// mutations or an error if the Check RPC failed.
func (i *interceptor) sendCheckRequest(ctx context.Context, method string, md metadata.MD, source, destination *v3authpb.AttributeContext_Peer) (*v3authpb.CheckResponse, error) {
	// Construct the request header map for the CheckRequest, applying the
	// allowed_headers and disallowed_headers filtering rules if configured.
	headers := httpfilter.ConstructHeaderMap(md, nil, i.config.allowedHeaders, i.config.disallowedHeaders).GetHeaders()

	req := &v3authpb.CheckRequest{
		Attributes: &v3authpb.AttributeContext{
			Source:      source,
			Destination: destination,
			Request: &v3authpb.AttributeContext_Request{
				Time: timestamppb.New(time.Now()),
				Http: &v3authpb.AttributeContext_HttpRequest{
					Method:    "POST",
					HeaderMap: &v3corepb.HeaderMap{Headers: headers},
					Path:      method,
					Size:      -1,
					Protocol:  "HTTP/2",
				},
			},
		},
	}

	// Prepare the context for the Check RPC by applying the configured timeout
	// and attaching any configured initial metadata.
	var extAuthzCtx context.Context
	if i.config.grpcService.Timeout != 0 {
		var cancel context.CancelFunc
		extAuthzCtx, cancel = context.WithTimeout(ctx, i.config.grpcService.Timeout)
		defer cancel()
	} else {
		extAuthzCtx = ctx
	}
	// Append the initial metadata from the grpc_service configuration to the
	// context used for the Check RPC.
	extAuthzCtx = metadata.NewOutgoingContext(extAuthzCtx, i.config.grpcService.InitialMetadata)
	authClient := i.authzClient.Value()
	return authClient.Check(extAuthzCtx, req)
}

// failureStatus returns the status error to fail the data plane RPC with for
// an error encountered during external authorization, based on the
// failure_mode_allow configuration. It always increments the failed_rpcs
// metric, and:
//   - If failure_mode_allow is false, the denied_rpcs metric is also
//     incremented, and an error with statusOnError is returned.
//   - If failure_mode_allow is true, the allowed_rpcs metric is also
//     incremented, and nil is returned for the RPC to be allowed.
func (i *interceptor) failureStatus(err error) error {
	// Per gRFC A92, count the RPC as failed whether the ext_authz call-out
	// itself failed or its response contained invalid or disallowed header
	// mutations.
	i.metrics.failedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
	if !i.config.failureModeAllow {
		i.metrics.deniedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
		return status.Errorf(i.config.statusOnError, "extauthz: %v", err)
	}

	// Per gRFC A92, an RPC allowed due to failure_mode_allow is also counted as
	// allowed, so that the other metrics reflect how traffic is handled
	// independently of failures.
	i.metrics.allowedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
	return nil
}

// handleFailure handles an error encountered during external authorization
// based on the failure_mode_allow configuration. It always increments the
// failed_rpcs metric, and:
//   - If failure_mode_allow is false, the denied_rpcs metric is also
//     incremented, and an error with statusOnError is returned.
//   - If failure_mode_allow is true, the allowed_rpcs metric is also
//     incremented, and ctx is returned with the failure mode header appended
//     to its outgoing metadata (if configured) and a nil error.
func (i *clientInterceptor) handleFailure(ctx context.Context, err error) (context.Context, error) {
	if err := i.failureStatus(err); err != nil {
		return nil, err
	}
	if i.config.failureModeAllowHeaderAdd {
		// Since outgoingMD is a copy of the metadata in ctx, a new context is
		// needed for the x-envoy-auth-failure-mode-allowed header added by
		// handleFailure, if any, to be sent.
		ctx = metadata.AppendToOutgoingContext(ctx, "x-envoy-auth-failure-mode-allowed", "true")
	}

	return ctx, nil
}

// applyHeaderMutations applies the request header additions and removals from
// okResp to a copy of md, the metadata of the data plane RPC, and validates
// the response headers to add against the configured header mutation rules.
// It returns the mutated metadata along with the validated response headers
// to add, or an error if any of the mutations fails or the response headers
// to add are invalid.
func (i *interceptor) applyHeaderMutations(okResp *v3authpb.OkHttpResponse, md metadata.MD) (metadata.MD, []*v3corepb.HeaderValueOption, error) {
	// Apply the request header mutations to a copy of the metadata, so that md
	// is left unmodified if any of the mutations fails.
	mutatedMD := md.Copy()

	// Apply the header additions specified by the external authorization
	// server.
	if err := i.config.decoderHeaderMutationRules.ApplyAdditions(okResp.GetHeaders(), mutatedMD); err != nil {
		return nil, nil, fmt.Errorf("error applying header additions: %v", err)
	}

	// Apply the headers_to_remove specified by the external authorization
	// server.
	if err := i.config.decoderHeaderMutationRules.ApplyRemovals(okResp.GetHeadersToRemove(), mutatedMD); err != nil {
		return nil, nil, fmt.Errorf("error applying header removals: %v", err)
	}

	// Validate response headers specified by the external authorization server
	// against header mutation rules before the data plane RPC proceeds.
	if err := i.config.decoderHeaderMutationRules.ApplyAdditions(okResp.GetResponseHeadersToAdd(), metadata.MD{}); err != nil {
		return nil, nil, fmt.Errorf("header validation fails for response headers: %v", err)
	}

	return mutatedMD, okResp.GetResponseHeadersToAdd(), nil
}

func (i *clientInterceptor) NewStream(ctx context.Context, ri resolver.RPCInfo, newStream func(ctx context.Context, opts ...grpc.CallOption) (grpc.ClientStream, error), opts ...grpc.CallOption) (grpc.ClientStream, error) {
	// When the filter is disabled for this RPC based on runtime fraction:
	// - If deny_at_disable is true, the RPC is denied with status_on_error.
	// - Otherwise, external authorization is bypassed and the RPC proceeds.
	if !i.isExtAuthzEnabled() {
		i.metrics.filterDisabledRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
		if i.config.denyAtDisable {
			i.metrics.deniedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
			return nil, status.Error(i.config.statusOnError, "extauthz: RPC denied due to the filter being disabled")
		}
		i.metrics.allowedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
		return newStream(ctx, opts...)
	}

	// Try to increment authzClient's refcount so the Check RPC keeps the
	// connection open even if the interceptor is closed concurrently. Decrement
	// is deferred to release the reference when NewStream completes. If
	// TryIncrement returns false, the underlying authz client is closed, so
	// we fail the RPC with an Unavailable status.
	if !i.authzClient.TryIncrement() {
		// The authz client is closed only once no interceptor or in-flight RPC
		// holds a reference to it. No metric is recorded here because Check RPC
		// is never attempted, so this is neither an ext_authz call-out failure
		// nor a header mutation failure.
		return nil, status.Error(codes.Unavailable, "extauthz: authz client is closed")
	}
	defer i.authzClient.Decrement()

	outgoingMD, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		outgoingMD = metadata.MD{}
	}

	// Per gRFC A92, the source and destination peers are set only on the
	// server side.
	resp, err := i.sendCheckRequest(ctx, ri.Method, outgoingMD, nil, nil)
	if err != nil {
		ctx, err = i.handleFailure(ctx, fmt.Errorf("RPC denied due to an error calling the external authorization server: %v", err))
		if err != nil {
			return nil, err
		}
		return newStream(ctx, opts...)
	}

	// When the external authorization server denies the RPC, we do not create
	// a dataplane stream to the backend. Instead, we return a denied client
	// stream wrapper that returns the denied error on stream operations.
	if resp.GetStatus().GetCode() != int32(codes.OK) {
		return i.handleDeniedResponse(ctx, resp, newStream, opts)
	}
	return i.handleOkResponse(ctx, resp, outgoingMD, newStream, opts)
}

// deniedStatus returns the status to fail the data plane RPC with when the
// external authorization server denies it, along with the trailers to send
// with that status. It returns an error if the headers in the denied response
// are invalid or disallowed by the header mutation rules.
func (i *interceptor) deniedStatus(resp *v3authpb.CheckResponse) (*status.Status, metadata.MD, error) {
	// Per gRFC A92, the status message from the CheckResponse, if set, is
	// included in the error returned for the data plane RPC.
	msg := "extauthz: RPC denied by external authorization server"
	if text := resp.GetStatus().GetMessage(); text != "" {
		msg = fmt.Sprintf("extauthz: RPC denied by external authorization server: %s", text)
	}

	deniedResp, ok := resp.GetHttpResponse().(*v3authpb.CheckResponse_DeniedResponse)
	if !ok {
		// Per gRFC A92, the status code to fail the RPC with is derived
		// from denied_response.status. If denied_response is omitted by the
		// authorization server despite a non-OK decision, we default to
		// PERMISSION_DENIED as the standard authorization rejection status.
		return status.New(codes.PermissionDenied, msg), nil, nil
	}

	// Validate denied response headers.
	trailers := metadata.MD{}
	if hvos := deniedResp.DeniedResponse.GetHeaders(); len(hvos) > 0 {
		if err := i.config.decoderHeaderMutationRules.ApplyAdditions(hvos, trailers); err != nil {
			return nil, nil, fmt.Errorf("error applying header mutation rules on denied response: %v", err)
		}
	}

	// Compute the status to return to the caller based on the status returned
	// by the external authorization server.
	code := codes.PermissionDenied
	if st := deniedResp.DeniedResponse.GetStatus().GetCode(); st != 0 {
		code = grpcStatusCode(int32(st))
	}
	return status.New(code, msg), trailers, nil
}

// handleDeniedResponse handles cases where the external authorization server
// denies the RPC.
func (i *clientInterceptor) handleDeniedResponse(ctx context.Context, resp *v3authpb.CheckResponse, newStream func(context.Context, ...grpc.CallOption) (grpc.ClientStream, error), opts []grpc.CallOption) (grpc.ClientStream, error) {
	st, trailers, err := i.deniedStatus(resp)
	if err != nil {
		// The authorization server denied the RPC, but the headers in its
		// denied response are invalid or disallowed by the header mutation
		// rules. Per gRFC A92, this is treated as a failure to call the
		// authorization server, and the denied response is discarded. As a
		// result, if failure_mode_allow is true, the RPC is sent to the
		// backend even though the authorization server denied it.
		// Otherwise, it fails with status_on_error.
		ctx, err = i.handleFailure(ctx, err)
		if err != nil {
			return nil, err
		}
		return newStream(ctx, opts...)
	}

	i.metrics.deniedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)

	// A denied client stream is only needed to return the denied response
	// headers as trailers. If there are none, fail the RPC right away.
	if len(trailers) == 0 {
		return nil, st.Err()
	}
	return newDeniedClientStream(ctx, st.Err(), trailers, opts), nil
}

// handleOkResponse handles cases where the external authorization server
// allows the RPC.
func (i *clientInterceptor) handleOkResponse(ctx context.Context, resp *v3authpb.CheckResponse, outgoingMD metadata.MD, newStream func(context.Context, ...grpc.CallOption) (grpc.ClientStream, error), opts []grpc.CallOption) (grpc.ClientStream, error) {
	var responseHeadersToAdd []*v3corepb.HeaderValueOption
	// If the response does not contain an OkResponse message despite having an
	// OK status, we proceed to create the stream without making any header
	// mutations.
	if okResp, ok := resp.GetHttpResponse().(*v3authpb.CheckResponse_OkResponse); ok && okResp.OkResponse != nil {
		mutatedMD, respHeaders, err := i.applyHeaderMutations(okResp.OkResponse, outgoingMD)
		if err != nil {
			ctx, err = i.handleFailure(ctx, err)
			if err != nil {
				return nil, err
			}
			return newStream(ctx, opts...)
		}
		// Create a new context with the mutated outgoing metadata. All
		// subsequent Filters in the chain and the final RPC call will see this
		// new context.
		ctx = metadata.NewOutgoingContext(ctx, mutatedMD)
		responseHeadersToAdd = respHeaders
	}

	// The external authorization server allowed the RPC, with or without an
	// ok_response. This is recorded before creating the data plane stream,
	// since failing to create it does not change the authorization decision.
	i.metrics.allowedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)

	// Create the underlying gRPC stream.
	stream, err := newStream(ctx, opts...)
	if err != nil {
		return nil, err
	}

	// If valid response headers to add were specified by the external
	// authorization server, wrap the stream to intercept and append them to the
	// response headers received from the server.
	if len(responseHeadersToAdd) > 0 {
		return &clientStream{
			ClientStream:         stream,
			responseHeadersToAdd: responseHeadersToAdd,
			mutationRules:        i.config.decoderHeaderMutationRules,
		}, nil
	}
	return stream, nil
}

// clientStream is a wrapper around grpc.ClientStream that applies the response
// headers specified by the external authorization server to the response
// headers received from the server or, if the RPC terminates without response
// headers (a Trailers-Only response), to the trailers instead, per gRFC A92.
type clientStream struct {
	grpc.ClientStream
	// responseHeadersToAdd holds the response headers specified by the external
	// authorization server to be added to the server's response headers.
	responseHeadersToAdd []*v3corepb.HeaderValueOption
	// mutationRules defines the rules governing which headers may be added or
	// modified.
	mutationRules httpfilter.HeaderMutationRules

	// headerOnce ensures that the response headers are read from the
	// underlying stream and mutated only once, even if Header is called
	// multiple times, possibly concurrently.
	headerOnce sync.Once
	// header and headerErr hold the result of reading the response headers
	// from the underlying stream. They are only written inside headerOnce.
	header    metadata.MD
	headerErr error
	// headerRead is set once header and headerErr are populated.
	headerRead atomic.Bool
}

// readHeader reads the response headers from the underlying stream and adds
// the response headers specified by the external authorization server to
// them. It does so only once, no matter how many times it is called, and
// blocks until the response headers are received or the RPC terminates
// without them.
func (s *clientStream) readHeader() {
	s.headerOnce.Do(func() {
		defer s.headerRead.Store(true)
		md, err := s.ClientStream.Header()
		if md == nil {
			s.headerErr = err
			return
		}
		// Mutate a copy, since the underlying stream may return the same
		// metadata on every call.
		s.header = md.Copy()
		// Since response headers to add were validated in NewStream before
		// wrapping the stream, ApplyAdditions will not fail here.
		s.mutationRules.ApplyAdditions(s.responseHeadersToAdd, s.header)
	})
}

// Header returns the header metadata received from the server, with the
// response headers specified by the external authorization server added, if
// there is any. It blocks if the metadata is not ready to read.
//
// The headers are read from the underlying stream and mutated only once, so
// successive and concurrent calls all return the same headers.
func (s *clientStream) Header() (metadata.MD, error) {
	s.readHeader()
	if s.header == nil {
		return nil, s.headerErr
	}
	// Return a copy, so that a caller modifying the returned metadata does not
	// affect the headers returned to other callers.
	return s.header.Copy(), nil
}

// RecvMsg blocks until it receives a message into m or the stream is done. It
// returns io.EOF when the stream completes successfully. On any other error,
// the stream is aborted and the error contains the RPC status.
//
// Once the stream is done, it also reads the response headers, for Trailer to
// know whether the server sent any.
func (s *clientStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil {
		// A non-nil error, including io.EOF, means that the stream is done,
		// so reading the response headers does not block.
		s.readHeader()
	}
	return err
}

// Trailer returns the trailer metadata from the server, if there is any. It
// must only be called after stream.CloseAndRecv has returned, or stream.Recv
// has returned a non-nil error (including io.EOF).
//
// If the server sent no response headers (a Trailers-Only response), the
// response headers from the external authorization server are added to the
// trailers, per gRFC A92.
func (s *clientStream) Trailer() metadata.MD {
	md := s.ClientStream.Trailer()
	if !s.headerRead.Load() || s.header != nil {
		// Return the trailers as is, without blocking, if Trailer is called
		// before the RPC has completed, or if response headers were received,
		// since the response headers to add are applied to those.
		return md
	}
	// Mutate a copy, since the underlying stream may return the same metadata
	// on every call. Since response headers to add were validated in
	// NewStream before wrapping the stream, ApplyAdditions will not fail
	// here.
	md = md.Copy()
	s.mutationRules.ApplyAdditions(s.responseHeadersToAdd, md)
	return md
}

// newDeniedClientStream returns a synthetic ClientStream that immediately fails
// stream operations with err and returns the specified trailers on Trailer(). It
// extracts and executes OnFinishCallOption callbacks when the stream completes
// or when ctx is canceled.
func newDeniedClientStream(ctx context.Context, err error, trailers metadata.MD, opts []grpc.CallOption) *deniedClientStream {
	// Collect OnFinishCallOption functions from the call options.
	var onFinish []func(error)
	for _, o := range opts {
		if onFinishOpt, ok := o.(grpc.OnFinishCallOption); ok && onFinishOpt.OnFinish != nil {
			onFinish = append(onFinish, onFinishOpt.OnFinish)
		}
	}

	callOnFinish := func() {
		for _, f := range onFinish {
			f(err)
		}
	}
	// Ensure onFinish callbacks are executed when the context is canceled or
	// expires, even if the caller abandons the stream without invoking any
	// stream methods.
	stop := context.AfterFunc(ctx, callOnFinish)

	return &deniedClientStream{
		ctx:             ctx,
		err:             err,
		mutatedTrailers: trailers,
		finish: func() {
			if stop() {
				callOnFinish()
			}
		},
	}
}

// deniedClientStream is a synthetic ClientStream returned when the external
// authorization server denies the RPC and specifies headers to return as
// trailers. It intercepts the stream operations to return error without
// creating a dataplane stream to the backend.
type deniedClientStream struct {
	// ctx is the context of the RPC call.
	ctx context.Context
	// err is the status error to return on stream operations.
	err error
	// mutatedTrailers holds response trailers specified by the external
	// authorization server in the denied response.
	mutatedTrailers metadata.MD
	// finish unregisters the context cancellation callback and executes
	// OnFinishCallOption callbacks at most once.
	finish func()
}

// Header returns nil metadata and a nil error because a denied RPC terminates
// without headers. Per the grpc.ClientStream contract, the status is then
// discovered by calling RecvMsg.
func (s *deniedClientStream) Header() (metadata.MD, error) {
	s.finish()
	return nil, nil
}

func (s *deniedClientStream) Trailer() metadata.MD {
	s.finish()
	return s.mutatedTrailers
}

func (s *deniedClientStream) CloseSend() error {
	s.finish()
	return nil
}

func (s *deniedClientStream) Context() context.Context {
	return s.ctx
}

func (s *deniedClientStream) SendMsg(any) error {
	s.finish()
	return io.EOF
}

func (s *deniedClientStream) RecvMsg(any) error {
	s.finish()
	return s.err
}

type serverFilter struct {
	// externalServicePool holds refcounted clients to external authorization
	// servers, enabling connection sharing across interceptors.
	externalServicePool

	// metricsRecorder is used to record server-side ext_authz metrics.
	metricsRecorder estats.MetricsRecorder
}

func (*serverFilter) Close() {}

// BuildServerInterceptor builds a server interceptor for the external
// authorization filter.
func (sf *serverFilter) BuildServerInterceptor(cfg, _ httpfilter.FilterConfig) (httpfilter.ServerInterceptor, error) {
	c, ok := cfg.(config)
	if !ok {
		return nil, fmt.Errorf("extauthz: incorrect config type provided (%T): %v", cfg, cfg)
	}

	// Create or reuse a refcounted channel to the external authorization server.
	rc, err := sf.getOrCreateExternalServiceClient(c.grpcService)
	if err != nil {
		return nil, err
	}

	return &serverInterceptor{
		interceptor: interceptor{
			config:          c,
			authzClient:     rc,
			metricsRecorder: sf.metricsRecorder,
			metrics:         serverMetrics,
		},
	}, nil
}

type serverInterceptor struct {
	interceptor

	// localPrincipals avoids parsing the server certificate for every RPC.
	localPrincipals localPrincipalCache
}

// handleFailure handles an error encountered during external authorization
// based on the failure_mode_allow configuration. It always increments the
// failed_rpcs metric, and:
//   - If failure_mode_allow is false, the denied_rpcs metric is also
//     incremented, and an error with statusOnError is returned.
//   - If failure_mode_allow is true, the allowed_rpcs metric is also
//     incremented, and a stream is returned with the failure mode header
//     appended to its incoming metadata (if configured) and a nil error.
func (i *serverInterceptor) handleFailure(ss grpc.ServerStream, incomingMD metadata.MD, err error) (grpc.ServerStream, error) {
	if err := i.failureStatus(err); err != nil {
		return nil, err
	}
	if !i.config.failureModeAllowHeaderAdd {
		return ss, nil
	}

	// Since incomingMD is a copy of the metadata in the context of ss, the
	// stream is wrapped with a new context for the
	// x-envoy-auth-failure-mode-allowed header to be seen by the handler.
	incomingMD.Append("x-envoy-auth-failure-mode-allowed", "true")
	return newServerStream(ss, incomingMD, nil, i.config.decoderHeaderMutationRules), nil
}

// InterceptRPC performs the external authorization check for the RPC and, if
// the RPC is allowed, invokes handler with the stream to use for it.
func (i *serverInterceptor) InterceptRPC(ss grpc.ServerStream, handler func(grpc.ServerStream) error) error {
	stream, err := i.authorize(ss)
	if err != nil {
		return err
	}
	err = handler(stream)
	// The handler has returned, and the status and the trailers of the RPC are
	// yet to be sent. If the handler caused no response headers to be sent,
	// the RPC results in a Trailers-Only response, and this is where the
	// response headers specified by the external authorization server are
	// applied to the trailers instead.
	if s, ok := stream.(*serverStream); ok && stream != ss {
		s.finish()
	}
	return err
}

// authorize performs the external authorization check for the RPC. If the RPC
// is allowed, it returns the stream to invoke the handler with, which is
// either ss or a serverStream wrapping it. Otherwise, it returns the status
// error to fail the RPC with.
func (i *serverInterceptor) authorize(ss grpc.ServerStream) (grpc.ServerStream, error) {
	// When the filter is disabled for this RPC based on runtime fraction:
	// - If deny_at_disable is true, the RPC is denied with status_on_error.
	// - Otherwise, external authorization is bypassed and the RPC proceeds.
	if !i.isExtAuthzEnabled() {
		i.metrics.filterDisabledRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
		if i.config.denyAtDisable {
			i.metrics.deniedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
			return nil, status.Error(i.config.statusOnError, "extauthz: RPC denied due to the filter being disabled")
		}
		i.metrics.allowedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
		return ss, nil
	}

	// Try to increment authzClient's refcount so the Check RPC keeps the
	// connection open even if the interceptor is closed concurrently. Decrement
	// is deferred to release the reference when authorize completes. If
	// TryIncrement returns false, the underlying authz client is closed, so
	// we fail the RPC with an Unavailable status.
	if !i.authzClient.TryIncrement() {
		// The authz client is closed only once no interceptor or in-flight RPC
		// holds a reference to it. No metric is recorded here because Check RPC
		// is never attempted, so this is neither an ext_authz call-out failure
		// nor a header mutation failure.
		return nil, status.Error(codes.Unavailable, "extauthz: authz client is closed")
	}
	defer i.authzClient.Decrement()

	ctx := ss.Context()
	method, ok := grpc.Method(ctx)
	if !ok {
		// The method name is always present in the context of an RPC handled
		// by a gRPC server. Fail the RPC rather than asking the external
		// authorization server to authorize it without its path.
		return nil, status.Error(codes.Internal, "extauthz: missing method name in incoming context")
	}
	incomingMD, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		incomingMD = metadata.MD{}
	}

	source, destination := peerAttributes(ctx, i.config.includePeerCertificate, &i.localPrincipals)
	resp, err := i.sendCheckRequest(ctx, method, incomingMD, source, destination)
	if err != nil {
		return i.handleFailure(ss, incomingMD, fmt.Errorf("RPC denied due to an error calling the external authorization server: %v", err))
	}

	// When the external authorization server denies the RPC, we do not invoke
	// the handler. Instead, we fail the RPC with the denied status, and send
	// the denied response headers as trailers.
	if resp.GetStatus().GetCode() != int32(codes.OK) {
		return i.handleDeniedResponse(ss, resp, incomingMD)
	}
	return i.handleOkResponse(ss, resp, incomingMD)
}

// handleDeniedResponse handles cases where the external authorization server
// denies the RPC.
func (i *serverInterceptor) handleDeniedResponse(ss grpc.ServerStream, resp *v3authpb.CheckResponse, incomingMD metadata.MD) (grpc.ServerStream, error) {
	st, trailers, err := i.deniedStatus(resp)
	if err != nil {
		// The authorization server denied the RPC, but the headers in its
		// denied response are invalid or disallowed by the header mutation
		// rules. Per gRFC A92, this is treated as a failure to call the
		// authorization server, and the denied response is discarded. As a
		// result, if failure_mode_allow is true, the RPC is passed to the
		// handler even though the authorization server denied it.
		// Otherwise, it fails with status_on_error.
		return i.handleFailure(ss, incomingMD, err)
	}

	i.metrics.deniedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)

	// Failing the RPC from the filter results in a Trailers-Only response, so
	// the denied response headers are sent as trailers.
	if len(trailers) > 0 {
		ss.SetTrailer(trailers)
	}
	return nil, st.Err()
}

// handleOkResponse handles cases where the external authorization server
// allows the RPC.
func (i *serverInterceptor) handleOkResponse(ss grpc.ServerStream, resp *v3authpb.CheckResponse, incomingMD metadata.MD) (grpc.ServerStream, error) {
	stream := ss
	// If the response does not contain an OkResponse message despite having an
	// OK status, the RPC proceeds on the original stream without any header
	// mutations.
	if okResp, ok := resp.GetHttpResponse().(*v3authpb.CheckResponse_OkResponse); ok && okResp.OkResponse != nil {
		mutatedMD, respHeaders, err := i.applyHeaderMutations(okResp.OkResponse, incomingMD)
		if err != nil {
			return i.handleFailure(ss, incomingMD, err)
		}
		// Wrap the stream with a new context carrying the mutated incoming
		// metadata. All subsequent Filters in the chain and the handler will
		// see this new context. If valid response headers to add were
		// specified by the external authorization server, the wrapped stream
		// also adds them to the response headers of the RPC.
		stream = newServerStream(ss, mutatedMD, respHeaders, i.config.decoderHeaderMutationRules)
	}

	// The external authorization server allowed the RPC, with or without an
	// ok_response.
	i.metrics.allowedRPCs.Record(i.metricsRecorder, 1, i.metricLabels...)
	return stream, nil
}

// serverStream wraps a grpc.ServerStream. Its context carries the incoming
// metadata mutated by the external authorization server.
//
// It also adds the response headers from the external authorization server to
// the response headers of the RPC or, for a Trailers-Only response, to its
// trailers, per gRFC A92. The response headers and trailers set by the handler
// are held back until they are sent, so that the additions apply to all of
// them. If there are no response headers to add, it only replaces the context.
type serverStream struct {
	grpc.ServerStream
	// ctx is the context of the stream, carrying the mutated incoming
	// metadata. If there are response headers to add, it also carries a
	// serverTransportStream wrapping the one of the underlying stream.
	ctx context.Context
	// responseHeadersToAdd holds the response headers specified by the external
	// authorization server to be added to the server's response headers.
	responseHeadersToAdd []*v3corepb.HeaderValueOption
	// mutationRules defines the rules governing which headers may be added or
	// modified.
	mutationRules httpfilter.HeaderMutationRules

	// mu protects the fields below.
	mu sync.Mutex
	// header holds the response headers set by the handler that are yet to be
	// passed to the underlying stream.
	header metadata.MD
	// trailer holds the trailers set by the handler, which are passed to the
	// underlying stream when the handler returns.
	trailer metadata.MD
	// headerDone is whether the response headers of the RPC are settled:
	// either they were passed to the underlying stream with the response
	// headers to add applied to them, or the RPC resulted in a Trailers-Only
	// response.
	headerDone bool
	// finished is whether the handler has returned.
	finished bool
}

// newServerStream wraps ss in a serverStream that carries incomingMD as the
// incoming metadata and adds responseHeadersToAdd, if any, to the response.
func newServerStream(ss grpc.ServerStream, incomingMD metadata.MD, responseHeadersToAdd []*v3corepb.HeaderValueOption, mutationRules httpfilter.HeaderMutationRules) *serverStream {
	s := &serverStream{
		ServerStream:         ss,
		responseHeadersToAdd: responseHeadersToAdd,
		mutationRules:        mutationRules,
	}
	ctx := metadata.NewIncomingContext(ss.Context(), incomingMD)
	// grpc.SetHeader, grpc.SendHeader and grpc.SetTrailer, typically used by
	// unary handlers, act on the ServerTransportStream in the context instead
	// of the grpc.ServerStream, so it has to be wrapped as well for the
	// response headers and the trailers to be intercepted.
	if len(responseHeadersToAdd) > 0 {
		if sts := grpc.ServerTransportStreamFromContext(ctx); sts != nil {
			ctx = grpc.NewContextWithServerTransportStream(ctx, &serverTransportStream{ServerTransportStream: sts, stream: s})
		}
	}
	s.ctx = ctx
	return s
}

// Context returns the context of the stream, carrying the incoming metadata
// mutated by the external authorization server.
func (s *serverStream) Context() context.Context {
	return s.ctx
}

// mutatedHeaderLocked returns the response headers of the RPC: the ones set
// by the handler so far joined with md, with the response headers specified
// by the external authorization server applied to them. It marks the
// response headers as settled.
//
// Caller must hold s.mu.
func (s *serverStream) mutatedHeaderLocked(md metadata.MD) metadata.MD {
	header := metadata.Join(s.header, md)
	// Since response headers to add were validated in InterceptRPC before
	// wrapping the stream, ApplyAdditions will not fail here.
	s.mutationRules.ApplyAdditions(s.responseHeadersToAdd, header)
	s.header = nil
	s.headerDone = true
	return header
}

// SetHeader sets the header metadata. It may be called multiple times. When
// called multiple times, all the provided metadata will be merged. All the
// metadata will be sent out when one of the following happens:
//   - SendHeader is called;
//   - The first response is sent out;
//   - An RPC status is sent out (error or success).
//
// The response headers from the external authorization server, if any, are
// added to the merged metadata right before it is sent out.
func (s *serverStream) SetHeader(md metadata.MD) error {
	if len(s.responseHeadersToAdd) == 0 {
		return s.ServerStream.SetHeader(md)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.headerDone {
		// The response headers were sent already, or are about to be. Let the
		// underlying stream handle it.
		return s.ServerStream.SetHeader(md)
	}
	// Validate the metadata right away, as the underlying stream would.
	if err := imetadata.Validate(md); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	// Hold the metadata back until the header metadata is sent out, for the
	// response headers to add to be applied to all of it.
	s.header = metadata.Join(s.header, md)
	return nil
}

// SendHeader sends the header metadata. The provided md and headers set by
// SetHeader will be sent, with the response headers from the external
// authorization server, if any, added to them. It fails if called multiple
// times.
func (s *serverStream) SendHeader(md metadata.MD) error {
	if len(s.responseHeadersToAdd) == 0 {
		return s.ServerStream.SendHeader(md)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.headerDone {
		return s.ServerStream.SendHeader(md)
	}
	return s.ServerStream.SendHeader(s.mutatedHeaderLocked(md))
}

// SendMsg sends a message. On error, SendMsg aborts the stream and the error
// is returned directly.
//
// If the header metadata was not sent out before, it is sent out with the
// first message, with the response headers from the external authorization
// server, if any, added to it.
func (s *serverStream) SendMsg(m any) error {
	if len(s.responseHeadersToAdd) > 0 {
		s.mu.Lock()
		if !s.headerDone {
			s.ServerStream.SetHeader(s.mutatedHeaderLocked(nil))
		}
		s.mu.Unlock()
	}
	return s.ServerStream.SendMsg(m)
}

// SetTrailer sets the trailer metadata which will be sent with the RPC status.
// When called more than once, all the provided metadata will be merged.
//
// If the RPC results in a Trailers-Only response, the response headers from
// the external authorization server, if any, are added to the merged metadata
// right before it is sent out, per gRFC A92.
func (s *serverStream) SetTrailer(md metadata.MD) {
	if len(s.responseHeadersToAdd) == 0 {
		s.ServerStream.SetTrailer(md)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		s.ServerStream.SetTrailer(md)
		return
	}
	// Hold the metadata back until the handler returns, which is when it is
	// known whether the RPC results in a Trailers-Only response.
	s.trailer = metadata.Join(s.trailer, md)
}

// finish must be called when the handler returns, before the status and the
// trailers of the RPC are sent. It passes the trailers set by the handler to
// the underlying stream. If the handler did not send response headers or a
// message, it also settles the response headers of the RPC:
//   - If the handler set response headers, they are sent along with the
//     status in a response that is not Trailers-Only, so the response headers
//     specified by the external authorization server are applied to them.
//   - Otherwise, the RPC results in a Trailers-Only response, and the
//     response headers specified by the external authorization server are
//     applied to the trailers instead, per gRFC A92.
func (s *serverStream) finish() {
	if len(s.responseHeadersToAdd) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return
	}
	s.finished = true
	trailer := s.trailer
	s.trailer = nil
	if !s.headerDone {
		if len(s.header) > 0 {
			s.ServerStream.SetHeader(s.mutatedHeaderLocked(nil))
		} else {
			s.headerDone = true
			if trailer == nil {
				trailer = metadata.MD{}
			}
			// Since response headers to add were validated in InterceptRPC
			// before wrapping the stream, ApplyAdditions will not fail here.
			s.mutationRules.ApplyAdditions(s.responseHeadersToAdd, trailer)
		}
	}
	s.ServerStream.SetTrailer(trailer)
}

// serverTransportStream is a wrapper around grpc.ServerTransportStream that
// routes the response headers and the trailers that the handler sets or sends
// via grpc.SetHeader, grpc.SendHeader and grpc.SetTrailer through the
// serverStream, for them to be intercepted the same way as the ones set or
// sent on the grpc.ServerStream.
type serverTransportStream struct {
	grpc.ServerTransportStream
	// stream is the serverStream that intercepts the response headers and
	// the trailers of the RPC.
	stream *serverStream
}

func (s *serverTransportStream) SetHeader(md metadata.MD) error {
	return s.stream.SetHeader(md)
}

func (s *serverTransportStream) SendHeader(md metadata.MD) error {
	return s.stream.SendHeader(md)
}

func (s *serverTransportStream) SetTrailer(md metadata.MD) error {
	s.stream.SetTrailer(md)
	return nil
}

// peerAttributes returns the source and destination peers to send in the
// CheckRequest for the RPC with the given ctx, which are the two ends of the
// connection that the RPC came in on. Per gRFC A92:
//   - The addresses are the remote and local addresses of the connection.
//   - If TLS is used, the principals are derived from the certificates
//     presented by the client, if any, and by the server.
//   - The certificate presented by the client is included in the source peer
//     only if includePeerCertificate is true.
func peerAttributes(ctx context.Context, includePeerCertificate bool, localPrincipals *localPrincipalCache) (source, destination *v3authpb.AttributeContext_Peer) {
	source, destination = &v3authpb.AttributeContext_Peer{}, &v3authpb.AttributeContext_Peer{}
	p, ok := peer.FromContext(ctx)
	if !ok {
		return source, destination
	}
	source.Address = socketAddress(p.Addr)
	destination.Address = socketAddress(p.LocalAddr)

	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return source, destination
	}
	if certs := tlsInfo.State.PeerCertificates; len(certs) > 0 {
		source.Principal = principalFromCert(certs[0])
		if includePeerCertificate {
			source.Certificate = urlEncodedCertificate(certs[0])
		}
	}
	// The principal of the server is available on Go 1.27+; it is an empty
	// string on older Go versions where local certificates are not exposed.
	destination.Principal = localPrincipals.principal(tlsInfo)
	return source, destination
}

// socketAddress converts addr to a socket address proto, with the IP address
// and the port in separate fields. If addr is not of the form "host:port", it
// is set as the address as is. It returns nil if addr is nil.
func socketAddress(addr net.Addr) *v3corepb.Address {
	if addr == nil {
		return nil
	}
	sa := &v3corepb.SocketAddress{Address: addr.String()}
	if host, port, err := net.SplitHostPort(addr.String()); err == nil {
		if p, err := strconv.ParseUint(port, 10, 16); err == nil {
			sa.Address = host
			sa.PortSpecifier = &v3corepb.SocketAddress_PortValue{PortValue: uint32(p)}
		}
	}
	return &v3corepb.Address{Address: &v3corepb.Address_SocketAddress{SocketAddress: sa}}
}

// principalFromCert extracts the principal from the given certificate. This
// will be set to the cert's first URI SAN if set, otherwise the cert's first
// DNS SAN if set, otherwise the subject field of the certificate in RFC 2253
// format.
func principalFromCert(cert *x509.Certificate) string {
	if len(cert.URIs) > 0 {
		return cert.URIs[0].String()
	}
	if len(cert.DNSNames) > 0 {
		return cert.DNSNames[0]
	}
	// cert.Subject.String() rebuilds the subject from its parsed fields in a
	// fixed order, which loses the order of the RDNs in the certificate. Decode
	// the raw subject instead, so that the RDNs are in the reverse of their
	// encoded order, as specified by RFC 2253.
	var rdns pkix.RDNSequence
	if rest, err := asn1.Unmarshal(cert.RawSubject, &rdns); err == nil && len(rest) == 0 {
		return rdns.String()
	}
	return cert.Subject.String()
}

// urlEncodedCertificate returns cert in the format of the certificate field
// of a peer in the CheckRequest: PEM encoded, and then URL encoded.
func urlEncodedCertificate(cert *x509.Certificate) string {
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	// url.QueryEscape encodes spaces as "+", whereas Envoy percent-encodes
	// them in this field. Encode them as "%20" as well, so that the
	// certificate is decoded correctly whether or not the external
	// authorization server treats "+" as an encoded space. The "+" characters
	// of the PEM encoding itself are encoded as "%2B" by url.QueryEscape, so
	// only encoded spaces are replaced here.
	return strings.ReplaceAll(url.QueryEscape(string(pemBytes)), "+", "%20")
}

// grpcStatusCode converts an HTTP status code to a gRPC status code using the
// mapping defined in
// https://github.com/grpc/grpc/blob/master/doc/http-grpc-status-mapping.md
func grpcStatusCode(httpStatus int32) codes.Code {
	if code, ok := transport.HTTPStatusConvTab[int(httpStatus)]; ok {
		return code
	}
	return codes.Unknown
}
