# ADR-0001: Adapters sit behind ports, and a test holds the boundaries

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "Design", "Layers"

## Context

storelet exists so that an app never has to know which provider holds its files. That only stays true if the provider's code cannot leak inwards. Five vendor SDKs, each with its own errors, options and ideas about what a file is, will leak wherever nothing stops them, and a layering rule that lives in a document is broken by the first hurried import.

## Decision

- **The layers point one way:** `internal/domain` ← `internal/ports` ← `internal/app` ← `internal/adapters` ← `cmd/storelet`.
- **The domain uses the standard library only.** The ports know the domain only. The use cases know the domain and the ports only.
- **One adapter never imports another.** Only `cmd/storelet` knows which adapters exist; `test/` may use them too.
- **`client/` stands alone.** It is for other people's programs, so it imports nothing else of storelet's.
- **`internal/testkit` is for tests.** No shipped package imports it.
- **An adapter turns its vendor's errors into the ones in `internal/ports/ports.go`.** No vendor type or error crosses that line.
- **Values are parsed once, into types that cannot hold a bad one** (`domain.Key`, `BucketName`, `MediaType`, `Prefix`). Nothing checks a key twice, because no unchecked key exists.
- **What a backend must do is defined by a suite, not by prose:** `test/conformance` ([ADR-0012](0012-every-backend-passes-one-suite-on-a-real-server-and-coverage-has-a-floor.md)).

## Consequences

**Positive**

- A provider is added by writing one package and one line in `cmd/storelet/wire.go`.
- The use cases are tested in microseconds against an in-memory backend that passes the same suite as the real ones.

**Negative / trade-offs**

- There is some mapping code at each edge, and a small port has to be stretched when providers differ. `Redirector` is optional, for example, because a local disk has no links of its own.
- A feature that only one provider has needs a decision about the port before it can be used.

## Alternatives considered

- **Go Cloud's `blob` package** instead of our own port. Its signed uploads take an expiry, a method and a content type but no size, and its copies take no condition, except through hooks that hand you the provider's own types. The size and the condition are what [ADR-0005](0005-a-signed-upload-lands-in-a-holding-area-and-is-moved-once-checked.md) rests on. It has no Cloudinary.
- **A linter's import rules** instead of a test. The test reads what `go list` says is really imported, needs no tool to be installed, and is itself tested.

## How it shows up in the code

- `test/architecture/architecture_test.go`: `TestLayers` holds the rules, and `TestTheGuardCatchesEachMistake` shows that each one can fail.
- `internal/ports/ports.go` is the whole of the boundary.
- `cmd/storelet/wire.go`: `kinds` is the list of adapters.
