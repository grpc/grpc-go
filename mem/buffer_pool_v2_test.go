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
	"bytes"
	"io"
	"testing"

	"google.golang.org/grpc/internal"
	"google.golang.org/grpc/mem"
)

// dirtyByte is the value of every byte, up to the capacity, of the buffers
// returned by v2Pool.
const dirtyByte = 0xAA

// v2Pool is a buffer pool that implements only BufferPoolV2. The buffers it
// returns are filled with dirtyByte up to their capacity, which is larger than
// the requested length. It ensures that there are matching Put calls for all
// GetUninitialized calls and no unexpected Put calls.
type v2Pool struct {
	allocated map[*[]byte]struct{}
	gets      int
}

func newV2Pool() *v2Pool {
	return &v2Pool{allocated: make(map[*[]byte]struct{})}
}

func (p *v2Pool) GetUninitialized(length int) *[]byte {
	p.gets++
	buf := bytes.Repeat([]byte{dirtyByte}, 2*length+1)[:length]
	p.allocated[&buf] = struct{}{}
	return &buf
}

func (p *v2Pool) Put(buf *[]byte) {
	if _, ok := p.allocated[buf]; !ok {
		panic("unexpected put")
	}
	delete(p.allocated, buf)
}

// checkAllReturned fails the test if the pool was not used, or if some of the
// buffers fetched from it were not returned.
func (p *v2Pool) checkAllReturned(t *testing.T) {
	t.Helper()
	if p.gets == 0 {
		t.Errorf("No buffers were fetched from the pool")
	}
	if got := len(p.allocated); got != 0 {
		t.Errorf("%d buffers were not returned to the pool", got)
	}
}

// Tests that a buffer created with NewBufferV2 is returned to the pool when it
// is freed.
func (s) TestNewBufferV2(t *testing.T) {
	pool := newV2Pool()
	const data = "abcd"
	b := pool.GetUninitialized(len(data))
	copy(*b, data)

	buf := mem.NewBufferV2(b, pool)
	if got := string(buf.ReadOnlyData()); got != data {
		t.Errorf("Buffer contains data %q, want %q", got, data)
	}
	buf.Free()
	pool.checkAllReturned(t)
}

// Tests that NewBufferV2 and the deprecated NewBuffer return a buffer that can
// be freed when the pool is nil.
func (s) TestNewBuffer_NilPool(t *testing.T) {
	const data = "abcd"
	for _, tc := range []struct {
		name      string
		newBuffer func(*[]byte) mem.Buffer
	}{
		{name: "NewBufferV2", newBuffer: func(b *[]byte) mem.Buffer { return mem.NewBufferV2(b, nil) }},
		{name: "NewBuffer", newBuffer: func(b *[]byte) mem.Buffer { return mem.NewBuffer(b, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := []byte(data)
			buf := tc.newBuffer(&b)
			if got := string(buf.ReadOnlyData()); got != data {
				t.Errorf("Buffer contains data %q, want %q", got, data)
			}
			buf.Free()
		})
	}
}

// Tests that CopyV2 copies the data into a buffer from the pool, and that the
// buffer is returned to the pool when it is freed.
func (s) TestCopyV2(t *testing.T) {
	pool := newV2Pool()
	data := []byte("abcd")

	buf := mem.CopyV2(data, pool)
	if got := buf.ReadOnlyData(); !bytes.Equal(got, data) {
		t.Errorf("Buffer contains data %q, want %q", got, data)
	}
	if pool.gets != 1 {
		t.Errorf("Pool received %d requests for a buffer, want 1", pool.gets)
	}
	buf.Free()
	pool.checkAllReturned(t)
}

// Tests that MaterializeToBufferV2 concatenates the buffers into a buffer from
// the pool, and that the buffer is returned to the pool when it is freed.
func (s) TestMaterializeToBufferV2(t *testing.T) {
	pool := newV2Pool()
	in := mem.BufferSlice{
		mem.SliceBuffer("abcd"),
		mem.SliceBuffer("efgh"),
	}
	const want = "abcdefgh"

	buf := in.MaterializeToBufferV2(pool)
	if got := string(buf.ReadOnlyData()); got != want {
		t.Errorf("MaterializeToBufferV2() = %q, want %q", got, want)
	}
	buf.Free()
	pool.checkAllReturned(t)
}

// Tests that the writer created by NewWriterV2 copies the data written to it
// into buffers from the pool.
func (s) TestNewWriterV2(t *testing.T) {
	pool := newV2Pool()
	var bs mem.BufferSlice
	w := mem.NewWriterV2(&bs, pool)
	for _, chunk := range []string{"abcd", "efgh"} {
		n, err := w.Write([]byte(chunk))
		if n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", chunk, n, err, len(chunk))
		}
	}

	const want = "abcdefgh"
	if got := string(bs.Materialize()); got != want {
		t.Errorf("Written data = %q, want %q", got, want)
	}
	if pool.gets != 2 {
		t.Errorf("Pool received %d requests for a buffer, want 2", pool.gets)
	}
	bs.Free()
	pool.checkAllReturned(t)
}

// Tests that ReadAllV2 reads all the data into buffers from the pool, and that
// only the bytes that were read are exposed.
func (s) TestReadAllV2(t *testing.T) {
	data := make([]byte, 100*1024)
	for i := range data {
		data[i] = byte(i)
	}

	for _, tc := range []struct {
		name   string
		reader func() io.Reader
	}{
		{
			name:   "reader",
			reader: func() io.Reader { return struct{ io.Reader }{bytes.NewReader(data)} },
		},
		{
			name:   "writer_to",
			reader: func() io.Reader { return bytes.NewReader(data) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newV2Pool()
			bs, err := mem.ReadAllV2(tc.reader(), pool)
			if err != nil {
				t.Fatalf("ReadAllV2() failed: %v", err)
			}
			if got := bs.Materialize(); !bytes.Equal(got, data) {
				t.Errorf("ReadAllV2() returned %d bytes that differ from the %d bytes that were read", len(got), len(data))
			}
			bs.Free()
			pool.checkAllReturned(t)
		})
	}
}

// overrideDefaultBufferPool sets the default buffer pool for the duration of
// the test.
func overrideDefaultBufferPool(t *testing.T, pool mem.BufferPoolV2) {
	t.Helper()
	setPool := internal.SetDefaultBufferPool.(func(mem.BufferPoolV2))
	orig := mem.DefaultBufferPoolV2()
	t.Cleanup(func() { setPool(orig) })
	setPool(pool)
}

// Tests the default buffer pool getters when the default buffer pool
// implements only BufferPoolV2. The deprecated getter must return a pool that
// clears buffers, and converting that pool back must return the original pool.
func (s) TestDefaultBufferPool_V2OnlyPool(t *testing.T) {
	pool := newV2Pool()
	overrideDefaultBufferPool(t, pool)

	if got := mem.DefaultBufferPoolV2(); got != mem.BufferPoolV2(pool) {
		t.Errorf("DefaultBufferPoolV2() = %v, want the pool that was set: %v", got, pool)
	}

	v1 := mem.DefaultBufferPool()
	const bufferSize = 16
	buf := v1.Get(bufferSize)
	if got := len(*buf); got != bufferSize {
		t.Errorf("DefaultBufferPool().Get(%d) returned buffer of length %d", bufferSize, got)
	}
	for i, b := range (*buf)[:cap(*buf)] {
		if b != 0 {
			t.Fatalf("DefaultBufferPool().Get(%d) returned buffer with byte %#x at index %d, want it to be cleared up to its capacity", bufferSize, b, i)
		}
	}
	v1.Put(buf)
	pool.checkAllReturned(t)

	toV2 := internal.BufferPoolV2FromV1.(func(mem.BufferPool) mem.BufferPoolV2)
	if got := toV2(v1); got != mem.BufferPoolV2(pool) {
		t.Errorf("Converting DefaultBufferPool() to a BufferPoolV2 returned %v, want the pool that was set: %v", got, pool)
	}
}

// Tests the default buffer pool getters when the default buffer pool is set
// using a pool that implements only the deprecated BufferPool. The deprecated
// getter must return the original pool, and the new getter must return a pool
// that fetches buffers from it.
func (s) TestDefaultBufferPool_V1OnlyPool(t *testing.T) {
	pool := &testPool{allocated: make(map[*[]byte]struct{})}
	toV2 := internal.BufferPoolV2FromV1.(func(mem.BufferPool) mem.BufferPoolV2)
	overrideDefaultBufferPool(t, toV2(pool))

	if got := mem.DefaultBufferPool(); got != mem.BufferPool(pool) {
		t.Errorf("DefaultBufferPool() = %v, want the pool that was set: %v", got, pool)
	}

	v2 := mem.DefaultBufferPoolV2()
	const bufferSize = 16
	buf := v2.GetUninitialized(bufferSize)
	if got := len(*buf); got != bufferSize {
		t.Errorf("DefaultBufferPoolV2().GetUninitialized(%d) returned buffer of length %d", bufferSize, got)
	}
	if got := len(pool.allocated); got != 1 {
		t.Errorf("Pool has %d outstanding buffers after GetUninitialized, want 1", got)
	}
	v2.Put(buf)
	if got := len(pool.allocated); got != 0 {
		t.Errorf("Pool has %d outstanding buffers after Put, want 0", got)
	}
}

// Tests that converting a BufferPool to a BufferPoolV2 keeps a nil pool nil,
// and returns pools that implement both interfaces as they are.
func (s) TestBufferPoolV2FromV1(t *testing.T) {
	toV2 := internal.BufferPoolV2FromV1.(func(mem.BufferPool) mem.BufferPoolV2)
	if got := toV2(nil); got != nil {
		t.Errorf("Converting a nil BufferPool returned %v, want nil", got)
	}

	pool := mem.NewTieredBufferPool(8)
	if got := toV2(pool); got != mem.BufferPoolV2(pool) {
		t.Errorf("Converting a pool that implements BufferPoolV2 returned %v (%T), want the same pool", got, got)
	}
}
