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

// Package callstats defines the V2 stats handler API, the intended successor
// to [google.golang.org/grpc/stats.Handler].
//
// V1 delivers every event through a single HandleRPC(context.Context,
// RPCStats) method, correlates state by stashing it in the context, and
// discriminates events with a type switch. It is also attempt-scoped only:
// there is no object or event representing the call as a whole, which is why
// V1 telemetry plugins must additionally install interceptors to observe a
// call boundary.
//
// V2 replaces both mechanisms with one tracer object per scope. gRPC asks
// each registered [Handler] for a tracer for every call, asks a client call's
// tracer for a child tracer for every attempt, and then reports events as
// ordinary typed method calls on those objects: no context values, no type
// switches. This is the shape of gRPC Core's ClientCallTracer and
// CallAttemptTracer. gRPC Java has no library-created call tracer (a plugin's
// interceptor creates a ClientStreamTracer.Factory per call), but its
// per-attempt ClientStreamTracer and its ServerStreamTracer correspond to the
// attempt and server tracers here.
//
// # Scopes
//
//   - Client: one [ClientCallTracer] per call, created when the call enters
//     the channel, after any client interceptors have run and before the call
//     waits for name resolution, and one [ClientAttemptTracer] per attempt,
//     created before the attempt's load balancing pick.
//   - Server: one [ServerCallTracer] per call that the transport accepts and
//     dispatches, including a call whose method is not registered on the
//     server or is malformed. A call that the transport rejects, or that a
//     [google.golang.org/grpc/tap.ServerInHandle] rejects, gets no tracer.
//     There is no attempt scope on the server: retries are a client-side
//     concept, and each server call corresponds to exactly one stream.
//
// There is no connection scope; V1's TagConn and HandleConn have no
// equivalent. Connection-level telemetry is provided by gRPC's own subchannel
// metrics, which a Handler receives by also implementing
// [google.golang.org/grpc/experimental/stats.MetricsRecorder].
//
// # Event ordering and concurrency
//
// gRPC guarantees the following orderings; "happens before" is in the sense
// of the Go memory model.
//
// On the client:
//   - A call-level delay (see Delays below) is reported to the
//     ClientCallTracer before its first StartAttempt.
//   - On an attempt, SetOptionalLabel and attempt-level delays are reported
//     during the load balancing pick, and so before MutateOutgoingHeaders.
//   - MutateOutgoingHeaders is invoked on the attempt tracer of every
//     registered handler, in registration order, before RecordOutgoingHeaders
//     is invoked on any of them.
//   - Incoming events (headers, messages and trailers) may be delivered
//     concurrently with outgoing events and with each other, because they
//     originate from both the application's goroutines and the transport's
//     reader.
//   - grpc-go does not implement hedging, so a call's attempts are currently
//     sequential. Implementations must not depend on this: hedging would
//     create concurrent attempts of the same call.
//   - ClientCallTracer.RecordEnd is invoked after RecordEnd has returned on
//     every attempt tracer of the call, and before the call's final status is
//     returned to the application.
//
// On the server:
//   - RecordIncomingHeaders is the first method invoked on a ServerCallTracer,
//     followed by FilterContext, which is invoked exactly once per call and
//     before any other method.
//   - MutateOutgoingHeaders, and likewise MutateOutgoingTrailers, is invoked
//     on the tracer of every registered handler, in registration order,
//     before the matching Record method is invoked on any of them.
//   - Whether a response is trailers-only depends on the transport. A server
//     serving through [google.golang.org/grpc.Server.ServeHTTP] never sends
//     trailers-only responses, so there MutateOutgoingHeaders is invoked even
//     for a response that carries only an error status.
//   - RecordEnd is invoked after the method handler has returned. gRPC can
//     guarantee that it is the final invocation only if the application does
//     not use the call's ServerStream after its handler returns.
//
// On every tracer:
//   - Every other method invocation happens before RecordEnd, which is
//     invoked exactly once and is the final invocation; gRPC makes no further
//     use of the tracer afterwards.
//   - Apart from the orderings above, methods may be invoked concurrently, so
//     implementations must be safe for concurrent use.
//   - Methods are invoked synchronously on gRPC's goroutines, possibly while
//     gRPC holds internal locks. They must not block, and must not call back
//     into gRPC (for example, to start an RPC).
//
// # Delays
//
// gRFC A121 defines delays: time an RPC spends blocked inside the client
// channel before it is sent, such as waiting for name resolution, a load
// balancing pick, or a connection. Both client tracers receive them through
// the same three methods, and the tracer they are invoked on determines the
// scope: a call-level delay is reported to the ClientCallTracer, before the
// call's first attempt; an attempt-level delay is reported to the
// ClientAttemptTracer, during its load balancing pick.
//
// On each tracer, gRPC invokes a well-formed sequence: RecordDelayStart, zero
// or more RecordDelayReasonChanged, then RecordDelayEnd, with at most one
// delay open at a time. A change of delay type ends the open delay and starts
// a new one. If the call or attempt ends while a delay is open, gRPC may omit
// RecordDelayEnd: a tracer should close an open delay in RecordEnd, and
// should treat RecordDelayEnd without an open delay as a no-op.
//
// The delay type is a low-cardinality value suitable as a metric label. The
// reason is a free-form, high-cardinality description intended for humans; it
// is not suitable as a metric label. The methods carry no timestamps: the
// plugin owns the clock.
//
// A plugin implementing gRFC A72 derives that gRFC's "Delayed name resolution
// complete" event from the end of a [DelayTypeResolving] delay, and its
// "Delayed LB pick complete" event from an attempt that had any delay
// creating its stream (RecordOutgoingHeaders).
//
// # Arguments
//
// The info passed when a tracer is created (*ClientCallInfo, *AttemptInfo and
// *ServerCallInfo) is passed by pointer, and gRPC never modifies it, so a
// tracer may retain it. Every other struct argument, such as HeadersInfo or
// MessageInfo, is passed by value, so a tracer may retain it too.
//
// Metadata and other values reachable from any argument, such as the
// *peer.Peer, are shared with gRPC and with other handlers: a tracer may
// retain them but must not modify them. The only exception is the metadata
// passed to a Mutate method, which the tracer may modify during that call.
//
// # Experimental
//
// Notice: All APIs in this package are EXPERIMENTAL and may be changed or
// removed in a later release.
package callstats
