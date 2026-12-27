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

package outlierdetection

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/internal"
	"google.golang.org/grpc/internal/balancer/stub"
	"google.golang.org/grpc/internal/channelz"
	iserviceconfig "google.golang.org/grpc/internal/serviceconfig"
	"google.golang.org/grpc/resolver"
)

// TestEjectionTransitionLogs verifies that channelz trace events for endpoint
// ejections and unejections explain the reason for the transition and do not
// include resolver attributes or metadata.
func (s) TestEjectionTransitionLogs(t *testing.T) {
	if !channelz.IsOn() {
		channelz.TurnOn()
		t.Cleanup(internal.ChannelzTurnOffForTesting)
	}

	for _, reason := range []string{"ejection period elapsed", "outlier detection disabled"} {
		t.Run(reason, func(t *testing.T) {
			stub.Register(t.Name(), stub.BalancerFuncs{})
			od, _, cleanup := setup(t)
			t.Cleanup(cleanup)

			const address = "127.0.0.1:1234"
			const attributeValue = "sensitive-attribute-value"
			addrs := []resolver.Address{{
				Addr:       address,
				Attributes: attributes.New("secret", attributeValue),
				Metadata:   attributeValue,
			}}
			state := balancer.ClientConnState{
				ResolverState: resolver.State{Endpoints: []resolver.Endpoint{{Addresses: addrs}}},
			}
			cfg := LBConfig{
				Interval:           iserviceconfig.Duration(time.Hour),
				BaseEjectionTime:   iserviceconfig.Duration(time.Minute),
				MaxEjectionPercent: 100,
				FailurePercentageEjection: &FailurePercentageEjection{
					Threshold:             50,
					EnforcementPercentage: 100,
					MinimumHosts:          1,
					RequestVolume:         1,
				},
				ChildPolicy: &iserviceconfig.BalancerConfig{Name: t.Name(), Config: emptyChildConfig{}},
			}
			state.BalancerConfig = &cfg
			if err := od.UpdateClientConnState(state); err != nil {
				t.Fatalf("UpdateClientConnState(active) failed: %v", err)
			}
			sc, err := od.NewSubConn(addrs, balancer.NewSubConnOptions{})
			if err != nil {
				t.Fatalf("NewSubConn(%v) failed: %v", addrs, err)
			}
			incrementCounter(sc, balancer.DoneInfo{Err: errors.New("application error")})
			od.intervalTimerAlgorithm()

			switch reason {
			case "outlier detection disabled":
				disabled := cfg
				disabled.FailurePercentageEjection = nil
				state.BalancerConfig = &disabled
				if err := od.UpdateClientConnState(state); err != nil {
					t.Fatalf("UpdateClientConnState(disabled) failed: %v", err)
				}
			case "ejection period elapsed":
				originalNow := now
				t.Cleanup(func() { now = originalNow })
				afterEjectionPeriod := od.timerStartTime.Add(2 * time.Minute)
				now = func() time.Time { return afterEjectionPeriod }
				od.intervalTimerAlgorithm()
			}

			ch := od.channelzParent.(*channelz.Channel)
			want := map[string]string{
				"Subchannel ejected:":   "failure_percentage",
				"Subchannel unejected:": reason,
			}
			for _, event := range ch.Trace().Events {
				if strings.Contains(event.Desc, attributeValue) {
					t.Errorf("trace contains resolver attribute or metadata: %q", event.Desc)
				}
				for prefix, detail := range want {
					if !strings.HasPrefix(event.Desc, prefix) {
						continue
					}
					if strings.Contains(event.Desc, address) && strings.Contains(event.Desc, detail) {
						delete(want, prefix)
					}
				}
			}
			if len(want) != 0 {
				t.Errorf("missing outlier detection trace events (prefix: detail): %v", want)
			}
		})
	}
}
