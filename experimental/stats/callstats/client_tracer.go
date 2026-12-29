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

package callstats

import (
	"google.golang.org/grpc/internal"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// ClientCallTracer traces one client call, across all of its attempts.
//
// gRPC creates one ClientCallTracer per call when the call enters the channel:
// after any client interceptors have run, and before the call waits for name
// resolution, so that a call blocked waiting for the first resolver result is
// observable. StartAttempt is then invoked once per attempt. A call may
// produce zero attempts, because it can fail before any attempt is made;
// RecordEnd is invoked in that case too.
//
// Implementations must embed UnimplementedClientCallTracer. See the package
// documentation for the ordering and concurrency guarantees.
type ClientCallTracer interface {
	// StartAttempt returns a tracer for a new attempt of this call. It is
	// invoked before the attempt's load balancing pick, so that a delayed pick
	// is observable. It must not return nil; return NopClientAttemptTracer{}
	// to decline.
	StartAttempt(info *AttemptInfo) ClientAttemptTracer

	// RecordDelayStart reports that the call started waiting before its first
	// attempt; see Delays in the package documentation. gRPC reports
	// DelayTypeResolving while the call waits for name resolution.
	RecordDelayStart(delayType, reason string)

	// RecordDelayReasonChanged reports that the reason for the open delay
	// changed while its type did not.
	RecordDelayReasonChanged(reason string)

	// RecordDelayEnd reports that the open delay ended.
	RecordDelayEnd()

	// RecordEnd is invoked exactly once, as the final invocation on this
	// object: after RecordEnd has returned on every attempt tracer this call
	// produced, and before the call's final status is returned to the
	// application.
	RecordEnd(info CallEndInfo)

	// EnforceClientCallTracerEmbedding is included to force implementers to
	// embed UnimplementedClientCallTracer.
	internal.EnforceClientCallTracerEmbedding
}

// ClientAttemptTracer traces one attempt of one client call.
//
// Implementations must embed UnimplementedClientAttemptTracer. See the package
// documentation for the ordering and concurrency guarantees.
type ClientAttemptTracer interface {
	// SetOptionalLabel sets an optional telemetry label on the metrics this
	// attempt produces. gRPC invokes it during the load balancing pick, so it
	// may be invoked before any other method, and more than once. When a key
	// is set more than once, the last value wins: it comes from the pick that
	// was used (gRFC A89).
	//
	// The keys gRPC produces include LabelLocality, LabelBackendService and
	// the csm.* labels taken from xDS cluster metadata. The set is open: a
	// plugin decides which labels it emits and ignores keys it does not
	// recognize. Applications that registered a callback with
	// experimental/stats/telemetry.NewContextWithLabelCallback continue to
	// receive the same labels through it.
	SetOptionalLabel(key, value string)

	// RecordDelayStart reports that the attempt started waiting, for example
	// for a load balancing pick or a connection; see Delays in the package
	// documentation. Attempt-level delays are reported during the pick,
	// before MutateOutgoingHeaders.
	RecordDelayStart(delayType, reason string)

	// RecordDelayReasonChanged reports that the reason for the open delay
	// changed while its type did not.
	RecordDelayReasonChanged(reason string)

	// RecordDelayEnd reports that the open delay ended.
	RecordDelayEnd()

	// MutateOutgoingHeaders is invoked before this attempt's headers are
	// serialized, with the outgoing header metadata, so that a plugin can add
	// headers, for example to propagate trace context or for metadata
	// exchange. It is the only client method whose metadata may be modified,
	// and only during the call.
	//
	// The map is owned by gRPC and private to this attempt. It already holds
	// the application's metadata, any metadata added by the load balancer, and
	// the additions of handlers registered earlier. An implementation may add
	// keys and replace values (metadata.MD.Set and metadata.MD.Append, which
	// also lowercase keys), but should not remove metadata it did not add.
	// Because the method is attempt-scoped, a retry injects again for its own
	// attempt.
	//
	// After every handler's MutateOutgoingHeaders has returned, gRPC validates
	// the metadata and drops any entry whose key or value is not valid in a
	// header, logging that it did so; the attempt proceeds without it. Values
	// for reserved headers that gRPC sets itself, such as content-type, te,
	// grpc-encoding and grpc-timeout, are ignored. Implementations must not
	// set grpc-accept-encoding, grpc-previous-rpc-attempts or authorization:
	// gRPC or its credentials also write those headers, so setting them sends
	// duplicates.
	MutateOutgoingHeaders(md metadata.MD)

	// RecordOutgoingHeaders is invoked with the headers sent for this attempt,
	// including the handlers' additions. The metadata must not be modified.
	RecordOutgoingHeaders(info HeadersInfo)

	// RecordIncomingHeaders is invoked with the response headers received from
	// the server. It is not invoked if the attempt fails before headers
	// arrive, nor for a trailers-only response, whose metadata is delivered
	// only to RecordIncomingTrailers. A plugin that reads response metadata,
	// for metadata exchange for example, must therefore also check the
	// trailers.
	RecordIncomingHeaders(info HeadersInfo)

	// RecordIncomingTrailers is invoked with the trailers received from the
	// server. It is not invoked if the attempt ends without receiving
	// trailers, for example because the stream was reset.
	RecordIncomingTrailers(info TrailersInfo)

	// RecordOutgoingMessage is invoked once per message sent on this attempt,
	// after the message has been handed to the transport.
	RecordOutgoingMessage(info MessageInfo)

	// RecordIncomingMessage is invoked once per message received on this
	// attempt, after the message has been successfully decompressed and
	// parsed.
	RecordIncomingMessage(info MessageInfo)

	// RecordEnd is invoked exactly once, as the final invocation on this
	// object.
	RecordEnd(info AttemptEndInfo)

	// EnforceClientAttemptTracerEmbedding is included to force implementers to
	// embed UnimplementedClientAttemptTracer.
	internal.EnforceClientAttemptTracerEmbedding
}

// Keys for the optional telemetry labels gRPC produces itself, passed to
// ClientAttemptTracer.SetOptionalLabel. They match the strings a plugin lists
// in a metric's OptionalLabels.
//
// gRPC Core's tracer API uses a closed enumeration of label keys. The keys
// here are plain strings instead because grpc-go's load balancing policies
// already deliver labels as string-keyed maps, and because
// MetricDescriptor.OptionalLabels is a []string.
const (
	// LabelLocality is the xDS locality an attempt was routed to.
	LabelLocality = "grpc.lb.locality"
	// LabelBackendService is the xDS cluster an attempt was routed to
	// (gRFC A89).
	LabelBackendService = "grpc.lb.backend_service"
)

// ClientCallInfo describes a client call to Handler.NewClientCallTracer.
type ClientCallInfo struct {
	// Method is the full RPC method string, i.e. /package.service/method.
	Method string
	// RegisteredMethod reports whether Method was known at compile time,
	// rather than constructed dynamically: the call's options, including the
	// channel's default call options, include grpc.StaticMethod(), which
	// generated code passes on every call. Plugins use it to decide whether
	// Method is safe to use as a metric label, since dynamically built method
	// names can be unbounded in cardinality.
	RegisteredMethod bool
	// IsClientStream and IsServerStream describe the call's streaming shape.
	IsClientStream bool
	IsServerStream bool
	// CustomLabel is the custom metric label the application set for this
	// call, as defined by gRFC A108, or "" if none was set.
	CustomLabel string
	// Target is the canonical target of the channel, as returned by
	// ClientConn.CanonicalTarget.
	Target string
}

// AttemptInfo describes one attempt to ClientCallTracer.StartAttempt.
type AttemptInfo struct {
	// PreviousAttempts is the number of attempts of this call that preceded
	// this one, not counting transparent retries. It is the value gRPC sends
	// in the grpc-previous-rpc-attempts header, and counts the same way as
	// gRPC Java's StreamInfo.getPreviousAttempts.
	PreviousAttempts int
	// IsTransparentRetry reports whether this attempt is a transparent retry:
	// one that gRPC makes without consulting the retry policy, because the
	// previous attempt failed in a way that guarantees the server application
	// did not process it.
	IsTransparentRetry bool
	// WaitForReady reports the effective wait-for-ready setting for this
	// attempt. It is reported per attempt rather than per call because it may
	// come from the service config, which is not known yet when the call
	// tracer is created.
	WaitForReady bool
}

// AttemptEndInfo describes the completion of one client attempt. It is passed
// by value.
type AttemptEndInfo struct {
	// Error is the error the attempt ended with, or nil on success.
	Error error
	// Peer describes the remote end this attempt used, or is nil if the
	// attempt ended before a transport was chosen.
	Peer *peer.Peer
}

// UnimplementedClientCallTracer must be embedded to have forward compatible
// implementations.
type UnimplementedClientCallTracer struct {
	internal.EnforceClientCallTracerEmbedding
}

// StartAttempt provides a no-op implementation.
func (UnimplementedClientCallTracer) StartAttempt(*AttemptInfo) ClientAttemptTracer {
	return NopClientAttemptTracer{}
}

// RecordDelayStart provides a no-op implementation.
func (UnimplementedClientCallTracer) RecordDelayStart(string, string) {}

// RecordDelayReasonChanged provides a no-op implementation.
func (UnimplementedClientCallTracer) RecordDelayReasonChanged(string) {}

// RecordDelayEnd provides a no-op implementation.
func (UnimplementedClientCallTracer) RecordDelayEnd() {}

// RecordEnd provides a no-op implementation.
func (UnimplementedClientCallTracer) RecordEnd(CallEndInfo) {}

// UnimplementedClientAttemptTracer must be embedded to have forward compatible
// implementations.
type UnimplementedClientAttemptTracer struct {
	internal.EnforceClientAttemptTracerEmbedding
}

// SetOptionalLabel provides a no-op implementation.
func (UnimplementedClientAttemptTracer) SetOptionalLabel(string, string) {}

// RecordDelayStart provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordDelayStart(string, string) {}

// RecordDelayReasonChanged provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordDelayReasonChanged(string) {}

// RecordDelayEnd provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordDelayEnd() {}

// MutateOutgoingHeaders provides a no-op implementation.
func (UnimplementedClientAttemptTracer) MutateOutgoingHeaders(metadata.MD) {}

// RecordOutgoingHeaders provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordOutgoingHeaders(HeadersInfo) {}

// RecordIncomingHeaders provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordIncomingHeaders(HeadersInfo) {}

// RecordIncomingTrailers provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordIncomingTrailers(TrailersInfo) {}

// RecordOutgoingMessage provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordOutgoingMessage(MessageInfo) {}

// RecordIncomingMessage provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordIncomingMessage(MessageInfo) {}

// RecordEnd provides a no-op implementation.
func (UnimplementedClientAttemptTracer) RecordEnd(AttemptEndInfo) {}

// NopClientCallTracer is the documented way for a Handler to decline tracing
// an individual client call. gRPC may skip reporting the call's events to a
// Handler that returned exactly this type.
type NopClientCallTracer struct{ UnimplementedClientCallTracer }

// NopClientAttemptTracer is the documented way for a ClientCallTracer to
// decline tracing an individual attempt. gRPC may skip reporting the
// attempt's events to a tracer that returned exactly this type.
type NopClientAttemptTracer struct {
	UnimplementedClientAttemptTracer
}
