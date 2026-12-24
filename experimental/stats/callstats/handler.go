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

// Handler is the unit of registration for the V2 stats API. A single Handler
// provides per-call tracers for both client and server calls.
//
// A Handler that also wants to receive the non-per-call metrics recorded by LB
// policies, resolvers and the channel itself (gRFC A79) additionally
// implements [google.golang.org/grpc/experimental/stats.MetricsRecorder],
// typically by embedding it, exactly as a V1 stats.Handler does today. gRPC
// discovers that by a type assertion at registration, as it does for V1
// handlers. MetricsRecorder is deliberately not part of Handler, so that a
// tracing-only Handler is not forced to be a recorder.
//
// A Handler may be registered on multiple channels and servers. gRPC does not
// manage its lifecycle, nor that of any telemetry backend it uses; flushing
// and shutdown are the application's responsibility. There is no Close
// method, matching V1.
//
// Implementations must embed UnimplementedHandler.
type Handler interface {
	// NewClientCallTracer returns a tracer for a new client call.
	//
	// ctx carries the application's values for the call, such as an ambient
	// trace span to parent from, or propagation baggage. It is derived with
	// context.WithoutCancel, so it is never cancelled and has no deadline: a
	// plugin cannot wait on it, and retaining it neither extends nor observes
	// the call's lifetime. Cancellation is reported as an error to RecordEnd
	// instead. Values that gRPC itself defines, such as the gRFC A108 custom
	// label, are also provided on info, and plugins should read them from
	// there.
	//
	// It must not return nil. To decline tracing a call, return
	// NopClientCallTracer{}; gRPC may then skip reporting that call's events
	// to this Handler altogether. (nil is not the opt-out because a nil
	// pointer stored in a non-nil interface is indistinguishable from a real
	// tracer at the call site, and panics when a method is invoked on it.)
	NewClientCallTracer(ctx context.Context, info *ClientCallInfo) ClientCallTracer

	// NewServerCallTracer returns a tracer for a new server call. It must not
	// return nil; return NopServerCallTracer{} to decline, in which case gRPC
	// may skip reporting that call's events to this Handler altogether.
	NewServerCallTracer(info *ServerCallInfo) ServerCallTracer

	// EnforceStatsHandlerV2Embedding is included to force implementers to
	// embed UnimplementedHandler, allowing gRPC to add methods without
	// breaking users.
	internal.EnforceStatsHandlerV2Embedding
}

// HeadersInfo describes a set of headers observed on a call. It is passed by
// value.
type HeadersInfo struct {
	// Headers is the header metadata. It must not be modified; outgoing
	// headers are added through the Mutate methods instead.
	Headers metadata.MD
	// WireLength is the size of the headers on the wire. It is 0 when the size
	// is not known at the point the event is reported. That is the case for
	// outgoing headers, because HPACK encoding happens afterwards, and for the
	// headers a server receives when it serves through
	// grpc.Server.ServeHTTP.
	WireLength int
	// Compression is the message compression algorithm used by the sender of
	// these headers, as named by the grpc-encoding header, or "" for none. It
	// is reported explicitly because gRPC removes that header before the
	// metadata reaches a tracer.
	Compression string
	// Authority is the :authority of the request. It is set on the headers a
	// client sends, after any override of the authority for that attempt by
	// the load balancer (gRFC A81), and on the headers a server receives. It
	// is empty on response headers.
	Authority string
	// Peer describes the remote end of the connection carrying the call.
	Peer *peer.Peer
}

// TrailersInfo describes a set of trailers observed on a call. It is passed by
// value.
type TrailersInfo struct {
	// Trailers is the trailer metadata. It must not be modified.
	Trailers metadata.MD
	// WireLength is the size of the trailers on the wire, or 0 when it is not
	// known at the point the event is reported.
	WireLength int
}

// MessageInfo describes one message sent or received. It is passed by value.
//
// Unlike V1's InPayload and OutPayload, it does not expose the decoded
// application message: no in-tree telemetry consumer reads it, exposing it
// invites mutation of a message gRPC still owns, and retaining it extends the
// message's lifetime unpredictably. Neither gRPC Core nor gRPC Java exposes a
// decoded message to its tracers. Code that needs message bodies should use
// binary logging or an interceptor.
type MessageInfo struct {
	// SeqNo is the 0-based index of this message within its own direction on
	// this attempt or server call. Sent and received messages are numbered
	// independently.
	SeqNo int
	// Length is the size of the uncompressed message, excluding any framing.
	Length int
	// CompressedLength is the size of the message as compressed, excluding any
	// framing. It equals Length when no compression is applied.
	CompressedLength int
	// WireLength is CompressedLength plus gRPC's 5-byte message framing. It
	// excludes HTTP/2 framing.
	WireLength int
}

// CallEndInfo describes the completion of a call. It is used by both the
// client call tracer and the server call tracer, and is passed by value.
//
// It carries no timestamps, which keeps gRPC out of the business of choosing
// a clock: a tracer is notified at the moment each event occurs, so a plugin
// that needs a duration takes its own reading when the tracer is created and
// again in RecordEnd. ClientCallTracer.RecordEnd is invoked before the call's
// status is returned to the application, so such a reading matches gRFC A66's
// definition of call duration. It excludes time spent in client interceptors,
// which run before the call tracer is created and after RecordEnd returns.
type CallEndInfo struct {
	// Error is the error the call ended with, or nil on success. It can be
	// converted to a status with status.FromError.
	//
	// On the server, it reflects the method handler's result, as V1's
	// stats.End does: if the handler returns nil, Error is nil, even if the
	// client cancelled the call or its deadline expired. For a call that gRPC
	// rejects without running a handler, because its method is not registered
	// or is malformed, Error holds the Unimplemented status that gRPC sent.
	Error error
}

// Delay types that gRPC itself reports (gRFC A121). Load balancing policies
// report others, such as "connecting" (or "0:connecting" under a priority
// policy). gRPC also reports "connecting" itself, while an attempt waits for
// the channel's first picker or for a policy that queued the pick without
// naming a delay type. The set is open, so a plugin should treat a delay type
// as an opaque, low-cardinality label value.
const (
	// DelayTypeResolving is reported to a ClientCallTracer while the call
	// waits for the channel's first name resolution result.
	DelayTypeResolving = "resolving"
	// DelayTypePickerFailingWithWaitForReady is reported to a
	// ClientAttemptTracer while a wait-for-ready attempt is queued because
	// the load balancing picker failed it. The reason is the picker's error.
	DelayTypePickerFailingWithWaitForReady = "picker_failing_with_wait_for_ready"
	// DelayTypeSubchannelStateMismatch is reported to a ClientAttemptTracer
	// while an attempt is queued because the subchannel that the picker chose
	// could not be used, for example because it was no longer READY.
	DelayTypeSubchannelStateMismatch = "subchannel_state_mismatch"
)

// UnimplementedHandler must be embedded to have forward compatible
// implementations.
//
// It does not provide MetricsRecorder: that is an optional, separately
// discovered capability (see Handler), so a Handler that wants it embeds a
// MetricsRecorder in its own type.
type UnimplementedHandler struct {
	internal.EnforceStatsHandlerV2Embedding
}

// NewClientCallTracer returns NopClientCallTracer{}, declining the call.
func (UnimplementedHandler) NewClientCallTracer(context.Context, *ClientCallInfo) ClientCallTracer {
	return NopClientCallTracer{}
}

// NewServerCallTracer returns NopServerCallTracer{}, declining the call.
func (UnimplementedHandler) NewServerCallTracer(*ServerCallInfo) ServerCallTracer {
	return NopServerCallTracer{}
}
