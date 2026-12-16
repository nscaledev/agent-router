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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/envoyproxy/ai-gateway/internal/filterapi"
	"github.com/envoyproxy/ai-gateway/internal/json"
	"github.com/envoyproxy/ai-gateway/internal/version"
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
			{MetadataKey: "output_token", Type: filterapi.LLMRequestCostTypeOutputToken},
			{MetadataKey: "total_token", Type: filterapi.LLMRequestCostTypeTotalToken},
			{MetadataKey: "some_cel", Type: filterapi.LLMRequestCostTypeCEL, CEL: "input_tokens * 3u + cached_input_tokens + output_tokens * 5u"},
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
	// replaced the first chunk's, rather than being added to them or left stale.
	const upstreamBody = `{"id":"chatcmpl-disconnect","model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}],"usage":{"prompt_tokens":8,"completion_tokens":1,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":3}}}
{"id":"chatcmpl-disconnect","model":"gpt-4o","choices":[{"index":0,"delta":{"content":" there"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,"prompt_tokens_details":{"cached_tokens":4}}}`
	// The converted delta for the second chunk. The response body passes through the extproc before it reaches
	// the client, so once the client reads this, the extproc has recorded the second chunk's usage.
	const lastDelta = `"delta":{"type":"text_delta","text":" there"}`

	for _, tc := range []struct {
		name    string
		backend string
		// expBilling is nil when nothing is billed.
		expBilling *disconnectBilling
	}{
		{
			name:    "continuous usage stats on",
			backend: "openai-continuous-usage",
			// Input is the whole prompt: 6 uncached + 4 cached. CEL: 10*3 + 4 + 2*5 = 44.
			expBilling: &disconnectBilling{input: 10, cachedInput: 4, output: 2, total: 12, cel: 44},
		},
		{
			// The backend sends the same running usage unasked, and the converter ignores it, as before.
			name:    "continuous usage stats off",
			backend: "openai",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCaseID := fmt.Sprintf("client-disconnect-%s-%d", tc.backend, time.Now().UnixNano())
			streamUntilDisconnect(t, env.EnvoyListenerPort(), tc.backend, testCaseID, upstreamBody, lastDelta)

			// The access log is written once the stream is torn down, and Envoy flushes it on an interval
			// (10s by default), so the line can trail the disconnect by several seconds.
			var lines []disconnectAccessLogLine
			require.Eventually(t, func() bool {
				lines = accessLogLinesFor(t, env.EnvoyStdout(), testCaseID)
				return len(lines) > 0
			}, 30*time.Second, 200*time.Millisecond, "no access log line for %s", testCaseID)

			// One request, one log line: the billing fields are written once.
			require.Len(t, lines, 1)
			line := lines[0]
			// Proves the client really disconnected mid-stream rather than the stream completing.
			require.Equal(t, "downstream_remote_disconnect", line.ResponseCodeDetails)

			if tc.expBilling == nil {
				require.Nil(t, line.UsedToken, "input tokens")
				require.Nil(t, line.CachedInputToken, "cached input tokens")
				require.Nil(t, line.OutputToken, "output tokens")
				require.Nil(t, line.TotalToken, "total tokens")
				require.Nil(t, line.SomeCel, "CEL cost")
				return
			}
			require.Equal(t, *tc.expBilling, disconnectBilling{
				input:       derefOrNegative(line.UsedToken),
				cachedInput: derefOrNegative(line.CachedInputToken),
				output:      derefOrNegative(line.OutputToken),
				total:       derefOrNegative(line.TotalToken),
				cel:         derefOrNegative(line.SomeCel),
			})
		})
	}
}

// disconnectBilling is the billing a disconnected request is expected to record.
type disconnectBilling struct {
	input, cachedInput, output, total, cel float64
}

// disconnectAccessLogLine is a line of the stdout access log in envoy.yaml. A billing field is nil when the
// request had no such metadata.
type disconnectAccessLogLine struct {
	TestCaseID          string   `json:"test_case_id"`
	ResponseCodeDetails string   `json:"response_code_details"`
	UsedToken           *float64 `json:"used_token"`
	CachedInputToken    *float64 `json:"cached_input_token"`
	OutputToken         *float64 `json:"output_token"`
	TotalToken          *float64 `json:"total_token"`
	SomeCel             *float64 `json:"some_cel"`
}

// streamUntilDisconnect streams a converted Anthropic request whose upstream stalls after upstreamBody, reads
// the response until it contains lastDelta, and then disconnects.
func streamUntilDisconnect(t *testing.T, listenerPort int, backend, testCaseID, upstreamBody, lastDelta string) {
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
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		received.WriteString(scanner.Text() + "\n")
		if strings.Contains(scanner.Text(), lastDelta) {
			// Disconnect while the upstream still holds the stream open.
			cancel()
			return
		}
	}
	t.Fatalf("stream ended before %s (err: %v); received:\n%s", lastDelta, scanner.Err(), received.String())
}

// accessLogLinesFor returns the access log lines for the test case.
func accessLogLinesFor(t *testing.T, accessLog, testCaseID string) []disconnectAccessLogLine {
	var lines []disconnectAccessLogLine
	scanner := bufio.NewScanner(strings.NewReader(accessLog))
	for scanner.Scan() {
		var l disconnectAccessLogLine
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			continue // Envoy's stdout also carries func-e's startup output.
		}
		if l.TestCaseID == testCaseID {
			t.Logf("access log line: %s", scanner.Text())
			lines = append(lines, l)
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
