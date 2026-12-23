# ADR-0012: Every backend passes one suite on a real server, and coverage has a floor

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "Tests"

## Context

The promise is that providers can be swapped. A set of unit tests for each adapter, written against mocks of its SDK, shows that the adapter does what its author thought the provider does. It says nothing about whether two adapters behave the same.

## Decision

- **`test/conformance` defines a backend.** Every backend runs all of it, the in-memory one that other tests stand on included.
- **It runs against a real server where there is one:** SeaweedFS for `s3` and `r2`, fake-gcs-server for `gcs`, Azurite for `azure`, a disk for `local`. `compose.dev.yaml` starts them, with pinned versions.
- **Cloudinary has a fake in its own package**, because there is no such server ([ADR-0011](0011-a-files-path-is-its-cloudinary-public-id-extension-included.md)).
- **A missing server skips a suite on a laptop and fails it in CI.** `STORELET_TEST_REQUIRE_SERVERS` makes the difference, and the `make` targets set it. A run that skipped everything would look like one that passed.
- **What a provider does not enforce is written down as a fact** in `conformance.Enforces`, next to the test that would show it.
- **`make test-live` runs the same suite on real accounts.** Only that proves real signatures and quirks. The [README](../../README.md) says which backends have had such a run.
- **Coverage floors:** 100% of statements for `internal/domain` and `internal/app`, 95% for every other package. `make cover` counts the unit, integration and end-to-end suites together, with the program itself built to count. No code is marked to be left out.
- **Tests run with the race detector**, and packages that start goroutines check that none is left.
- **Limits on time are tested in time that is not real**, by `testing/synctest` with connections from `testkit.Network`. The limits are storelet's own: a second under one is fine, and a second over it is not. On real sockets such a test means something else on every machine, because they hold from a few hundred kilobytes to ten megabytes that nobody has read.
- **A guard is itself tested.** The architecture test, the fakes and the harness each have a test that shows them failing.

## Consequences

**Positive**

- A new backend is finished when the suite passes. There is little left to argue about.
- Several bugs were found this way that mocks had hidden, among them metadata that came back in another case and a redirect that turned a `PUT` into a `GET`.

**Negative / trade-offs**

- The full run needs Docker and takes minutes.
- An emulator is not the provider. fake-gcs-server checks no signatures, for example. It also ignores one of the conditions that storelet uses, and keeps headers in a copy that Google leaves out. `strict` in `gcs_test.go` puts the last two right. A gap that cannot be put right has a unit test beside it.
- A percentage says that a line ran, not that anything looked at what it did.

## Alternatives considered

- **MinIO for S3.** Its community images stopped being published in October 2025.
- **Recorded answers from the providers.** They go stale without a sound.

## How it shows up in the code

- `test/conformance/conformance.go`, `test/servers`, `compose.dev.yaml`, `.testcoverage.yml`, the `Makefile`.
- `cmd/storelet/live_test.go`: `TestLive`, `TestEveryProviderCanBeTriedLive`.
- `internal/testkit/network.go`; `TestHowLongAProviderMayTake` in `cmd/storelet`, `TestHowLongACallerMayTake` in `httpapi`.
- `internal/testkit/memory_test.go`: `TestMemoryIsAnHonestBackend`; `internal/adapters/driven/mimetype/mimetype_test.go`: `TestTheFakeDetectorAgrees`.
