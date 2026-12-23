# Monitoring storelet

What storelet tells you about itself, and which of it is worth being woken for. Why its telemetry says so little: [ADR-0014](../adrs/0014-telemetry-is-off-until-it-has-an-address-and-never-carries-a-name.md).

## The probes

| Address | 200 means | Use it for |
|---|---|---|
| `/healthz` | the program is running | restarting it when it is not |
| `/readyz` | it is running and has not been told to stop | sending it work |

Neither asks the providers. When a provider is down, taking storelet out of service would help nobody, and would cut off the buckets on the other providers too. Provider trouble shows in the answers and in the log, as `backend_unavailable`.

## The log

Standard error, one JSON line for each event. `log_format: text` is easier on the eyes, and `log_level: warn` leaves out the line for each request.

```json
{"time":"2026-12-23T15:33:09.246529Z","level":"INFO","msg":"request","request_id":"pgzg7bg7ykx6z74jnbq7hzzrad","method":"PUT","route":"PUT /v1/buckets/{bucket}/objects/{key...}","path":"/v1/buckets/avatars/objects/me.png","status":200,"bytes":193,"took_ms":20.783}
```

| `msg` | Level | Means |
|---|---|---|
| `request` | INFO | One for every request, when it is over. `bytes` is what was sent back |
| `request failed` | ERROR | Beside a `request` with a status of 500 or more: `code`, and in `error` what really happened, which the caller was not told |
| `request failed` | INFO | The same with `code` `canceled`: the caller left. Not a fault |
| `download cut off` | WARN | A download ended early, because the reader left, the provider stopped, or a file on local disk is damaged. `error` says which |
| `sweep failed` | ERROR | Some abandoned uploads could not be listed or deleted, or it took longer than 30 minutes. `error` says how many stay, and why the first of them does. The next sweep, within the hour, tries again |
| `swept abandoned uploads` | INFO | How many were deleted |
| `telemetry was not sent` | WARN | The collector did not take it. Nothing else is affected |
| `some transfers were cut off` | WARN | A stop took longer than `shutdown_timeout` |
| `panic` | ERROR | A bug in storelet. Please report it, with the `stack` |
| `listening`, `stopping` | INFO | The start and the stop |

Every answer carries its `request_id` in the `X-Request-Id` header, and errors have it in the body. A caller can also choose one, by sending that header. Ask for it when somebody reports a problem: it finds every line about their request.

Private links and page cursors are never written down. Where the address was a link, or led nowhere and so could be one with a slip in it, `path` is `…`. Names of files are written. The log has no IP addresses: those are in your proxy's log.

## The audit log

Standard output, and nothing else goes there, so it can be kept apart from the log and for longer. One line for everything a client did or was refused:

```json
{"time":"2026-12-23T15:33:09.562264Z","level":"INFO","msg":"audit","request_id":"2qq5oaekofe6nckuhfmtjstxsh","client":"example","action":"delete","bucket":"receipts","target":"u/42/signed.pdf","decision":"allow","outcome":"ok"}
```

- `action` is `read`, `write`, `delete` or `list`. Starting a signed upload and completing it are both a `write`, and making a link is a `read`.
- `follow-link` is somebody opening a link, in the name of the client that made it. `transfer` is a signed upload arriving on a local disk.
- `decision` is `allow` or `deny`, and `outcome` is `ok` or one of the API's error codes.
- No `client` means that nobody had signed in: a public file, for example.
- A ticket or a link that storelet did not make, or that has expired, is a `deny`. If it could not be read, the line has no `bucket` and no `target`, because nobody can say what it was for.
- A request with a wrong API key never gets as far as this. It is in the log, with status 401.
- `sweep` is the running server looking for abandoned uploads, once for every backend. `storelet copy` and `storelet sweep` on the command line write their result to the terminal and nothing here.

```sh
# who was refused what, most often first
jq -r 'select(.decision=="deny") | [.client, .action, .bucket] | @tsv' audit.log | sort | uniq -c | sort -rn
```

## OpenTelemetry

Off until it has an address. storelet reads OpenTelemetry's own variables:

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4318   # OTLP over HTTP as protobuf, not gRPC and not JSON
OTEL_RESOURCE_ATTRIBUTES=deployment.environment.name=production
```

`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` alone sends only that. `OTEL_SDK_DISABLED=true` turns it all off.

| Metric | Attributes |
|---|---|
| `http.server.request.duration` | `http.request.method`, `http.route`, `http.response.status_code`, `url.scheme`, `error.type` |
| `storelet.backend.duration` | `storelet.backend`, `storelet.operation`, `storelet.outcome` |

- Both are histograms, in seconds.
- `storelet.operation` is `put`, `get`, `stat`, `delete`, `list`, `sign_upload`, `sign_download` or `promote`. A `get` is over once the file is open.
- `storelet.outcome` is `ok` or an error code. `not_found` is an ordinary answer, and `backend_unavailable` and `timeout` are not.
- Each request is also a trace, with a span for every call to a backend. The log has the same `trace_id`.

Prometheus can take these by itself, when it runs with `--web.enable-otlp-receiver`: `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://prometheus:9090/api/v1/otlp/v1/metrics`. The names then are `http_server_request_duration_seconds` and `storelet_backend_duration_seconds`.

## What is worth an alert

| When | Because | Look at |
|---|---|---|
| `/readyz`, asked from outside, fails for 2 minutes | Nobody can reach storelet | the proxy, then `listening` in the log |
| More than 1 in 50 requests answers 500 or more, for 5 minutes | A provider or storelet is failing | `request failed` in the log: `code`, then `error` |
| `storelet.outcome` is `backend_unavailable` for one backend only | It is that provider, or its credential | the provider's status page, then `storelet config check --connect` |
| Any `panic` | A bug | the `stack` |
| `sweep failed` for a day | Abandoned uploads are piling up, because a credential may not delete, or something holds on to some of them | [uploads-that-do-not-complete.md](uploads-that-do-not-complete.md) |
| Many more 401s than usual | A client has a wrong key, or somebody is trying keys | the proxy's log for the address, [rotate-a-key.md](rotate-a-key.md) |

```promql
sum(rate(http_server_request_duration_seconds_count{http_response_status_code=~"5.."}[5m]))
  / sum(rate(http_server_request_duration_seconds_count[5m])) > 0.02
```

A slow request is not always a slow storelet: `took_ms` includes the time that the caller took to send or read the file. For the provider's part, look at `storelet.backend.duration`.

## Check that it works

1. `curl -i https://media.example.com/healthz` and find its `X-Request-Id` in the log.
2. Fetch a file, and find the same id in the audit log.
3. With telemetry on, wait a minute for the first metrics, and look for `telemetry was not sent` in the log.
