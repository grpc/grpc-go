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

package grpc

import (
	"context"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s) TestWaitForReplayDone(t *testing.T) {
	t.Run("cancel while waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cs := &clientStream{ctx: ctx}
			done := make(chan struct{})
			defer close(done)
			result := make(chan error, 1)
			go func() {
				result <- cs.waitForReplayDone(done)
			}()
			synctest.Wait()
			cancel()
			synctest.Wait()
			select {
			case err := <-result:
				if status.Code(err) != codes.Canceled {
					t.Fatalf("waitForReplayDone() = %v, want Canceled", err)
				}
			default:
				t.Fatal("waitForReplayDone() blocked after RPC cancellation")
			}
		})
	})
	t.Run("transport already done", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cs := &clientStream{ctx: ctx}
		done := make(chan struct{})
		close(done)
		if err := cs.waitForReplayDone(done); err != nil {
			t.Fatalf("waitForReplayDone() = %v, want nil", err)
		}
	})
}
