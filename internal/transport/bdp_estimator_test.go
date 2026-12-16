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

package transport

import (
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/internal/envconfig"
	"google.golang.org/grpc/internal/testutils"
)

func (s) TestBDPEstimator_ConcurrentAccess(*testing.T) {
	b := &bdpEstimator{
		bdp:               initialWindowSize,
		updateFlowControl: func(uint32) {},
	}

	const iterations = 1000
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; i < iterations; i++ {
			b.timesnap(bdpPing.data)
		}
	})
	wg.Go(func() {
		for i := 0; i < iterations; i++ {
			b.calculate(bdpPing.data)
		}
	})
	wg.Go(func() {
		for i := 0; i < iterations; i++ {
			b.add(100)
		}
	})
	wg.Wait()
}

// TestBDPEstimator_AckBeforeFirstPing checks that an ack before the first BDP
// ping leaves rtt finite. A later large sample then still grows the estimate.
func (s) TestBDPEstimator_AckBeforeFirstPing(t *testing.T) {
	var gotUpdate uint32
	b := &bdpEstimator{
		bdp:               initialWindowSize,
		updateFlowControl: func(n uint32) { gotUpdate = n },
	}
	b.calculate(bdpPing.data)
	if math.IsNaN(b.rtt) || math.IsInf(b.rtt, 0) {
		t.Fatalf("rtt = %v after an ack before the first ping, want a finite value", b.rtt)
	}

	const frameSize = 16 * 1024
	const frames = 4
	for i := range frames {
		if got, want := b.add(frameSize), i == 0; got != want {
			t.Fatalf("add() on frame %d = %v, want %v", i, got, want)
		}
	}
	b.timesnap(bdpPing.data)
	b.calculate(bdpPing.data)
	if wantBDP := uint32(gamma * frames * frameSize); gotUpdate != wantBDP || b.bdp != wantBDP {
		t.Fatalf("Estimate = %d with update %d, want %d", b.bdp, gotUpdate, wantBDP)
	}
}

// TestBDPEstimator_AckBeforePingWritten checks that an ack for a BDP ping that
// has not been written yet is ignored. The ping stays outstanding and its real
// ack then still grows the estimate.
func (s) TestBDPEstimator_AckBeforePingWritten(t *testing.T) {
	var gotUpdate uint32
	b := &bdpEstimator{
		bdp:               initialWindowSize,
		updateFlowControl: func(n uint32) { gotUpdate = n },
	}

	const frameSize = 16 * 1024
	const frames = 4
	for i := range frames {
		if got, want := b.add(frameSize), i == 0; got != want {
			t.Fatalf("add() on frame %d = %v, want %v", i, got, want)
		}
	}
	b.calculate(bdpPing.data)
	if b.rtt != 0 || !b.isSent {
		t.Fatalf("rtt = %v and isSent = %v after an ack before the ping was written, want 0 and true", b.rtt, b.isSent)
	}

	b.timesnap(bdpPing.data)
	b.calculate(bdpPing.data)
	if wantBDP := uint32(gamma * frames * frameSize); gotUpdate != wantBDP || b.bdp != wantBDP {
		t.Fatalf("Estimate = %d with update %d, want %d", b.bdp, gotUpdate, wantBDP)
	}
}

// ackBDPPing should be called under synctest. It writes the outstanding BDP
// ping with timesnap and acks it a millisecond later on the fake clock. So
// every rtt is exactly a millisecond. Tests use it when a later sample must
// grow the estimate. Growth needs that sample to set a new bwMax. A zero rtt
// makes the bandwidth sample +Inf and then no later sample can set a new
// bwMax. With equal rtts a sample hundreds of times larger always sets a new
// bwMax.
func ackBDPPing(b *bdpEstimator) {
	b.timesnap(bdpPing.data)
	time.Sleep(time.Millisecond)
	b.calculate(bdpPing.data)
}

// addUntilPing adds frames of n bytes until add() starts a ping. It returns
// the number of frames before that one.
func addUntilPing(t *testing.T, b *bdpEstimator, n uint32) int {
	t.Helper()
	maxFrames := 2 * maxPingBackoff * (bdpLimit / 2) / int(n)
	for i := range maxFrames {
		if b.add(n) {
			return i
		}
	}
	t.Fatalf("add() did not start a ping within %d frames of %d bytes", maxFrames, n)
	return 0
}

// TestBDPEstimator_SmallSamplesBackOff checks that the gap between pings grows
// with every sample that does not grow the estimate, up to maxPingBackoff.
func (s) TestBDPEstimator_SmallSamplesBackOff(t *testing.T) {
	testutils.SetEnvConfig(t, &envconfig.EnableBDPPingBackoff, true)
	var updates int
	b := &bdpEstimator{
		bdp:               initialWindowSize,
		updateFlowControl: func(uint32) { updates++ },
	}

	// Use small 100B frames so the BDP estimate never grows. Reaching
	// maxPingBackoff (10) takes (1+2+...+10) * 32 KiB (~1.8 MB, ~18k frames),
	// and each ping at the cap takes 10 * 32 KiB (~320 KiB, ~3.3k frames), so
	// 200,000 frames (20 MB) covers the full ramp plus ~55 capped pings.
	const frameSize = 100
	const frames = 200_000
	var pingAt []int
	for i := range frames {
		if b.add(frameSize) {
			pingAt = append(pingAt, i)
			b.timesnap(bdpPing.data)
			b.calculate(bdpPing.data)
		}
	}

	if updates != 0 || b.bdp != initialWindowSize {
		t.Fatalf("Estimate updated %d times to %d, want no updates", updates, b.bdp)
	}
	if len(pingAt) == 0 || pingAt[0] != 0 {
		t.Fatalf("First ping at frame %v, want frame 0", pingAt)
	}
	// Make sure that the loop below checks gaps at the cap.
	if len(pingAt) <= maxPingBackoff+1 || b.backoff != maxPingBackoff {
		t.Fatalf("%d pings with backoff %d, want more than %d with backoff %d", len(pingAt), b.backoff, maxPingBackoff+1, maxPingBackoff)
	}
	// (threshold+frameSize-1)/frameSize is ceil(threshold/frameSize), the
	// total number of frames needed for b.sample to reach threshold. Subtract
	// 1 because the frame at pingAt[k-1] is already counted in b.sample (and
	// calculate does not reset it), so pingAt[k]-pingAt[k-1] is the number of
	// additional frames until b.sample >= threshold (inclusive of pingAt[k]).
	for k := 1; k < len(pingAt); k++ {
		threshold := min(k, maxPingBackoff) * (initialWindowSize / 2)
		wantGap := (threshold+frameSize-1)/frameSize - 1
		if gotGap := pingAt[k] - pingAt[k-1]; gotGap != wantGap {
			t.Fatalf("Gap before ping %d = %d frames, want %d", k, gotGap, wantGap)
		}
	}
}

// TestBDPEstimator_GrowingSampleResetsBackoff checks that a large sample still
// grows the estimate at the capped backoff. The next frame then starts a ping.
func (s) TestBDPEstimator_GrowingSampleResetsBackoff(t *testing.T) {
	testutils.SetEnvConfig(t, &envconfig.EnableBDPPingBackoff, true)
	synctest.Test(t, func(t *testing.T) {
		var gotUpdate uint32
		b := &bdpEstimator{
			bdp:               initialWindowSize,
			updateFlowControl: func(n uint32) { gotUpdate = n },
		}
		for range maxPingBackoff + 1 {
			addUntilPing(t, b, 100)
			ackBDPPing(b)
		}
		if b.backoff != maxPingBackoff {
			t.Fatalf("backoff = %d, want %d", b.backoff, maxPingBackoff)
		}

		// The 100-byte frame that started the last ping is still in b.sample,
		// so ceil((threshold-100)/frameSize) is the total number of frames
		// needed to reach threshold. Subtract 1 because addUntilPing returns
		// the number of frames before the one that starts the ping.
		const frameSize = 16 * 1024
		threshold := maxPingBackoff * (initialWindowSize / 2)
		wantFrames := (threshold-100+frameSize-1)/frameSize - 1
		if frames := addUntilPing(t, b, frameSize); frames != wantFrames {
			t.Fatalf("Ping started after %d frames of %d bytes, want %d", frames, frameSize, wantFrames)
		}
		// About one window of data arrives before the ack. With the frame that
		// started the ping the sample is four frames.
		const framesBeforeAck = 3
		for range framesBeforeAck {
			if b.add(frameSize) {
				t.Fatal("add() started a ping while one is outstanding")
			}
		}
		ackBDPPing(b)

		wantBDP := uint32(gamma * (framesBeforeAck + 1) * frameSize)
		if gotUpdate != wantBDP || b.bdp != wantBDP {
			t.Fatalf("Estimate = %d with update %d, want %d", b.bdp, gotUpdate, wantBDP)
		}
		if b.backoff != 0 {
			t.Fatalf("backoff = %d after the estimate grew, want 0", b.backoff)
		}
		if !b.add(100) {
			t.Fatal("add() did not start a ping on the first frame after the estimate grew")
		}
	})
}

// TestBDPEstimator_BackoffAfterGrowth checks that the wait before a ping is
// counted in halves of the initial window after the estimate has grown. A
// wait counted in halves of the grown estimate would delay further growth.
func (s) TestBDPEstimator_BackoffAfterGrowth(t *testing.T) {
	testutils.SetEnvConfig(t, &envconfig.EnableBDPPingBackoff, true)
	b := &bdpEstimator{
		bdp:               initialWindowSize,
		updateFlowControl: func(uint32) {},
	}
	// The first sample always sets bwMax. So one large sample grows the
	// estimate to 16 initial windows without a minimum rtt.
	const bulk = 8 * initialWindowSize
	if !b.add(bulk) {
		t.Fatal("add() did not start the first ping")
	}
	b.timesnap(bdpPing.data)
	b.calculate(bdpPing.data)
	if want := uint32(gamma * bulk); b.bdp != want {
		t.Fatalf("Estimate = %d, want %d", b.bdp, want)
	}

	// initialWindowSize/2 is 31 frames of 1057 bytes. The threshold is then
	// a whole number of frames, so a ping that waited for more than the
	// threshold would start one frame later.
	const frameSize = 1057
	const framesPerUnit = (initialWindowSize / 2) / frameSize
	// These samples are far below beta*bdp and never grow the estimate.
	for k := range maxPingBackoff + 2 {
		// The threshold counts the frame that started the last ping and the
		// frame that starts the next one.
		wantFrames := 0
		if k > 0 {
			wantFrames = min(k, maxPingBackoff)*framesPerUnit - 2
		}
		if frames := addUntilPing(t, b, frameSize); frames != wantFrames {
			t.Fatalf("With backoff %d ping started after %d frames of %d bytes, want %d", b.backoff, frames, frameSize, wantFrames)
		}
		b.timesnap(bdpPing.data)
		b.calculate(bdpPing.data)
	}
	if want := uint32(gamma * bulk); b.bdp != want {
		t.Fatalf("Estimate = %d after small samples, want %d", b.bdp, want)
	}
}

// TestBDPEstimator_AckWithoutPingIgnored checks that an ack that arrives while
// the estimator is backing off does not count the data received over many
// round trips as one sample.
func (s) TestBDPEstimator_AckWithoutPingIgnored(t *testing.T) {
	testutils.SetEnvConfig(t, &envconfig.EnableBDPPingBackoff, true)
	synctest.Test(t, func(t *testing.T) {
		b := &bdpEstimator{
			bdp:               initialWindowSize,
			updateFlowControl: func(n uint32) { t.Fatalf("Estimate updated to %d, want no update", n) },
		}
		for range maxPingBackoff {
			addUntilPing(t, b, 100)
			ackBDPPing(b)
		}
		// Stay below the ping threshold but well above beta*bdp.
		for range initialWindowSize / 1024 * 2 {
			if b.add(1024) {
				t.Fatal("add() started a ping before the backoff threshold")
			}
		}
		// sentAt still holds the time the last ping was written. Only isSent
		// shows that no ping is outstanding.
		b.calculate(bdpPing.data)
		if b.bdp != initialWindowSize {
			t.Fatalf("Estimate = %d, want %d", b.bdp, initialWindowSize)
		}
	})
}

// TestBDPEstimator_BackoffDisabled checks that with the backoff turned off
// every frame starts a ping once the last one is acked.
func (s) TestBDPEstimator_BackoffDisabled(t *testing.T) {
	testutils.SetEnvConfig(t, &envconfig.EnableBDPPingBackoff, false)
	b := &bdpEstimator{
		bdp:               initialWindowSize,
		updateFlowControl: func(n uint32) { t.Fatalf("Estimate updated to %d, want no update", n) },
	}
	for i := range 1000 {
		if !b.add(100) {
			t.Fatalf("add() on frame %d did not start a ping, want a ping on every frame", i)
		}
		b.timesnap(bdpPing.data)
		b.calculate(bdpPing.data)
	}
}
