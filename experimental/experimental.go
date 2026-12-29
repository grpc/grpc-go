/*
 *
 * Copyright 2023 gRPC authors.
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

// Package experimental is a collection of experimental features that might
// have some rough edges to them. Housing experimental features in this package
// results in a user accessing these APIs as `experimental.Foo`, thereby making
// it explicit that the feature is experimental and using them in production
// code is at their own risk.
//
// All APIs in this package are experimental.
package experimental

import (
	"google.golang.org/grpc"
	"google.golang.org/grpc/internal"
	"google.golang.org/grpc/mem"
)

// SetDefaultBufferPoolV2 sets the default buffer pool used by all grpc clients
// and servers that do not have a buffer pool configured via WithBufferPoolV2 or
// BufferPoolV2. It also changes the buffer pool used by the proto codec, which
// can't be changed otherwise. The provided buffer pool must be non-nil. The
// default value is mem.DefaultBufferPoolV2.
//
// NOTE: this function must only be called during initialization time (i.e. in
// an init() function), and is not thread-safe. The last caller wins.
func SetDefaultBufferPoolV2(bufferPool mem.BufferPoolV2) {
	internal.SetDefaultBufferPool.(func(mem.BufferPoolV2))(bufferPool)
}

// SetDefaultBufferPool is like SetDefaultBufferPoolV2, but it accepts a
// mem.BufferPool.
//
// Deprecated: Use SetDefaultBufferPoolV2 instead. See
// https://github.com/grpc/grpc-go/issues/8790.
func SetDefaultBufferPool(bufferPool mem.BufferPool) {
	toV2 := internal.BufferPoolV2FromV1.(func(mem.BufferPool) mem.BufferPoolV2)
	SetDefaultBufferPoolV2(toV2(bufferPool))
}

// WithBufferPoolV2 returns a grpc.DialOption that configures the use of bufferPool
// for parsing incoming messages on a grpc.ClientConn, and for temporary buffers
// when marshaling outgoing messages. By default, mem.DefaultBufferPoolV2 is used,
// and this option only exists to provide alternative buffer pool implementations
// to the client, such as more optimized size allocations etc. However, the
// default buffer pool is already tuned to account for many different use-cases.
//
// Note: The following options will interfere with the buffer pool because they
// require a fully materialized buffer instead of a sequence of buffers:
// EnableTracing, and binary logging. In such cases, materializing the buffer
// will generate a lot of garbage, reducing the overall benefit from using a
// pool.
func WithBufferPoolV2(bufferPool mem.BufferPoolV2) grpc.DialOption {
	return internal.WithBufferPool.(func(mem.BufferPoolV2) grpc.DialOption)(bufferPool)
}

// WithBufferPool is like WithBufferPoolV2, but it accepts a mem.BufferPool.
//
// Deprecated: Use WithBufferPoolV2 instead. See
// https://github.com/grpc/grpc-go/issues/8790.
func WithBufferPool(bufferPool mem.BufferPool) grpc.DialOption {
	toV2 := internal.BufferPoolV2FromV1.(func(mem.BufferPool) mem.BufferPoolV2)
	return WithBufferPoolV2(toV2(bufferPool))
}

// BufferPoolV2 returns a grpc.ServerOption that configures the server to use the
// provided buffer pool for parsing incoming messages and for temporary buffers
// when marshaling outgoing messages. By default, mem.DefaultBufferPoolV2 is used,
// and this option only exists to provide alternative buffer pool implementations
// to the server, such as more optimized size allocations etc. However, the
// default buffer pool is already tuned to account for many different use-cases.
//
// Note: The following options will interfere with the buffer pool because they
// require a fully materialized buffer instead of a sequence of buffers:
// EnableTracing, and binary logging. In such cases, materializing the buffer
// will generate a lot of garbage, reducing the overall benefit from using a
// pool.
func BufferPoolV2(bufferPool mem.BufferPoolV2) grpc.ServerOption {
	return internal.BufferPool.(func(mem.BufferPoolV2) grpc.ServerOption)(bufferPool)
}

// BufferPool is like BufferPoolV2, but it accepts a mem.BufferPool.
//
// Deprecated: Use BufferPoolV2 instead. See
// https://github.com/grpc/grpc-go/issues/8790.
func BufferPool(bufferPool mem.BufferPool) grpc.ServerOption {
	toV2 := internal.BufferPoolV2FromV1.(func(mem.BufferPool) mem.BufferPoolV2)
	return BufferPoolV2(toV2(bufferPool))
}

// AcceptCompressors returns a CallOption that limits the values
// advertised in the grpc-accept-encoding header for the provided RPC. The
// supplied names must correspond to compressors registered via
// encoding.RegisterCompressor. Passing no names advertises "identity" (no
// compression) only.
func AcceptCompressors(names ...string) grpc.CallOption {
	return internal.AcceptCompressors.(func(...string) grpc.CallOption)(names...)
}
