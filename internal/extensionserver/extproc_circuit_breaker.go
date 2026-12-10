// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// defaultExtProcUDSCircuitBreakerLimit is the max_requests and max_pending_requests threshold
// on the ai-gateway-extproc-uds cluster when no GatewayConfig sets one.
//
// Every in-flight AI request holds a stream on that cluster, so Envoy's own default of 1024
// would cap each Envoy pod at about 1024 concurrent AI requests; above it the fail-closed
// ext_proc filter answers with an empty 500. The sidecar's gRPC server sets no stream limit,
// so the real ceiling is the sidecar's capacity, not this number.
const defaultExtProcUDSCircuitBreakerLimit = 8192

// extProcUDSCircuitBreakers returns the circuit breaker for the ai-gateway-extproc-uds cluster
// of the snapshot owned by the given routes.
//
// The limits come from spec.extProc.circuitBreaker on the GatewayConfig of each Gateway owning
// the snapshot. Under mergeGateways several Gateways share one Envoy and one such cluster, so
// for each limit the largest value any of them sets applies. A limit none of them sets, or a
// snapshot whose Gateway cannot be identified, gets defaultExtProcUDSCircuitBreakerLimit.
func (s *Server) extProcUDSCircuitBreakers(ctx context.Context, routes []*routev3.RouteConfiguration) (*clusterv3.CircuitBreakers, error) {
	var maxRequests, maxPendingRequests int64
	for _, key := range gatewaysInSnapshot(routes) {
		gatewayConfig, err := s.gatewayConfigForGateway(ctx, key.Name, key.Namespace)
		if err != nil {
			return nil, err
		}
		if gatewayConfig == nil || gatewayConfig.Spec.ExtProc == nil || gatewayConfig.Spec.ExtProc.CircuitBreaker == nil {
			continue
		}
		cb := gatewayConfig.Spec.ExtProc.CircuitBreaker
		if cb.MaxParallelRequests != nil {
			maxRequests = max(maxRequests, *cb.MaxParallelRequests)
		}
		if cb.MaxPendingRequests != nil {
			maxPendingRequests = max(maxPendingRequests, *cb.MaxPendingRequests)
		}
	}
	return &clusterv3.CircuitBreakers{
		Thresholds: []*clusterv3.CircuitBreakers_Thresholds{{
			Priority:           corev3.RoutingPriority_DEFAULT,
			MaxRequests:        circuitBreakerLimit(maxRequests),
			MaxPendingRequests: circuitBreakerLimit(maxPendingRequests),
		}},
	}, nil
}

// circuitBreakerLimit converts a resolved limit to Envoy's threshold, defaulting an unset (zero)
// limit. The CRD bounds every set value to [1, 4294967295], so the conversion cannot overflow.
func circuitBreakerLimit(limit int64) *wrapperspb.UInt32Value {
	if limit <= 0 {
		limit = defaultExtProcUDSCircuitBreakerLimit
	}
	return wrapperspb.UInt32(uint32(limit)) // #nosec G115 -- bounded by the CRD validation.
}
