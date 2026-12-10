// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"strings"
	"testing"
	"time"

	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	rawbufferv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/raw_buffer/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// endpointPickerAddress returns the address and port of the one endpoint in a priority of an
// endpoint picker cluster, and the port its health checks are sent to instead, which is 0 when
// they go to the endpoint's own port.
func endpointPickerAddress(t *testing.T, locality *endpointv3.LocalityLbEndpoints) (host string, port, healthCheckPort uint32) {
	t.Helper()
	require.Len(t, locality.LbEndpoints, 1)
	ep := locality.LbEndpoints[0].GetEndpoint()
	return ep.GetAddress().GetSocketAddress().GetAddress(),
		ep.GetAddress().GetSocketAddress().GetPortValue(),
		ep.GetHealthCheckConfig().GetPortValue()
}

// standbyTestPool is a pool whose endpoint picker is test-epp on port 9102, with the given
// annotations.
func standbyTestPool(annotations map[string]string) *gwaiev1.InferencePool {
	return &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool", Namespace: "test-ns", Annotations: annotations},
		Spec: gwaiev1.InferencePoolSpec{
			TargetPorts:       []gwaiev1.Port{{Number: 8080}},
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "test-epp", Port: &gwaiev1.Port{Number: 9102}},
		},
	}
}

func TestStandbyEndpointPickerFromAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		expName     string
		expOK       bool
	}{
		{name: "no annotations"},
		{name: "other annotations only", annotations: map[string]string{processingBodyModeAnnotation: "buffered"}},
		{
			name:        "a standby",
			annotations: map[string]string{standbyEndpointPickerServiceAnnotation: "test-epp-standby"},
			expName:     "test-epp-standby", expOK: true,
		},
		{name: "an empty standby name", annotations: map[string]string{standbyEndpointPickerServiceAnnotation: ""}},
		{
			name:        "a standby name of 63 characters",
			annotations: map[string]string{standbyEndpointPickerServiceAnnotation: strings.Repeat("a", 63)},
			expName:     strings.Repeat("a", 63), expOK: true,
		},
		// No Service can have these names, so they can never resolve.
		{name: "a standby name of 64 characters", annotations: map[string]string{standbyEndpointPickerServiceAnnotation: strings.Repeat("a", 64)}},
		{name: "a standby name with a dot", annotations: map[string]string{standbyEndpointPickerServiceAnnotation: "test-epp.other-ns"}},
		{name: "a standby name with a slash", annotations: map[string]string{standbyEndpointPickerServiceAnnotation: "test/epp"}},
		{name: "a standby name in upper case", annotations: map[string]string{standbyEndpointPickerServiceAnnotation: "Test-EPP"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, ok := standbyEndpointPickerFromAnnotations(standbyTestPool(tc.annotations))
			require.Equal(t, tc.expOK, ok)
			require.Equal(t, tc.expName, name)
			require.Equal(t, tc.expName, getStandbyEndpointPickerStringFromAnnotations(standbyTestPool(tc.annotations)))
		})
	}
}

func TestBuildExtProcClusterForInferencePoolEndpointPicker_Standby(t *testing.T) {
	off, err := buildExtProcClusterForInferencePoolEndpointPicker(standbyTestPool(nil))
	require.NoError(t, err)
	on, err := buildExtProcClusterForInferencePoolEndpointPicker(standbyTestPool(map[string]string{
		standbyEndpointPickerServiceAnnotation: "test-epp-standby",
	}))
	require.NoError(t, err)

	t.Run("off without the annotation", func(t *testing.T) {
		require.Len(t, off.LoadAssignment.Endpoints, 1)
		require.Empty(t, off.HealthChecks)
		require.Nil(t, off.OutlierDetection)
		require.Empty(t, off.TransportSocketMatches)
		require.Equal(t, 10*time.Second, off.ConnectTimeout.AsDuration())
		_, _, healthCheckPort := endpointPickerAddress(t, off.LoadAssignment.Endpoints[0])
		require.Zero(t, healthCheckPort)
	})

	// An annotation value that cannot name a standby must leave the pool exactly as it is without
	// one, not with a second address that can never resolve.
	for name, annotations := range map[string]map[string]string{
		"a standby name no Service can have": {standbyEndpointPickerServiceAnnotation: "Not_A_Service"},
		"an empty standby name":              {standbyEndpointPickerServiceAnnotation: ""},
	} {
		t.Run(name+" changes nothing", func(t *testing.T) {
			c, err := buildExtProcClusterForInferencePoolEndpointPicker(standbyTestPool(annotations))
			require.NoError(t, err)
			require.True(t, proto.Equal(off, c), "cluster must equal the one built without a standby")
		})
	}

	t.Run("the pool's own endpoint picker first, the standby second", func(t *testing.T) {
		require.Len(t, on.LoadAssignment.Endpoints, 2)
		primary, standbyTier := on.LoadAssignment.Endpoints[0], on.LoadAssignment.Endpoints[1]

		require.Equal(t, uint32(0), primary.Priority)
		host, port, healthCheckPort := endpointPickerAddress(t, primary)
		require.Equal(t, "test-epp.test-ns.svc", host)
		require.Equal(t, uint32(9102), port)
		require.Equal(t, uint32(9003), healthCheckPort)

		require.Equal(t, uint32(1), standbyTier.Priority)
		host, port, healthCheckPort = endpointPickerAddress(t, standbyTier)
		// The standby is looked up in the pool's namespace, whatever the annotation says.
		require.Equal(t, "test-epp-standby.test-ns.svc", host)
		require.Equal(t, uint32(9102), port)
		// Requests go to the pool's endpoint picker port, health checks to the health port.
		require.Equal(t, uint32(9003), healthCheckPort)

		// Both stay names for Envoy to resolve, so a standby Service can come and go.
		require.Equal(t, clusterv3.Cluster_STRICT_DNS, on.GetType())
	})

	t.Run("health checks are gRPC, on the health port, on a new connection each time", func(t *testing.T) {
		require.Len(t, on.HealthChecks, 1)
		hc := on.HealthChecks[0]
		// The ext_proc service, which the health port answers for only while the endpoint picker
		// can route.
		require.Equal(t, "envoy.service.ext_proc.v3.ExternalProcessor", hc.GetGrpcHealthCheck().GetServiceName())
		require.Equal(t, time.Second, hc.Interval.AsDuration())
		require.Equal(t, time.Second, hc.Timeout.AsDuration())
		require.Equal(t, time.Second, hc.NoTrafficInterval.AsDuration())
		require.Equal(t, uint32(2), hc.UnhealthyThreshold.GetValue())
		require.Equal(t, uint32(2), hc.HealthyThreshold.GetValue())
		require.NotNil(t, hc.ReuseConnection)
		require.False(t, hc.ReuseConnection.GetValue())
	})

	t.Run("health checks are plaintext, requests keep the cluster's TLS socket", func(t *testing.T) {
		hc := on.HealthChecks[0]
		// The health port is plaintext: a check selects a plaintext socket and asks for no TLS.
		require.Nil(t, hc.TlsOptions)
		require.Len(t, on.TransportSocketMatches, 1)
		match := on.TransportSocketMatches[0]
		require.Equal(t, "envoy.transport_sockets.raw_buffer", match.TransportSocket.Name)
		require.NoError(t, match.TransportSocket.GetTypedConfig().UnmarshalTo(&rawbufferv3.RawBuffer{}))
		require.NotEmpty(t, match.Match.GetFields())
		require.True(t, proto.Equal(match.Match, hc.TransportSocketMatchCriteria),
			"the health check must select the plaintext socket, and nothing else")

		// Requests select a socket by endpoint metadata. No endpoint has any, so none matches the
		// plaintext socket and every request uses the cluster's own socket, which is still TLS.
		for _, locality := range on.LoadAssignment.Endpoints {
			require.Nil(t, locality.LbEndpoints[0].Metadata)
		}
		require.Equal(t, "envoy.transport_sockets.tls", on.TransportSocket.Name)
		require.NoError(t, on.TransportSocket.GetTypedConfig().UnmarshalTo(&tlsv3.UpstreamTlsContext{}))
		require.True(t, proto.Equal(off.TransportSocket, on.TransportSocket))
	})

	t.Run("one connection failure takes an endpoint picker out for new requests", func(t *testing.T) {
		od := on.OutlierDetection
		require.NotNil(t, od)
		require.True(t, od.SplitExternalLocalOriginErrors)
		require.Equal(t, uint32(1), od.ConsecutiveLocalOriginFailure.GetValue())
		require.Equal(t, uint32(100), od.EnforcingConsecutiveLocalOriginFailure.GetValue())
		require.Equal(t, uint32(1), od.ConsecutiveGatewayFailure.GetValue())
		require.Equal(t, uint32(100), od.EnforcingConsecutiveGatewayFailure.GetValue())
		// An endpoint picker that answers is never taken out for what it answers.
		require.Equal(t, uint32(0), od.EnforcingConsecutive_5Xx.GetValue())
		require.Equal(t, uint32(0), od.EnforcingSuccessRate.GetValue())
		require.Equal(t, 5*time.Second, od.BaseEjectionTime.AsDuration())
		// Either endpoint picker may be the one taken out, and each is all of its priority.
		require.Equal(t, uint32(100), od.MaxEjectionPercent.GetValue())
	})

	t.Run("a request does not wait ten seconds to connect", func(t *testing.T) {
		require.Equal(t, time.Second, on.ConnectTimeout.AsDuration())
	})

	t.Run("nothing else changes", func(t *testing.T) {
		c := proto.Clone(on).(*clusterv3.Cluster)
		c.LoadAssignment = off.LoadAssignment
		c.ConnectTimeout = off.ConnectTimeout
		c.HealthChecks = nil
		c.TransportSocketMatches = nil
		c.OutlierDetection = nil
		require.True(t, proto.Equal(off, c))
	})

	t.Run("the default endpoint picker port", func(t *testing.T) {
		pool := standbyTestPool(map[string]string{standbyEndpointPickerServiceAnnotation: "test-epp-standby"})
		pool.Spec.EndpointPickerRef.Port = nil
		c, err := buildExtProcClusterForInferencePoolEndpointPicker(pool)
		require.NoError(t, err)
		require.Len(t, c.LoadAssignment.Endpoints, 2)
		for _, locality := range c.LoadAssignment.Endpoints {
			_, port, healthCheckPort := endpointPickerAddress(t, locality)
			require.Equal(t, uint32(defaultEndpointPickerPort), port)
			require.Equal(t, uint32(9003), healthCheckPort)
		}
	})
}

// The extension server sees a pool once, when its route is translated, and rebuilds it from a
// reference kept on the route's cluster when it builds the endpoint picker cluster. The standby
// has to survive that round trip, and a pool without one has to keep the reference it always had:
// the reference is part of the cluster, and a cluster that changed would be replaced on the
// proxies, resetting the requests open on it.
func TestInferencePoolReference_Standby(t *testing.T) {
	reference := func(t *testing.T, pool *gwaiev1.InferencePool) (*corev3.Metadata, string) {
		t.Helper()
		metadata := &corev3.Metadata{}
		buildEPPMetadata(metadata, pool)
		return metadata, metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace].
			Fields[internalMetadataInferencePoolKey].GetStringValue()
	}

	t.Run("a pool without a standby keeps its reference", func(t *testing.T) {
		for name, annotations := range map[string]map[string]string{
			"no annotations":                     nil,
			"a standby name no Service can have": {standbyEndpointPickerServiceAnnotation: "Not_A_Service"},
		} {
			t.Run(name, func(t *testing.T) {
				metadata, encoded := reference(t, standbyTestPool(annotations))
				require.Equal(t, "test-ns/test-pool/test-epp/9102/duplex/false/false", encoded)
				parsed := getInferencePoolByMetadata(metadata)
				require.NotNil(t, parsed)
				_, ok := standbyEndpointPickerFromAnnotations(parsed)
				require.False(t, ok)
			})
		}
	})

	t.Run("a pool with a standby carries it", func(t *testing.T) {
		pool := standbyTestPool(map[string]string{standbyEndpointPickerServiceAnnotation: "test-epp-standby"})
		metadata, encoded := reference(t, pool)
		require.Equal(t, "test-ns/test-pool/test-epp/9102/duplex/false/false/test-epp-standby", encoded)

		parsed := getInferencePoolByMetadata(metadata)
		require.NotNil(t, parsed)
		name, ok := standbyEndpointPickerFromAnnotations(parsed)
		require.True(t, ok)
		require.Equal(t, "test-epp-standby", name)

		// The cluster built from the reference is the one built from the pool itself.
		fromPool, err := buildExtProcClusterForInferencePoolEndpointPicker(pool)
		require.NoError(t, err)
		fromReference, err := buildExtProcClusterForInferencePoolEndpointPicker(parsed)
		require.NoError(t, err)
		require.True(t, proto.Equal(fromPool, fromReference))
	})

	// The standby field follows the keepalive field, and neither changes the other.
	t.Run("a pool with a standby and keepalive carries both", func(t *testing.T) {
		pool := standbyTestPool(map[string]string{
			standbyEndpointPickerServiceAnnotation: "test-epp-standby",
			endpointPickerKeepaliveAnnotation:      "true",
		})
		metadata, encoded := reference(t, pool)
		require.Equal(t, "test-ns/test-pool/test-epp/9102/duplex/false/true/test-epp-standby", encoded)

		parsed := getInferencePoolByMetadata(metadata)
		require.NotNil(t, parsed)
		require.True(t, getEndpointPickerKeepaliveFromAnnotations(parsed))
		c, err := buildExtProcClusterForInferencePoolEndpointPicker(parsed)
		require.NoError(t, err)
		require.Len(t, c.LoadAssignment.Endpoints, 2)
		require.NotNil(t, http2OptionsOfEndpointPickerCluster(t, c).GetConnectionKeepalive())

		// Keepalive alone gives the same HTTP/2 options, and a standby alone the same endpoints.
		keepaliveOnly, err := buildExtProcClusterForInferencePoolEndpointPicker(standbyTestPool(map[string]string{endpointPickerKeepaliveAnnotation: "true"}))
		require.NoError(t, err)
		require.True(t, proto.Equal(keepaliveOnly.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"],
			c.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"]))
		standbyOnly, err := buildExtProcClusterForInferencePoolEndpointPicker(standbyTestPool(map[string]string{standbyEndpointPickerServiceAnnotation: "test-epp-standby"}))
		require.NoError(t, err)
		require.True(t, proto.Equal(standbyOnly.LoadAssignment, c.LoadAssignment))
	})

	// A reference written before either field was added is a pool with neither.
	t.Run("a six-field reference is a pool without a standby", func(t *testing.T) {
		metadata := &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
			internalapi.InternalEndpointMetadataNamespace: {Fields: map[string]*structpb.Value{
				internalMetadataInferencePoolKey: structpb.NewStringValue("test-ns/test-pool/test-epp/9102/duplex/false"),
			}},
		}}
		parsed := getInferencePoolByMetadata(metadata)
		require.NotNil(t, parsed)
		_, ok := standbyEndpointPickerFromAnnotations(parsed)
		require.False(t, ok)
	})

	t.Run("a reference with any other number of fields is not a pool", func(t *testing.T) {
		for _, encoded := range []string{
			"test-ns/test-pool/test-epp/9102/duplex",
			"test-ns/test-pool/test-epp/9102/duplex/false/false/test-epp-standby/extra",
		} {
			metadata := &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
				internalapi.InternalEndpointMetadataNamespace: {Fields: map[string]*structpb.Value{
					internalMetadataInferencePoolKey: structpb.NewStringValue(encoded),
				}},
			}}
			require.Nil(t, getInferencePoolByMetadata(metadata), encoded)
		}
	})
}

func routeClusterWithInferencePoolReference(name, reference string) *clusterv3.Cluster {
	return &clusterv3.Cluster{
		Name: name,
		Metadata: &corev3.Metadata{
			FilterMetadata: map[string]*structpb.Struct{
				internalapi.InternalEndpointMetadataNamespace: {
					Fields: map[string]*structpb.Value{
						internalMetadataInferencePoolKey: structpb.NewStringValue(reference),
					},
				},
			},
		},
	}
}

// A standby is one pool's own: a pool that names one gets it, and the pool beside it does not.
func TestBuildClustersForInferencePoolEndpointPickers_Standby(t *testing.T) {
	result, err := buildClustersForInferencePoolEndpointPickers([]*clusterv3.Cluster{
		routeClusterWithInferencePoolReference("route-a", "test-ns/pool-a/pool-a-epp/9002/duplex/false/false/pool-a-epp-standby"),
		routeClusterWithInferencePoolReference("route-b", "test-ns/pool-b/pool-b-epp/9002/duplex/false/false"),
	})
	require.NoError(t, err)
	require.Len(t, result, 2)

	require.Len(t, result[0].LoadAssignment.Endpoints, 2)
	host, _, _ := endpointPickerAddress(t, result[0].LoadAssignment.Endpoints[0])
	require.Equal(t, "pool-a-epp.test-ns.svc", host)
	host, _, _ = endpointPickerAddress(t, result[0].LoadAssignment.Endpoints[1])
	require.Equal(t, "pool-a-epp-standby.test-ns.svc", host)
	require.Len(t, result[0].HealthChecks, 1)

	require.Len(t, result[1].LoadAssignment.Endpoints, 1)
	require.Empty(t, result[1].HealthChecks)
	require.Nil(t, result[1].OutlierDetection)
}

// TestPostTranslateModify_StandbyEndpointPicker checks the standby through the call Envoy Gateway
// makes, so it covers the annotation reaching the cluster the proxy receives.
func TestPostTranslateModify_StandbyEndpointPicker(t *testing.T) {
	pickerCluster := func(t *testing.T, s *Server, reference string) *clusterv3.Cluster {
		t.Helper()
		resp, err := s.PostTranslateModify(context.Background(), &egextension.PostTranslateModifyRequest{
			Clusters: []*clusterv3.Cluster{routeClusterWithInferencePoolReference("httproute/test-ns/test-route/rule/0", reference)},
		})
		require.NoError(t, err)
		for _, c := range resp.Clusters {
			if c.Name == "envoy.clusters.endpointpicker_test-pool_test-ns_ext_proc" {
				return c
			}
		}
		require.Fail(t, "no endpoint picker cluster in the response")
		return nil
	}
	s, err := New(newFakeClient(), logr.Discard(), udsPath, false, nil, nil, "envoy-ai-gateway-ratelimit.envoy-gateway-system", 5, false)
	require.NoError(t, err)
	const withoutStandby = "test-ns/test-pool/test-epp/9002/duplex/false/false"
	const withStandby = withoutStandby + "/test-epp-standby"

	t.Run("a pool without a standby", func(t *testing.T) {
		c := pickerCluster(t, s, withoutStandby)
		require.Len(t, c.LoadAssignment.Endpoints, 1)
		require.Empty(t, c.HealthChecks)
	})

	t.Run("a pool with a standby", func(t *testing.T) {
		c := pickerCluster(t, s, withStandby)
		require.Len(t, c.LoadAssignment.Endpoints, 2)
		host, port, healthCheckPort := endpointPickerAddress(t, c.LoadAssignment.Endpoints[1])
		require.Equal(t, "test-epp-standby.test-ns.svc", host)
		require.Equal(t, uint32(9002), port)
		require.Equal(t, uint32(9003), healthCheckPort)
		require.Len(t, c.HealthChecks, 1)
	})

	// The proxy replaces a cluster whose definition changes, and that resets the requests on it.
	// So the same pool must give the same cluster every time.
	t.Run("the cluster is the same on every translation", func(t *testing.T) {
		firstBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(pickerCluster(t, s, withStandby))
		require.NoError(t, err)
		for range 5 {
			again, err := proto.MarshalOptions{Deterministic: true}.Marshal(pickerCluster(t, s, withStandby))
			require.NoError(t, err)
			require.Equal(t, firstBytes, again)
		}
	})
}
