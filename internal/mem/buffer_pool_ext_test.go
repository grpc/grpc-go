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

// dualPool is implemented by the buffer pools in the mem package. They can hand
// out both cleared and uninitialized buffers.
type dualPool interface {
	Get(length int) *[]byte
	GetUninitialized(length int) *[]byte
	Put(*[]byte)
}

// marker is the byte written to buffers before they are returned to a pool,
// to detect whether a reused buffer was cleared.
const marker = 0xAA

// TestBufferPool_Clears verifies that reused buffers are cleared when they are
// fetched using Get, and are not cleared when they are fetched using
// GetUninitialized.
func (s) TestBufferPool_Clears(t *testing.T) {
	newBinaryTiered := func(t *testing.T) dualPool {
		pool, err := mem.NewBinaryTieredBufferPool(3) // 8 bytes
		if err != nil {
			t.Fatalf("Failed to create pool: %v", err)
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
		{
			name:       "simple",
			factory:    func(*testing.T) dualPool { return &mem.SimpleBufferPool{} },
			bufferSize: 8,
		},
		{
			name: "max_size",
			factory: func(t *testing.T) dualPool {
				return mem.NewMaxSizeBufferPool(newBinaryTiered(t), 16)
			},
			bufferSize: 8,
		},
	}
	getters := []struct {
		name        string
		get         func(pool dualPool, size int) *[]byte
		wantCleared bool
	}{
		{
			name:        "Get",
			get:         func(pool dualPool, size int) *[]byte { return pool.Get(size) },
			wantCleared: true,
		},
		{
			name:        "GetUninitialized",
			get:         func(pool dualPool, size int) *[]byte { return pool.GetUninitialized(size) },
			wantCleared: false,
		},
	}

	for _, tc := range poolConfigs {
		for _, getter := range getters {
			t.Run(tc.name+"/"+getter.name, func(t *testing.T) {
				pool := tc.factory(t)

				for {
					buf1 := pool.Get(tc.bufferSize)
					// Mark the buffer with data.
					for i := range *buf1 {
						(*buf1)[i] = marker
					}
					pool.Put(buf1)

					buf2 := getter.get(pool, tc.bufferSize)
					if got, want := len(*buf2), tc.bufferSize; got != want {
						t.Fatalf("Buffer length = %d, want %d", got, want)
					}
					// Check if we got the same underlying array. This test is
					// only relevant if a buffer is reused, otherwise try
					// again. Buffers may not be reused if a GC cycle runs
					// between putting the buffer back in the pool and getting
					// a new one.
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
}
