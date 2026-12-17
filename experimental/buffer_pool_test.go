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

package experimental_test

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/experimental"
	"google.golang.org/grpc/internal/stubserver"
	"google.golang.org/grpc/mem"

	testpb "google.golang.org/grpc/interop/grpc_testing"
)

// countingPoolV1 is a buffer pool that implements only the deprecated
// mem.BufferPool interface. It counts the buffers fetched from it.
type countingPoolV1 struct {
	gets *atomic.Int32
}

func (p *countingPoolV1) Get(length int) *[]byte {
	p.gets.Add(1)
	b := make([]byte, length)
	return &b
}

func (p *countingPoolV1) Put(*[]byte) {}

// countingPoolV2 is a buffer pool that implements only the mem.BufferPoolV2
// interface. It counts the buffers fetched from it. The buffers it returns are
// filled with a non-zero byte, to catch code that reads bytes it did not
// write.
type countingPoolV2 struct {
	gets *atomic.Int32
}

func (p *countingPoolV2) GetUninitialized(length int) *[]byte {
	p.gets.Add(1)
	b := bytes.Repeat([]byte{0xAA}, length)
	return &b
}

func (p *countingPoolV2) Put(*[]byte) {}

// Tests that the buffer pools configured using the dial and server options
// are used for RPCs, and that messages are transferred correctly. It covers
// the options that accept a mem.BufferPoolV2, and the deprecated ones that
// accept a mem.BufferPool.
func (s) TestBufferPoolOptions(t *testing.T) {
	tests := []struct {
		name         string
		serverOption func(*atomic.Int32) grpc.ServerOption
		dialOption   func(*atomic.Int32) grpc.DialOption
	}{
		{
			name: "v2",
			serverOption: func(gets *atomic.Int32) grpc.ServerOption {
				return experimental.BufferPoolV2(&countingPoolV2{gets: gets})
			},
			dialOption: func(gets *atomic.Int32) grpc.DialOption {
				return experimental.WithBufferPoolV2(&countingPoolV2{gets: gets})
			},
		},
		{
			name: "deprecated_v1",
			serverOption: func(gets *atomic.Int32) grpc.ServerOption {
				return experimental.BufferPool(&countingPoolV1{gets: gets})
			},
			dialOption: func(gets *atomic.Int32) grpc.DialOption {
				return experimental.WithBufferPool(&countingPoolV1{gets: gets})
			},
		},
	}

	// The payload is large enough to be read into pooled buffers.
	body := make([]byte, 64*1024)
	for i := range body {
		body[i] = byte(i)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ss := &stubserver.StubServer{
				UnaryCallF: func(_ context.Context, in *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
					return &testpb.SimpleResponse{Payload: in.GetPayload()}, nil
				},
			}
			var serverGets, clientGets atomic.Int32
			if err := ss.Start([]grpc.ServerOption{tc.serverOption(&serverGets)}, tc.dialOption(&clientGets)); err != nil {
				t.Fatalf("Error starting endpoint server: %v", err)
			}
			defer ss.Stop()

			ctx, cancel := context.WithTimeout(context.Background(), defaultTestTimeout)
			defer cancel()

			resp, err := ss.Client.UnaryCall(ctx, &testpb.SimpleRequest{Payload: &testpb.Payload{Body: body}})
			if err != nil {
				t.Fatalf("ss.Client.UnaryCall failed: %v", err)
			}
			if got := resp.GetPayload().GetBody(); !bytes.Equal(got, body) {
				t.Errorf("Response body of %d bytes differs from the request body of %d bytes", len(got), len(body))
			}
			if serverGets.Load() == 0 {
				t.Errorf("No buffers were fetched from the pool configured on the server")
			}
			if clientGets.Load() == 0 {
				t.Errorf("No buffers were fetched from the pool configured on the client")
			}
		})
	}
}

// Tests that the pools set using SetDefaultBufferPoolV2 and the deprecated
// SetDefaultBufferPool become the default buffer pool.
func (s) TestSetDefaultBufferPool(t *testing.T) {
	orig := mem.DefaultBufferPoolV2()
	t.Cleanup(func() { experimental.SetDefaultBufferPoolV2(orig) })

	poolV2 := &countingPoolV2{gets: new(atomic.Int32)}
	experimental.SetDefaultBufferPoolV2(poolV2)
	if got := mem.DefaultBufferPoolV2(); got != mem.BufferPoolV2(poolV2) {
		t.Errorf("mem.DefaultBufferPoolV2() = %v, want the pool set using SetDefaultBufferPoolV2: %v", got, poolV2)
	}

	var v1Gets atomic.Int32
	poolV1 := &countingPoolV1{gets: &v1Gets}
	experimental.SetDefaultBufferPool(poolV1)
	pool := mem.DefaultBufferPoolV2()
	pool.Put(pool.GetUninitialized(16))
	if got := v1Gets.Load(); got != 1 {
		t.Errorf("Pool set using SetDefaultBufferPool received %d requests for a buffer, want 1", got)
	}
}
