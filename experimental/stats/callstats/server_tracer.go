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
	"context"

	"google.golang.org/grpc/internal"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// ServerCallTracer traces one server call.
//
// There is no attempt scope on the server, so this tracer plays the role of
// both the call tracer and the attempt tracer, which is also how gRPC Core
// models it: its ServerCallTracer derives from the same CallTracerInterface
// as its client attempt tracer.
//
// Implementations must embed UnimplementedServerCallTracer. See the package
// documentation for the ordering and concurrency guarantees.
type ServerCallTracer interface {
	// RecordIncomingHeaders is invoked with the headers received from the
	// client. It is the first method invoked on the tracer.
	RecordIncomingHeaders(info HeadersInfo)

	// FilterContext is invoked exactly once per call, after
	// RecordIncomingHeaders and before any other method, interceptor or
	// application handler, with the context that will serve the call. This
	// includes a call that gRPC rejects because its method is not registered
	// or is malformed. The returned context becomes the base of the context
	// the application observes, which lets a plugin attach state, such as an
	// extracted trace span, without registering an interceptor. gRPC Java's
	// ServerStreamTracer.filterContext plays the same role.
	//
	// The returned context must be derived from ctx, because ctx carries the
	// call's deadline, cancellation, peer and metadata; returning ctx
	// unchanged is always valid. When several handlers are registered, each
	// receives the context returned by the previous one, in registration
	// order.
	FilterContext(ctx context.Context) context.Context

	// MutateOutgoingHeaders is invoked before the response headers are
	// serialized, with the outgoing header metadata, following the same rules
	// as ClientAttemptTracer.MutateOutgoingHeaders, including the validation
	// of the result. It is not invoked for a trailers-only response, where no
	// headers are sent separately from the trailers. A server serving through
	// grpc.Server.ServeHTTP never sends trailers-only responses, so there it
	// is invoked even for a response that carries only an error status.
	MutateOutgoingHeaders(md metadata.MD)

	// RecordOutgoingHeaders is invoked with the headers sent to the client,
	// including the handlers' additions. The metadata must not be modified.
	RecordOutgoingHeaders(info HeadersInfo)

	// MutateOutgoingTrailers is invoked before the response trailers are
	// serialized, with the outgoing trailer metadata, following the same rules
	// as MutateOutgoingHeaders. The response is trailers-only if, and only if,
	// MutateOutgoingHeaders has not been invoked by then. Headers and trailers
	// are then sent together, so this is the last opportunity to add response
	// metadata that would otherwise have gone in the headers, such as a
	// metadata-exchange header. It may be invoked even if the stream is being
	// reset at the same time, in which case the trailers are not sent.
	MutateOutgoingTrailers(md metadata.MD)

	// RecordOutgoingTrailers is invoked with the trailers sent to the client,
	// only if they were handed to the transport. The metadata must not be
	// modified.
	RecordOutgoingTrailers(info TrailersInfo)

	// RecordIncomingMessage is invoked once per message received, after the
	// message has been successfully decompressed and parsed.
	RecordIncomingMessage(info MessageInfo)

	// RecordOutgoingMessage is invoked once per message sent, after the
	// message has been handed to the transport.
	RecordOutgoingMessage(info MessageInfo)

	// RecordEnd is invoked exactly once, as the final invocation on this
	// object, after the method handler has returned. See CallEndInfo.Error
	// for the error it reports.
	RecordEnd(info CallEndInfo)

	// EnforceServerCallTracerEmbedding is included to force implementers to
	// embed UnimplementedServerCallTracer.
	internal.EnforceServerCallTracerEmbedding
}

// ServerCallInfo describes a server call to Handler.NewServerCallTracer.
type ServerCallInfo struct {
	// Method is the full RPC method string, i.e. /package.service/method, as
	// named by the client in the request's :path. gRPC creates a tracer for
	// every call that the transport accepts and dispatches, including a call
	// whose method is not registered on this server, or whose :path is
	// malformed, in which case Method holds the :path as received.
	// RegisteredMethod is false for both.
	Method string
	// RegisteredMethod reports whether Method is registered on this server.
	// Plugins bucket unregistered methods, which a client can set to any
	// string, into a single value such as "other", to bound metric-label
	// cardinality.
	RegisteredMethod bool
	// IsClientStream and IsServerStream describe the streaming shape of the
	// handler that serves the call: the registered method's, or bidirectional
	// (both true) for a call served by the server's UnknownServiceHandler.
	// Both are false for a call that gRPC rejects because its method is not
	// registered or is malformed.
	IsClientStream bool
	IsServerStream bool
	// Headers are the headers received from the client, provided so that a
	// Handler can decide whether to trace the call (from a propagated sampling
	// decision, for example) before returning a tracer. They must not be
	// modified.
	Headers metadata.MD
	// Peer describes the remote end of the connection carrying this call.
	Peer *peer.Peer
}

// UnimplementedServerCallTracer must be embedded to have forward compatible
// implementations.
type UnimplementedServerCallTracer struct {
	internal.EnforceServerCallTracerEmbedding
}

// RecordIncomingHeaders provides a no-op implementation.
func (UnimplementedServerCallTracer) RecordIncomingHeaders(HeadersInfo) {}

// FilterContext provides a no-op implementation, returning ctx unchanged.
func (UnimplementedServerCallTracer) FilterContext(ctx context.Context) context.Context {
	return ctx
}

// MutateOutgoingHeaders provides a no-op implementation.
func (UnimplementedServerCallTracer) MutateOutgoingHeaders(metadata.MD) {}

// RecordOutgoingHeaders provides a no-op implementation.
func (UnimplementedServerCallTracer) RecordOutgoingHeaders(HeadersInfo) {}

// MutateOutgoingTrailers provides a no-op implementation.
func (UnimplementedServerCallTracer) MutateOutgoingTrailers(metadata.MD) {}

// RecordOutgoingTrailers provides a no-op implementation.
func (UnimplementedServerCallTracer) RecordOutgoingTrailers(TrailersInfo) {}

// RecordIncomingMessage provides a no-op implementation.
func (UnimplementedServerCallTracer) RecordIncomingMessage(MessageInfo) {}

// RecordOutgoingMessage provides a no-op implementation.
func (UnimplementedServerCallTracer) RecordOutgoingMessage(MessageInfo) {}

// RecordEnd provides a no-op implementation.
func (UnimplementedServerCallTracer) RecordEnd(CallEndInfo) {}

// NopServerCallTracer is the documented way for a Handler to decline tracing
// an individual server call. gRPC may skip reporting the call's events to a
// Handler that returned exactly this type.
type NopServerCallTracer struct{ UnimplementedServerCallTracer }
