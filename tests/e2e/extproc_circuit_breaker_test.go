// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/envoyproxy/ai-gateway/tests/internal/e2elib"
)

// Test_ExtProcCircuitBreaker checks that the GatewayConfig's extProc.circuitBreaker reaches the
// ai-gateway-extproc-uds cluster of a running Envoy, that changing only those limits updates
// the same Envoy pod without restarting anything, and that deleting the GatewayConfig restores
// the defaults.
func Test_ExtProcCircuitBreaker(t *testing.T) {
	const (
		manifest      = "testdata/extproc_circuit_breaker.yaml"
		name          = "envoy-ai-gateway-extproc-circuit-breaker"
		envoySelector = "gateway.envoyproxy.io/owning-gateway-name=" + name
	)
	require.NoError(t, e2elib.KubectlApplyManifest(t.Context(), manifest))
	t.Cleanup(func() {
		_ = e2elib.KubectlDeleteManifest(context.Background(), manifest)
	})
	e2elib.RequireWaitForGatewayPodReady(t, envoySelector)
	// Creating the Gateway and its GatewayConfig together rolls the Envoy Deployment once, when
	// the controller first stamps its pod template; wait for that to settle before recording.
	requireSingleEnvoyPod(t, envoySelector)
	e2elib.RequireWaitForGatewayPodReady(t, envoySelector)

	podBefore := envoyPodState(t, envoySelector)
	generationBefore := envoyDeploymentGeneration(t, envoySelector)
	t.Logf("Envoy pod before the change: %s, Deployment generation %s", podBefore, generationBefore)
	admin := portForwardEnvoyAdmin(t, podBefore.name)

	requireEventuallyUDSLimits(t, admin, 9000, 9001)
	reconcileBefore := envoyPodReconcileUUID(t, envoySelector)

	// Change only the limits: no other resource moves, so nothing else can trigger the update.
	require.NoError(t, e2elib.Kubectl(t.Context(), "patch", "gatewayconfig", "-n", "default", name,
		"--type=merge", "-p", `{"spec":{"extProc":{"circuitBreaker":{"maxParallelRequests":9100,"maxPendingRequests":9101}}}}`).Run())
	requireEventuallyUDSLimits(t, admin, 9100, 9101)
	requireWorkloadReconciledSince(t, envoySelector, reconcileBefore)
	requireNoRollout(t, envoySelector, podBefore, generationBefore)

	// Deleting the GatewayConfig restores the defaults on the same pod.
	require.NoError(t, e2elib.Kubectl(t.Context(), "delete", "gatewayconfig", "-n", "default", name).Run())
	requireEventuallyUDSLimits(t, admin, 8192, 8192)
}

// requireWorkloadReconciledSince waits until the Gateway controller has annotated the Envoy pod
// with a new reconcile UUID. The controller writes that annotation and then, in the same call,
// patches the Deployment template if the extproc hash changed, so once the UUID moves any rollout
// the change caused has already been requested.
func requireWorkloadReconciledSince(t *testing.T, selector, uuidBefore string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return envoyPodReconcileUUID(t, selector) != uuidBefore
	}, 2*time.Minute, 2*time.Second, "the Gateway controller did not reconcile the Envoy workload")
}

// envoyPodReconcileUUID returns the UUID the Gateway controller last stamped on the Envoy pod.
func envoyPodReconcileUUID(t *testing.T, selector string) string {
	t.Helper()
	cmd := e2elib.Kubectl(t.Context(), "get", "pod", "-n", e2elib.EnvoyGatewayNamespace, "--selector="+selector,
		"-o", `jsonpath={.items[*].metadata.annotations.aigateway\.envoyproxy\.io/uuid}`)
	cmd.Stdout = nil
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

// requireNoRollout checks, over a window after the controller reconciled the change, that the
// Envoy Deployment template was not changed and the pod was neither replaced nor restarted.
// Envoy can show new limits before the controller patches the workload, so a single check right
// after the limits change could pass ahead of a rollout.
func requireNoRollout(t *testing.T, selector string, podBefore podState, generationBefore string) {
	t.Helper()
	for i := range 10 {
		if i > 0 {
			time.Sleep(3 * time.Second)
		}
		require.Equal(t, generationBefore, envoyDeploymentGeneration(t, selector), "the Envoy Deployment template changed")
		require.Equal(t, podBefore, envoyPodState(t, selector), "the Envoy pod was replaced or restarted")
	}
}

// envoyDeploymentGeneration returns the generation of the Envoy Deployment for the selector,
// which moves on any change to its pod template.
func envoyDeploymentGeneration(t *testing.T, selector string) string {
	t.Helper()
	cmd := e2elib.Kubectl(t.Context(), "get", "deployment", "-n", e2elib.EnvoyGatewayNamespace, "--selector="+selector,
		"-o", "jsonpath={.items[*].metadata.generation}")
	cmd.Stdout = nil
	out, err := cmd.Output()
	require.NoError(t, err)
	generation := strings.TrimSpace(string(out))
	require.NotEmpty(t, generation)
	require.NotContains(t, generation, " ", "expected exactly one Envoy Deployment")
	return generation
}

type podState struct {
	name, uid, restarts string
}

func (p podState) String() string {
	return fmt.Sprintf("name=%s uid=%s restarts=[%s]", p.name, p.uid, p.restarts)
}

// requireSingleEnvoyPod waits until exactly one Envoy pod exists for the selector.
func requireSingleEnvoyPod(t *testing.T, selector string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		cmd := e2elib.Kubectl(t.Context(), "get", "pod", "-n", e2elib.EnvoyGatewayNamespace, "--selector="+selector, "-o", "name")
		cmd.Stdout = nil
		out, err := cmd.Output()
		if err == nil && len(strings.Fields(string(out))) == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("want exactly one Envoy pod for %s, got %q (err %v)", selector, out, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// envoyPodState returns the only Envoy pod for the selector with the restart counts of all its
// containers, including the ai-gateway-extproc sidecar.
func envoyPodState(t *testing.T, selector string) podState {
	t.Helper()
	cmd := e2elib.Kubectl(t.Context(), "get", "pod", "-n", e2elib.EnvoyGatewayNamespace, "--selector="+selector,
		"-o", `jsonpath={range .items[*]}{.metadata.name}{"|"}{.metadata.uid}{"|"}{range .status.initContainerStatuses[*]}{.name}={.restartCount},{end}{range .status.containerStatuses[*]}{.name}={.restartCount},{end}{"\n"}{end}`)
	cmd.Stdout = nil
	out, err := cmd.Output()
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	require.Len(t, lines, 1, "expected exactly one Envoy pod, got %q", out)
	parts := strings.Split(lines[0], "|")
	require.Len(t, parts, 3)
	return podState{name: parts[0], uid: parts[1], restarts: parts[2]}
}

// portForwardEnvoyAdmin forwards a local port to the Envoy admin interface, which listens on the
// pod's loopback only, and returns its base URL.
func portForwardEnvoyAdmin(t *testing.T, pod string) string {
	t.Helper()
	cmd := e2elib.Kubectl(t.Context(), "port-forward", "-n", e2elib.EnvoyGatewayNamespace, "pod/"+pod, ":19000")
	cmd.Stdout = nil // Kubectl sets it to os.Stdout; the pipe needs it unset.
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	forwarding := regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)
	lines := bufio.NewScanner(stdout)
	for lines.Scan() {
		if m := forwarding.FindStringSubmatch(lines.Text()); m != nil {
			go func() { _, _ = io.Copy(io.Discard, stdout) }()
			return "http://127.0.0.1:" + m[1]
		}
	}
	t.Fatalf("kubectl port-forward to %s exited before forwarding: %v", pod, lines.Err())
	return ""
}

// requireEventuallyUDSLimits waits for the Envoy admin /clusters output to show the given
// circuit-breaker limits on the ai-gateway-extproc-uds cluster.
func requireEventuallyUDSLimits(t *testing.T, admin string, maxRequests, maxPendingRequests int) {
	t.Helper()
	want := []string{
		fmt.Sprintf("ai-gateway-extproc-uds::default_priority::max_requests::%d", maxRequests),
		fmt.Sprintf("ai-gateway-extproc-uds::default_priority::max_pending_requests::%d", maxPendingRequests),
	}
	deadline := time.Now().Add(2 * time.Minute)
	var last string
	for {
		var body string
		body, last = fetchUDSThresholds(t, admin)
		if containsAll(body, want) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %v; last /clusters thresholds:\n%s", want, last)
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("Envoy /clusters shows %v", want)
}

// fetchUDSThresholds returns the /clusters body and its ai-gateway-extproc-uds threshold lines,
// or an empty body and the error text when the admin interface cannot be read.
func fetchUDSThresholds(t *testing.T, admin string) (body, thresholds string) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, admin+"/clusters", nil)
	if err != nil {
		return "", err.Error()
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err.Error()
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err.Error()
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "ai-gateway-extproc-uds::default_priority::max_") {
			thresholds += line + "\n"
		}
	}
	return string(b), thresholds
}

func containsAll(body string, lines []string) bool {
	for _, l := range lines {
		if !strings.Contains(body, l+"\n") {
			return false
		}
	}
	return true
}
