// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	upstreamsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

// http2OptionsOfEndpointPickerCluster returns the HTTP/2 options of an endpoint picker cluster.
func http2OptionsOfEndpointPickerCluster(t *testing.T, cluster *clusterv3.Cluster) *corev3.Http2ProtocolOptions {
	t.Helper()
	anyOpts, ok := cluster.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"]
	require.True(t, ok)
	opts := &upstreamsv3.HttpProtocolOptions{}
	require.NoError(t, anyOpts.UnmarshalTo(opts))
	http2Opts := opts.GetExplicitHttpConfig().GetHttp2ProtocolOptions()
	// A cluster that lost HTTP/2 altogether would also have no keepalive, so require the options.
	require.NotNil(t, http2Opts)
	return http2Opts
}

func keepaliveTestPool(annotations map[string]string) *gwaiev1.InferencePool {
	return &gwaiev1.InferencePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pool", Namespace: "test-ns", Annotations: annotations},
		Spec: gwaiev1.InferencePoolSpec{
			EndpointPickerRef: &gwaiev1.EndpointPickerRef{Name: "test-picker"},
		},
	}
}

func TestGetEndpointPickerKeepaliveFromAnnotations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		exp         bool
	}{
		{name: "no annotations", exp: false},
		{name: "annotation unset", annotations: map[string]string{processingBodyModeAnnotation: "buffered"}, exp: false},
		{name: "true", annotations: map[string]string{endpointPickerKeepaliveAnnotation: "true"}, exp: true},
		{name: "false", annotations: map[string]string{endpointPickerKeepaliveAnnotation: "false"}, exp: false},
		{name: "values are case-sensitive", annotations: map[string]string{endpointPickerKeepaliveAnnotation: "True"}, exp: false},
		{name: "any other value", annotations: map[string]string{endpointPickerKeepaliveAnnotation: "15s"}, exp: false},
		{name: "empty", annotations: map[string]string{endpointPickerKeepaliveAnnotation: ""}, exp: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := keepaliveTestPool(tc.annotations)
			assert.Equal(t, tc.exp, getEndpointPickerKeepaliveFromAnnotations(pool))
			expString := "false"
			if tc.exp {
				expString = "true"
			}
			assert.Equal(t, expString, getEndpointPickerKeepaliveStringFromAnnotations(pool))
		})
	}
}

func TestBuildExtProcClusterForInferencePoolEndpointPicker_Keepalive(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		cluster, err := buildExtProcClusterForInferencePoolEndpointPicker(keepaliveTestPool(nil))
		require.NoError(t, err)
		assert.Nil(t, http2OptionsOfEndpointPickerCluster(t, cluster).GetConnectionKeepalive())
	})

	t.Run("enabled by the annotation", func(t *testing.T) {
		cluster, err := buildExtProcClusterForInferencePoolEndpointPicker(
			keepaliveTestPool(map[string]string{endpointPickerKeepaliveAnnotation: "true"}))
		require.NoError(t, err)
		keepalive := http2OptionsOfEndpointPickerCluster(t, cluster).GetConnectionKeepalive()
		require.NotNil(t, keepalive)
		assert.Equal(t, 15*time.Second, keepalive.GetInterval().AsDuration())
		assert.Equal(t, 5*time.Second, keepalive.GetTimeout().AsDuration())
	})
}

// TestBuildAndParseMetadata_EndpointPickerKeepalive ensures the keepalive annotation survives the
// metadata round trip and reaches the endpoint picker cluster. The cluster is built from the pool
// parsed out of the metadata, not from the original InferencePool, so an annotation that isn't
// encoded into the metadata would be silently dropped.
func TestBuildAndParseMetadata_EndpointPickerKeepalive(t *testing.T) {
	encoded := func(t *testing.T, metadata *corev3.Metadata) string {
		t.Helper()
		return metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace].
			Fields[internalMetadataInferencePoolKey].GetStringValue()
	}

	t.Run("enabled", func(t *testing.T) {
		metadata := &corev3.Metadata{}
		buildEPPMetadata(metadata, keepaliveTestPool(map[string]string{endpointPickerKeepaliveAnnotation: "true"}))
		assert.Equal(t, "test-ns/test-pool/test-picker/9002/duplex/false/true", encoded(t, metadata))

		parsedPool := getInferencePoolByMetadata(metadata)
		require.NotNil(t, parsedPool)
		assert.Equal(t, "true", parsedPool.Annotations[endpointPickerKeepaliveAnnotation])

		cluster, err := buildExtProcClusterForInferencePoolEndpointPicker(parsedPool)
		require.NoError(t, err)
		assert.NotNil(t, http2OptionsOfEndpointPickerCluster(t, cluster).GetConnectionKeepalive())
	})

	// A raw annotation value must not be able to add a "/" to the encoded metadata.
	t.Run("a value with a slash is encoded as disabled", func(t *testing.T) {
		metadata := &corev3.Metadata{}
		buildEPPMetadata(metadata, keepaliveTestPool(map[string]string{endpointPickerKeepaliveAnnotation: "true/x"}))
		assert.Equal(t, "test-ns/test-pool/test-picker/9002/duplex/false/false", encoded(t, metadata))
		parsedPool := getInferencePoolByMetadata(metadata)
		require.NotNil(t, parsedPool)
		assert.Equal(t, "false", parsedPool.Annotations[endpointPickerKeepaliveAnnotation])
	})
}

// TestGetInferencePoolByMetadata_SixFieldFormat ensures metadata written before the
// endpointPickerKeepalive field was added is still parsed, with keepalive disabled. An older
// controller can write this format during an upgrade.
func TestGetInferencePoolByMetadata_SixFieldFormat(t *testing.T) {
	withReference := func(reference string) *corev3.Metadata {
		return &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{
			internalapi.InternalEndpointMetadataNamespace: {Fields: map[string]*structpb.Value{
				internalMetadataInferencePoolKey: structpb.NewStringValue(reference),
			}},
		}}
	}

	pool := getInferencePoolByMetadata(withReference("test-ns/test-pool/test-picker/9002/buffered/true"))
	require.NotNil(t, pool)
	assert.Equal(t, "test-pool", pool.Name)
	assert.Equal(t, "test-ns", pool.Namespace)
	assert.Equal(t, "test-picker", string(pool.Spec.EndpointPickerRef.Name))
	assert.Equal(t, gwaiev1.PortNumber(9002), pool.Spec.EndpointPickerRef.Port.Number)
	assert.Equal(t, "buffered", pool.Annotations[processingBodyModeAnnotation])
	assert.Equal(t, "true", pool.Annotations[allowModeOverrideAnnotation])
	assert.Equal(t, "false", pool.Annotations[endpointPickerKeepaliveAnnotation])

	cluster, err := buildExtProcClusterForInferencePoolEndpointPicker(pool)
	require.NoError(t, err)
	assert.Nil(t, http2OptionsOfEndpointPickerCluster(t, cluster).GetConnectionKeepalive())

	for _, reference := range []string{
		"test-ns/test-pool/test-picker/9002/buffered",
		"test-ns/test-pool/test-picker/9002/buffered/true/true/test-picker-standby/extra",
	} {
		assert.Nil(t, getInferencePoolByMetadata(withReference(reference)), reference)
	}
}
