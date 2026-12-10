---
id: inferencepool-support
title: InferencePool Support
sidebar_position: 1
---

# InferencePool Support

InferencePool is a powerful feature that enables intelligent routing and load balancing for AI inference workloads. It integrates with the [Gateway API Inference Extension](https://gateway-api-inference-extension.sigs.k8s.io/) to provide dynamic endpoint selection based on real-time metrics and availability. Real-time metrics refer to data points such as KVCache Usage, Queued Inference Requests, LoRA Adapters info and etc, which are continuously monitored to make informed routing decisions.

![](/img/request-flow.png)

## What is InferencePool?

InferencePool is a Kubernetes custom resource that defines a pool of inference endpoints and specifies how requests should be routed among them. It solves several key challenges in AI inference deployments:

- **Dynamic Load Balancing**: Automatically distribute requests across multiple inference instances
- **Intelligent Routing**: Route requests to the most suitable endpoints based on current load, latency, and more self-defined routing algorithms.
- **Automatic Failover**: Handle endpoint failures gracefully with built-in retry mechanisms
- **Resource Optimization**: Maximize utilization of inference compute resources

## Core Problems Solved

Traditional load balancing treats all backends equally, but inference workloads have unique characteristics:

- Variable processing times based on model complexity and input size
- Different resource requirements for different models
- Need for intelligent routing based on real-time metrics

## Request Flow

InferencePool supports two integration modes with different request flows:

### AIGatewayRoute + InferencePool Flow

```mermaid
sequenceDiagram
    participant Client as Client (OpenAI SDK)
    participant Envoy as Envoy Proxy
    participant RLS as Rate Limit Service
    participant Processor as AI Gateway External Processor
    participant EPP as Endpoint Picker Provider
    participant Backend as Inference Backend

    Client->>Envoy: Request with model header
    Envoy->>RLS: Check Rate Limit
    RLS-->>Envoy: Rate limit OK
    Envoy->>Processor: Router-level ExtProc Request
    Note over Processor: Extract Model Name
    Processor-->>Envoy: ClearRouteCache
    Envoy->>EPP: Router-level ExtProc Request
    Note over EPP: Pick Optimal Endpoint
    EPP-->>Envoy: Add x-gateway-destination-endpoint header
    loop Retry/Fallback loop
    Note over Envoy: Forward to Selected Endpoint
    Envoy->>Processor: Upstream-level ExtProc Request
    Note over Processor: Request Transform
    Processor-->>Envoy: Transformed Request
    Envoy->>Backend: Forward Request
    Backend-->>Envoy: Response
    end
    Envoy->>Processor: Process Response
    Note over Processor: Extract Token Usage & Metrics
    Processor-->>Envoy: Add Usage Metadata
    Envoy->>RLS: Update Rate Limit Budget
    RLS-->>Envoy: Budget Updated
    Envoy->>Client: Response
```

### HTTPRoute + InferencePool Flow

```mermaid
sequenceDiagram
    participant Client as Client
    participant Envoy as Envoy Proxy
    participant EPP as Endpoint Picker Provider
    participant Backend as Inference Backend

    Client->>Envoy: Request
    Envoy->>EPP: Router-level ExtProc Request
    Note over EPP: Pick Optimal Endpoint
    EPP-->>Envoy: Add x-gateway-destination-endpoint header
    loop Retry/Fallback loop
    Note over Envoy: Forward to Selected Endpoint
    Envoy->>Backend: Forward Request
    Backend-->>Envoy: Response
    end
    Envoy->>Client: Response
```

## Integration Approaches

Agent Router supports two ways to use InferencePool:

### 1. HTTPRoute + InferencePool

Direct integration with standard Gateway API HTTPRoute for simple inference routing scenarios.

**Use Cases:**

- Simple inference workloads without complex AI-specific requirements
- Direct OpenAI-compatible API forwarding

### 2. AIGatewayRoute + InferencePool

Enhanced integration with AI Gateway's custom route type for advanced AI-specific features.

**Use Cases:**

- Multi-model routing based on request content
- Token-based rate limiting
- Advanced observability and metrics
- Request/response transformation

## AIGatewayRoute Advantages

AIGatewayRoute provides several advantages over standard HTTPRoute when used with InferencePool:

### Advanced OpenAI Routing

- Built-in OpenAI API schema validation
- Seamless integration with OpenAI SDKs
- Route multiple models in a single listener
- Mix InferencePool and traditional backends
- Automatic model extraction from request body

### AI-Specific Features

- Token-based rate limiting
- Model performance metrics
- Cost tracking and management
- Request/response transformation

## Standby Endpoint Picker

Envoy cannot route a request to an InferencePool without the pool's endpoint picker. While the
endpoint picker is down, restarting or on a node that was lost, every request to the pool fails,
even though the model servers behind it are healthy.

A pool can name a second endpoint picker for Envoy to use during that time. Annotate the
InferencePool with the name of the standby's Service, which must be in the pool's namespace:

```yaml
apiVersion: inference.networking.k8s.io/v1
kind: InferencePool
metadata:
  name: my-pool
  annotations:
    aigateway.envoyproxy.io/standby-endpoint-picker-service: my-epp-standby
spec:
  endpointPickerRef:
    name: my-epp
    port:
      number: 9002
```

A pool without the annotation is unchanged: one endpoint picker, no health checks.

Both endpoint pickers are health-checked on port 9003, the gRPC health port of the Gateway API
Inference Extension endpoint picker (its `--grpc-health-port`, 9003 unless set otherwise). That is
where the endpoint picker reports whether it can route. Envoy must be able to reach port 9003 of
both endpoint pickers as well as the endpoint picker port, so a network policy that admits Envoy
to an endpoint picker has to admit both ports.

How Envoy chooses:

- It checks both endpoint pickers once a second with the gRPC health protocol, on port 9003 and
  in plaintext, asking for the `envoy.service.ext_proc.v3.ExternalProcessor` service. Requests
  keep going to the endpoint picker port over TLS. Two failed checks in a row make an endpoint
  picker unhealthy, and two passed checks make it healthy again.
- New requests go to the pool's own endpoint picker while it is healthy, and to the standby only
  while it is not. When the pool's own endpoint picker is healthy again, new requests return to it.
- A failed connection, a reset stream or an answer of 502, 503 or 504 (a gRPC `UNAVAILABLE` or
  `DEADLINE_EXCEEDED`) takes an endpoint picker out for new requests at once, without waiting for
  the health check. It stays out until its next passed health check, five seconds at most: an
  endpoint picker that is still alive is back after about a second, and a dead one stays out
  because the health check has marked it unhealthy by then.
- A request that is already with an endpoint picker stays with it. Requests in flight on an
  endpoint picker that dies fail; the standby protects the requests that come after.
- If neither endpoint picker is healthy, Envoy spreads requests over both rather than failing
  every request. That is also what happens while Envoy can reach neither health port, for example
  because a network policy admits it to the endpoint picker port only: requests are served, by
  either, the pool's own endpoint picker is no longer preferred, and when one of the two dies
  about half of the requests fail until it is back.
- A standby that Envoy cannot reach is unhealthy and gets no requests while the pool's own
  endpoint picker is healthy. The pool then behaves as it does without a standby, with one
  difference: naming a standby also gives the pool's own endpoint picker the one-second connect
  timeout and the ejection above, so a connection to it that takes longer than a second to open
  now fails.
- When an endpoint picker fails its health check, Envoy drains its connections to it: no new
  request uses them, and each closes when its requests have ended. Requests therefore return to
  a replaced endpoint picker on new connections, with or without HTTP/2 keepalive.

What the health check shows:

- A passed check shows that the endpoint picker reports itself able to route. On its health port
  the Gateway API Inference Extension endpoint picker answers `SERVING` only while its pool has
  synced, its plugins are ready and it is not shutting down.
- An endpoint picker that is told to stop answers `NOT_SERVING` at once and goes on serving the
  requests it has until its drain time is over. Envoy sends new requests to the standby within two
  checks, so no request starts on an endpoint picker that is about to exit.
- The health port is not the port requests go to. An endpoint picker that answers health checks
  while its request port does not is taken out by the ejection above, at its first failed
  connection, not by the health check.
- An endpoint picker whose health port Envoy cannot reach is unhealthy, however well it serves
  requests.

What a standby Service must be:

- Each endpoint picker should be one address to Envoy, a Service with a cluster IP. The switch is
  then all or nothing. Behind a headless Service every pod is an address of its own, and Envoy
  starts moving a share of the requests to the standby as soon as some of the pool's own endpoint
  picker pods are unhealthy.
- Health checks do not reuse a connection: each proxy opens a new plaintext connection to each
  endpoint picker every second. That is small for a few pools and worth knowing for a gateway
  with many pools that name a standby.

When requests are disturbed:

- The standby is found by DNS. Creating or removing the standby Service under an annotation that
  is already there changes nothing in Envoy's configuration and does not disturb requests. The
  annotation may name a Service that does not exist yet.
- Adding, changing or removing the annotation on a pool that is serving changes how Envoy connects
  to that pool's endpoint picker, and the requests that pool has in flight at that moment fail.
  Other pools are not affected. Set the annotation when the pool is created, or when that is
  acceptable.

What you provide:

- A second endpoint picker for the pool behind the standby Service, serving the pool's endpoint
  picker port as the pool's own does.
- Both endpoint pickers serving the gRPC health protocol in plaintext on port 9003, which the
  Gateway API Inference Extension endpoint picker does by default, and a network path from Envoy
  to that port on both.
- An endpoint picker that can serve at any time. Both endpoint pickers receive requests in turn
  during a switch, so the standby must not wait to be elected. An endpoint picker that reports
  ready only while it holds a leader lease is not a standby in this sense.
- Different nodes for the two, if the standby is to cover the loss of a node.
- A standby Service name that is a valid Service name. An annotation with any other value is
  ignored, and the pool keeps its one endpoint picker.

## Getting Started

To use InferencePool with Agent Router, you'll need to:

1. **Install Prerequisites**:
   - Deploy Gateway API Inference Extension CRD.
   - Configure Envoy Gateway with the InferencePool support. See [Envoy Gateway Installation Guide](../../getting-started/prerequisites.md#additional-features-rate-limiting-inferencepool-etc) for details.
2. **Configure InferencePool**: Define your inference endpoints and selection criteria
3. **Set up Routes**: Configure either HTTPRoute or AIGatewayRoute to use the InferencePool
4. **Deploy Endpoint Picker**: Install and configure the endpoint picker provider

The following sections provide detailed guides for both integration approaches with complete examples and step-by-step instructions.
