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
	"cmp"
	"math"
	"slices"
	"sort"
	"strconv"

	xxhash "github.com/cespare/xxhash/v2"
	"google.golang.org/grpc/internal/grpclog"
	"google.golang.org/grpc/resolver"
)

// A ring is immutable once published and can be shared by multiple pickers.
type ring struct {
	items []ringEntry
	keys  []string
}

type endpointInfo struct {
	hashKey      string
	scaledWeight float64
}

type ringEntry struct {
	hash     uint64
	endpoint int // Index into ring.keys.
}

// newRing assigns entries to endpoints in proportion to their weights and
// sorts them by hash for binary search.
//
// Must be called with a non-empty endpoints map.
func newRing(endpoints *resolver.EndpointMap[*endpointState], minRingSize, maxRingSize uint64, logger *grpclog.PrefixLogger) *ring {
	if logger.V(2) {
		logger.Infof("newRing: number of endpoints is %d, minRingSize is %d, maxRingSize is %d", endpoints.Len(), minRingSize, maxRingSize)
	}

	// https://github.com/envoyproxy/envoy/blob/765c970f06a4c962961a0e03a467e165b276d50f/source/common/upstream/ring_hash_lb.cc#L114
	normalizedWeights, minWeight := normalizeWeights(endpoints)
	if logger.V(2) {
		logger.Infof("newRing: normalized endpoint weights is %v", normalizedWeights)
	}

	// Normalized weights for {3,3,4} is {0.3,0.3,0.4}.

	// Scale up the size of the ring such that the least-weighted host gets a
	// whole number of hashes on the ring.
	//
	// Note that size is limited by the input max/min.
	scale := math.Min(math.Ceil(minWeight*float64(minRingSize))/minWeight, float64(maxRingSize))
	ringSize := math.Ceil(scale)
	items := make([]ringEntry, 0, int(ringSize))
	keys := make([]string, 0, min(len(normalizedWeights), int(ringSize)))
	if logger.V(2) {
		logger.Infof("newRing: creating new ring of size %v", ringSize)
	}

	// Accumulate fractional targets across endpoints so rounding an
	// individual weight does not discard its remainder.
	var currentHashes, targetHashes float64
	for _, epInfo := range normalizedWeights {
		targetHashes += scale * epInfo.scaledWeight
		// A capped ring may omit some endpoints.
		if currentHashes >= targetHashes {
			continue
		}
		endpoint := len(keys)
		keys = append(keys, epInfo.hashKey)
		// Restart the counter for each endpoint to keep its hashes stable
		// when other endpoints change.
		for idx := 0; currentHashes < targetHashes; idx++ {
			h := xxhash.Sum64String(epInfo.hashKey + "_" + strconv.Itoa(idx))
			items = append(items, ringEntry{hash: h, endpoint: endpoint})
			currentHashes++
		}
	}

	// Sort items based on hash, to prepare for binary search.
	slices.SortFunc(items, func(a, b ringEntry) int { return cmp.Compare(a.hash, b.hash) })
	return &ring{items: items, keys: keys}
}

// normalizeWeights calculates the normalized weights for each endpoint in the
// given endpoints map. It returns a slice of endpointInfo structs, where each
// struct contains the hash key of an endpoint along with its normalized weight.
// The function also returns the minimum normalized weight among all endpoints.
//
// The normalized weight of each endpoint is calculated by dividing its weight
// attribute by the sum of all endpoint weights. If the weight attribute is not
// found on the endpoint, a default weight of 1 is used.
//
// The endpoints are sorted in ascending order to ensure consistent results.
//
// Must be called with a non-empty endpoints map.
func normalizeWeights(endpoints *resolver.EndpointMap[*endpointState]) ([]endpointInfo, float64) {
	// Accumulate in a uint64 because the aggregate weight across all endpoints
	// can exceed math.MaxUint32. A 32-bit overflow would corrupt normalized
	// weights, causing the ring to exceed maxRingSize or enter an infinite
	// loop if the sum wraps to 0.
	var weightSum uint64
	// Since attributes are explicitly ignored in the EndpointMap key, we need
	// to iterate over the values to get the weights.
	endpointVals := endpoints.Values()
	for _, epState := range endpointVals {
		weightSum += uint64(epState.weight)
	}
	ret := make([]endpointInfo, 0, endpoints.Len())
	min := 1.0
	for _, epState := range endpointVals {
		// (*endpointState).weight is set to 1 if the weight attribute is not
		// found on the endpoint. And since this function is guaranteed to be
		// called with a non-empty endpoints map, weightSum is guaranteed to be
		// non-zero. So, we need not worry about divide by zero error here.
		nw := float64(epState.weight) / float64(weightSum)
		ret = append(ret, endpointInfo{
			hashKey:      epState.hashKey,
			scaledWeight: nw,
		})
		min = math.Min(min, nw)
	}
	// Sort the endpoints to return consistent results.
	//
	// Note: this might not be necessary, but this makes sure the ring is
	// consistent as long as the endpoints are the same, for example, in cases
	// where an endpoint is added and then removed, the RPCs will still pick the
	// same old endpoint.
	sort.Slice(ret, func(i, j int) bool {
		return ret[i].hashKey < ret[j].hashKey
	})
	return ret, min
}

// pick returns the first index whose hash is at least h, wrapping to zero.
func (r *ring) pick(h uint64) int {
	i := sort.Search(len(r.items), func(i int) bool { return r.items[i].hash >= h })
	if i == len(r.items) {
		return 0
	}
	return i
}

func (r *ring) hashKey(index int) string {
	return r.keys[r.items[index].endpoint]
}
