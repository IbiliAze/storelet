# ADR-0004: HTTP described by an OpenAPI document is the first interface

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "HTTP API"

## Context

Files are sent and fetched by browsers, by `curl`, by apps in any language, and by the providers' own signed addresses. All of them speak HTTP already. The question was what else to offer from the start, and what counts as the contract.

## Decision

- **HTTP is the interface.** The CLI's file commands and the Go client use it like anybody else. Another one, such as gRPC, would be one more package under `internal/adapters/driving` and would change nothing further in.
- **`api/openapi.yaml` is the contract, and it is written first.** storelet serves it at `/v1/openapi.yaml`. A route or a field that is not in it does not exist.
- **Tests hold the two together.** In `internal/adapters/driving/httpapi` every answer to every test request is checked against the document, the lists of routes must match, and so must the lists of error codes.
- **An error is `application/problem+json`** (RFC 9457) with a stable `code`. Codes are added and never renamed. `detail` is for people and may change.
- **From 499 up, the answer says nothing of the cause.** The log has it, under the same request id.
- **An unknown field in a request is refused.** New fields may appear in answers at any time.
- **The version is in the path**, `/v1`. A change that breaks a caller means `/v2` beside it.
- **Routing is the standard library's `ServeMux`.** A path with an empty, `.` or `..` segment is refused before the mux can tidy it up.

## Consequences

**Positive**

- `curl -T file` is a complete client.
- A client in any language can be generated from the document.

**Negative / trade-offs**

- The document and the handlers are written by hand, side by side. The tests notice a difference; they do not remove the work.
- Large files go through HTTP bodies in one piece. There is no resuming of an upload.

## Alternatives considered

- **gRPC first.** Good between services, and no use to a browser or to a provider's signed address, so HTTP would have been needed as well.
- **Generating the handlers from the document.** Generators are weakest exactly here: streams of unknown length, ranges, redirects and keys with slashes in them.

## How it shows up in the code

- `internal/adapters/driving/httpapi/httpapi_test.go`: `TestRoutesAndTheContractAreTheSame`, `TestEveryCodeIsInTheContract`, `TestFailuresOfABackend`. The `checked` transport in `harness_test.go` validates each answer.
- `internal/app/service.go`: `codes`.
