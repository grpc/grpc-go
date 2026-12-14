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
