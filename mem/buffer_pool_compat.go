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

package mem

import "google.golang.org/grpc/internal"

// This file contains the code that exists only to support the deprecated
// BufferPool interface while users migrate to BufferPoolV2. It should be
// deleted along with BufferPool.

func init() {
	// The deprecated functions in the experimental package that accept a
	// BufferPool use this to convert it to a BufferPoolV2.
	internal.BufferPoolV2FromV1 = toV2
}

// v1AsV2 adapts a BufferPool to BufferPoolV2. The buffers it returns are
// cleared, since that is all a BufferPool can provide.
//
// Get stays reachable through the embedded pool. gRPC uses it to fetch a
// cleared buffer when it needs one, instead of clearing the buffer returned by
// GetUninitialized a second time.
type v1AsV2 struct {
	BufferPool
}

func (p v1AsV2) GetUninitialized(length int) *[]byte {
	return p.Get(length)
}

// v2AsV1 adapts a BufferPoolV2 to BufferPool.
type v2AsV1 struct {
	BufferPoolV2
}

func (p v2AsV1) Get(length int) *[]byte {
	buf := p.GetUninitialized(length)
	// The pool may have just allocated this buffer, in which case it is
	// already zeroed and is cleared a second time here. There is no way to
	// tell a new buffer from a reused one. This only happens during the
	// migration, when a pool that implements only BufferPoolV2 is used through
	// the deprecated BufferPool API. gRPC doesn't use this adapter internally.
	clear((*buf)[:cap(*buf)])
	return buf
}

// toV2 returns pool as a BufferPoolV2. A nil pool stays nil. A pool that also
// implements BufferPoolV2 is returned as is, and a pool created by toV1 is
// unwrapped. Any other pool is wrapped in an adapter.
func toV2(pool BufferPool) BufferPoolV2 {
	switch p := pool.(type) {
	case nil:
		return nil
	case v2AsV1:
		return p.BufferPoolV2
	case BufferPoolV2:
		return p
	}
	return v1AsV2{BufferPool: pool}
}

// toV1 returns pool as a BufferPool. A nil pool stays nil. A pool that also
// implements BufferPool is returned as is, and a pool created by toV2 is
// unwrapped. Any other pool is wrapped in an adapter.
func toV1(pool BufferPoolV2) BufferPool {
	switch p := pool.(type) {
	case nil:
		return nil
	case v1AsV2:
		return p.BufferPool
	case BufferPool:
		return p
	}
	return v2AsV1{BufferPoolV2: pool}
}
