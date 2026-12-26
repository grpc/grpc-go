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

package ringhash

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	iringhash "google.golang.org/grpc/internal/ringhash"
	"google.golang.org/grpc/resolver"
)

func benchmarkEndpoints(n int, skew bool) *resolver.EndpointMap[*endpointState] {
	m := resolver.NewEndpointMap[*endpointState]()
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("10.0.%d.%d:80", i/256, i%256)
		w := uint32(1)
		if skew {
			key = strings.Repeat("region/", 6) + key
			if i == 0 {
				w = 10000
			}
		}
		m.Set(testEndpoint(key, w), &endpointState{hashKey: key, weight: w})
	}
	return m
}

func BenchmarkRingBuild(b *testing.B) {
	for _, tc := range []struct {
		name             string
		endpoints        int
		minSize, maxSize uint64
		skew             bool
	}{
		{"default", 100, defaultMinSize, defaultMaxSize, false},
		{"9", 9, 4096, 4096, false},
		{"100", 100, 4096, 4096, false},
		{"1024", 1024, 4096, 4096, false},
		{"4096", 4096, 4096, 4096, false},
		{"8192", 8192, 4096, 4096, false},
		{"skew-long", 100, 4096, 4096, true},
		{"large", 100, 65536, 65536, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := benchmarkEndpoints(tc.endpoints, tc.skew)
			log := prefixLogger(nil)
			var r *ring
			for b.Loop() {
				r = newRing(m, tc.minSize, tc.maxSize, log)
			}
			b.ReportMetric(float64(len(r.items)), "entries")
			b.ReportMetric(float64(cap(r.items)), "capacity")
		})
	}
}

func BenchmarkRingSearch(b *testing.B) {
	m := benchmarkEndpoints(100, false)
	for _, size := range []uint64{1024, 4096, 65536} {
		r := newRing(m, size, size, prefixLogger(nil))
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			rng := rand.New(rand.NewPCG(1, 2))
			var hashes [4096]uint64
			for i := range hashes {
				hashes[i] = rng.Uint64()
			}
			i := 0
			for b.Loop() {
				r.pick(hashes[i%len(hashes)])
				i++
			}
		})
	}
}

func BenchmarkRingPicker(b *testing.B) {
	m := benchmarkEndpoints(100, false)
	r := newRing(m, 4096, 4096, prefixLogger(nil))
	for _, name := range []string{"ready", "partial", "failed", "missing-header", "parallel"} {
		b.Run(name, func(b *testing.B) {
			p := &picker{ring: r, endpointStates: make(map[string]endpointState)}
			for _, key := range r.keys {
				st := connectivity.Ready
				if name == "failed" || name == "partial" && key == r.hashKey(0) {
					st = connectivity.TransientFailure
				}
				p.endpointStates[key] = endpointState{state: balancer.State{
					ConnectivityState: st,
					Picker:            &fakeChildPicker{connectivityState: st, subConn: testSubConns[0], tfError: errPicker},
				}}
			}
			info := balancer.PickInfo{Ctx: iringhash.SetXDSRequestHash(context.Background(), 0)}
			if name == "missing-header" {
				p.requestHashHeader = "key"
				p.randUint64 = rand.Uint64
			}
			if name == "parallel" {
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						p.Pick(info)
					}
				})
				return
			}
			for b.Loop() {
				p.Pick(info)
			}
		})
	}
}
