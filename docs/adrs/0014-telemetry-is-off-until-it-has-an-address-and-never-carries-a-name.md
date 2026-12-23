# ADR-0014: Telemetry is off until it has an address, and never carries a name

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "Build order", 10

## Context

An operator wants to see how long backends take and which of them fail. OpenTelemetry is what most tools understand. But an address here can be a permission in itself (`/v1/transfers/<token>`), and names of files say things about people. The usual instrumentation for `net/http` records whole addresses.

## Decision

- **Nothing is sent unless the standard `OTEL_EXPORTER_OTLP_ENDPOINT` is set**, or its variant for traces or metrics alone. storelet has no settings of its own for this and never calls home.
- **What is sent:** a span and a duration for every request, with its method, its route pattern and its status; and a span and a duration for every call to a backend, with the backend's name, the operation and the outcome. An outcome is one of the API's error codes.
- **What is never sent:** addresses, keys, bucket names, clients, tokens, or a provider's error text.
- **The instrumentation is our own**, in `internal/adapters/driven/telemetry`, for that reason. OpenTelemetry's process-wide provider is left unset, so that instrumentation inside the providers' SDKs stays silent.
- **The log gains `trace_id` and `span_id`** while telemetry is on. The log has what telemetry leaves out, so the two are used together.
- **A collector that is down is a warning in the log.** It fails no request, and holds up a stop by 5 seconds at most.
- **Only `serve` sends anything.** The other commands do not.

## Consequences

**Positive**

- Telemetry can go to somebody else's service without a second thought about what is in it.
- Backends are timed at the port, so a new one is measured from its first day.

**Negative / trade-offs**

- A trace shows that a call to a provider was slow, and not which of the SDK's requests was.
- A `get` is timed until the file is open. How long the reader took is in the request's time.
- OTLP over gRPC is not supported, only over HTTP.

## Alternatives considered

- **otelhttp with a filter on attributes.** One forgotten attribute, in this version or the next, would send out working links.
- **A `/metrics` endpoint for Prometheus.** Prometheus takes OTLP itself, and an endpoint would need protecting.

## How it shows up in the code

- `internal/adapters/driven/telemetry/telemetry_test.go`: `TestRequests`, `TestWhatIsToldOfARequest` and `TestWhatIsToldOfABackend` read what a collector receives, and look for secrets in it; `TestAWatchedBackendConforms` runs the whole suite through the timing.
- `cmd/storelet/main_test.go`: `TestTelemetry`, `TestACollectorThatIsDown`, `TestACollectorThatHangs`.
- [The runbook for monitoring](../runbooks/monitoring.md).
