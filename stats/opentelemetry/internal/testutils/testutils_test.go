/*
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
 */

package testutils

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/metric/metricdata/metricdatatest"
	"google.golang.org/grpc/internal/grpctest"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

// snapshotReader returns successive collections, repeating the last one.
type snapshotReader struct {
	metric.Reader
	snapshots []metricdata.Metrics
}

func (r *snapshotReader) Collect(_ context.Context, rm *metricdata.ResourceMetrics) error {
	rm.ScopeMetrics = []metricdata.ScopeMetrics{{Metrics: r.snapshots[:1]}}
	if len(r.snapshots) > 1 {
		r.snapshots = r.snapshots[1:]
	}
	return nil
}

func (s) TestWaitForRecordedHistogram(t *testing.T) {
	t.Run("float64", testWaitForRecordedHistogram[float64])
	t.Run("int64", testWaitForRecordedHistogram[int64])
}

func testWaitForRecordedHistogram[N int64 | float64](t *testing.T) {
	point := func(method string, count uint64) metricdata.HistogramDataPoint[N] {
		return metricdata.HistogramDataPoint[N]{
			Attributes:   attribute.NewSet(attribute.String("grpc.method", method)),
			Count:        count,
			Bounds:       []float64{5},
			BucketCounts: []uint64{count, 0},
		}
	}
	snapshot := func(streamCount uint64) metricdata.Metrics {
		return metricdata.Metrics{
			Name: "test.histogram",
			Data: metricdata.Histogram[N]{
				Temporality: metricdata.CumulativeTemporality,
				DataPoints: []metricdata.HistogramDataPoint[N]{
					point("unary", 1),
					point("stream", streamCount),
				},
			},
		}
	}
	// Both methods are visible before the stream records its observation.
	want := snapshot(1)
	reader := &snapshotReader{snapshots: []metricdata.Metrics{snapshot(0), want}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := waitForServerCompletedRPCs(ctx, reader, want)
	if err != nil {
		t.Fatal(err)
	}
	metricdatatest.AssertEqual(t, want, got[want.Name])
}
