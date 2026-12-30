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

package mdutil

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestBuilder(t *testing.T) {
	for _, hint := range []int{0, 2, 8} {
		b := NewBuilder(hint)
		values := []string{"one", "two"}
		b.Add("a", "one")
		b.Add("b", "neighbor")
		b.Add("a", "two")
		b.Add("a", "three")
		b.Add("c", "old")
		b.SetValues("c", values)
		b.SetValues("empty", nil)
		values[0] = "changed"
		if got := b.Len(); got != 4 {
			t.Fatalf("hint=%d: Len() = %d, want 4", hint, got)
		}
		got := b.Build()
		got["c"] = append(got["c"], "four")
		want := map[string][]string{
			"a":     {"one", "two", "three"},
			"b":     {"neighbor"},
			"c":     {"one", "two", "four"},
			"empty": {},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("hint=%d: Build() mismatch (-want +got):\n%s", hint, diff)
		}
	}
}

func TestClone(t *testing.T) {
	for _, tc := range []struct {
		lowercase bool
		key       string
	}{
		{false, "X-Key"},
		{true, "x-key"},
	} {
		src := map[string][]string{"X-Key": {"one", "two"}, "other": {"three"}, "nil": nil, "empty": {}}
		got := Clone(src, tc.lowercase)
		want := map[string][]string{tc.key: {"one", "two"}, "other": {"three"}, "nil": {}, "empty": {}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("Clone(lowercase=%t) mismatch (-want +got):\n%s", tc.lowercase, diff)
		}

		got[tc.key][0] = "changed"
		delete(got, "empty")
		if _, ok := src["empty"]; !ok || src["X-Key"][0] != "one" {
			t.Fatalf("modifying the clone changed the source: %v", src)
		}
		// Append to both keys since their order in the backing array can vary.
		got[tc.key] = append(got[tc.key], "four")
		got["other"] = append(got["other"], "five")
		want = map[string][]string{tc.key: {"changed", "two", "four"}, "other": {"three", "five"}, "nil": {}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("after appending to the clone (-want +got):\n%s", diff)
		}
	}
}

func TestBuilderEmpty(t *testing.T) {
	var lazy Builder
	if lazy.Len() != 0 || lazy.Build() != nil {
		t.Fatal("uninitialized builder should yield a nil map")
	}
	b := NewBuilder(0)
	if b.Build() == nil {
		t.Fatal("initialized builder should yield a writable map")
	}
}
