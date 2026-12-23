# Architecture

How storelet is put together, for somebody about to change it. Why it is like this is in [docs/adrs](docs/adrs/README.md); how to run it is in [docs/runbooks](docs/runbooks/README.md).

## The system in one picture

```
   an app          a browser or phone        somebody with a link
      |                 |        \                  |
      | API key         |         \ signed          | expiring link, or the
      |                 |          \ upload         | address of a public file
      v                 v           \               v
  +---------------------------------------------------------+
  |  storelet                                               |
  |                                                         |
  |   httpapi  ->  app: who may, is it allowed, is it what  |----> audit log
  |                it says it is, where does it go          |----> log, traces, metrics
  |                    |                                    |
  |                    v                                    |
  |   a Backend for each entry under `backends`             |
  +------|----------|---------|--------|---------|---------|+
         v          v         v        v         v         v
         S3         R2        GCS      Azure     Cloudinary  disk
                          ^
                          | a signed upload lands here, in _pending/
```

There is one program and no database. A config file says which backends there are, which bucket is on which, and which client may do what. Everything else storelet needs to know is with the files, or in tokens that callers hold for it ([ADR-0003](docs/adrs/0003-there-is-no-database-what-must-be-remembered-travels-in-sealed-tokens.md)).

## What happens to a file

**Stored through storelet** (`PUT /v1/buckets/{bucket}/objects/{key}`). `app.Put` checks the client's rules, reads the first 3 KiB, settles the type, and then streams the rest to the backend while counting. A file that turns out too large, or a sender who leaves, makes the backend drop what it has. Nothing is ever held whole.

**Stored by a signed upload** ([ADR-0005](docs/adrs/0005-a-signed-upload-lands-in-a-holding-area-and-is-moved-once-checked.md)).

```
app         -> storelet   start: key, type, size           <- a signed request, a ticket
browser     -> provider   the file, into _pending/storelet-<id>
app         -> storelet   complete: the ticket
storelet    -> provider   describe it, read its first 3 KiB, check
storelet    -> provider   move exactly that version to its key   <- the object
```

**Fetched.** `app.Get` checks the rules, unless the bucket is public. A bucket with `delivery: stream` sends the bytes on, with ranges and etags. One with `delivery: redirect` answers 302 with a link at the provider that lasts five minutes ([ADR-0008](docs/adrs/0008-a-link-is-always-storelets-own-address.md)).

**Linked to.** `app.CreateLink` seals the client, bucket, key and time into a token. Whoever opens it is served as that client would be now.

## The repository

| Path | What lives there |
|---|---|
| `api/` | `openapi.yaml`, the contract, embedded in the program |
| `client/` | The Go client. Standard library only, and imports nothing else of storelet's |
| `cmd/storelet/` | `main.go` starts the command line; `wire.go` builds everything from a config, and is the only file that knows every adapter; `outbound.go` makes the one HTTP client that they share; `operator.go` runs the server and the operator's commands |
| `internal/domain/` | The words of the problem: keys, buckets, media types, tokens' contents. A value that exists is valid |
| `internal/ports/` | What the core needs from outside: `Backend`, `Sealer`, `TypeDetector`, `AuditSink`, `Clock`, `IDs`, and the errors they may answer with |
| `internal/app/` | One file for each thing storelet does. Every one goes through `guard` in `service.go`, which decides and audits |
| `internal/config/` | Every setting, where it can come from, and what is wrong with it |
| `internal/adapters/driving/` | What calls the core: `httpapi`, and `cli` |
| `internal/adapters/driven/` | What the core calls: `local`, `s3` (R2 too), `gcs`, `azure`, `cloudinary`, and `aeadseal`, `mimetype`, `logaudit`, `telemetry` |
| `internal/testkit/` | Fakes for tests, among them an in-memory backend that passes the same suite as the real ones |
| `test/` | Suites that are about more than one package: see [CONTRIBUTING.md](CONTRIBUTING.md) |
| `examples/` | A config for every kind of backend. Tests start from each |
| `docs/` | Decisions, runbooks, and the plan storelet was built from |

## Inside

```
domain  <-  ports  <-  app  <-  adapters  <-  cmd/storelet
```

Imports only go to the left, and [a test](test/architecture/architecture_test.go) fails if one does not ([ADR-0001](docs/adrs/0001-adapters-sit-behind-ports-and-a-test-holds-the-boundaries.md)).

**A backend** is the interface `ports.Backend`: store, open, describe, delete and list files, sign one upload, and move a checked upload into place. A backend that can hand out links of its own also has `Redirector`, which all but local disk and Cloudinary do. The comments in `ports.go` say what each method promises, and [test/conformance](test/conformance/conformance.go) is what holds it to that. `telemetry` wraps every backend to time it, and the use cases cannot tell.

**Calls to providers** go through one HTTP client, signing in included. Only Google's library signs in with a client of its own, which gives up after 30 seconds. It keeps connections, follows no redirect that would make another request of the first, and gives up on a provider that hangs. It speaks HTTP/1.1, where an upload that is stuck holds up no other.

**Where a file is:** `<the backend's prefix>/<the bucket's path>/<key>`. The first part is the adapter's business (`domain.Root`), and the other two are the core's (`domain.ObjectPath`). Uploads that wait to be checked are in `<prefix>/_pending/`, which no key can name. Their names start with `storelet-`, and the sweep takes no others.

**Who may do what** is `decide` in `internal/app/service.go`, and nothing else. It answers "there is no such bucket" to a client that has no part in one.

**Errors** start as a value in `domain`, `ports` or `app`. The table `codes` in `service.go` gives each its public name, and the one in `httpapi/problem.go` its HTTP status. An adapter wraps its vendor's error in one of the ports' errors, so the log has the details and the caller does not.

**Time and chance** come through `Clock` and `IDs`, so tests decide both.

## When things go wrong

- **A sender or reader leaves, or stands still.** Each has `stall_timeout` for the next bytes. What was half stored is dropped. If storelet answers before all of a request has come, the rest gets half of that time.
- **A provider fails.** Its SDK tries three times. Then the caller hears `backend_unavailable`, and the log what happened. The other buckets are not affected.
- **A provider hangs.** It has five minutes to begin an answer, which is enough to copy 5 GiB, as long again for each next piece of it, and one minute to take the next bytes of an upload.
- **An answer is lost.** Every write can be repeated. Completing an upload twice gives the same object, and deleting twice is no error. A caller who leaves while an upload is moved into place does not stop the move.
- **storelet is killed.** What a signed upload left is swept after a day. On disk, a file exists once its `meta.json` has been renamed into place, and not before. At S3, the parts of a streamed upload stay until [a rule of the bucket's](docs/runbooks/configure-a-backend.md#amazon-s3-and-servers-like-it) clears them away.
- **A disk changes a file.** Local disk checks a whole file against its hash as it is read, and breaks off before the last piece if it is not what was stored.
- **Several copies run.** They share only the config and the signing keys. Conditions such as "only if new" are the provider's to decide, so two copies cannot disagree. Cloudinary knows no conditions, and [ADR-0011](docs/adrs/0011-a-files-path-is-its-cloudinary-public-id-extension-included.md) says what that costs.

## Deployment

One program or one container, behind a proxy that does TLS. The [deployment runbook](docs/runbooks/deployment.md) has the details.

## Where to go next

- To change something: [CONTRIBUTING.md](CONTRIBUTING.md), and [AGENTS.md](AGENTS.md) for the rules in short.
- To add a provider: the [add-backend](.claude/skills/add-backend/SKILL.md) recipe. It is written for coding agents and works for people.
- To see what a security control rests on: [SECURITY.md](SECURITY.md).
