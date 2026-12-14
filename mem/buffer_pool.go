/*
 *
 * Copyright 2024 gRPC authors.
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

package mem

import (
	"fmt"

	"google.golang.org/grpc/internal"
	imem "google.golang.org/grpc/internal/mem"
)

var (
	_ BufferPool = NopBufferPool{}
	_ BufferPool = (*TieredBufferPool)(nil)
	_ BufferPool = (*BinaryTieredBufferPool)(nil)
)

// BufferPool is a pool of buffers that can be shared and reused, resulting in
// decreased memory allocation.
type BufferPool interface {
	// Get returns a buffer with specified length from the pool.
	Get(length int) *[]byte

	// Put returns a buffer to the pool.
	//
	// The provided pointer must hold a prefix of the buffer obtained via
	// BufferPool.Get to ensure the buffer's entire capacity can be re-used.
	Put(*[]byte)
}

const (
	// defaultBufferPoolMaxSize is the maximum size of a buffer pooled by the
	// default buffer pool (2MiB + 8KiB). The extra 8KiB of headroom keeps
	// payloads slightly larger than 2MiB poolable. The fallback pool rounds
	// allocations up to a multiple of the 4KiB page size, so this value must
	// remain a multiple of 4KiB so that every buffer handed out for a request
	// within the limit can be returned to the pool on Put.
	defaultBufferPoolMaxSize = 2<<20 + 8<<10
)

var (
	defaultBufferPoolSizeExponents = []uint8{
		8,
		12, // Go page size, 4KB
		14, // 16KB (max HTTP/2 frame size used by gRPC)
		15, // 32KB (default buffer size for io.Copy)
		// A tier at every power of 2 between 32KB and 1MB ensures that requests
		// in this range get a buffer that is at most twice the requested size.
		16, // 64KB
		17, // 128KB
		18, // 256KB
		19, // 512KB
		20, // 1MB
	}
	defaultBufferPool BufferPool
)

func init() {
	pool, err := NewBinaryTieredBufferPool(defaultBufferPoolSizeExponents...)
	if err != nil {
		panic(fmt.Sprintf("Failed to create default buffer pool: %v", err))
	}
	defaultBufferPool = imem.NewMaxSizeBufferPool(pool, defaultBufferPoolMaxSize)

	internal.SetDefaultBufferPool = func(pool BufferPool) {
		defaultBufferPool = pool
	}
}

// DefaultBufferPool returns the current default buffer pool. It is a BufferPool
// created with NewBufferPool that uses a set of default sizes optimized for
// expected workflows.
//
// Very large buffers may not be pooled.
func DefaultBufferPool() BufferPool {
	return defaultBufferPool
}

// NewTieredBufferPool returns a new [TieredBufferPool] that uses multiple
// underlying pools of the given pool sizes.
func NewTieredBufferPool(poolSizes ...int) *TieredBufferPool {
	return &TieredBufferPool{pool: imem.NewTieredBufferPool(poolSizes...)}
}

// TieredBufferPool is a BufferPool implementation that uses multiple tiers of
// underlying pools for different buffer sizes. It must be created using
// NewTieredBufferPool; the zero value is not usable.
type TieredBufferPool struct {
	pool *imem.TieredBufferPool
}

// GetUninitialized returns a buffer with the specified length from the pool.
// The contents of the buffer, up to its capacity, are unspecified and may
// contain data from previous users of the buffer. Callers must write every byte
// that they later read or expose to others.
func (p *TieredBufferPool) GetUninitialized(length int) *[]byte {
	return p.pool.GetUninitialized(length)
}

// Get implements BufferPool.
func (p *TieredBufferPool) Get(length int) *[]byte {
	return p.pool.Get(length)
}

// Put implements BufferPool.
func (p *TieredBufferPool) Put(buf *[]byte) {
	p.pool.Put(buf)
}

// NewBinaryTieredBufferPool returns a new [BinaryTieredBufferPool] backed by
// multiple sub-pools. This structure enables O(1) lookup time for Get and Put
// operations.
//
// The arguments provided are the exponents for the buffer capacities (powers
// of 2), not the raw byte sizes. For example, to create a pool of 16KB buffers
// (2^14 bytes), pass 14 as the argument.
//
// It returns an error if any exponent is larger than bits.UintSize-2 (62 on
// 64-bit platforms, 30 on 32-bit platforms), since buffers of that size cannot
// be allocated.
func NewBinaryTieredBufferPool(powerOfTwoExponents ...uint8) (*BinaryTieredBufferPool, error) {
	p, err := imem.NewBinaryTieredBufferPool(powerOfTwoExponents...)
	if err != nil {
		return nil, err
	}
	return &BinaryTieredBufferPool{pool: p}, nil
}

// BinaryTieredBufferPool is a BufferPool implementation backed by sub-pools
// whose buffer capacities are powers of two. It must be created using
// NewBinaryTieredBufferPool; the zero value is not usable.
type BinaryTieredBufferPool struct {
	pool *imem.BinaryTieredBufferPool
}

// GetUninitialized returns a buffer with the specified length from the pool.
// The contents of the buffer, up to its capacity, are unspecified and may
// contain data from previous users of the buffer. Callers must write every byte
// that they later read or expose to others.
func (p *BinaryTieredBufferPool) GetUninitialized(length int) *[]byte {
	return p.pool.GetUninitialized(length)
}

// Get implements BufferPool.
func (p *BinaryTieredBufferPool) Get(length int) *[]byte {
	return p.pool.Get(length)
}

// Put implements BufferPool.
func (p *BinaryTieredBufferPool) Put(buf *[]byte) {
	p.pool.Put(buf)
}

// NopBufferPool is a buffer pool that returns new buffers without pooling.
type NopBufferPool struct{}

// GetUninitialized returns a newly allocated buffer with the specified length.
// Since the buffer is always newly allocated, its contents are zeroed.
func (NopBufferPool) GetUninitialized(length int) *[]byte {
	return imem.NopBufferPool{}.GetUninitialized(length)
}

// Get implements BufferPool.
func (NopBufferPool) Get(length int) *[]byte {
	return imem.NopBufferPool{}.Get(length)
}

// Put implements BufferPool.
func (NopBufferPool) Put(*[]byte) {}
