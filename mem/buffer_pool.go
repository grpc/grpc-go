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
	"math/bits"
	"slices"
	"sort"
	"sync"

	"google.golang.org/grpc/internal"
	imem "google.golang.org/grpc/internal/mem"
)

var uintSize = bits.UintSize // use a variable for mocking during tests.

// dualBufferPool is a buffer pool that can hand out both cleared and
// uninitialized buffers. It is implemented by all the concrete pools in this
// package and internal/mem.
//
// TODO: i/8790 - Remove this interface once BufferPool is removed.
type dualBufferPool interface {
	BufferPool
	BufferPoolV2
}

var (
	_ dualBufferPool = NopBufferPool{}
	_ dualBufferPool = (*TieredBufferPool)(nil)
	_ dualBufferPool = (*BinaryTieredBufferPool)(nil)
	_ dualBufferPool = (*sizedBufferPool)(nil)
	_ dualBufferPool = (*maxSizeBufferPool)(nil)
	_ dualBufferPool = (*imem.SimpleBufferPool)(nil)
)

// BufferPoolV2 is a pool of buffers that can be shared and reused, resulting
// in decreased memory allocation.
type BufferPoolV2 interface {
	// GetUninitialized returns a buffer with the specified length from the
	// pool. The contents of the buffer, up to its capacity, are unspecified
	// and may contain data from previous users of the buffer. Callers must
	// write every byte that they later read or expose to others.
	GetUninitialized(length int) *[]byte

	// Put returns a buffer to the pool.
	//
	// The provided pointer must hold a prefix of the buffer obtained via
	// GetUninitialized to ensure the buffer's entire capacity can be re-used.
	Put(*[]byte)
}

// BufferPool is a pool of buffers that can be shared and reused, resulting in
// decreased memory allocation.
//
// Deprecated: Use BufferPoolV2 instead. BufferPool will be removed in a
// future release. See https://github.com/grpc/grpc-go/issues/8790.
type BufferPool interface {
	// Get returns a buffer with specified length from the pool.
	Get(length int) *[]byte

	// Put returns a buffer to the pool.
	//
	// The provided pointer must hold a prefix of the buffer obtained from the
	// pool to ensure the buffer's entire capacity can be re-used.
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
	// defaultBufferPoolV2 is the current default buffer pool.
	defaultBufferPoolV2 BufferPoolV2
	// defaultBufferPoolV1 is defaultBufferPoolV2 as a BufferPool. It is
	// computed when the default pool is set, so that DefaultBufferPool doesn't
	// need to allocate an adapter on every call.
	defaultBufferPoolV1 BufferPool
)

func init() {
	pool, err := NewBinaryTieredBufferPool(defaultBufferPoolSizeExponents...)
	if err != nil {
		panic(fmt.Sprintf("Failed to create default buffer pool: %v", err))
	}
	setDefaultBufferPool(newMaxSizeBufferPool(pool, defaultBufferPoolMaxSize))

	internal.SetDefaultBufferPool = setDefaultBufferPool
}

func setDefaultBufferPool(pool BufferPoolV2) {
	defaultBufferPoolV2 = pool
	defaultBufferPoolV1 = toV1(pool)
}

// DefaultBufferPoolV2 returns the current default buffer pool. Unless it was
// replaced, it is a pool that uses a set of default sizes optimized for
// expected workflows.
//
// Very large buffers may not be pooled.
func DefaultBufferPoolV2() BufferPoolV2 {
	return defaultBufferPoolV2
}

// DefaultBufferPool returns the current default buffer pool as a BufferPool.
// If the default buffer pool implements only BufferPoolV2, the returned pool
// clears the buffers it fetches from it.
//
// Deprecated: Use DefaultBufferPoolV2 instead. See
// https://github.com/grpc/grpc-go/issues/8790.
func DefaultBufferPool() BufferPool {
	return defaultBufferPoolV1
}

// sizedBufferPool is a BufferPool implementation that is optimized for specific
// buffer sizes. For example, HTTP/2 frames within gRPC have a default max size
// of 16kb and a sizedBufferPool can be configured to only return buffers with a
// capacity of 16kb. Note that however it does not support returning larger
// buffers and in fact panics if such a buffer is requested. Because of this,
// this BufferPool implementation is not meant to be used on its own and rather
// is intended to be embedded in a TieredBufferPool such that Get is only
// invoked when the required size is smaller than or equal to defaultSize.
type sizedBufferPool struct {
	pool        sync.Pool
	defaultSize int
}

func (p *sizedBufferPool) Get(size int) *[]byte {
	return p.get(size, true)
}

func (p *sizedBufferPool) GetUninitialized(size int) *[]byte {
	return p.get(size, false)
}

func (p *sizedBufferPool) get(size int, zero bool) *[]byte {
	buf, ok := p.pool.Get().(*[]byte)
	if !ok {
		buf := make([]byte, size, p.defaultSize)
		return &buf
	}
	b := *buf
	if zero {
		clear(b[:cap(b)])
	}
	*buf = b[:size]
	return buf
}

func (p *sizedBufferPool) Put(buf *[]byte) {
	if cap(*buf) < p.defaultSize {
		// Ignore buffers that are too small to fit in the pool. Otherwise, when
		// Get is called it will panic as it tries to index outside the bounds
		// of the buffer.
		return
	}
	p.pool.Put(buf)
}

func newSizedBufferPool(size int) *sizedBufferPool {
	return &sizedBufferPool{
		defaultSize: size,
	}
}

// NewTieredBufferPool returns a new [TieredBufferPool] that uses multiple
// underlying pools of the given pool sizes.
func NewTieredBufferPool(poolSizes ...int) *TieredBufferPool {
	sort.Ints(poolSizes)
	pools := make([]*sizedBufferPool, len(poolSizes))
	for i, s := range poolSizes {
		pools[i] = newSizedBufferPool(s)
	}
	return &TieredBufferPool{
		sizedPools: pools,
	}
}

// TieredBufferPool is a BufferPoolV2 implementation that uses multiple tiers
// of underlying pools for different buffer sizes. It must be created using
// NewTieredBufferPool; the zero value is not usable.
type TieredBufferPool struct {
	sizedPools   []*sizedBufferPool
	fallbackPool imem.SimpleBufferPool
}

// GetUninitialized implements BufferPoolV2.
func (p *TieredBufferPool) GetUninitialized(length int) *[]byte {
	return p.getPool(length).GetUninitialized(length)
}

// Get implements BufferPool. The returned buffer's contents are zeroed.
//
// Deprecated: Use GetUninitialized instead, and clear the buffer if its
// contents are read before being written. Get will be removed in a future
// release. See https://github.com/grpc/grpc-go/issues/8790.
func (p *TieredBufferPool) Get(length int) *[]byte {
	return p.getPool(length).Get(length)
}

// Put implements BufferPoolV2.
func (p *TieredBufferPool) Put(buf *[]byte) {
	p.getPool(cap(*buf)).Put(buf)
}

func (p *TieredBufferPool) getPool(size int) dualBufferPool {
	poolIdx := sort.Search(len(p.sizedPools), func(i int) bool {
		return p.sizedPools[i].defaultSize >= size
	})

	if poolIdx == len(p.sizedPools) {
		return &p.fallbackPool
	}

	return p.sizedPools[poolIdx]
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
	slices.Sort(powerOfTwoExponents)
	powerOfTwoExponents = slices.Compact(powerOfTwoExponents)

	// Determine the maximum exponent we need to support. This depends on the
	// word size (32-bit vs 64-bit).
	maxExponent := uintSize - 2
	indexOfNextLargestBit := slices.Repeat([]int{-1}, maxExponent+1)
	indexOfPreviousLargestBit := slices.Repeat([]int{-1}, maxExponent+1)

	maxTier := 0
	pools := make([]*sizedBufferPool, 0, len(powerOfTwoExponents))

	for i, exp := range powerOfTwoExponents {
		// Allocating slices of size > 2^maxExponent isn't possible on
		// maxExponent-bit machines.
		if int(exp) > maxExponent {
			return nil, fmt.Errorf("mem: allocating slice of size 2^%d is not possible", exp)
		}
		tierSize := 1 << exp
		pools = append(pools, newSizedBufferPool(tierSize))
		maxTier = max(maxTier, tierSize)

		// Map the exact power of 2 to this pool index.
		indexOfNextLargestBit[exp] = i
		indexOfPreviousLargestBit[exp] = i
	}

	// Fill gaps for Get() (Next Largest)
	// We iterate backwards. If current is empty, take the value from the right (larger).
	for i := maxExponent - 1; i >= 0; i-- {
		if indexOfNextLargestBit[i] == -1 {
			indexOfNextLargestBit[i] = indexOfNextLargestBit[i+1]
		}
	}

	// Fill gaps for Put() (Previous Largest)
	// We iterate forwards. If current is empty, take the value from the left (smaller).
	for i := 1; i <= maxExponent; i++ {
		if indexOfPreviousLargestBit[i] == -1 {
			indexOfPreviousLargestBit[i] = indexOfPreviousLargestBit[i-1]
		}
	}

	return &BinaryTieredBufferPool{
		exponentToNextLargestPoolMap:     indexOfNextLargestBit,
		exponentToPreviousLargestPoolMap: indexOfPreviousLargestBit,
		sizedPools:                       pools,
		maxPoolCap:                       maxTier,
	}, nil
}

// BinaryTieredBufferPool is a BufferPoolV2 implementation backed by sub-pools
// whose buffer capacities are powers of two. It must be created using
// NewBinaryTieredBufferPool; the zero value is not usable.
type BinaryTieredBufferPool struct {
	// exponentToNextLargestPoolMap maps a power-of-two exponent (e.g., 12 for
	// 4KB) to the index of the next largest sizedBufferPool. This is used by
	// Get() to find the smallest pool that can satisfy a request for a given
	// size.
	exponentToNextLargestPoolMap []int
	// exponentToPreviousLargestPoolMap maps a power-of-two exponent to the
	// index of the previous largest sizedBufferPool. This is used by Put()
	// to return a buffer to the most appropriate pool based on its capacity.
	exponentToPreviousLargestPoolMap []int
	sizedPools                       []*sizedBufferPool
	fallbackPool                     imem.SimpleBufferPool
	maxPoolCap                       int // Optimization: Cache max capacity
}

// GetUninitialized implements BufferPoolV2.
func (p *BinaryTieredBufferPool) GetUninitialized(length int) *[]byte {
	return p.poolForGet(length).GetUninitialized(length)
}

// Get implements BufferPool. The returned buffer's contents are zeroed.
//
// Deprecated: Use GetUninitialized instead, and clear the buffer if its
// contents are read before being written. Get will be removed in a future
// release. See https://github.com/grpc/grpc-go/issues/8790.
func (p *BinaryTieredBufferPool) Get(length int) *[]byte {
	return p.poolForGet(length).Get(length)
}

func (p *BinaryTieredBufferPool) poolForGet(size int) dualBufferPool {
	if size == 0 {
		// A zero-length request needs no pooled storage. Routing it to the
		// fallback pool would clear the entire capacity of whatever buffer
		// happens to be pooled there. Match poolForPut, which already
		// discards zero-capacity buffers via NopBufferPool.
		return NopBufferPool{}
	}
	if size > p.maxPoolCap {
		return &p.fallbackPool
	}

	// Calculate the exponent of the smallest power of 2 >= size.
	// We subtract 1 from size to handle exact powers of 2 correctly.
	//
	// Examples:
	// size=16 (0b10000) -> size-1=15 (0b01111) -> bits.Len=4 -> Pool for 2^4
	// size=17 (0b10001) -> size-1=16 (0b10000) -> bits.Len=5 -> Pool for 2^5
	querySize := uint(size - 1)
	poolIdx := p.exponentToNextLargestPoolMap[bits.Len(querySize)]

	return p.sizedPools[poolIdx]
}

// Put implements BufferPoolV2.
func (p *BinaryTieredBufferPool) Put(buf *[]byte) {
	// We pass the capacity of the buffer, and not the size of the buffer here.
	// If we did the latter, all buffers would eventually move to the smallest
	// pool.
	p.poolForPut(cap(*buf)).Put(buf)
}

func (p *BinaryTieredBufferPool) poolForPut(bCap int) BufferPoolV2 {
	if bCap == 0 {
		return NopBufferPool{}
	}
	if bCap > p.maxPoolCap {
		return &p.fallbackPool
	}
	// Find the pool with the largest capacity <= bCap.
	//
	// We calculate the exponent of the largest power of 2 <= bCap.
	// bits.Len(x) returns the minimum number of bits required to represent x;
	// i.e. the number of bits up to and including the most significant bit.
	// Subtracting 1 gives the 0-based index of the most significant bit,
	// which is the exponent of the largest power of 2 <= bCap.
	//
	// Examples:
	// cap=16 (0b10000) -> Len=5 -> 5-1=4 -> 2^4
	// cap=15 (0b01111) -> Len=4 -> 4-1=3 -> 2^3
	largestPowerOfTwo := bits.Len(uint(bCap)) - 1
	poolIdx := p.exponentToPreviousLargestPoolMap[largestPowerOfTwo]
	// The buffer is smaller than the smallest power of 2, discard it.
	if poolIdx == -1 {
		// Buffer is smaller than our smallest pool bucket.
		return NopBufferPool{}
	}
	return p.sizedPools[poolIdx]
}

// NopBufferPool is a buffer pool that returns new buffers without pooling.
type NopBufferPool struct{}

// GetUninitialized implements BufferPoolV2. Since the buffer is always newly
// allocated, its contents are zeroed.
func (NopBufferPool) GetUninitialized(length int) *[]byte {
	b := make([]byte, length)
	return &b
}

// Get implements BufferPool. The returned buffer's contents are zeroed.
//
// Deprecated: Use GetUninitialized instead. Get will be removed in a future
// release. See https://github.com/grpc/grpc-go/issues/8790.
func (NopBufferPool) Get(length int) *[]byte {
	b := make([]byte, length)
	return &b
}

// Put implements BufferPoolV2. It is a no-op.
func (NopBufferPool) Put(*[]byte) {}

// maxSizeBufferPool wraps a buffer pool and enforces a maximum buffer size that
// will be served from or returned to the wrapped pool. Buffers larger than
// maxSize are allocated directly without pooling and discarded on Put.
type maxSizeBufferPool struct {
	pool    dualBufferPool
	maxSize int
}

// newMaxSizeBufferPool returns a maxSizeBufferPool that delegates to pool for
// buffers up to maxSize bytes and uses NopBufferPool for larger buffers.
func newMaxSizeBufferPool(pool dualBufferPool, maxSize int) *maxSizeBufferPool {
	return &maxSizeBufferPool{
		pool:    pool,
		maxSize: maxSize,
	}
}

// Get returns a buffer with specified length from the wrapped pool if length is
// at most maxSize, or allocates a new unpooled buffer otherwise.
func (p *maxSizeBufferPool) Get(length int) *[]byte {
	if length > p.maxSize {
		return NopBufferPool{}.Get(length)
	}
	return p.pool.Get(length)
}

// GetUninitialized is like Get, but the contents of buffers returned from the
// wrapped pool are unspecified.
func (p *maxSizeBufferPool) GetUninitialized(length int) *[]byte {
	if length > p.maxSize {
		return NopBufferPool{}.GetUninitialized(length)
	}
	return p.pool.GetUninitialized(length)
}

// Put returns a buffer to the wrapped pool if its capacity is at most maxSize;
// otherwise the buffer is discarded.
func (p *maxSizeBufferPool) Put(buf *[]byte) {
	if cap(*buf) > p.maxSize {
		return
	}
	p.pool.Put(buf)
}
