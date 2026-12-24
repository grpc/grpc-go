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

// Package mem provides utilities that facilitate memory reuse in byte slices
// that are used as buffers.
package mem

import (
	"sync"

	"google.golang.org/grpc/internal"
)

const (
	goPageSize = 4 * 1024 // 4KiB. N.B. this must be a power of 2.
)

var (
	// BufferPoolingThreshold is the minimum size of a buffer that can be pooled.
	// This is used to determine whether to pool buffers or allocate them directly.
	BufferPoolingThreshold = 1 << 10
)

func init() {
	internal.SetBufferPoolingThresholdForTesting = func(threshold int) {
		BufferPoolingThreshold = threshold
	}
}

// bufferPoolV2 is a copy of the public mem.BufferPoolV2 interface used to
// avoid circular dependencies.
type bufferPoolV2 interface {
	// GetUninitialized returns a buffer with the specified length from the
	// pool. The contents of the buffer, up to its capacity, are unspecified
	// and may contain data from previous users of the buffer.
	GetUninitialized(length int) *[]byte

	// Put returns a buffer to the pool.
	//
	// The provided pointer must hold a prefix of the buffer obtained via
	// GetUninitialized to ensure the buffer's entire capacity can be re-used.
	Put(*[]byte)
}

// GetZeroed returns a buffer of the given length from the pool, with its
// contents cleared up to its capacity.
func GetZeroed(pool bufferPoolV2, length int) *[]byte {
	// Pools that also have a Get method (the pools in gRPC and adapted V1
	// pools) are asked for a cleared buffer directly. They can skip clearing
	// newly allocated buffers.
	if p, ok := pool.(interface{ Get(int) *[]byte }); ok {
		return p.Get(length)
	}
	// A pool that implements only GetUninitialized can't tell us whether the
	// buffer is newly allocated, so a new buffer is cleared a second time.
	buf := pool.GetUninitialized(length)
	clear((*buf)[:cap(*buf)])
	return buf
}

// SimpleBufferPool is an implementation of the mem.BufferPool interface that
// attempts to pool buffers with a sync.Pool. When Get is invoked, it tries to
// acquire a buffer from the pool but if that buffer is too small, it returns it
// to the pool and creates a new one.
//
// The zero value is ready to use.
type SimpleBufferPool struct {
	pool sync.Pool
}

// Get returns a buffer with specified length from the pool, with its
// contents zeroed.
func (p *SimpleBufferPool) Get(size int) *[]byte {
	return p.get(size, true)
}

// GetUninitialized returns a buffer with specified length from the pool. The
// contents of the buffer are unspecified.
//
// The returned buffer may be returned to the pool via Put.
func (p *SimpleBufferPool) GetUninitialized(size int) *[]byte {
	return p.get(size, false)
}

func (p *SimpleBufferPool) get(size int, zero bool) *[]byte {
	bs, ok := p.pool.Get().(*[]byte)
	if ok && cap(*bs) >= size {
		if zero {
			clear((*bs)[:cap(*bs)])
		}
		*bs = (*bs)[:size]
		return bs
	}

	// A buffer was pulled from the pool, but it is too small. Put it back in
	// the pool and create one large enough.
	if ok {
		p.pool.Put(bs)
	}

	// If we're going to allocate, round up to the nearest page. This way if
	// requests frequently arrive with small variation we don't allocate
	// repeatedly if we get unlucky and they increase over time. By default we
	// only allocate here if size > 1MiB. Because goPageSize is a power of 2, we
	// can round up efficiently.
	allocSize := (size + goPageSize - 1) & ^(goPageSize - 1)

	b := make([]byte, size, allocSize)
	return &b
}

// Put returns a buffer to the pool.
//
// The provided pointer must hold a prefix of the buffer obtained from the pool
// via Get or GetUninitialized to ensure the buffer's entire capacity can be
// re-used.
func (p *SimpleBufferPool) Put(buf *[]byte) {
	p.pool.Put(buf)
}
