/*
 *
 * Copyright 2021 gRPC authors.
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

package ringhash

import (
	"fmt"
	"math"
	"testing"

	xxhash "github.com/cespare/xxhash/v2"
	"google.golang.org/grpc/experimental/balancer/weight"
	"google.golang.org/grpc/resolver"
)

var testEndpoints []resolver.Endpoint
var testEndpointStateMap *resolver.EndpointMap[*endpointState]

func init() {
	testEndpoints = []resolver.Endpoint{
		testEndpoint("a", 3),
		testEndpoint("b", 3),
		testEndpoint("c", 4),
	}
	testEndpointStateMap = resolver.NewEndpointMap[*endpointState]()
	testEndpointStateMap.Set(testEndpoints[0], &endpointState{hashKey: "a", weight: 3})
	testEndpointStateMap.Set(testEndpoints[1], &endpointState{hashKey: "b", weight: 3})
	testEndpointStateMap.Set(testEndpoints[2], &endpointState{hashKey: "c", weight: 4})
}

func testEndpoint(addr string, endpointWeight uint32) resolver.Endpoint {
	ep := resolver.Endpoint{Addresses: []resolver.Address{{Addr: addr}}}
	return weight.Set(ep, weight.EndpointInfo{Weight: endpointWeight})
}

func (s) TestRingNew(t *testing.T) {
	var totalWeight float64 = 10
	for _, min := range []uint64{3, 4, 6, 8} {
		for _, max := range []uint64{20, 8} {
			t.Run(fmt.Sprintf("size-min-%v-max-%v", min, max), func(t *testing.T) {
				r := newRing(testEndpointStateMap, min, max, nil)
				totalCount := len(r.items)
				if totalCount < int(min) || totalCount > int(max) {
					t.Fatalf("unexpected size %v, want min %v, max %v", totalCount, min, max)
				}
				for _, e := range testEndpoints {
					var count int
					for i := range r.items {
						if r.hashKey(i) == hashKey(e) {
							count++
						}
					}
					got := float64(count) / float64(totalCount)
					want := float64(getWeightAttribute(e)) / totalWeight
					if !equalApproximately(got, want) {
						t.Fatalf("unexpected item weight in ring: %v != %v", got, want)
					}
				}
			})
		}
	}
}

// TestRingNewWeightSumOverflow tests the scenario where the sum of endpoint
// weights exceeds math.MaxUint32 and would wrap to exactly zero in a uint32.
// Verifies that the ring-build loop in newRing terminates and produces a ring
// within the configured size bounds, with the endpoints evenly distributed.
func (s) TestRingNewWeightSumOverflow(t *testing.T) {
	endpoints := []resolver.Endpoint{
		testEndpoint("a", 1<<31),
		testEndpoint("b", 1<<31), // sum is exactly 2^32, wraps a uint32 to 0.
	}
	m := resolver.NewEndpointMap[*endpointState]()
	m.Set(endpoints[0], &endpointState{hashKey: "a", weight: 1 << 31})
	m.Set(endpoints[1], &endpointState{hashKey: "b", weight: 1 << 31})

	const min, max uint64 = 1024, 4096
	r := newRing(m, min, max, nil)
	if got := uint64(len(r.items)); got < min || got > max {
		t.Fatalf("newRing built a ring of size %d, want within [%d, %d]", got, min, max)
	}
	for _, e := range endpoints {
		var count int
		for i := range r.items {
			if r.hashKey(i) == hashKey(e) {
				count++
			}
		}
		if got := float64(count) / float64(len(r.items)); !equalApproximately(got, 0.5) {
			t.Fatalf("Endpoint %q occupies %v of the ring, want ~0.5", hashKey(e), got)
		}
	}
}

// TestRingNewWeightSumOverflowToNonZero tests the scenario where the sum of
// endpoint weights exceeds math.MaxUint32 and would wrap to a smaller non-zero
// value in a uint32, which makes the normalized weights greater than 1 and
// grows the ring past maxRingSize. Verifies that the ring stays within the
// configured size bounds, with the endpoints distributed by weight.
func (s) TestRingNewWeightSumOverflowToNonZero(t *testing.T) {
	endpoints := []resolver.Endpoint{
		testEndpoint("a", 1<<31),
		testEndpoint("b", 1<<31),
		testEndpoint("c", 1<<30), // sum is 2^32 + 2^30, wraps a uint32 to 2^30.
	}
	m := resolver.NewEndpointMap[*endpointState]()
	m.Set(endpoints[0], &endpointState{hashKey: "a", weight: 1 << 31})
	m.Set(endpoints[1], &endpointState{hashKey: "b", weight: 1 << 31})
	m.Set(endpoints[2], &endpointState{hashKey: "c", weight: 1 << 30})

	const min, max uint64 = 1024, 4096
	r := newRing(m, min, max, nil)
	if got := uint64(len(r.items)); got < min || got > max {
		t.Fatalf("newRing built a ring of size %d, want within [%d, %d]", got, min, max)
	}
	wantFractions := map[string]float64{"a": 0.4, "b": 0.4, "c": 0.2}
	for _, e := range endpoints {
		var count int
		for i := range r.items {
			if r.hashKey(i) == hashKey(e) {
				count++
			}
		}
		got := float64(count) / float64(len(r.items))
		if want := wantFractions[hashKey(e)]; !equalApproximately(got, want) {
			t.Fatalf("Endpoint %q occupies %v of the ring, want ~%v", hashKey(e), got, want)
		}
	}
}

func equalApproximately(x, y float64) bool {
	delta := math.Abs(x - y)
	mean := math.Abs(x+y) / 2.0
	return delta/mean < 0.25
}

func (s) TestRingOrder(t *testing.T) {
	for _, tt := range []struct {
		name    string
		weights []uint32
		want    []string
	}{
		{"capped", []uint32{1, 1, 1, 1}, []string{"a_0", "c_0"}},
		{"equal", []uint32{1, 1, 1}, []string{"b_0", "a_0", "c_0"}},
		{"fractional", []uint32{3, 3, 4}, []string{"a_2", "c_1", "b_0", "b_1", "a_0", "c_0", "a_1"}},
		{"skewed", []uint32{1, 9}, []string{"b_3", "b_2", "b_0", "b_1", "a_0"}},
		{"overflow", []uint32{1 << 31, 1 << 31}, []string{"b_0", "b_1", "a_0", "a_1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := resolver.NewEndpointMap[*endpointState]()
			for i, w := range tt.weights {
				k := string(rune('a' + i))
				m.Set(testEndpoint(k, w), &endpointState{hashKey: k, weight: w})
			}
			size := uint64(len(tt.want))
			r := newRing(m, size, size, nil)
			if len(r.items) != len(tt.want) {
				t.Fatalf("got %d entries, want %d", len(r.items), size)
			}
			for i, input := range tt.want {
				e := r.items[i]
				if e.hash != xxhash.Sum64String(input) || r.hashKey(i) != input[:1] {
					t.Errorf("entry %d = %v, want %s", i, e, input)
				}
			}
		})
	}
}

func (s) TestRingPick(t *testing.T) {
	r := &ring{items: []ringEntry{{hash: 10}, {hash: 20}, {hash: 20}, {hash: 30}}}
	for _, tt := range []struct {
		h    uint64
		want int
	}{
		{0, 0}, {10, 0}, {11, 1}, {20, 1}, {21, 3}, {30, 3}, {31, 0}, {math.MaxUint64, 0},
	} {
		if got := r.pick(tt.h); got != tt.want {
			t.Errorf("pick(%d) = %d, want %d", tt.h, got, tt.want)
		}
	}
	r.items = r.items[:1]
	if got := r.pick(math.MaxUint64); got != 0 {
		t.Errorf("singleton pick = %d, want 0", got)
	}
}
