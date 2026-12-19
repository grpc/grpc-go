/*
 *
 * Copyright 2018 gRPC authors.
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

package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/internal/balancer/stub"
	"google.golang.org/grpc/internal/grpcsync"
	"google.golang.org/grpc/internal/stubserver"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	testgrpc "google.golang.org/grpc/interop/grpc_testing"
	testpb "google.golang.org/grpc/interop/grpc_testing"
)

func (s) TestRetryUnary(t *testing.T) {
	serverMu := sync.Mutex{}
	i := -1
	ss := &stubserver.StubServer{
		EmptyCallF: func(context.Context, *testpb.Empty) (r *testpb.Empty, err error) {
			serverMu.Lock()
			defer serverMu.Unlock()
			defer func() { t.Logf("server call %v returning err %v", i, err) }()
			i++
			switch i {
			case 0, 2, 5:
				return &testpb.Empty{}, nil
			case 6, 8, 11:
				return nil, status.New(codes.Internal, "non-retryable error").Err()
			}
			return nil, status.New(codes.AlreadyExists, "retryable error").Err()
		},
	}
	if err := ss.Start([]grpc.ServerOption{},
		grpc.WithDefaultServiceConfig(`{
    "methodConfig": [{
      "name": [{"service": "grpc.testing.TestService"}],
      "waitForReady": true,
      "retryPolicy": {
        "MaxAttempts": 4,
        "InitialBackoff": ".01s",
        "MaxBackoff": ".01s",
        "BackoffMultiplier": 1.0,
        "RetryableStatusCodes": [ "ALREADY_EXISTS" ]
      }
    }]}`)); err != nil {
		t.Fatalf("Error starting endpoint server: %v", err)
	}
	defer ss.Stop()

	testCases := []struct {
		wantCode  codes.Code
		wantCount int
	}{
		{codes.OK, 0},
		{codes.OK, 2},
		{codes.OK, 5},
		{codes.Internal, 6},
		{codes.Internal, 8},
		{codes.Internal, 11},
		{codes.AlreadyExists, 15},
	}
	for num, tc := range testCases {
		t.Log("Case", num)
		ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
		_, err := ss.Client.EmptyCall(ctx, &testpb.Empty{})
		cancel()
		if status.Code(err) != tc.wantCode {
			t.Fatalf("EmptyCall(_, _) = _, %v; want _, <Code() = %v>", err, tc.wantCode)
		}
		serverMu.Lock()
		if i != tc.wantCount {
			serverMu.Unlock()
			t.Fatalf("i = %v; want %v", i, tc.wantCount)
		}
		serverMu.Unlock()
	}
}

func (s) TestRetryThrottling(t *testing.T) {
	serverMu := sync.Mutex{}
	i := -1

	ss := &stubserver.StubServer{
		EmptyCallF: func(context.Context, *testpb.Empty) (*testpb.Empty, error) {
			serverMu.Lock()
			defer serverMu.Unlock()
			i++
			switch i {
			case 0, 3, 6, 10, 11, 12, 13, 14, 16, 18:
				return &testpb.Empty{}, nil
			}
			return nil, status.New(codes.Unavailable, "retryable error").Err()
		},
	}
	const serviceConfigFmt = `{
    "methodConfig": [{
      "name": [{"service": "grpc.testing.TestService"}],
      "waitForReady": true,
      "retryPolicy": {
        "MaxAttempts": 4,
        "InitialBackoff": ".01s",
        "MaxBackoff": ".01s",
        "BackoffMultiplier": 1.0,
        "RetryableStatusCodes": [ "UNAVAILABLE" ]
      }
    }],
    "retryThrottling": {
      "maxTokens": %d,
      "tokenRatio": 0.5
    }
    }`
	if err := ss.Start([]grpc.ServerOption{}, grpc.WithDefaultServiceConfig(fmt.Sprintf(serviceConfigFmt, 10))); err != nil {
		t.Fatalf("Error starting endpoint server: %v", err)
	}
	defer ss.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	addrs := []resolver.Address{{Addr: ss.Address}}
	// Resolver updates that must not reset the retry throttling tokens.
	updateWithoutServiceConfig := func() {
		if err := ss.R.CC().UpdateState(resolver.State{Addresses: addrs}); err != nil {
			t.Fatalf("UpdateState() failed: %v", err)
		}
	}
	reportResolverError := func() {
		ss.R.CC().ReportError(errors.New("resolver error"))
	}
	updateWithServiceConfig := func(maxTokens int) func() {
		return func() {
			sc := ss.R.CC().ParseServiceConfig(fmt.Sprintf(serviceConfigFmt, maxTokens))
			if err := ss.R.CC().UpdateState(resolver.State{Addresses: addrs, ServiceConfig: sc}); err != nil {
				t.Fatalf("UpdateState() failed: %v", err)
			}
		}
	}

	testCases := []struct {
		wantCode       codes.Code
		wantCount      int
		resolverUpdate func() // If set, run before the RPC.
	}{
		{codes.OK, 0, nil},          // tokens = 10
		{codes.OK, 3, nil},          // tokens = 8.5 (10 - 2 failures + 0.5 success)
		{codes.OK, 6, nil},          // tokens = 6
		{codes.Unavailable, 8, nil}, // tokens = 5 -- first attempt is retried; second aborted.

		// Resolver updates that must not reset the tokens.
		{codes.Unavailable, 9, updateWithoutServiceConfig}, // tokens = 4
		{codes.OK, 10, reportResolverError},                // tokens = 4.5
		{codes.OK, 11, updateWithServiceConfig(10)},        // tokens = 5 -- unchanged retry throttling policy.

		{codes.OK, 12, nil},          // tokens = 5.5
		{codes.OK, 13, nil},          // tokens = 6
		{codes.OK, 14, nil},          // tokens = 6.5
		{codes.OK, 16, nil},          // tokens = 5.5
		{codes.Unavailable, 17, nil}, // tokens = 4.5

		// A changed retry throttling policy resets the tokens.
		{codes.OK, 18, updateWithServiceConfig(20)}, // tokens = 20.5

		{codes.Unavailable, 22, nil}, // tokens = 16.5 -- all 3 retries are allowed (thresh = 10).
	}
	for _, tc := range testCases {
		if tc.resolverUpdate != nil {
			tc.resolverUpdate()
		}
		_, err := ss.Client.EmptyCall(ctx, &testpb.Empty{})
		if status.Code(err) != tc.wantCode {
			t.Errorf("EmptyCall(_, _) = _, %v; want _, <Code() = %v>", err, tc.wantCode)
		}
		serverMu.Lock()
		if i != tc.wantCount {
			t.Errorf("i = %v; want %v", i, tc.wantCount)
		}
		serverMu.Unlock()
	}
}

func (s) TestRetryStreaming(t *testing.T) {
	req := func(b byte) *testpb.StreamingOutputCallRequest {
		return &testpb.StreamingOutputCallRequest{Payload: &testpb.Payload{Body: []byte{b}}}
	}
	res := func(b byte) *testpb.StreamingOutputCallResponse {
		return &testpb.StreamingOutputCallResponse{Payload: &testpb.Payload{Body: []byte{b}}}
	}

	largePayload, _ := newPayload(testpb.PayloadType_COMPRESSABLE, 500)

	type serverOp func(stream testgrpc.TestService_FullDuplexCallServer) error
	type clientOp func(stream testgrpc.TestService_FullDuplexCallClient) error

	// Server Operations
	sAttempts := func(n int) serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			const key = "grpc-previous-rpc-attempts"
			md, ok := metadata.FromIncomingContext(stream.Context())
			if !ok {
				return status.Errorf(codes.Internal, "server: no header metadata received")
			}
			if got := md[key]; len(got) != 1 || got[0] != strconv.Itoa(n) {
				return status.Errorf(codes.Internal, "server: metadata = %v; want <contains %q: %q>", md, key, strconv.Itoa(n))
			}
			return nil
		}
	}
	sReq := func(b byte) serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			want := req(b)
			if got, err := stream.Recv(); err != nil || !proto.Equal(got, want) {
				return status.Errorf(codes.Internal, "server: Recv() = %v, %v; want %v, <nil>", got, err, want)
			}
			return nil
		}
	}
	sReqPayload := func(p *testpb.Payload) serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			want := &testpb.StreamingOutputCallRequest{Payload: p}
			if got, err := stream.Recv(); err != nil || !proto.Equal(got, want) {
				return status.Errorf(codes.Internal, "server: Recv() = %v, %v; want %v, <nil>", got, err, want)
			}
			return nil
		}
	}
	sHdr := func() serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			return stream.SendHeader(metadata.Pairs("test_header", "test_value"))
		}
	}
	sRes := func(b byte) serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			msg := res(b)
			if err := stream.Send(msg); err != nil {
				return status.Errorf(codes.Internal, "server: Send(%v) = %v; want <nil>", msg, err)
			}
			return nil
		}
	}
	sErr := func(c codes.Code) serverOp {
		return func(testgrpc.TestService_FullDuplexCallServer) error {
			return status.New(c, "this is a test error").Err()
		}
	}
	sCloseSend := func() serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			if msg, err := stream.Recv(); msg != nil || err != io.EOF {
				return status.Errorf(codes.Internal, "server: Recv() = %v, %v; want <nil>, io.EOF", msg, err)
			}
			return nil
		}
	}
	sPushback := func(s string) serverOp {
		return func(stream testgrpc.TestService_FullDuplexCallServer) error {
			stream.SetTrailer(metadata.MD{"grpc-retry-pushback-ms": []string{s}})
			return nil
		}
	}

	// Client Operations
	cReq := func(b byte) clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			msg := req(b)
			if err := stream.Send(msg); err != nil {
				return fmt.Errorf("client: Send(%v) = %v; want <nil>", msg, err)
			}
			return nil
		}
	}
	cReqPayload := func(p *testpb.Payload) clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			msg := &testpb.StreamingOutputCallRequest{Payload: p}
			if err := stream.Send(msg); err != nil {
				return fmt.Errorf("client: Send(%v) = %v; want <nil>", msg, err)
			}
			return nil
		}
	}
	cRes := func(b byte) clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			want := res(b)
			if got, err := stream.Recv(); err != nil || !proto.Equal(got, want) {
				return fmt.Errorf("client: Recv() = %v, %v; want %v, <nil>", got, err, want)
			}
			return nil
		}
	}
	cErr := func(c codes.Code) clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			res, err := stream.Recv()
			var gotCode codes.Code
			if err == io.EOF {
				gotCode = codes.OK
			} else {
				gotCode = status.Code(err)
			}
			if res != nil || gotCode != c {
				return fmt.Errorf("client: Recv() = %v, %v; want <nil>, %v", res, err, c)
			}
			return nil
		}
	}
	cCloseSend := func() clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			if err := stream.CloseSend(); err != nil {
				return fmt.Errorf("client: CloseSend() = %v; want <nil>", err)
			}
			return nil
		}
	}
	var curTime time.Time
	cGetTime := func() clientOp {
		return func(_ testgrpc.TestService_FullDuplexCallClient) error {
			curTime = time.Now()
			return nil
		}
	}
	cCheckElapsed := func(d time.Duration) clientOp {
		return func(_ testgrpc.TestService_FullDuplexCallClient) error {
			if elapsed := time.Since(curTime); elapsed < d {
				return fmt.Errorf("elapsed time: %v; want >= %v", elapsed, d)
			}
			return nil
		}
	}
	cHdr := func() clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			_, err := stream.Header()
			if err == io.EOF {
				// The stream ended successfully; convert to nil to avoid
				// erroring the test case.
				err = nil
			}
			return err
		}
	}
	cCtx := func() clientOp {
		return func(stream testgrpc.TestService_FullDuplexCallClient) error {
			stream.Context()
			return nil
		}
	}

	testCases := []struct {
		desc      string
		serverOps []serverOp
		clientOps []clientOp
	}{{
		desc:      "Non-retryable error code",
		serverOps: []serverOp{sReq(1), sErr(codes.Internal)},
		clientOps: []clientOp{cReq(1), cErr(codes.Internal)},
	}, {
		desc:      "One retry necessary",
		serverOps: []serverOp{sReq(1), sErr(codes.Unavailable), sReq(1), sAttempts(1), sRes(1)},
		clientOps: []clientOp{cReq(1), cRes(1), cErr(codes.OK)},
	}, {
		desc: "Exceed max attempts (4); check attempts header on server",
		serverOps: []serverOp{
			sReq(1), sErr(codes.Unavailable),
			sReq(1), sAttempts(1), sErr(codes.Unavailable),
			sAttempts(2), sReq(1), sErr(codes.Unavailable),
			sAttempts(3), sReq(1), sErr(codes.Unavailable),
		},
		clientOps: []clientOp{cReq(1), cErr(codes.Unavailable)},
	}, {
		desc: "Multiple requests",
		serverOps: []serverOp{
			sReq(1), sReq(2), sErr(codes.Unavailable),
			sReq(1), sReq(2), sRes(5),
		},
		clientOps: []clientOp{cReq(1), cReq(2), cRes(5), cErr(codes.OK)},
	}, {
		desc: "Multiple successive requests",
		serverOps: []serverOp{
			sReq(1), sErr(codes.Unavailable),
			sReq(1), sReq(2), sErr(codes.Unavailable),
			sReq(1), sReq(2), sReq(3), sRes(5),
		},
		clientOps: []clientOp{cReq(1), cReq(2), cReq(3), cRes(5), cErr(codes.OK)},
	}, {
		desc: "No retry after receiving",
		serverOps: []serverOp{
			sReq(1), sErr(codes.Unavailable),
			sReq(1), sRes(3), sErr(codes.Unavailable),
		},
		clientOps: []clientOp{cReq(1), cRes(3), cErr(codes.Unavailable)},
	}, {
		desc:      "Retry via ClientStream.Header()",
		serverOps: []serverOp{sReq(1), sErr(codes.Unavailable), sReq(1), sAttempts(1)},
		clientOps: []clientOp{cReq(1), cHdr() /* this should cause a retry */, cErr(codes.OK)},
	}, {
		desc:      "No retry after header",
		serverOps: []serverOp{sReq(1), sHdr(), sErr(codes.Unavailable)},
		clientOps: []clientOp{cReq(1), cHdr(), cErr(codes.Unavailable)},
	}, {
		desc:      "No retry after context",
		serverOps: []serverOp{sReq(1), sErr(codes.Unavailable)},
		clientOps: []clientOp{cReq(1), cCtx(), cErr(codes.Unavailable)},
	}, {
		desc: "Replaying close send",
		serverOps: []serverOp{
			sReq(1), sReq(2), sCloseSend(), sErr(codes.Unavailable),
			sReq(1), sReq(2), sCloseSend(), sRes(1), sRes(3), sRes(5),
		},
		clientOps: []clientOp{cReq(1), cReq(2), cCloseSend(), cRes(1), cRes(3), cRes(5), cErr(codes.OK)},
	}, {
		desc:      "Negative server pushback - no retry",
		serverOps: []serverOp{sReq(1), sPushback("-1"), sErr(codes.Unavailable)},
		clientOps: []clientOp{cReq(1), cErr(codes.Unavailable)},
	}, {
		desc:      "Non-numeric server pushback - no retry",
		serverOps: []serverOp{sReq(1), sPushback("xxx"), sErr(codes.Unavailable)},
		clientOps: []clientOp{cReq(1), cErr(codes.Unavailable)},
	}, {
		desc:      "Multiple server pushback values - no retry",
		serverOps: []serverOp{sReq(1), sPushback("100"), sPushback("10"), sErr(codes.Unavailable)},
		clientOps: []clientOp{cReq(1), cErr(codes.Unavailable)},
	}, {
		desc:      "1s server pushback - delayed retry",
		serverOps: []serverOp{sReq(1), sPushback("1000"), sErr(codes.Unavailable), sReq(1), sRes(2)},
		clientOps: []clientOp{cGetTime(), cReq(1), cRes(2), cCheckElapsed(time.Second), cErr(codes.OK)},
	}, {
		desc:      "Overflowing buffer - no retry",
		serverOps: []serverOp{sReqPayload(largePayload), sErr(codes.Unavailable)},
		clientOps: []clientOp{cReqPayload(largePayload), cErr(codes.Unavailable)},
	}}

	serverMu := sync.Mutex{}
	var serverOpIter int
	var serverOps []serverOp

	ss := &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			serverMu.Lock()
			defer serverMu.Unlock()
			for serverOpIter < len(serverOps) {
				op := serverOps[serverOpIter]
				serverOpIter++
				if err := op(stream); err != nil {
					return err
				}
			}
			return nil
		},
	}
	if err := ss.Start([]grpc.ServerOption{}, grpc.WithDefaultCallOptions(grpc.MaxRetryRPCBufferSize(200)),
		grpc.WithDefaultServiceConfig(`{
    "methodConfig": [{
      "name": [{"service": "grpc.testing.TestService"}],
      "waitForReady": true,
      "retryPolicy": {
          "MaxAttempts": 4,
          "InitialBackoff": ".01s",
          "MaxBackoff": ".01s",
          "BackoffMultiplier": 1.0,
          "RetryableStatusCodes": [ "UNAVAILABLE" ]
      }
    }]}`)); err != nil {
		t.Fatalf("Error starting endpoint server: %v", err)
	}
	defer ss.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	for {
		if ctx.Err() != nil {
			t.Fatalf("Timed out waiting for service config update")
		}
		if ss.CC.GetMethodConfig("/grpc.testing.TestService/FullDuplexCall").WaitForReady != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}

	for i, tc := range testCases {
		func() {
			serverMu.Lock()
			serverOpIter = 0
			serverOps = tc.serverOps
			serverMu.Unlock()

			stream, err := ss.Client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("%v: Error while creating stream: %v", tc.desc, err)
			}
			for j, op := range tc.clientOps {
				if err := op(stream); err != nil {
					t.Errorf("%d %d %v: %v", i, j, tc.desc, err)
					break
				}
			}
			serverMu.Lock()
			defer serverMu.Unlock()
			if serverOpIter != len(serverOps) {
				t.Errorf("%v: serverOpIter = %v; want %v", tc.desc, serverOpIter, len(serverOps))
			}
		}()
	}
}

func (s) TestMaxCallAttempts(t *testing.T) {
	testCases := []struct {
		serviceMaxAttempts int
		clientMaxAttempts  int
		expectedAttempts   int
	}{
		{serviceMaxAttempts: 9, clientMaxAttempts: 4, expectedAttempts: 4},
		{serviceMaxAttempts: 9, clientMaxAttempts: 7, expectedAttempts: 7},
		{serviceMaxAttempts: 3, clientMaxAttempts: 10, expectedAttempts: 3},
		{serviceMaxAttempts: 8, clientMaxAttempts: -1, expectedAttempts: 5}, // 5 is default max
		{serviceMaxAttempts: 3, clientMaxAttempts: 0, expectedAttempts: 3},
	}

	for _, tc := range testCases {
		clientOpts := []grpc.DialOption{
			grpc.WithMaxCallAttempts(tc.clientMaxAttempts),
			grpc.WithDefaultServiceConfig(fmt.Sprintf(`{
				"methodConfig": [{
					"name": [{"service": "grpc.testing.TestService"}],
					"waitForReady": true,
					"retryPolicy": {
						"MaxAttempts": %d,
						"InitialBackoff": ".01s",
						"MaxBackoff": ".01s",
						"BackoffMultiplier": 1.0,
						"RetryableStatusCodes": [ "UNAVAILABLE" ]
					}
					}]}`, tc.serviceMaxAttempts),
			),
		}

		serverMu := sync.Mutex{}
		streamCallCount := 0
		unaryCallCount := 0

		ss := &stubserver.StubServer{
			FullDuplexCallF: func(testgrpc.TestService_FullDuplexCallServer) error {
				serverMu.Lock()
				defer serverMu.Unlock()
				streamCallCount++
				return status.New(codes.Unavailable, "this is a test error").Err()
			},
			EmptyCallF: func(context.Context, *testpb.Empty) (r *testpb.Empty, err error) {
				serverMu.Lock()
				defer serverMu.Unlock()
				unaryCallCount++
				return nil, status.New(codes.Unavailable, "this is a test error").Err()
			},
		}

		func() {

			if err := ss.Start([]grpc.ServerOption{}, clientOpts...); err != nil {
				t.Fatalf("Error starting endpoint server: %v", err)
			}
			defer ss.Stop()
			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			for {
				if ctx.Err() != nil {
					t.Fatalf("Timed out waiting for service config update")
				}
				if ss.CC.GetMethodConfig("/grpc.testing.TestService/FullDuplexCall").WaitForReady != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}

			// Test streaming RPC
			stream, err := ss.Client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("Error while creating stream: %v", err)
			}
			if got, err := stream.Recv(); err == nil {
				t.Fatalf("client: Recv() = %s, %v; want <nil>, error", got, err)
			} else if status.Code(err) != codes.Unavailable {
				t.Fatalf("client: Recv() = _, %v; want _, Unavailable", err)
			} else if !strings.Contains(err.Error(), "retries exhausted") {
				t.Fatalf("want: retries exhausted, got: %v", err)
			}

			serverMu.Lock()
			if streamCallCount != tc.expectedAttempts {
				serverMu.Unlock()
				t.Fatalf("stream expectedAttempts = %v; want %v", streamCallCount, tc.expectedAttempts)
			}
			serverMu.Unlock()

			// Test unary RPC
			if ugot, err := ss.Client.EmptyCall(ctx, &testpb.Empty{}); err == nil {
				t.Fatalf("client: EmptyCall() = %s, %v; want <nil>, error", ugot, err)
			} else if status.Code(err) != codes.Unavailable {
				t.Fatalf("client: EmptyCall() = _, %v; want _, Unavailable", err)
			}
			serverMu.Lock()
			defer serverMu.Unlock()
			if unaryCallCount != tc.expectedAttempts {
				t.Fatalf("unary expectedAttempts = %v; want %v", unaryCallCount, tc.expectedAttempts)
			}
		}()
	}
}

type retryStatsHandler struct {
	mu sync.Mutex
	s  []stats.RPCStats
}

func (*retryStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (h *retryStatsHandler) HandleRPC(_ context.Context, s stats.RPCStats) {
	// these calls come in nondeterministically - so can just ignore
	if _, ok := s.(*stats.DelayedPickComplete); ok {
		return
	}
	h.mu.Lock()
	h.s = append(h.s, s)
	h.mu.Unlock()
}
func (*retryStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (*retryStatsHandler) HandleConn(context.Context, stats.ConnStats) {}

func (s) TestRetryStats(t *testing.T) {
	lis, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("Failed to listen. Err: %v", err)
	}
	defer lis.Close()
	server := &httpServer{
		waitForEndStream: true,
		responses: []httpServerResponse{{
			trailers: [][]string{{
				":status", "200",
				"content-type", "application/grpc",
				"grpc-status", "14", // UNAVAILABLE
				"grpc-message", "unavailable retry",
				"grpc-retry-pushback-ms", "10",
			}},
		}, {
			headers: [][]string{{
				":status", "200",
				"content-type", "application/grpc",
			}},
			payloads: [][]byte{{0, 0, 0, 0, 0}}, // header for 0-byte response message.
			trailers: [][]string{{
				"grpc-status", "0", // OK
			}},
		}},
		refuseStream: func(i uint32) bool {
			return i == 1
		},
	}
	server.start(t, lis)
	handler := &retryStatsHandler{}
	cc, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithStatsHandler(handler),
		grpc.WithDefaultServiceConfig((`{
    "methodConfig": [{
      "name": [{"service": "grpc.testing.TestService"}],
      "retryPolicy": {
          "MaxAttempts": 4,
          "InitialBackoff": ".01s",
          "MaxBackoff": ".01s",
          "BackoffMultiplier": 1.0,
          "RetryableStatusCodes": [ "UNAVAILABLE" ]
      }
    }]}`)))
	if err != nil {
		t.Fatalf("grpc.NewClient(%q) = %v", lis.Addr().String(), err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	client := testgrpc.NewTestServiceClient(cc)

	if _, err := client.EmptyCall(ctx, &testpb.Empty{}); err != nil {
		t.Fatalf("unexpected EmptyCall error: %v", err)
	}
	handler.mu.Lock()
	want := []stats.RPCStats{
		&stats.Begin{},
		&stats.OutHeader{FullMethod: "/grpc.testing.TestService/EmptyCall"},
		&stats.OutPayload{WireLength: 5},
		&stats.End{},

		&stats.Begin{IsTransparentRetryAttempt: true},
		&stats.OutHeader{FullMethod: "/grpc.testing.TestService/EmptyCall"},
		&stats.OutPayload{WireLength: 5},
		&stats.InTrailer{Trailer: metadata.Pairs("content-type", "application/grpc", "grpc-retry-pushback-ms", "10")},
		&stats.End{},

		&stats.Begin{},
		&stats.OutHeader{FullMethod: "/grpc.testing.TestService/EmptyCall"},
		&stats.OutPayload{WireLength: 5},
		&stats.InHeader{},
		&stats.InPayload{WireLength: 5},
		&stats.InTrailer{},
		&stats.End{},
	}

	toString := func(ss []stats.RPCStats) (ret []string) {
		for _, s := range ss {
			ret = append(ret, fmt.Sprintf("%T - %v", s, s))
		}
		return ret
	}
	t.Logf("Handler received frames:\n%v\n---\nwant:\n%v\n",
		strings.Join(toString(handler.s), "\n"),
		strings.Join(toString(want), "\n"))

	if len(handler.s) != len(want) {
		t.Fatalf("received unexpected number of RPCStats: got %v; want %v", len(handler.s), len(want))
	}

	// There is a race between receiving the payload (triggered by the
	// application / gRPC library) and receiving the trailer (triggered at the
	// transport layer).  Adjust the received stats accordingly if necessary.
	const tIdx, pIdx = 13, 14
	_, okT := handler.s[tIdx].(*stats.InTrailer)
	_, okP := handler.s[pIdx].(*stats.InPayload)
	if okT && okP {
		handler.s[pIdx], handler.s[tIdx] = handler.s[tIdx], handler.s[pIdx]
	}

	// The transparent retry attempt has a similar race, but between sending
	// the payload and receiving the trailer.  OutPayload is reported once the
	// data frame is queued on the transport, not once it is written, so the
	// server can respond and the trailer can be reported first.  Adjust the
	// received stats accordingly if necessary.
	const tIdx2, pIdx2 = 6, 7
	_, okT2 := handler.s[tIdx2].(*stats.InTrailer)
	_, okP2 := handler.s[pIdx2].(*stats.OutPayload)
	if okT2 && okP2 {
		handler.s[pIdx2], handler.s[tIdx2] = handler.s[tIdx2], handler.s[pIdx2]
	}

	for i := range handler.s {
		w, s := want[i], handler.s[i]

		// Validate the event type
		if reflect.TypeOf(w) != reflect.TypeOf(s) {
			t.Fatalf("at position %v: got %T; want %T", i, s, w)
		}
		wv, sv := reflect.ValueOf(w).Elem(), reflect.ValueOf(s).Elem()

		// Validate that Client is always true
		if sv.FieldByName("Client").Interface().(bool) != true {
			t.Fatalf("at position %v: got Client=false; want true", i)
		}

		// Validate any set fields in want
		for i := 0; i < wv.NumField(); i++ {
			if !wv.Field(i).IsZero() {
				if got, want := sv.Field(i).Interface(), wv.Field(i).Interface(); !reflect.DeepEqual(got, want) {
					name := reflect.TypeOf(w).Elem().Field(i).Name
					t.Fatalf("at position %v, field %v: got %v; want %v", i, name, got, want)
				}
			}
		}

		// Since the above only tests non-zero-value fields, test
		// IsTransparentRetryAttempt=false explicitly when needed.
		if wb, ok := w.(*stats.Begin); ok && !wb.IsTransparentRetryAttempt {
			if s.(*stats.Begin).IsTransparentRetryAttempt {
				t.Fatalf("at position %v: got IsTransparentRetryAttempt=true; want false", i)
			}
		}
	}

	// Validate timings between last Begin and preceding End.
	end := handler.s[8].(*stats.End)
	begin := handler.s[9].(*stats.Begin)
	diff := begin.BeginTime.Sub(end.EndTime)
	if diff < 10*time.Millisecond || diff > 50*time.Millisecond {
		t.Fatalf("pushback time before final attempt = %v; want ~10ms", diff)
	}
}

func (s) TestRetryTransparentWhenCommitted(t *testing.T) {
	// With MaxConcurrentStreams=1:
	//
	// 1. Create stream 1 that is retriable.
	// 2. Stream 1 is created and fails with a retriable code.
	// 3. Create dummy stream 2, blocking indefinitely.
	// 4. Stream 1 retries (and blocks until stream 2 finishes)
	// 5. Stream 1 is canceled manually.
	//
	// If there is no bug, the stream is done and errors with CANCELED.  With a bug:
	//
	// 6. Stream 1 has a nil stream (attempt.s).  Operations like CloseSend will panic.

	first := grpcsync.NewEvent()
	ss := &stubserver.StubServer{
		FullDuplexCallF: func(stream testgrpc.TestService_FullDuplexCallServer) error {
			// signal?
			if !first.HasFired() {
				first.Fire()
				t.Log("returned first error")
				return status.Error(codes.AlreadyExists, "first attempt fails and is retriable")
			}
			t.Log("blocking")
			<-stream.Context().Done()
			return stream.Context().Err()
		},
	}

	if err := ss.Start([]grpc.ServerOption{grpc.MaxConcurrentStreams(1)},
		grpc.WithDefaultServiceConfig(`{
    "methodConfig": [{
      "name": [{"service": "grpc.testing.TestService"}],
      "waitForReady": true,
      "retryPolicy": {
        "MaxAttempts": 2,
        "InitialBackoff": ".1s",
        "MaxBackoff": ".1s",
        "BackoffMultiplier": 1.0,
        "RetryableStatusCodes": [ "ALREADY_EXISTS" ]
      }
    }]}`)); err != nil {
		t.Fatalf("Error starting endpoint server: %v", err)
	}
	defer ss.Stop()

	ctx1, cancel1 := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel1()
	ctx2, cancel2 := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel2()

	stream1, err := ss.Client.FullDuplexCall(ctx1)
	if err != nil {
		t.Fatalf("Error creating stream 1: %v", err)
	}

	// Create dummy stream to block indefinitely.
	_, err = ss.Client.FullDuplexCall(ctx2)
	if err != nil {
		t.Errorf("Error creating stream 2: %v", err)
	}

	stream1Closed := grpcsync.NewEvent()
	go func() {
		_, err := stream1.Recv()
		// Will trigger a retry when it sees the ALREADY_EXISTS error
		if status.Code(err) != codes.Canceled {
			t.Errorf("Expected stream1 to be canceled; got error: %v", err)
		}
		stream1Closed.Fire()
	}()

	// Wait longer than the retry backoff timer.
	time.Sleep(200 * time.Millisecond)
	cancel1()

	// Operations on the stream should not panic.
	<-stream1Closed.Done()
	stream1.CloseSend()
	stream1.Recv()
	stream1.Send(&testpb.StreamingOutputCallRequest{})
}

func (s) TestNoRetry(t *testing.T) {
	scJSON := `{
	"methodConfig": [{
	  "name": [{"service": "grpc.testing.TestService"}],
	  "retryPolicy": {
		"MaxAttempts": 4,
		"InitialBackoff": ".01s",
		"MaxBackoff": ".01s",
		"BackoffMultiplier": 1.0,
		"RetryableStatusCodes": [ "UNAVAILABLE" ]
	  }
	}]}`
	tests := []struct {
		name     string
		dialOpts []grpc.DialOption
	}{
		{
			name: "disabled",
			dialOpts: []grpc.DialOption{
				grpc.WithDefaultServiceConfig(scJSON),
				grpc.WithDisableRetry(),
			},
		},
		{
			name:     "not_configured",
			dialOpts: []grpc.DialOption{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ss := &stubserver.StubServer{
				FullDuplexCallF: func(testgrpc.TestService_FullDuplexCallServer) error {
					return status.New(codes.Unavailable, "retryable error").Err()
				},
				EmptyCallF: func(context.Context, *testpb.Empty) (r *testpb.Empty, err error) {
					return nil, status.New(codes.Unavailable, "retryable error").Err()
				},
			}
			if err := ss.Start([]grpc.ServerOption{}, tc.dialOpts...); err != nil {
				t.Fatalf("Error starting endpoint server: %v", err)
			}
			defer ss.Stop()

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			// Test streaming RPC
			stream, err := ss.Client.FullDuplexCall(ctx)
			if err != nil {
				t.Fatalf("Error while creating stream: %v", err)
			}
			_, err = stream.Recv()
			if err == nil {
				t.Fatal("stream.Recv() succeeded when expected to fail")
			}
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("client: Recv() = _, %v; want _, Unavailable", err)
			}
			if strings.Contains(err.Error(), "retries exhausted") {
				t.Fatalf("client: EmptyCall() failed with an unexpected 'retries exhausted' error: %v", err)
			}

			// Test unary RPC
			_, err = ss.Client.EmptyCall(ctx, &testpb.Empty{})
			if err == nil {
				t.Fatal("EmptyCall() succeeded when expected to fail")
			}
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("client: EmptyCall() = _, %v; want _, Unavailable", err)
			}

			if strings.Contains(err.Error(), "retries exhausted") {
				t.Fatalf("client: EmptyCall() failed with an unexpected 'retries exhausted' error: %v", err)
			}
		})
	}
}

// authorityOverridePicker returns an authority override in the pick result
// metadata for every pick made before the server has seen the first attempt
// of the RPC, and no metadata for later picks. This mirrors an xDS cluster
// (gRFC A81) where only some of the endpoints carry a hostname, so only some
// picks rewrite the authority. The decision is keyed off the server-side
// attempt count, rather than a per-picker pick count, so that it stays stable
// if the channel re-picks for the first attempt or installs a new picker
// instance on a connectivity state change.
type authorityOverridePicker struct {
	sc             balancer.SubConn
	authority      string
	serverAttempts *atomic.Int32
}

func (p *authorityOverridePicker) Pick(balancer.PickInfo) (balancer.PickResult, error) {
	res := balancer.PickResult{SubConn: p.sc}
	if p.serverAttempts.Load() == 0 {
		res.Metadata = metadata.Pairs(":authority", p.authority)
	}
	return res, nil
}

// TestAuthorityOverrideNotReusedAcrossAttempts verifies that an authority
// override supplied by the LB picker applies only to the attempt it was picked
// for. A retry attempt whose pick carries no override must fall back to the
// channel's authority instead of reusing the previous attempt's override.
func (s) TestAuthorityOverrideNotReusedAcrossAttempts(t *testing.T) {
	const (
		balancerName      = "authority-override-retry-balancer"
		overrideAuthority = "picked-endpoint.example.com"
		wantAuthority     = "test.server"
	)

	// Incremented by the server handler as attempts arrive, and read by the
	// picker to decide whether to return the authority override.
	serverAttempts := &atomic.Int32{}

	bf := stub.BalancerFuncs{
		UpdateClientConnState: func(bd *stub.BalancerData, ccs balancer.ClientConnState) error {
			addrs := ccs.ResolverState.Addresses
			if len(addrs) == 0 {
				return nil
			}
			var sc balancer.SubConn
			sc, err := bd.ClientConn.NewSubConn(addrs[:1], balancer.NewSubConnOptions{
				StateListener: func(state balancer.SubConnState) {
					bd.ClientConn.UpdateState(balancer.State{
						ConnectivityState: state.ConnectivityState,
						Picker:            &authorityOverridePicker{sc: sc, authority: overrideAuthority, serverAttempts: serverAttempts},
					})
				},
			})
			if err != nil {
				return err
			}
			sc.Connect()
			return nil
		},
	}
	stub.Register(balancerName, bf)

	// Attempts run sequentially (the retry is only scheduled after the first
	// attempt's handler has returned), so authorities needs no extra
	// synchronization.
	var authorities []string
	ss := &stubserver.StubServer{
		EmptyCallF: func(ctx context.Context, _ *testpb.Empty) (*testpb.Empty, error) {
			md, _ := metadata.FromIncomingContext(ctx)
			authorities = append(authorities, md.Get(":authority")...)
			// Fail the first attempt with a retryable code so that the RPC is
			// retried, and let the second attempt succeed.
			if serverAttempts.Add(1) == 1 {
				return nil, status.Error(codes.Unavailable, "forcing a retry")
			}
			return &testpb.Empty{}, nil
		},
	}
	if err := ss.StartServer(); err != nil {
		t.Fatalf("Failed to start server: %v", err)
	}
	defer ss.Stop()

	r := manual.NewBuilderWithScheme("whatever")
	r.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: ss.Address}}})

	sc := fmt.Sprintf(`{
		"loadBalancingConfig": [{%q: {}}],
		"methodConfig": [{
			"name": [{"service": "grpc.testing.TestService"}],
			"retryPolicy": {
				"maxAttempts": 2,
				"initialBackoff": "0.01s",
				"maxBackoff": "0.01s",
				"backoffMultiplier": 1.0,
				"retryableStatusCodes": ["UNAVAILABLE"]
			}
		}]
	}`, balancerName)

	cc, err := grpc.NewClient(r.Scheme()+":///"+wantAuthority, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithResolvers(r), grpc.WithDefaultServiceConfig(sc))
	if err != nil {
		t.Fatalf("grpc.NewClient() failed: %v", err)
	}
	defer cc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	if _, err := testgrpc.NewTestServiceClient(cc).EmptyCall(ctx, &testpb.Empty{}); err != nil {
		t.Fatalf("EmptyCall() failed: %v", err)
	}

	if len(authorities) != 2 {
		t.Fatalf("Server saw %d attempts (%q), want 2", len(authorities), authorities)
	}
	if authorities[0] != overrideAuthority {
		t.Errorf("First attempt used authority %q, want %q", authorities[0], overrideAuthority)
	}
	if authorities[1] != wantAuthority {
		t.Errorf("Retry attempt used authority %q, want %q", authorities[1], wantAuthority)
	}
}

// TestRetryWriteOnEndedStream checks that a failed write preserves the
// server's status and any response, including during replay.
func (s) TestRetryWriteOnEndedStream(t *testing.T) {
	const config = `{
		"methodConfig": [{
			"name": [{"service": "grpc.testing.TestService", "method": "StreamingInputCall"}],
			"retryPolicy": {
				"maxAttempts": 2,
				"initialBackoff": "0.01s",
				"maxBackoff": "0.01s",
				"backoffMultiplier": 1,
				"retryableStatusCodes": ["UNAVAILABLE"]
			}
		}]
	}`
	tests := []struct {
		name        string
		codes       []codes.Code
		readFirst   bool
		retryHeader bool
		wantWrapped bool
		wantSendEOF bool
	}{
		{
			name:      "replay fails with non-retryable status",
			codes:     []codes.Code{codes.Unavailable, codes.PermissionDenied},
			readFirst: true,
		},
		{
			name:        "header triggers replay rejected by server",
			codes:       []codes.Code{codes.Unavailable, codes.PermissionDenied},
			readFirst:   true,
			retryHeader: true,
		},
		{
			name:      "server responds before replay finishes",
			codes:     []codes.Code{codes.Unavailable, codes.OK},
			readFirst: true,
		},
		{
			name:        "retry attempts exhausted",
			codes:       []codes.Code{codes.Unavailable, codes.Unavailable},
			wantWrapped: true,
		},
		{
			name:        "send returns EOF for a non-retryable status",
			codes:       []codes.Code{codes.PermissionDenied},
			wantSendEOF: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var attempts atomic.Int32
			wantResponse := &testpb.StreamingInputCallResponse{AggregatedPayloadSize: 42}
			ss := &stubserver.StubServer{
				StreamingInputCallF: func(stream testgrpc.TestService_StreamingInputCallServer) error {
					attempt := int(attempts.Add(1))
					if attempt > len(test.codes) {
						return status.Errorf(codes.Internal, "unexpected attempt %d", attempt)
					}
					if test.readFirst && attempt == 1 {
						for {
							_, err := stream.Recv()
							if err == io.EOF {
								break
							}
							if err != nil {
								return status.Errorf(codes.Internal, "server Recv() failed: %v", err)
							}
						}
					}
					code := test.codes[attempt-1]
					if code == codes.OK {
						return stream.SendAndClose(wantResponse)
					}
					return status.Errorf(code, "server rejected attempt %d", attempt)
				},
			}
			// Use fixed windows so the whole request cannot be sent if the
			// server rejects the stream without reading any messages.
			serverOpts := []grpc.ServerOption{
				grpc.StaticStreamWindowSize(65535),
				grpc.StaticConnWindowSize(65535),
			}
			sh := &retryStatsHandler{}
			if err := ss.Start(serverOpts, grpc.WithDefaultServiceConfig(config), grpc.WithStatsHandler(sh)); err != nil {
				t.Fatalf("Failed to start endpoints: %v", err)
			}
			defer ss.Stop()

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()
			finishErr := make(chan error, 1)
			stream, err := ss.Client.StreamingInputCall(ctx, grpc.OnFinish(func(err error) { finishErr <- err }))
			if err != nil {
				t.Fatalf("StreamingInputCall() failed: %v", err)
			}
			req := &testpb.StreamingInputCallRequest{
				Payload: &testpb.Payload{Body: make([]byte, 64*1024)},
			}
			for range 3 {
				if err = stream.Send(req); err != nil {
					break
				}
			}
			if test.readFirst && err != nil {
				t.Fatalf("Send() on the first attempt failed: %v", err)
			}
			if !test.readFirst && err == nil {
				t.Fatal("Send() succeeded for the whole request, want a write failure")
			}
			if test.wantSendEOF && err != io.EOF {
				t.Fatalf("Send() = %v, want io.EOF", err)
			}
			if test.retryHeader {
				if err := stream.CloseSend(); err != nil {
					t.Fatalf("CloseSend() failed: %v", err)
				}
				if _, err := stream.Header(); err != nil {
					t.Fatalf("Header() failed: %v", err)
				}
			}
			var response *testpb.StreamingInputCallResponse
			if err == nil || err == io.EOF {
				response, err = stream.CloseAndRecv()
			}
			wantAttempts := len(test.codes)
			wantCode := test.codes[wantAttempts-1]
			if got := status.Code(err); got != wantCode {
				t.Errorf("RPC error = %v, want code %v", err, wantCode)
			}
			if wantCode == codes.OK {
				if !proto.Equal(response, wantResponse) {
					t.Errorf("CloseAndRecv() response = %v, want %v", response, wantResponse)
				}
			} else {
				if test.wantWrapped {
					err = errors.Unwrap(err)
				}
				wantStatus := status.New(wantCode, fmt.Sprintf("server rejected attempt %d", wantAttempts))
				if got := status.Convert(err); !proto.Equal(got.Proto(), wantStatus.Proto()) {
					t.Errorf("Final server status = %v, want %v", got, wantStatus)
				}
			}
			if got := attempts.Load(); int(got) != wantAttempts {
				t.Errorf("Server saw %d attempts, want %d", got, wantAttempts)
			}
			select {
			case err := <-finishErr:
				if got := status.Code(err); got != wantCode {
					t.Errorf("OnFinish error = %v, want code %v", err, wantCode)
				}
			case <-ctx.Done():
				t.Fatal("Timed out waiting for OnFinish")
			}
			var endCodes []codes.Code
			sh.mu.Lock()
			for _, event := range sh.s {
				if end, ok := event.(*stats.End); ok {
					endCodes = append(endCodes, status.Code(end.Error))
				}
			}
			sh.mu.Unlock()
			if !slices.Equal(endCodes, test.codes) {
				t.Errorf("Attempt end status codes = %v, want %v", endCodes, test.codes)
			}
		})
	}
}
