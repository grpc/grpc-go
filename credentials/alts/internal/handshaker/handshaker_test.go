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

package handshaker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	grpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	core "google.golang.org/grpc/credentials/alts/internal"
	altspb "google.golang.org/grpc/credentials/alts/internal/proto/grpc_gcp"
	"google.golang.org/grpc/credentials/alts/internal/testutil"
	"google.golang.org/grpc/internal/envconfig"
	"google.golang.org/grpc/internal/grpctest"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

var (
	testRecordProtocol = rekeyRecordProtocolName
	testKey            = []byte{
		// 44 arbitrary bytes.
		0x1f, 0x8b, 0x08, 0x00, 0x00, 0x09, 0x6e, 0x88, 0x02, 0xff, 0xe2, 0xd2, 0x4c, 0xce, 0x4f, 0x49,
		0x08, 0x00, 0x00, 0x09, 0x6e, 0x88, 0x02, 0xff, 0xe2, 0xd2, 0x4c, 0xce, 0x4f, 0x49, 0x1f, 0x8b,
		0xd2, 0x4c, 0xce, 0x08, 0x00, 0x00, 0x09, 0x6e, 0x88, 0x02, 0xff, 0xe2,
	}
	testServiceAccount        = "test_service_account"
	testTargetServiceAccounts = []string{testServiceAccount}
	testClientIdentity        = &altspb.Identity{
		IdentityOneof: &altspb.Identity_Hostname{
			Hostname: "i_am_a_client",
		},
	}
)

const defaultTestTimeout = 10 * time.Second

// testRPCStream mimics a altspb.HandshakerService_DoHandshakeClient object.
type testRPCStream struct {
	grpc.ClientStream
	t        *testing.T
	isClient bool
	// The resp expected to be returned by Recv(). Make sure this is set to
	// the content the test requires before Recv() is invoked.
	recvBuf *altspb.HandshakerResp
	// false if it is the first access to Handshaker service on Envelope.
	first bool
	// useful for testing concurrent calls.
	delay time.Duration
	// The minimum expected value of the network_latency_ms field in a
	// NextHandshakeMessageReq.
	minExpectedNetworkLatency time.Duration
	// peerMaxFrameSize is the max_frame_size in the HandshakerResult.
	peerMaxFrameSize uint32
	// nextStatus, if set, is returned as the status of the response to a
	// NextHandshakeMessageReq, with no out_frames and no result. This
	// simulates the handshaker service failing the handshake after
	// processing the peer's final frame.
	nextStatus *altspb.HandshakerStatus
}

func (t *testRPCStream) Recv() (*altspb.HandshakerResp, error) {
	resp := t.recvBuf
	t.recvBuf = nil
	return resp, nil
}

func (t *testRPCStream) Send(req *altspb.HandshakerReq) error {
	var resp *altspb.HandshakerResp
	if !t.first {
		// Generate the bytes to be returned by Recv() for the initial
		// handshaking.
		t.first = true
		if t.isClient {
			resp = &altspb.HandshakerResp{
				OutFrames: testutil.MakeFrame("ClientInit"),
				// Simulate consuming ServerInit.
				BytesConsumed: 14,
			}
		} else {
			resp = &altspb.HandshakerResp{
				OutFrames: testutil.MakeFrame("ServerInit"),
				// Simulate consuming ClientInit.
				BytesConsumed: 14,
			}
		}
	} else {
		switch req := req.ReqOneof.(type) {
		case *altspb.HandshakerReq_Next:
			// Compare the network_latency_ms field to the minimum expected network
			// latency.
			if nl := time.Duration(req.Next.NetworkLatencyMs) * time.Millisecond; nl < t.minExpectedNetworkLatency {
				return fmt.Errorf("networkLatency (%v) is smaller than expected min network latency (%v)", nl, t.minExpectedNetworkLatency)
			}
		default:
			return fmt.Errorf("handshake request has unexpected type: %v", req)
		}

		// Add delay to test concurrent calls.
		cleanup := stat.Update()
		defer cleanup()
		time.Sleep(t.delay)

		if t.nextStatus != nil {
			t.recvBuf = &altspb.HandshakerResp{Status: t.nextStatus}
			return nil
		}

		// Generate the response to be returned by Recv() for the
		// follow-up handshaking.
		result := &altspb.HandshakerResult{
			RecordProtocol: testRecordProtocol,
			KeyData:        testKey,
			MaxFrameSize:   t.peerMaxFrameSize,
		}
		resp = &altspb.HandshakerResp{
			Result: result,
			// Simulate consuming ClientFinished or ServerFinished.
			BytesConsumed: 18,
		}
	}
	t.recvBuf = resp
	return nil
}

func (t *testRPCStream) CloseSend() error {
	return nil
}

var stat testutil.Stats

func (s) TestClientHandshake(t *testing.T) {
	for _, testCase := range []struct {
		delay              time.Duration
		numberOfHandshakes int
		readLatency        time.Duration
	}{
		{0 * time.Millisecond, 1, time.Duration(0)},
		{0 * time.Millisecond, 1, 2 * time.Millisecond},
		{100 * time.Millisecond, 10 * int(envconfig.ALTSMaxConcurrentHandshakes), time.Duration(0)},
	} {
		errc := make(chan error)
		stat.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
		defer cancel()

		for i := 0; i < testCase.numberOfHandshakes; i++ {
			stream := &testRPCStream{
				t:                         t,
				isClient:                  true,
				minExpectedNetworkLatency: testCase.readLatency,
			}
			// Preload the inbound frames.
			f1 := testutil.MakeFrame("ServerInit")
			f2 := testutil.MakeFrame("ServerFinished")
			in := bytes.NewBuffer(f1)
			in.Write(f2)
			out := new(bytes.Buffer)
			tc := testutil.NewTestConnWithReadLatency(in, out, testCase.readLatency)
			chs := &altsHandshaker{
				stream: stream,
				conn:   tc,
				clientOpts: &ClientHandshakerOptions{
					TargetServiceAccounts: testTargetServiceAccounts,
					ClientIdentity:        testClientIdentity,
				},
				side: core.ClientSide,
			}
			go func() {
				_, context, err := chs.ClientHandshake(ctx)
				if err == nil && context == nil {
					errc <- errors.New("expected non-nil ALTS context")
					return
				}
				errc <- err
				chs.Close()
			}()
		}

		// Ensure that there are no errors.
		for i := 0; i < testCase.numberOfHandshakes; i++ {
			if err := <-errc; err != nil {
				t.Errorf("ClientHandshake() = _, %v, want _, <nil>", err)
			}
		}

		// Ensure that there are no concurrent calls more than the limit.
		if stat.MaxConcurrentCalls > int(envconfig.ALTSMaxConcurrentHandshakes) {
			t.Errorf("Observed %d concurrent handshakes; want <= %d", stat.MaxConcurrentCalls, envconfig.ALTSMaxConcurrentHandshakes)
		}
	}
}

func (s) TestServerHandshake(t *testing.T) {
	for _, testCase := range []struct {
		delay              time.Duration
		numberOfHandshakes int
	}{
		{0 * time.Millisecond, 1},
		{100 * time.Millisecond, 10 * int(envconfig.ALTSMaxConcurrentHandshakes)},
	} {
		errc := make(chan error)
		stat.Reset()

		ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
		defer cancel()

		for i := 0; i < testCase.numberOfHandshakes; i++ {
			stream := &testRPCStream{
				t:        t,
				isClient: false,
			}
			// Preload the inbound frames.
			f1 := testutil.MakeFrame("ClientInit")
			f2 := testutil.MakeFrame("ClientFinished")
			in := bytes.NewBuffer(f1)
			in.Write(f2)
			out := new(bytes.Buffer)
			tc := testutil.NewTestConn(in, out)
			shs := &altsHandshaker{
				stream:     stream,
				conn:       tc,
				serverOpts: DefaultServerHandshakerOptions(),
				side:       core.ServerSide,
			}
			go func() {
				_, context, err := shs.ServerHandshake(ctx)
				if err == nil && context == nil {
					errc <- errors.New("expected non-nil ALTS context")
					return
				}
				errc <- err
				shs.Close()
			}()
		}

		// Ensure that there are no errors.
		for i := 0; i < testCase.numberOfHandshakes; i++ {
			if err := <-errc; err != nil {
				t.Errorf("ServerHandshake() = _, %v, want _, <nil>", err)
			}
		}

		// Ensure that there are no concurrent calls more than the limit.
		if stat.MaxConcurrentCalls > int(envconfig.ALTSMaxConcurrentHandshakes) {
			t.Errorf("Observed %d concurrent handshakes; want <= %d", stat.MaxConcurrentCalls, envconfig.ALTSMaxConcurrentHandshakes)
		}
	}
}

// testUnresponsiveRPCStream is used for testing the PeerNotResponding case.
type testUnresponsiveRPCStream struct {
	grpc.ClientStream
}

func (t *testUnresponsiveRPCStream) Recv() (*altspb.HandshakerResp, error) {
	return &altspb.HandshakerResp{}, nil
}

func (t *testUnresponsiveRPCStream) Send(*altspb.HandshakerReq) error {
	return nil
}

func (t *testUnresponsiveRPCStream) CloseSend() error {
	return nil
}

func (s) TestPeerNotResponding(t *testing.T) {
	stream := &testUnresponsiveRPCStream{}
	chs := &altsHandshaker{
		stream: stream,
		conn:   testutil.NewUnresponsiveTestConn(),
		clientOpts: &ClientHandshakerOptions{
			TargetServiceAccounts: testTargetServiceAccounts,
			ClientIdentity:        testClientIdentity,
		},
		side: core.ClientSide,
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	_, context, err := chs.ClientHandshake(ctx)
	chs.Close()
	if context != nil {
		t.Error("expected non-nil ALTS context")
	}
	if got, want := err, core.PeerNotRespondingError; got != want {
		t.Errorf("ClientHandshake() = %v, want %v", got, want)
	}
}

// TestClientHandshakeNextStatusError verifies that the client handshake fails
// with the handshaker service's error when a response to a
// NextHandshakeMessageReq carries a non-OK status, instead of waiting on the
// peer.
func (s) TestClientHandshakeNextStatusError(t *testing.T) {
	const details = "server authorization denied"
	stream := &testRPCStream{
		t:        t,
		isClient: true,
		nextStatus: &altspb.HandshakerStatus{
			Code:    uint32(codes.PermissionDenied),
			Details: details,
		},
	}
	in := bytes.NewBuffer(testutil.MakeFrame("ServerInit"))
	in.Write(testutil.MakeFrame("ServerFinished"))
	out := new(bytes.Buffer)
	chs := &altsHandshaker{
		stream: stream,
		conn:   testutil.NewTestConn(in, out),
		clientOpts: &ClientHandshakerOptions{
			TargetServiceAccounts: testTargetServiceAccounts,
			ClientIdentity:        testClientIdentity,
		},
		side: core.ClientSide,
	}
	defer chs.Close()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	conn, authInfo, err := chs.ClientHandshake(ctx)
	if err == nil {
		t.Fatalf("ClientHandshake() = %v, %v, nil, want error", conn, authInfo)
	}
	if !strings.Contains(err.Error(), details) {
		t.Errorf("ClientHandshake() error = %q, want it to contain %q", err, details)
	}
}

func (s) TestNewClientHandshaker(t *testing.T) {
	conn := testutil.NewTestConn(nil, nil)
	clientConn := &grpc.ClientConn{}
	opts := &ClientHandshakerOptions{}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	hs, err := NewClientHandshaker(ctx, clientConn, conn, opts)
	if err != nil {
		t.Errorf("NewClientHandshaker returned unexpected error: %v", err)
	}
	expectedHs := &altsHandshaker{
		stream:     nil,
		conn:       conn,
		clientConn: clientConn,
		clientOpts: opts,
		serverOpts: nil,
		side:       core.ClientSide,
	}
	cmpOpts := []cmp.Option{
		cmp.AllowUnexported(altsHandshaker{}),
		cmpopts.IgnoreFields(altsHandshaker{}, "conn", "clientConn"),
	}
	if got, want := hs.(*altsHandshaker), expectedHs; !cmp.Equal(got, want, cmpOpts...) {
		t.Errorf("NewClientHandshaker() returned unexpected handshaker: got: %v, want: %v", got, want)
	}
	if hs.(*altsHandshaker).stream != nil {
		t.Errorf("NewClientHandshaker() returned handshaker with non-nil stream")
	}
	if hs.(*altsHandshaker).clientConn != clientConn {
		t.Errorf("NewClientHandshaker() returned handshaker with unexpected clientConn")
	}
	hs.Close()
}

func (s) TestNewServerHandshaker(t *testing.T) {
	conn := testutil.NewTestConn(nil, nil)
	clientConn := &grpc.ClientConn{}
	opts := &ServerHandshakerOptions{}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()
	hs, err := NewServerHandshaker(ctx, clientConn, conn, opts)
	if err != nil {
		t.Errorf("NewServerHandshaker returned unexpected error: %v", err)
	}
	expectedHs := &altsHandshaker{
		stream:     nil,
		conn:       conn,
		clientConn: clientConn,
		clientOpts: nil,
		serverOpts: opts,
		side:       core.ServerSide,
	}
	cmpOpts := []cmp.Option{
		cmp.AllowUnexported(altsHandshaker{}),
		cmpopts.IgnoreFields(altsHandshaker{}, "conn", "clientConn"),
	}
	if got, want := hs.(*altsHandshaker), expectedHs; !cmp.Equal(got, want, cmpOpts...) {
		t.Errorf("NewServerHandshaker() returned unexpected handshaker: got: %v, want: %v", got, want)
	}
	if hs.(*altsHandshaker).stream != nil {
		t.Errorf("NewServerHandshaker() returned handshaker with non-nil stream")
	}
	if hs.(*altsHandshaker).clientConn != clientConn {
		t.Errorf("NewServerHandshaker() returned handshaker with unexpected clientConn")
	}
	hs.Close()
}

func (s) TestHandshakeMaxFrameSizeNegotiation(t *testing.T) {
	old := envconfig.ALTSMaxFrameSize
	envconfig.ALTSMaxFrameSize = 64 * 1024
	defer func() { envconfig.ALTSMaxFrameSize = old }()

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream := &testRPCStream{
		t:                t,
		isClient:         true,
		peerMaxFrameSize: 1024 * 1024,
	}
	f1 := testutil.MakeFrame("ServerInit")
	f2 := testutil.MakeFrame("ServerFinished")
	in := bytes.NewBuffer(f1)
	in.Write(f2)
	out := new(bytes.Buffer)
	tc := testutil.NewTestConn(in, out)
	chs := &altsHandshaker{
		stream: stream,
		conn:   tc,
		clientOpts: &ClientHandshakerOptions{
			TargetServiceAccounts: testTargetServiceAccounts,
			ClientIdentity:        testClientIdentity,
		},
		side: core.ClientSide,
	}
	defer chs.Close()

	sc, _, err := chs.ClientHandshake(ctx)
	if err != nil {
		t.Fatalf("ClientHandshake() failed: %v", err)
	}
	if sc == nil {
		t.Fatal("ClientHandshake() returned nil conn, want non-nil")
	}

	// Clear any handshake frames written to out during ClientHandshake.
	out.Reset()

	// Write a payload large enough to produce a full ALTS frame.
	payload := make([]byte, 128*1024)
	if _, err := sc.Write(payload); err != nil {
		t.Fatalf("Secure conn Write() failed: %v", err)
	}
	// In ALTS wire format, the first 4 bytes of a frame contain the little-endian
	// frame length (frameLen). Writing a large payload splits it into frames of
	// the maximum calculated size. We verify the connection's max frame size by
	// asserting that the total wire frame length (4 + frameLen) equals 64 * 1024.
	if len(out.Bytes()) < 4 {
		t.Fatalf("Output buffer too small: %d bytes", len(out.Bytes()))
	}
	frameLen := int(binary.LittleEndian.Uint32(out.Bytes()[:4]))
	if got, want := 4+frameLen, 64*1024; got != want {
		t.Errorf("Wire frame size = %v, want %v", got, want)
	}
}

type funcTestConn struct {
	net.Conn
	readFn func([]byte) (int, error)
}

func (c *funcTestConn) Read(b []byte) (int, error) {
	return c.readFn(b)
}

func (c *funcTestConn) Write(b []byte) (int, error) {
	return len(b), nil
}

func (c *funcTestConn) Close() error {
	return nil
}

type recordingRPCStream struct {
	testRPCStream
	mu           sync.Mutex
	sendCalls    atomic.Int32
	firstInBytes []byte
}

func (r *recordingRPCStream) Send(req *altspb.HandshakerReq) error {
	if r.sendCalls.Add(1) == 1 {
		if ss := req.GetServerStart(); ss != nil {
			r.mu.Lock()
			r.firstInBytes = append([]byte(nil), ss.GetInBytes()...)
			r.mu.Unlock()
		}
	}
	return r.testRPCStream.Send(req)
}

func (s) TestServerHandshakeSilentConnDoesNotAcquirePermit(t *testing.T) {
	ResetConcurrentHandshakeSemaphoreForTesting(1)
	defer ResetConcurrentHandshakeSemaphoreForTesting(int64(envconfig.ALTSMaxConcurrentHandshakes))

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	silentStarted := make(chan struct{})
	releaseSilent := make(chan struct{})
	var startOnce sync.Once
	silentStream := &recordingRPCStream{testRPCStream: testRPCStream{t: t, isClient: false}}
	silentHS := &altsHandshaker{
		stream: silentStream,
		conn: &funcTestConn{readFn: func([]byte) (int, error) {
			startOnce.Do(func() { close(silentStarted) })
			<-releaseSilent
			return 0, io.EOF
		}},
		serverOpts: DefaultServerHandshakerOptions(),
		side:       core.ServerSide,
	}

	silentErr := make(chan error, 1)
	go func() {
		_, _, err := silentHS.ServerHandshake(ctx)
		silentErr <- err
	}()

	<-silentStarted

	// Another server handshake must still be able to acquire the sole permit
	// and complete while the silent connection is waiting for its first byte.
	f1 := testutil.MakeFrame("ClientInit")
	f2 := testutil.MakeFrame("ClientFinished")
	in := bytes.NewBuffer(append(append([]byte(nil), f1...), f2...))
	activeHS := &altsHandshaker{
		stream:     &testRPCStream{t: t, isClient: false},
		conn:       testutil.NewTestConn(in, new(bytes.Buffer)),
		serverOpts: DefaultServerHandshakerOptions(),
		side:       core.ServerSide,
	}
	if _, authInfo, err := activeHS.ServerHandshake(ctx); err != nil || authInfo == nil {
		t.Fatalf("active ServerHandshake() = _, %v, %v, want non-nil authInfo and nil error", authInfo, err)
	}

	// Disconnect the silent connection while the sole permit is held.
	if !serverHandshakes.TryAcquire(1) {
		t.Fatal("expected server handshake permit to be available")
	}
	defer serverHandshakes.Release(1)
	close(releaseSilent)

	if err := <-silentErr; err != io.EOF {
		t.Errorf("silent ServerHandshake() error = %v, want %v", err, io.EOF)
	}
	if got := silentStream.sendCalls.Load(); got != 0 {
		t.Errorf("silent handshaker stream Send() called %d times, want 0", got)
	}
}

func (s) TestServerHandshakeEmptyReadDoesNotAcquirePermit(t *testing.T) {
	ResetConcurrentHandshakeSemaphoreForTesting(1)
	defer ResetConcurrentHandshakeSemaphoreForTesting(int64(envconfig.ALTSMaxConcurrentHandshakes))

	if !serverHandshakes.TryAcquire(1) {
		t.Fatal("failed to acquire sole server handshake permit")
	}
	defer serverHandshakes.Release(1)

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	stream := &recordingRPCStream{testRPCStream: testRPCStream{t: t, isClient: false}}
	reads := 0
	hs := &altsHandshaker{
		stream: stream,
		conn: &funcTestConn{readFn: func([]byte) (int, error) {
			reads++
			return 0, nil
		}},
		serverOpts: DefaultServerHandshakerOptions(),
		side:       core.ServerSide,
	}
	if _, _, err := hs.ServerHandshake(ctx); err != core.PeerNotRespondingError {
		t.Errorf("ServerHandshake() error = %v, want %v", err, core.PeerNotRespondingError)
	}
	if reads != 1 {
		t.Errorf("Read() called %d times, want 1", reads)
	}
	if got := stream.sendCalls.Load(); got != 0 {
		t.Errorf("stream Send() called %d times, want 0", got)
	}
}

func (s) TestServerHandshakeQueuesOnFirstByteAndPreservesBytes(t *testing.T) {
	ResetConcurrentHandshakeSemaphoreForTesting(1)
	defer ResetConcurrentHandshakeSemaphoreForTesting(int64(envconfig.ALTSMaxConcurrentHandshakes))

	if !serverHandshakes.TryAcquire(1) {
		t.Fatal("failed to acquire sole server handshake permit")
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
	defer cancel()

	f1 := testutil.MakeFrame("ClientInit")
	f2 := testutil.MakeFrame("ClientFinished")
	in := bytes.NewBuffer(append(append([]byte(nil), f1...), f2...))
	firstReadDone := make(chan struct{})
	var firstOnce sync.Once
	stream := &recordingRPCStream{testRPCStream: testRPCStream{t: t, isClient: false}}
	hs := &altsHandshaker{
		stream: stream,
		conn: &funcTestConn{readFn: func(b []byte) (int, error) {
			n, err := in.Read(b)
			if n > 0 {
				firstOnce.Do(func() { close(firstReadDone) })
			}
			return n, err
		}},
		serverOpts: DefaultServerHandshakerOptions(),
		side:       core.ServerSide,
	}

	errc := make(chan error, 1)
	go func() {
		_, authInfo, err := hs.ServerHandshake(ctx)
		if err == nil && authInfo == nil {
			errc <- errors.New("expected non-nil ALTS authInfo")
			return
		}
		errc <- err
	}()

	<-firstReadDone

	select {
	case err := <-errc:
		t.Fatalf("ServerHandshake() returned early while permit was held: %v", err)
	default:
	}
	if got := stream.sendCalls.Load(); got != 0 {
		t.Errorf("stream Send() called %d times while waiting for permit, want 0", got)
	}

	serverHandshakes.Release(1)
	if err := <-errc; err != nil {
		t.Fatalf("ServerHandshake() error = %v, want nil", err)
	}

	wantInBytes := append(append([]byte(nil), f1...), f2...)
	stream.mu.Lock()
	gotInBytes := stream.firstInBytes
	stream.mu.Unlock()
	if !bytes.Equal(gotInBytes, wantInBytes) {
		t.Errorf("first ServerStart InBytes = %x, want %x", gotInBytes, wantInBytes)
	}
	if !serverHandshakes.TryAcquire(1) {
		t.Fatal("expected server handshake permit to be released after completion")
	}
	serverHandshakes.Release(1)
}

func (s) TestServerHandshakeTimeoutActiveFromStart(t *testing.T) {
	ResetConcurrentHandshakeSemaphoreForTesting(1)
	defer ResetConcurrentHandshakeSemaphoreForTesting(int64(envconfig.ALTSMaxConcurrentHandshakes))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	stream := &recordingRPCStream{testRPCStream: testRPCStream{t: t, isClient: false}}
	hs := &altsHandshaker{
		stream: stream,
		conn: &funcTestConn{readFn: func(b []byte) (int, error) {
			<-ctx.Done()
			b[0] = 0x01
			return 1, nil
		}},
		serverOpts: DefaultServerHandshakerOptions(),
		side:       core.ServerSide,
	}

	if _, _, err := hs.ServerHandshake(ctx); err != context.DeadlineExceeded {
		t.Errorf("ServerHandshake() error = %v, want %v", err, context.DeadlineExceeded)
	}
	if got := stream.sendCalls.Load(); got != 0 {
		t.Errorf("stream Send() called %d times, want 0", got)
	}
	if !serverHandshakes.TryAcquire(1) {
		t.Fatal("expected server handshake permit to remain available")
	}
	serverHandshakes.Release(1)
}

func (s) TestClientHandshakeAcquiresPermitImmediately(t *testing.T) {
	ResetConcurrentHandshakeSemaphoreForTesting(1)
	defer ResetConcurrentHandshakeSemaphoreForTesting(int64(envconfig.ALTSMaxConcurrentHandshakes))

	if !clientHandshakes.TryAcquire(1) {
		t.Fatal("failed to acquire sole client handshake permit")
	}
	defer clientHandshakes.Release(1)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	stream := &recordingRPCStream{testRPCStream: testRPCStream{t: t, isClient: true}}
	chs := &altsHandshaker{
		stream: stream,
		conn: &funcTestConn{readFn: func([]byte) (int, error) {
			return 0, errors.New("unexpected Read before permit acquisition")
		}},
		clientOpts: &ClientHandshakerOptions{
			TargetServiceAccounts: testTargetServiceAccounts,
			ClientIdentity:        testClientIdentity,
		},
		side: core.ClientSide,
	}

	if _, _, err := chs.ClientHandshake(ctx); err != context.DeadlineExceeded {
		t.Errorf("ClientHandshake() error = %v, want %v", err, context.DeadlineExceeded)
	}
	if got := stream.sendCalls.Load(); got != 0 {
		t.Errorf("stream Send() called %d times, want 0", got)
	}
}
