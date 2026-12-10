// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"testing"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/controller"
)

// newCircuitBreakerServer returns a server whose client holds one Gateway per entry in
// gatewayConfigs, all in namespace "ns". A nil config gives a Gateway with no GatewayConfig
// annotation; a config with an empty name gives a Gateway whose annotation names a missing one.
func newCircuitBreakerServer(t *testing.T, c client.Client, gatewayConfigs map[string]*aigv1b1.GatewayConfigExtProcCircuitBreaker) *Server {
	t.Helper()
	for gatewayName, cb := range gatewayConfigs {
		gw := &gwapiv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: "ns"},
			Spec:       gwapiv1.GatewaySpec{GatewayClassName: "eg"},
		}
		if cb != nil {
			gw.Annotations = map[string]string{gatewayConfigAnnotationKey: gatewayName + "-config"}
			require.NoError(t, c.Create(t.Context(), &aigv1b1.GatewayConfig{
				ObjectMeta: metav1.ObjectMeta{Name: gatewayName + "-config", Namespace: "ns"},
				Spec:       aigv1b1.GatewayConfigSpec{ExtProc: &aigv1b1.GatewayConfigExtProc{CircuitBreaker: cb}},
			}))
		}
		require.NoError(t, c.Create(t.Context(), gw))
	}
	s, err := New(c, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	return s
}

func requireThresholds(t *testing.T, cb *clusterv3.CircuitBreakers, maxRequests, maxPendingRequests uint32) {
	t.Helper()
	require.Len(t, cb.GetThresholds(), 1)
	th := cb.GetThresholds()[0]
	require.Equal(t, corev3.RoutingPriority_DEFAULT, th.GetPriority())
	require.Equal(t, maxRequests, th.GetMaxRequests().GetValue(), "max_requests")
	require.Equal(t, maxPendingRequests, th.GetMaxPendingRequests().GetValue(), "max_pending_requests")
	// Only the two limits are raised; Envoy's defaults stand for the rest.
	require.Nil(t, th.GetMaxConnections())
	require.Nil(t, th.GetMaxRetries())
}

func Test_extProcUDSCircuitBreakers(t *testing.T) {
	type limits = aigv1b1.GatewayConfigExtProcCircuitBreaker
	for _, tc := range []struct {
		name                            string
		gateways                        map[string]*limits
		snapshot                        []*routev3.RouteConfiguration
		wantMaxRequests, wantMaxPending uint32
	}{
		{
			name:            "unidentifiable snapshot gets the defaults",
			snapshot:        []*routev3.RouteConfiguration{{VirtualHosts: []*routev3.VirtualHost{{Name: "example_com"}}}},
			wantMaxRequests: 8192, wantMaxPending: 8192,
		},
		{
			name:            "Gateway without a GatewayConfig gets the defaults",
			gateways:        map[string]*limits{"gw": nil},
			snapshot:        snapshotOf("gw"),
			wantMaxRequests: 8192, wantMaxPending: 8192,
		},
		{
			name:            "GatewayConfig without a circuit breaker gets the defaults",
			gateways:        map[string]*limits{"gw": {}},
			snapshot:        snapshotOf("gw"),
			wantMaxRequests: 8192, wantMaxPending: 8192,
		},
		{
			name:            "each limit defaults on its own",
			gateways:        map[string]*limits{"gw": {MaxParallelRequests: ptr.To[int64](20000)}},
			snapshot:        snapshotOf("gw"),
			wantMaxRequests: 20000, wantMaxPending: 8192,
		},
		{
			name:            "values below the default are honoured",
			gateways:        map[string]*limits{"gw": {MaxParallelRequests: ptr.To[int64](512), MaxPendingRequests: ptr.To[int64](64)}},
			snapshot:        snapshotOf("gw"),
			wantMaxRequests: 512, wantMaxPending: 64,
		},
		{
			name:            "the full uint32 range reaches Envoy",
			gateways:        map[string]*limits{"gw": {MaxParallelRequests: ptr.To[int64](4294967295), MaxPendingRequests: ptr.To[int64](1)}},
			snapshot:        snapshotOf("gw"),
			wantMaxRequests: 4294967295, wantMaxPending: 1,
		},
		{
			// Under mergeGateways the Gateways share one cluster, so per limit the largest set value wins,
			// and a limit only one of them sets is still that Gateway's value, not the default.
			name: "merged Gateways take the largest value each sets",
			gateways: map[string]*limits{
				"gw-a":     {MaxParallelRequests: ptr.To[int64](512)},
				"gw-b":     {MaxParallelRequests: ptr.To[int64](9000), MaxPendingRequests: ptr.To[int64](100)},
				"gw-plain": nil,
			},
			snapshot:        snapshotOf("gw-a", "gw-b", "gw-plain"),
			wantMaxRequests: 9000, wantMaxPending: 100,
		},
		{
			name:            "a Gateway outside the snapshot does not count",
			gateways:        map[string]*limits{"gw": {MaxParallelRequests: ptr.To[int64](100)}, "other": {MaxParallelRequests: ptr.To[int64](50000)}},
			snapshot:        snapshotOf("gw"),
			wantMaxRequests: 100, wantMaxPending: 8192,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCircuitBreakerServer(t, newFakeClient(), tc.gateways)
			cb, err := s.extProcUDSCircuitBreakers(t.Context(), tc.snapshot)
			require.NoError(t, err)
			requireThresholds(t, cb, tc.wantMaxRequests, tc.wantMaxPending)
		})
	}

	t.Run("a GatewayConfig the Gateway names but that does not exist gets the defaults", func(t *testing.T) {
		c := newFakeClient()
		require.NoError(t, c.Create(t.Context(), &gwapiv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns", Annotations: map[string]string{gatewayConfigAnnotationKey: "missing"}},
			Spec:       gwapiv1.GatewaySpec{GatewayClassName: "eg"},
		}))
		s := newCircuitBreakerServer(t, c, nil)
		cb, err := s.extProcUDSCircuitBreakers(t.Context(), snapshotOf("gw"))
		require.NoError(t, err)
		requireThresholds(t, cb, 8192, 8192)
	})

	// A transient API error must fail the translation rather than silently fall back to the
	// defaults, which could lower a limit the GatewayConfig raised.
	t.Run("an API error fails rather than defaulting", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(controller.Scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("apiserver unavailable")
				},
			}).Build()
		s, err := New(c, logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
		require.NoError(t, err)
		_, err = s.extProcUDSCircuitBreakers(t.Context(), snapshotOf("gw"))
		require.ErrorContains(t, err, "apiserver unavailable")
	})
}

// PostTranslateModify puts the resolved limits on the cluster it builds.
func TestServerPostTranslateModify_extProcUDSCircuitBreaker(t *testing.T) {
	s := newCircuitBreakerServer(t, newFakeClient(), map[string]*aigv1b1.GatewayConfigExtProcCircuitBreaker{
		"gw": {MaxParallelRequests: ptr.To[int64](9000), MaxPendingRequests: ptr.To[int64](300)},
	})
	res, err := s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
		Clusters: []*clusterv3.Cluster{{Name: "foo"}},
		Routes:   snapshotOf("gw"),
	})
	require.NoError(t, err)
	require.Len(t, res.Clusters, 2)
	uds := res.Clusters[1]
	require.Equal(t, extProcUDSClusterName, uds.Name)
	requireThresholds(t, uds.CircuitBreakers, 9000, 300)
	// The rest of the cluster is unchanged.
	require.Equal(t, uint32(52428800), uds.GetPerConnectionBufferLimitBytes().GetValue())
	require.Equal(t, udsPath, uds.GetLoadAssignment().GetEndpoints()[0].GetLbEndpoints()[0].GetEndpoint().GetAddress().GetPipe().GetPath())
}

// A UDS cluster already in the request is passed through as is: its circuit breaker, set or not,
// is never replaced or added.
func TestServerPostTranslateModify_existingExtProcUDSClusterUntouched(t *testing.T) {
	s := newCircuitBreakerServer(t, newFakeClient(), map[string]*aigv1b1.GatewayConfigExtProcCircuitBreaker{
		"gw": {MaxParallelRequests: ptr.To[int64](9000)},
	})
	for _, tc := range []struct {
		name     string
		existing *clusterv3.Cluster
	}{
		{name: "without a circuit breaker", existing: &clusterv3.Cluster{Name: extProcUDSClusterName}},
		{name: "with its own circuit breaker", existing: &clusterv3.Cluster{
			Name: extProcUDSClusterName,
			CircuitBreakers: &clusterv3.CircuitBreakers{Thresholds: []*clusterv3.CircuitBreakers_Thresholds{
				{MaxRequests: wrapperspb.UInt32(7)},
			}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := proto.Clone(tc.existing)
			res, err := s.PostTranslateModify(t.Context(), &egextension.PostTranslateModifyRequest{
				Clusters: []*clusterv3.Cluster{tc.existing},
				Routes:   snapshotOf("gw"),
			})
			require.NoError(t, err)
			require.Len(t, res.Clusters, 1)
			require.True(t, proto.Equal(want, res.Clusters[0]), "got %v", res.Clusters[0])
		})
	}
}
