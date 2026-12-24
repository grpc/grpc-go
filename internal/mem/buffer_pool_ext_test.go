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

package mem_test

import (
	"testing"
	"unsafe"

	"google.golang.org/grpc/internal/grpctest"
	"google.golang.org/grpc/internal/mem"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

// marker is the byte written to buffers before they are returned to a pool,
// to detect whether a reused buffer was cleared.
const marker = 0xAA

// TestSimpleBufferPool_Clears verifies that reused buffers are cleared when
// they are fetched using Get, and are not cleared when they are fetched using
// GetUninitialized.
func (s) TestSimpleBufferPool_Clears(t *testing.T) {
	const bufferSize = 8
	getters := []struct {
		name        string
		get         func(pool *mem.SimpleBufferPool, size int) *[]byte
		wantCleared bool
	}{
		{
			name:        "Get",
			get:         func(pool *mem.SimpleBufferPool, size int) *[]byte { return pool.Get(size) },
			wantCleared: true,
		},
		{
			name:        "GetUninitialized",
			get:         func(pool *mem.SimpleBufferPool, size int) *[]byte { return pool.GetUninitialized(size) },
			wantCleared: false,
		},
	}

	for _, getter := range getters {
		t.Run(getter.name, func(t *testing.T) {
			pool := &mem.SimpleBufferPool{}

			for {
				buf1 := pool.Get(bufferSize)
				// Mark the buffer with data.
				for i := range *buf1 {
					(*buf1)[i] = marker
				}
				pool.Put(buf1)

				buf2 := getter.get(pool, bufferSize)
				if got, want := len(*buf2), bufferSize; got != want {
					t.Fatalf("Buffer length = %d, want %d", got, want)
				}
				// Check if we got the same underlying array. This test is
				// only relevant if a buffer is reused, otherwise try again.
				// Buffers may not be reused if a GC cycle runs between putting
				// the buffer back in the pool and getting a new one.
				if unsafe.SliceData(*buf1) != unsafe.SliceData(*buf2) {
					pool.Put(buf2)
					continue
				}

				wantByte := byte(marker)
				if getter.wantCleared {
					wantByte = 0
				}
				for i, b := range *buf2 {
					if b != wantByte {
						t.Fatalf("Reused buffer has byte %#x at index %d, want %#x (wantCleared = %t)", b, i, wantByte, getter.wantCleared)
					}
				}
				pool.Put(buf2)
				break
			}
		})
	}
}

// uninitializedOnlyPool is a buffer pool that implements only
// GetUninitialized. It returns buffers that are filled with marker up to their
// capacity, which is larger than the requested length. It records the number
// of calls to GetUninitialized.
type uninitializedOnlyPool struct {
	uninitializedGets int
}

func (p *uninitializedOnlyPool) GetUninitialized(length int) *[]byte {
	p.uninitializedGets++
	b := make([]byte, 2*length)
	for i := range b {
		b[i] = marker
	}
	b = b[:length]
	return &b
}

func (p *uninitializedOnlyPool) Put(*[]byte) {}

// getPool is a buffer pool that also implements Get, which returns cleared
// buffers. It records the number of calls to Get.
type getPool struct {
	uninitializedOnlyPool
	gets int
}

func (p *getPool) Get(length int) *[]byte {
	p.gets++
	b := make([]byte, length)
	return &b
}

// TestGetZeroed_PoolWithGet verifies that GetZeroed fetches the buffer using
// Get when the pool has such a method, so that the pool decides whether the
// buffer needs to be cleared.
func (s) TestGetZeroed_PoolWithGet(t *testing.T) {
	const bufferSize = 16
	pool := &getPool{}
	buf := mem.GetZeroed(pool, bufferSize)
	if got := len(*buf); got != bufferSize {
		t.Errorf("GetZeroed(%d) returned buffer of length %d", bufferSize, got)
	}
	for i, b := range (*buf)[:cap(*buf)] {
		if b != 0 {
			t.Errorf("GetZeroed(%d) returned buffer with byte %#x at index %d, want 0", bufferSize, b, i)
			break
		}
	}
	if pool.gets != 1 || pool.uninitializedGets != 0 {
		t.Errorf("Pool received %d calls to Get and %d calls to GetUninitialized, want 1 and 0", pool.gets, pool.uninitializedGets)
	}
}

// TestGetZeroed_PoolWithoutGet verifies that GetZeroed clears the buffer up to
// its capacity when the pool implements only GetUninitialized.
func (s) TestGetZeroed_PoolWithoutGet(t *testing.T) {
	const bufferSize = 16
	pool := &uninitializedOnlyPool{}
	buf := mem.GetZeroed(pool, bufferSize)
	if got := len(*buf); got != bufferSize {
		t.Errorf("GetZeroed(%d) returned buffer of length %d", bufferSize, got)
	}
	for i, b := range (*buf)[:cap(*buf)] {
		if b != 0 {
			t.Errorf("GetZeroed(%d) returned buffer with byte %#x at index %d, want 0", bufferSize, b, i)
			break
		}
	}
	if pool.uninitializedGets != 1 {
		t.Errorf("Pool received %d calls to GetUninitialized, want 1", pool.uninitializedGets)
	}
}
