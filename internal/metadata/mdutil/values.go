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

// Package mdutil provides shared storage for building metadata maps.
package mdutil

import "strings"

// ValueCount returns the total number of key-value pairs in md.
func ValueCount(md map[string][]string) int {
	n := 0
	for _, vv := range md {
		n += len(vv)
	}
	return n
}

// Builder constructs a metadata map without changing the keys. Initialize
// it with NewBuilder before adding values. Do not copy it after first use.
type Builder struct {
	md   map[string][]string
	free []string // unused portion of the shared backing array
}

// NewBuilder reserves space for hint keys with one value each. The hint
// need not be exact: additional keys and values are allocated as needed.
func NewBuilder(hint int) Builder {
	return Builder{md: make(map[string][]string, hint), free: make([]string, hint)}
}

// Len reports the number of keys, or zero for an uninitialized builder.
func (b *Builder) Len() int {
	return len(b.md)
}

// Add appends value to key.
func (b *Builder) Add(key, value string) {
	cur := b.md[key]
	if cur == nil {
		cur = b.take(1)
		cur[0] = value
	} else {
		cur = append(cur, value)
	}
	b.md[key] = cur
}

// SetValues replaces key's values with a copy, preserving an empty key as
// a non-nil empty slice even when values is nil.
func (b *Builder) SetValues(key string, values []string) {
	dst := b.take(len(values))
	copy(dst, values)
	b.md[key] = dst
}

// Limit capacity so appending to one key cannot overwrite the next key.
func (b *Builder) take(n int) []string {
	if n == 0 || n > len(b.free) {
		return make([]string, n)
	}
	v := b.free[:n:n]
	b.free = b.free[n:]
	return v
}

// Build returns the completed map, or nil for an uninitialized builder.
// The builder must not be used afterwards.
func (b *Builder) Build() map[string][]string {
	return b.md
}

// Clone copies the map and its value slices, optionally lowercasing keys for
// context accessors. Unlike incremental construction, all lengths are known.
func Clone(md map[string][]string, lowercase bool) map[string][]string {
	b := Builder{md: make(map[string][]string, len(md))}
	if len(md) > 1 { // A single key cannot share storage.
		b.free = make([]string, ValueCount(md))
	}
	for k, v := range md {
		if lowercase {
			k = strings.ToLower(k)
		}
		b.SetValues(k, v)
	}
	return b.Build()
}
