---
name: run-tests
description: Choose and run storelet's test suites, and read what they say. Use when running tests, before saying that a change works, when coverage is under its floor, or when a test fails in CI but not here. Not for trying a change by hand (run-locally).
---

# Run the tests

## When to use

Always run the narrowest test while you work, and the widest that applies before you say that something is done.

## Before you start

Which suites does the change touch?

| Changed | Run |
|---|---|
| `internal/domain`, `internal/app`, `internal/config` | `go test ./internal/app` (the package), then `make check` |
| the HTTP API, the client, the CLI | that, and `go test ./test/security ./test/e2e` |
| an adapter for S3, R2, GCS or Azure | `make servers`, `make test-integration` |
| Cloudinary, local disk | the package's own tests: neither needs a server |
| the wiring, a suite, the `Makefile` | `make servers`, `make cover` |
| `go.mod` | `make check`, `make audit`, and `make snapshot` for the size |
| a parser | `make fuzz`, for longer with `FUZZTIME=5m` |

`make servers` starts Docker containers, so ask first on somebody else's machine. `make test-live` writes to a real account: never run it unasked.

## Steps

1. **One package:** `go test ./internal/app`. One test: `go test -run TestName ./internal/app`. Add `-race` when goroutines are involved.
2. **Without servers:** `make check`. Formatting, linters, and every test that needs no server.
3. **With servers:** `make servers`, then `make cover`. It runs all suites, merges their coverage and holds it to the floors. `make servers-down` stops them and throws their files away.
4. **Read the skips.** Without `STORELET_TEST_REQUIRE_SERVERS`, a suite that finds no server is skipped and the run is green. `go test -v ./internal/adapters/driven/s3 | grep -A1 SKIP` shows it.

## When something fails

- **Coverage under a floor:** `go tool cover -func=coverage/cover.out | grep -v 100.0%` lists what no test reaches. Write a test for what the code promises there, or delete code that nothing needs. Do not lower the floor.
- **Only as root, or only in a container:** the test counted on permissions, which root does not have to obey. `spoil` in `local_test.go` shows another way.
- **Only on macOS or only on Linux:** names that differ in case only, or paths under `/tmp` and `/private/tmp`.
- **`found unexpected goroutines`:** a response body or an idle connection was not closed. The stack says whose.
- **Only against an emulator:** look at the provider's documentation before changing the adapter. The emulator may be the one that is wrong, and then a comment in the test says so.
- **Google's emulator is slow, or gone:** it keeps every upload that was broken off, some 160 MB for each run of the suite. `make servers-down`, then `make servers`.
- **Now and then:** find out why. A retry hides it from us and not from users.

## Done when

- Every suite in the table's row passes, and you have seen the output.
- You have said which suites did not run, and why.
