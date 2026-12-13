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

package extauthz

import (
	estats "google.golang.org/grpc/experimental/stats"
)

var (
	extAuthzClientAllowedRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.client_ext_authz.allowed_rpcs",
		Description: "Number of RPCs that were allowed by the ext_authz server or by virtue of failure_mode_allow being true.",
		Unit:        "{RPCs}",
		Labels:      []string{"grpc.target"},
		Default:     false,
	})
	extAuthzClientDeniedRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.client_ext_authz.denied_rpcs",
		Description: "Number of RPCs that were denied by the ext_authz server.",
		Unit:        "{RPCs}",
		Labels:      []string{"grpc.target"},
		Default:     false,
	})
	extAuthzClientFilterDisabledRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.client_ext_authz.filter_disabled_rpcs",
		Description: "Number of RPCs for which the filter was disabled.",
		Unit:        "{RPCs}",
		Labels:      []string{"grpc.target"},
		Default:     false,
	})
	extAuthzClientFailedRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.client_ext_authz.failed_rpcs",
		Description: "Number of RPCs for which the ext_authz call-out failed or contained invalid data (e.g., disallowed header mutations).",
		Unit:        "{RPCs}",
		Labels:      []string{"grpc.target"},
		Default:     false,
	})
	extAuthzServerAllowedRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.server_ext_authz.allowed_rpcs",
		Description: "Number of RPCs that were allowed by the ext_authz server or by virtue of failure_mode_allow being true.",
		Unit:        "{RPCs}",
		Default:     false,
	})
	extAuthzServerDeniedRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.server_ext_authz.denied_rpcs",
		Description: "Number of RPCs that were denied by the ext_authz server.",
		Unit:        "{RPCs}",
		Default:     false,
	})
	extAuthzServerFilterDisabledRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.server_ext_authz.filter_disabled_rpcs",
		Description: "Number of RPCs for which the filter was disabled.",
		Unit:        "{RPCs}",
		Default:     false,
	})
	extAuthzServerFailedRPCsMetric = estats.RegisterInt64Count(estats.MetricDescriptor{
		Name:        "grpc.server_ext_authz.failed_rpcs",
		Description: "Number of RPCs for which the ext_authz call-out failed or contained invalid data (e.g., disallowed header mutations).",
		Unit:        "{RPCs}",
		Default:     false,
	})
)

// rpcMetrics groups the handles of the metrics recorded for each RPC on one
// side (client or server), so that the logic recording them can be shared by
// both sides.
type rpcMetrics struct {
	allowedRPCs        *estats.Int64CountHandle
	deniedRPCs         *estats.Int64CountHandle
	filterDisabledRPCs *estats.Int64CountHandle
	failedRPCs         *estats.Int64CountHandle
}

var (
	// clientMetrics holds the metrics recorded by the filter on the client
	// side. Per gRFC A92, they carry the target of the channel as a label.
	clientMetrics = &rpcMetrics{
		allowedRPCs:        extAuthzClientAllowedRPCsMetric,
		deniedRPCs:         extAuthzClientDeniedRPCsMetric,
		filterDisabledRPCs: extAuthzClientFilterDisabledRPCsMetric,
		failedRPCs:         extAuthzClientFailedRPCsMetric,
	}
	// serverMetrics holds the metrics recorded by the filter on the server
	// side. Per gRFC A92, they carry no labels.
	serverMetrics = &rpcMetrics{
		allowedRPCs:        extAuthzServerAllowedRPCsMetric,
		deniedRPCs:         extAuthzServerDeniedRPCsMetric,
		filterDisabledRPCs: extAuthzServerFilterDisabledRPCsMetric,
		failedRPCs:         extAuthzServerFailedRPCsMetric,
	}
)
