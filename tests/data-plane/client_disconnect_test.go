// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package dataplane

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/version"
	"github.com/envoyproxy/ai-gateway/tests/internal/dataplaneenv"
	"github.com/envoyproxy/ai-gateway/tests/internal/testupstreamlib"
)

// TestAnthropicStreamClientDisconnectBillsRunningUsage streams /anthropic/v1/messages to an OpenAI-compatible
// backend that sends running usage on every chunk and then stalls before its final usage-only chunk. The client
// disconnects part-way through, so billing can only come from the running usage. With continuousUsageStats on,
// the access log bills the latest chunk's cumulative totals; off, it bills nothing.
func TestAnthropicStreamClientDisconnectBillsRunningUsage(t *testing.T) {
	config := &filterapi.Config{
		Version: version.Parse(),
		// The keys match the stdout access log format in envoy.yaml.
		GlobalLLMRequestCosts: []filterapi.GlobalLLMRequestCost{
			{MetadataKey: "used_token", Type: filterapi.LLMRequestCostTypeInputToken},
			{MetadataKey: "cached_input_token", Type: filterapi.LLMRequestCostTypeCachedInputToken},
			{MetadataKey: "cache_creation_input_token", Type: filterapi.LLMRequestCostTypeCacheCreationInputToken},
			{MetadataKey: "output_token", Type: filterapi.LLMRequestCostTypeOutputToken},
			{MetadataKey: "total_token", Type: filterapi.LLMRequestCostTypeTotalToken},
			{MetadataKey: "some_cel", Type: filterapi.LLMRequestCostTypeCEL, CEL: "input_tokens * 3u + cached_input_tokens + cache_creation_input_tokens * 7u + output_tokens * 5u"},
		},
		Backends: []filterapi.Backend{
			testUpstreamOpenAIBackend,
			testUpstreamOpenAIContinuousUsageBackend,
		},
	}
	configBytes, err := yaml.Marshal(config)
	require.NoError(t, err)
	env := startTestEnvironment(t, string(configBytes), true, false)

	// Two content chunks, each carrying the cumulative usage so far, and every count changes between them. The
	// stream then stalls: no final usage-only chunk and no [DONE]. Billing the second chunk's totals means they
	// replaced the first chunk's, rather than being added to them or left stale. Both chunks repeat
	// prompt_tokens_details; a backend that sends it only on the first chunk is not covered here.
	const upstreamBody = `{"id":"chatcmpl-disconnect","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":3,"cache_write_tokens":1}}}
{"id":"chatcmpl-disconnect","model":"gpt-4o","choices":[{"index":0,"delta":{"content":" there"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":2}}}`
	// The text of the second chunk. The response body passes through the extproc before it reaches the client,
	// so once the client reads its converted delta, the extproc has recorded the second chunk's usage.
	const lastText = " there"

	for _, tc := range []struct {
		name    string
		backend string
		// expBilling is nil when nothing is billed.
		expBilling *disconnectBilling
	}{
		{
			name:    "continuous usage stats on",
			backend: "openai-continuous-usage",
			// Input is the whole prompt: 4 uncached + 4 cached + 2 cache writes. CEL: 10*3 + 4 + 2*7 + 2*5 = 58.
			expBilling: &disconnectBilling{input: 10, cachedInput: 4, cacheCreation: 2, output: 2, total: 12, cel: 58},
		},
		{
			// The backend sends the same running usage unasked, and the converter ignores it, as before.
			name:    "continuous usage stats off",
			backend: "openai",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCaseID := fmt.Sprintf("client-disconnect-%s-%d", tc.backend, time.Now().UnixNano())
			streamUntilDisconnect(t, env.EnvoyListenerPort(), tc.backend, testCaseID, upstreamBody, lastText)
			waitForAccessLogLine(t, env, testCaseID)

			// Envoy writes access log lines in order, so once a later request's line is out, any second line for
			// the disconnected request would be out too.
			sentinelID := testCaseID + "-sentinel"
			sendSentinelRequest(t, env.EnvoyListenerPort(), sentinelID)
			waitForAccessLogLine(t, env, sentinelID)

			// One request, one log line: the billing fields are written once.
			lines := accessLogLinesFor(env.EnvoyStdout(), testCaseID)
			require.Len(t, lines, 1)
			var line disconnectAccessLogLine
			require.NoError(t, json.Unmarshal([]byte(lines[0]), &line), lines[0])
			t.Logf("access log line: %s", lines[0])
			// Proves the client really disconnected mid-stream rather than the stream completing.
			require.Equal(t, "downstream_remote_disconnect", line.ResponseCodeDetails)

			if tc.expBilling == nil {
				require.Nil(t, line.UsedToken, "input tokens")
				require.Nil(t, line.CachedInputToken, "cached input tokens")
				require.Nil(t, line.CacheCreationToken, "cache creation input tokens")
				require.Nil(t, line.OutputToken, "output tokens")
				require.Nil(t, line.TotalToken, "total tokens")
				require.Nil(t, line.SomeCel, "CEL cost")
				return
			}
			require.Equal(t, *tc.expBilling, disconnectBilling{
				input:         derefOrNegative(line.UsedToken),
				cachedInput:   derefOrNegative(line.CachedInputToken),
				cacheCreation: derefOrNegative(line.CacheCreationToken),
				output:        derefOrNegative(line.OutputToken),
				total:         derefOrNegative(line.TotalToken),
				cel:           derefOrNegative(line.SomeCel),
			})
		})
	}
}

// disconnectBilling is the billing a disconnected request is expected to record.
type disconnectBilling struct {
	input, cachedInput, cacheCreation, output, total, cel float64
}

// disconnectAccessLogLine is a line of the stdout access log in envoy.yaml. A billing field is nil when the
// request had no such metadata.
type disconnectAccessLogLine struct {
	TestCaseID          string   `json:"test_case_id"`
	ResponseCodeDetails string   `json:"response_code_details"`
	UsedToken           *float64 `json:"used_token"`
	CachedInputToken    *float64 `json:"cached_input_token"`
	CacheCreationToken  *float64 `json:"cache_creation_input_token"`
	OutputToken         *float64 `json:"output_token"`
	TotalToken          *float64 `json:"total_token"`
	SomeCel             *float64 `json:"some_cel"`
}

// streamUntilDisconnect streams a converted Anthropic request whose upstream stalls after upstreamBody, reads
// the response until a text delta carries lastText, and then disconnects.
func streamUntilDisconnect(t *testing.T, listenerPort int, backend, testCaseID, upstreamBody, lastText string) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("http://localhost:%d/anthropic/v1/messages", listenerPort),
		strings.NewReader(`{"model":"claude-test","max_tokens":100,"messages":[{"role":"user","content":"Say hi"}],"stream":true}`))
	require.NoError(t, err)
	req.Header.Set("x-test-backend", backend)
	req.Header.Set("x-test-case-id", testCaseID)
	req.Header.Set(testupstreamlib.ResponseTypeKey, "sse")
	req.Header.Set(testupstreamlib.ResponseHoldOpenKey, "true")
	req.Header.Set(testupstreamlib.ExpectedPathHeaderKey, base64.StdEncoding.EncodeToString([]byte("/v1/chat/completions")))
	req.Header.Set(testupstreamlib.ResponseBodyHeaderKey, base64.StdEncoding.EncodeToString([]byte(upstreamBody)))

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var received strings.Builder
	matched := false
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		received.WriteString(scanner.Text() + "\n")
		if matched && scanner.Text() == "" {
			cancel() // The event is complete, and the upstream still holds the stream open.
			return
		}
		data, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &event), data)
		if event.Type == "content_block_delta" && event.Delta.Type == "text_delta" && event.Delta.Text == lastText {
			matched = true
		}
	}
	t.Fatalf("stream ended before a text delta of %q (err: %v); received:\n%s", lastText, scanner.Err(), received.String())
}

// sendSentinelRequest sends a request that completes normally, so it gets an access log line of its own.
func sendSentinelRequest(t *testing.T, listenerPort int, testCaseID string) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://localhost:%d/v1/models", listenerPort), nil)
	require.NoError(t, err)
	req.Header.Set("x-test-backend", "openai")
	req.Header.Set("x-test-case-id", testCaseID)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// waitForAccessLogLine waits for an access log line for the test case. Envoy flushes the access log on an
// interval (10s by default), so a line can trail its request by several seconds.
func waitForAccessLogLine(t *testing.T, env *dataplaneenv.TestEnvironment, testCaseID string) {
	require.Eventually(t, func() bool {
		return len(accessLogLinesFor(env.EnvoyStdout(), testCaseID)) > 0
	}, 30*time.Second, 200*time.Millisecond, "no access log line for %s", testCaseID)
}

// accessLogLinesFor returns the raw access log lines for the test case. It matches on the test case ID alone,
// so a line whose other fields do not decode is still counted.
func accessLogLinesFor(accessLog, testCaseID string) []string {
	var lines []string
	scanner := bufio.NewScanner(strings.NewReader(accessLog))
	for scanner.Scan() {
		var l struct {
			TestCaseID string `json:"test_case_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			continue // Envoy's stdout also carries func-e's startup output.
		}
		if l.TestCaseID == testCaseID {
			lines = append(lines, scanner.Text())
		}
	}
	return lines
}

// derefOrNegative returns *v, or -1 when the field is absent, so a missing field fails the comparison.
func derefOrNegative(v *float64) float64 {
	if v == nil {
		return -1
	}
	return *v
}
