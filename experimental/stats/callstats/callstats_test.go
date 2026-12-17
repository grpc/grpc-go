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
	"reflect"
	"testing"

	estats "google.golang.org/grpc/experimental/stats"
	"google.golang.org/grpc/internal/grpctest"
	"google.golang.org/grpc/metadata"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

// The Unimplemented and Nop types must themselves satisfy the interfaces they
// exist to make implementable. Asserting this at compile time is not ceremony:
// a marker-only struct compiles on its own but fails to satisfy its interface,
// so every implementer embedding it would break instead.
var (
	_ Handler             = UnimplementedHandler{}
	_ ClientCallTracer    = UnimplementedClientCallTracer{}
	_ ClientAttemptTracer = UnimplementedClientAttemptTracer{}
	_ ServerCallTracer    = UnimplementedServerCallTracer{}
	_ ClientCallTracer    = NopClientCallTracer{}
	_ ClientAttemptTracer = NopClientAttemptTracer{}
	_ ServerCallTracer    = NopServerCallTracer{}
)

// testCtx returns a cancelable context for tests; grpc-go's vet.sh disallows a
// bare background context in test code.
func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

// minimalHandler is the smallest thing a user can write: embed the
// Unimplemented type and override nothing. It must satisfy Handler, which does
// not include MetricsRecorder, so a bare handler is not a recorder.
type minimalHandler struct {
	UnimplementedHandler
}

var _ Handler = minimalHandler{}

// recordingHandler opts into non-per-call metrics by also embedding
// MetricsRecorder, exactly as a V1 stats.Handler does today. gRPC discovers
// this by type assertion.
type recordingHandler struct {
	UnimplementedHandler
	estats.UnimplementedMetricsRecorder
}

var _ Handler = recordingHandler{}

// TestBareHandlerIsNotRecorder verifies that a Handler is not automatically a
// MetricsRecorder; the capability is opt-in.
func (s) TestBareHandlerIsNotRecorder(t *testing.T) {
	if _, ok := any(minimalHandler{}).(estats.MetricsRecorder); ok {
		t.Error("minimalHandler satisfies MetricsRecorder; it must not without opting in")
	}
}

// TestRecordingHandlerIsRecorder verifies that a Handler that embeds a
// MetricsRecorder is discovered as one, and is still a Handler.
func (s) TestRecordingHandlerIsRecorder(t *testing.T) {
	if _, ok := any(recordingHandler{}).(estats.MetricsRecorder); !ok {
		t.Error("recordingHandler does not satisfy MetricsRecorder despite embedding it")
	}
}

// TestUnimplementedTracersNonNil verifies that the tracer-returning methods
// never return nil. gRPC invokes methods on whatever it receives, so a nil
// return would panic; the Nop types are the opt-out instead.
func (s) TestUnimplementedTracersNonNil(t *testing.T) {
	h := minimalHandler{}
	if got := h.NewClientCallTracer(testCtx(t), &ClientCallInfo{Method: "/s/m"}); got == nil {
		t.Error("NewClientCallTracer() = nil, want non-nil")
	}
	if got := h.NewServerCallTracer(&ServerCallInfo{Method: "/s/m"}); got == nil {
		t.Error("NewServerCallTracer() = nil, want non-nil")
	}
	if got := (UnimplementedClientCallTracer{}).StartAttempt(&AttemptInfo{}); got == nil {
		t.Error("StartAttempt() = nil, want non-nil")
	}
}

// TestNopTracersAreCallable verifies that every method on the Nop tracers can
// be invoked with zero-value arguments without panicking, in the sequence gRPC
// uses: a declined call or attempt may still receive every event.
func (s) TestNopTracersAreCallable(*testing.T) {
	ct := NopClientCallTracer{}
	ct.RecordDelayStart(DelayTypeResolving, "waiting for the first resolver result")
	ct.RecordDelayReasonChanged("still waiting")
	ct.RecordDelayEnd()
	at := ct.StartAttempt(&AttemptInfo{})
	at.SetOptionalLabel(LabelLocality, "region/zone/subzone")
	at.RecordDelayStart(DelayTypeSubchannelStateMismatch, "subchannel is no longer READY")
	at.RecordDelayReasonChanged("subchannel is still not READY")
	at.RecordDelayEnd()
	at.MutateOutgoingHeaders(metadata.MD{})
	at.RecordOutgoingHeaders(HeadersInfo{})
	at.RecordIncomingHeaders(HeadersInfo{})
	at.RecordOutgoingMessage(MessageInfo{})
	at.RecordIncomingMessage(MessageInfo{})
	at.RecordIncomingTrailers(TrailersInfo{})
	at.RecordEnd(AttemptEndInfo{})
	ct.RecordEnd(CallEndInfo{})

	st := NopServerCallTracer{}
	st.RecordIncomingHeaders(HeadersInfo{})
	st.MutateOutgoingHeaders(metadata.MD{})
	st.RecordOutgoingHeaders(HeadersInfo{})
	st.RecordIncomingMessage(MessageInfo{})
	st.RecordOutgoingMessage(MessageInfo{})
	st.MutateOutgoingTrailers(metadata.MD{})
	st.RecordOutgoingTrailers(TrailersInfo{})
	st.RecordEnd(CallEndInfo{})
}

// TestNopMutateHooksLeaveMetadataUnchanged verifies that declining a call does
// not alter the headers or trailers gRPC sends.
func (s) TestNopMutateHooksLeaveMetadataUnchanged(t *testing.T) {
	md := metadata.Pairs("k", "v")
	NopClientAttemptTracer{}.MutateOutgoingHeaders(md)
	NopServerCallTracer{}.MutateOutgoingHeaders(md)
	NopServerCallTracer{}.MutateOutgoingTrailers(md)
	if want := metadata.Pairs("k", "v"); !reflect.DeepEqual(md, want) {
		t.Errorf("metadata after Nop mutate hooks = %v, want %v", md, want)
	}
}

// TestFilterContextReturnsInputUnchanged verifies that the no-op FilterContext
// is the identity. A no-op that returned nil or a fresh empty context would
// silently destroy the call's context, so this default has to be the safe one.
func (s) TestFilterContextReturnsInputUnchanged(t *testing.T) {
	type keyType struct{}
	ctx := context.WithValue(testCtx(t), keyType{}, "value")
	got := UnimplementedServerCallTracer{}.FilterContext(ctx)
	if got != ctx {
		t.Errorf("FilterContext() returned a different context; want the input context")
	}
}
