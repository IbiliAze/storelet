---
name: add-endpoint
description: Add or change a route, a field, a header or an error code in storelet's HTTP API, from the contract to the client. Use when callers need something from the API that it cannot do or say yet. Not for a new setting (add-config-setting), a new provider (add-backend), or a command that works on the server's own config, such as copy or sweep.
---

# Add an endpoint

The contract is `api/openapi.yaml`. It is written first, and the tests check every answer against it ([ADR-0004](../../../docs/adrs/0004-http-described-by-an-openapi-document-is-the-first-interface.md)).

## When to use

Anything a caller sends or gets changes. If only the inside changes, the contract stays as it is, and so does this recipe.

## Before you start

- **Is it storelet's business?** It stores, checks and serves files ([ADR-0006](../../../docs/adrs/0006-storelet-checks-files-and-never-changes-them.md)). It does not change them, and it does not know people.
- **Does it break somebody?** Adding a route, an optional field or a code is safe. Renaming or removing one is not, nor is making a field required. That needs a `/v2` or a very good reason, and an entry in the changelog that says what to do.
- **What would it give away?** An answer must not tell a caller whether a bucket exists, or which provider is behind it.

## Steps

1. **Write the contract:** the operation, its parameters, each answer, and every new error code in the table under `components.responses.Problem`.
2. **Write the test** in `internal/adapters/driving/httpapi/httpapi_test.go`. Its client checks every answer against the contract. See it fail.
3. **Write the use case** in `internal/app`, one to a file, with a test against `testkit.Memory`.
   - All its work happens inside `s.guard(ctx, onKey(…) or onPrefix(…), …)`, which decides and writes the audit record.
   - Keys, prefixes and types are parsed by `domain` before they are used.
   - A new failure is a new `Err…` value with a row in `codes` in `service.go`.
4. **Write the handler.** Add a row to `routes` in `api.go`, `withKey` unless a token or a public bucket stands in for one. The handler returns its error, and `fail` turns it into a problem document. A new code needs a row in `statuses` in `problem.go`. JSON goes through `readJSON`.
5. **Bring the callers along:** a method in `client/client.go`, a command or flag in `internal/adapters/driving/cli/files.go` if a person would want it, and the README if it is something most apps need.
6. **Try to misuse it** in `test/security`: without a key, with another client's key, with a forged token, with too much of everything.
7. **Write it down:** `CHANGELOG.md`, and the runbooks if an operator will see it.

## Checks

```bash
go test ./internal/app ./internal/adapters/driving/httpapi ./client
go test ./test/security ./test/e2e
```

`TestRoutesAndTheContractAreTheSame` and `TestEveryCodeIsInTheContract` fail if one side was forgotten.

## Done when

- The contract, the code, the client and the CLI agree.
- An audit record is written when it is allowed and when it is denied, and holds no token.
- A caller without a right to the bucket gets the same answer as for a bucket that does not exist.
- `make check` passes, and `internal/app` is still at 100%.
