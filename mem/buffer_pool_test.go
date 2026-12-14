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

package mem_test

import (
	"bytes"
	"fmt"
	"testing"
	"unsafe"

	"google.golang.org/grpc/mem"
)

func (s) TestBufferPool(t *testing.T) {
	var poolSizes = []int{4, 8, 16, 32}
	pools := []mem.BufferPool{
		mem.NopBufferPool{},
		mem.NewTieredBufferPool(poolSizes...),
	}

	testSizes := append([]int{1}, poolSizes...)
	testSizes = append(testSizes, 64)

	for _, p := range pools {
		for _, l := range testSizes {
			bs := p.Get(l)
			if len(*bs) != l {
				t.Fatalf("Get(%d) returned buffer of length %d, want %d", l, len(*bs), l)
			}

			p.Put(bs)
		}
	}
}

func (s) TestBufferPoolClears(t *testing.T) {
	const poolSize = 4
	pool := mem.NewTieredBufferPool(poolSize)
	tests := []struct {
		name       string
		bufferSize int
	}{
		{
			name:       "sized_buffer_pool",
			bufferSize: poolSize,
		},
		{
			name:       "simple_buffer_pool",
			bufferSize: poolSize + 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for {
				buf1 := pool.Get(tc.bufferSize)
				copy(*buf1, "1234")
				pool.Put(buf1)

				buf2 := pool.Get(tc.bufferSize)
				if unsafe.SliceData(*buf1) != unsafe.SliceData(*buf2) {
					pool.Put(buf2)
					// This test is only relevant if a buffer is reused, otherwise try again. This
					// can happen if a GC pause happens between putting the buffer back in the pool
					// and getting a new one.
					continue
				}

				if !bytes.Equal(*buf1, make([]byte, tc.bufferSize)) {
					t.Fatalf("buffer not cleared")
				}
				break
			}
		})
	}
}

func (s) TestBufferPoolIgnoresShortBuffers(t *testing.T) {
	pool := mem.NewTieredBufferPool(10, 20)
	buf := pool.Get(1)
	if cap(*buf) != 10 {
		t.Fatalf("Get(1) returned buffer with capacity: %d, want 10", cap(*buf))
	}

	// Insert a short buffer into the pool, which is currently empty.
	short := make([]byte, 1)
	pool.Put(&short)
	// Then immediately request a buffer that would be pulled from the pool where the
	// short buffer would have been returned. If the short buffer is pulled from the
	// pool, it could cause a panic.
	pool.Get(10)
}

func TestBinaryBufferPool(t *testing.T) {
	poolSizes := []uint8{0, 2, 3, 4, 2, 3, 4} // duplicates will be ignored.

	testCases := []struct {
		requestSize  int
		wantCapacity int
	}{
		{requestSize: 0, wantCapacity: 0},
		{requestSize: 1, wantCapacity: 1},
		{requestSize: 2, wantCapacity: 4},
		{requestSize: 3, wantCapacity: 4},
		{requestSize: 4, wantCapacity: 4},
		{requestSize: 5, wantCapacity: 8},
		{requestSize: 6, wantCapacity: 8},
		{requestSize: 7, wantCapacity: 8},
		{requestSize: 8, wantCapacity: 8},
		{requestSize: 9, wantCapacity: 16},
		{requestSize: 15, wantCapacity: 16},
		{requestSize: 16, wantCapacity: 16},
		{requestSize: 17, wantCapacity: 4096}, // fallback pool returns sizes in multiples of 4096.
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("requestSize=%d", tc.requestSize), func(t *testing.T) {
			pool, err := mem.NewBinaryTieredBufferPool(poolSizes...)
			if err != nil {
				t.Fatalf("Failed to create buffer pool: %v", err)
			}
			buf := pool.Get(tc.requestSize)
			if cap(*buf) != tc.wantCapacity {
				t.Errorf("Get(%d) returned buffer with capacity: %d, want %d", tc.requestSize, cap(*buf), tc.wantCapacity)
			}
			if len(*buf) != tc.requestSize {
				t.Errorf("Get(%d) returned buffer with length: %d, want %d", tc.requestSize, len(*buf), tc.requestSize)
			}
			pool.Put(buf)
		})
	}
}

// Tests that NewBinaryTieredBufferPool returns an error and a nil pool when
// given an exponent that is too large to allocate.
func (s) TestBinaryBufferPool_ExponentTooLarge(t *testing.T) {
	// 63 is out of range on both 32-bit and 64-bit platforms, since the
	// largest supported exponent is bits.UintSize-2.
	const exponent = 63
	pool, err := mem.NewBinaryTieredBufferPool(exponent)
	if err == nil {
		t.Fatalf("NewBinaryTieredBufferPool(%d) succeeded, want error", exponent)
	}
	if pool != nil {
		t.Errorf("NewBinaryTieredBufferPool(%d) returned pool %p, want nil", exponent, pool)
	}
}

// Tests that the default buffer pool serves requests between 32KiB and 1MiB
// with a buffer that is at most twice the requested size. The check is on the
// ratio of capacity to requested size rather than on exact tier sizes, so that
// adding or adjusting tiers does not require changing this test.
func (s) TestDefaultBufferPool_CapacityAtMostTwiceRequestSize(t *testing.T) {
	pool := mem.DefaultBufferPool()

	// Sizes just above a power of 2 are the worst case for a pool with
	// power-of-2 tiers, since they are rounded up to the next tier.
	for exp := 15; exp < 20; exp++ {
		requestSize := 1<<exp + 1
		t.Run(fmt.Sprintf("requestSize=%d", requestSize), func(t *testing.T) {
			buf := pool.Get(requestSize)
			defer pool.Put(buf)
			if got := len(*buf); got != requestSize {
				t.Errorf("Get(%d) returned buffer with length %d, want %d", requestSize, got, requestSize)
			}
			if got, maxCap := cap(*buf), 2*requestSize; got > maxCap {
				t.Errorf("Get(%d) returned buffer with capacity %d, want <= %d", requestSize, got, maxCap)
			}
		})
	}
}

// Tests that the default buffer pool does not pool very large buffers. The
// size used is well above the default pool's limit so that small adjustments
// to the limit do not require changing this test.
func (s) TestDefaultBufferPool_VeryLargeBuffersNotPooled(t *testing.T) {
	const largeSize = 3<<20 + 1
	pool := mem.DefaultBufferPool()

	buf1 := pool.Get(largeSize)
	if got := cap(*buf1); got != largeSize {
		t.Fatalf("Get(%d) returned buffer with capacity %d, want %d", largeSize, got, largeSize)
	}

	pool.Put(buf1)
	buf2 := pool.Get(largeSize)
	defer pool.Put(buf2)
	if unsafe.SliceData(*buf2) == unsafe.SliceData(*buf1) {
		t.Fatalf("Get(%d) reused a discarded buffer", largeSize)
	}
}

// Tests that the concrete buffer pools in the mem package return buffers of the
// requested length from GetUninitialized.
func (s) TestBufferPool_GetUninitialized(t *testing.T) {
	// TODO: i/8790 - Remove this interface and use mem.BufferPoolV2 once it is
	// added.
	type uninitializedPool interface {
		mem.BufferPool
		GetUninitialized(length int) *[]byte
	}
	var poolSizes = []int{4, 8, 16, 32}
	binaryPool, err := mem.NewBinaryTieredBufferPool(2, 3, 4, 5)
	if err != nil {
		t.Fatalf("NewBinaryTieredBufferPool() failed: %v", err)
	}
	pools := []uninitializedPool{
		mem.NopBufferPool{},
		mem.NewTieredBufferPool(poolSizes...),
		binaryPool,
	}

	testSizes := append([]int{1}, poolSizes...)
	testSizes = append(testSizes, 64)

	for _, p := range pools {
		for _, l := range testSizes {
			bs := p.GetUninitialized(l)
			if len(*bs) != l {
				t.Fatalf("%T.GetUninitialized(%d) returned buffer of length %d, want %d", p, l, len(*bs), l)
			}
			p.Put(bs)
		}
	}
}

// Tests that the concrete buffer pools in the mem package don't clear reused
// buffers fetched using GetUninitialized, and do clear the ones fetched using
// Get.
func (s) TestBufferPool_GetUninitializedDoesNotClear(t *testing.T) {
	// TODO: i/8790 - Embed mem.BufferPoolV2 once it is added, and remove this
	// interface once mem.BufferPool is removed.
	type dualPool interface {
		mem.BufferPool
		GetUninitialized(length int) *[]byte
	}
	newBinaryTiered := func(t *testing.T) dualPool {
		pool, err := mem.NewBinaryTieredBufferPool(3) // 8 bytes
		if err != nil {
			t.Fatalf("NewBinaryTieredBufferPool() failed: %v", err)
		}
		return pool
	}
	newTiered := func(*testing.T) dualPool {
		return mem.NewTieredBufferPool(8)
	}
	poolConfigs := []struct {
		name       string
		factory    func(*testing.T) dualPool
		bufferSize int
	}{
		{name: "binary_tiered_sized", factory: newBinaryTiered, bufferSize: 8},
		{name: "binary_tiered_fallback", factory: newBinaryTiered, bufferSize: 10},
		{name: "tiered_sized", factory: newTiered, bufferSize: 8},
		{name: "tiered_fallback", factory: newTiered, bufferSize: 10},
	}
	getters := []struct {
		name        string
		get         func(p dualPool, size int) *[]byte
		wantCleared bool
	}{
		{
			name:        "Get",
			get:         func(p dualPool, size int) *[]byte { return p.Get(size) },
			wantCleared: true,
		},
		{
			name:        "GetUninitialized",
			get:         func(p dualPool, size int) *[]byte { return p.GetUninitialized(size) },
			wantCleared: false,
		},
	}
	const dirtyByte = 0xAA

	for _, tc := range poolConfigs {
		for _, getter := range getters {
			t.Run(tc.name+"/"+getter.name, func(t *testing.T) {
				pool := tc.factory(t)

				for {
					buf1 := pool.GetUninitialized(tc.bufferSize)
					for i := range *buf1 {
						(*buf1)[i] = dirtyByte
					}
					pool.Put(buf1)

					buf2 := getter.get(pool, tc.bufferSize)
					if got, want := len(*buf2), tc.bufferSize; got != want {
						t.Fatalf("Buffer length = %d, want %d", got, want)
					}
					// This test is only relevant if the buffer is reused,
					// otherwise try again. Buffers may not be reused if a GC
					// cycle runs between putting the buffer back in the pool
					// and getting a new one.
					if unsafe.SliceData(*buf1) != unsafe.SliceData(*buf2) {
						pool.Put(buf2)
						continue
					}

					wantByte := byte(dirtyByte)
					if getter.wantCleared {
						wantByte = 0
					}
					for i, b := range *buf2 {
						if b != wantByte {
							t.Fatalf("Reused buffer has byte %#x at index %d, want %#x", b, i, wantByte)
						}
					}
					pool.Put(buf2)
					break
				}
			})
		}
	}
}
