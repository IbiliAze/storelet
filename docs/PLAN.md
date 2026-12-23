# storelet: a storage gateway for media

This is the plan storelet was built from, as it was approved on 23 December 2026. Private references and notes about the working setup have been taken out, and two headings renamed. The rest is as it was, even where the building found a better way: [PLAN-STATUS.md](PLAN-STATUS.md) lists those places, and the [ADRs](adrs/README.md) hold what is true now.

## Context

Apps that store media each end up with their own provider code: signing, uploading, deleting, checking types. Changing provider means changing every app. storelet is one service in front of the providers. An app talks to a named **bucket**, and config decides which provider holds it.

It is built to a fixed standard: rules enforced by tests, a full doc set, ADRs that name the test that pins them, runbooks, skills, and a release from a tag.

**Success:** a stranger can run it from the README in a few minutes, and a bucket can move from Cloudinary to R2 without any app changing its code or its saved links.

## What the owner decided

| Question | Decision |
|---|---|
| Purpose | Open-source tool: public on GitHub, MIT, `github.com/IbiliAze/storelet` |
| Adapters | One instance, many backends; each bucket routes to one |
| Upload path | Both: streamed through storelet, and signed uploads straight to the provider |
| Backends | S3-compatible, Cloudflare R2, Cloudinary, Azure Blob, Google Cloud Storage, local disk |
| Interface | HTTP described by OpenAPI, plus a CLI. gRPC can come later as another adapter |
| Repo | One repo for the program, the client and the docs |
| Processing | Store and check only; a file is never altered |
| Sign-in | API keys, hashed in config, with rules per bucket, key prefix and action |
| Links | Always storelet's address; each bucket streams or redirects to the provider |
| Existing files | A bucket can point at an existing folder, and `storelet copy` moves a bucket to another backend |

**Not in the first version:** resizing or converting, replicas, a database, OIDC, gRPC, a web UI, resumable or multipart signed uploads.

**It has failed if** a caller has to know which provider is behind a bucket, or an unchecked file can appear under its real key.

## What the plan decides itself

1. **No database.** The provider is the only store. What storelet must remember between "sign" and "complete" travels in a sealed, expiring ticket the caller hands back.
2. **Signed uploads land in a holding area first.** Providers enforce different things (table below), and a signed link still works after a file is checked. So the browser uploads to `_pending/<random id>`, storelet checks the real bytes, then moves exactly those bytes to the real key.
3. **SeaweedFS replaces MinIO in tests.** MinIO stopped publishing community images in October 2025.
4. **R2 is its own backend kind on shared S3 code**, with its own config and its own run of the test suite.
5. **One binary**, `storelet`, holds the server and the CLI.
6. **`CHANGELOG.md`, not `.rst`**, because GitHub and goreleaser expect it.
7. **Nothing private in the public repo.** No doc, comment, example or commit names anybody's private projects, machines or hosts.
8. **HTML and SVG are always streamed, never redirected**, even in a redirect bucket. Only storelet can add `nosniff`; a provider link cannot.

| Signed upload | How | Provider enforces type | Provider enforces size |
|---|---|---|---|
| S3 | PUT | yes, signed header | yes, signed exact length |
| R2 | PUT (no form POST) | yes, signed header | not documented; checked on complete |
| GCS | PUT | yes, signed header | yes, signed range header |
| Azure | PUT with SAS | no; checked on complete | no; checked on complete |
| Cloudinary | form POST | by format list | no; checked on complete |
| Local disk | PUT to storelet | yes | yes |

The S3, Azure and size entries are from general knowledge, not confirmed in the docs that were read. Complete checks both on every backend, so nothing depends on them.

## Design

### Layers

`domain` ← `ports` ← `app` ← `adapters` ← `cmd/storelet` (the only place that knows every adapter).

- **`internal/domain`** (standard library only): `BucketName`, `Key`, `Object`, `ETag` (opaque, compared for equality only), `MediaType`, `UploadRules`, `Ticket`, `SignedRequest`. Invalid values cannot be built.
- **`internal/ports`**: `Backend`, made of small interfaces: `ObjectStore` (Put, Get with range, Stat, Delete, List), `Signer` (SignUpload, SignDownload) and `Promoter` (move from pending; the contract is that the bytes checked are the bytes moved, or it fails). Also `TypeDetector`, `Sealer`, `AuditSink`, `Clock`, `IDs`. Shared errors: `ErrNotFound`, `ErrAlreadyExists`, `ErrChanged`, `ErrTooLarge`, `ErrUnavailable`. Vendor errors never leave an adapter.
- **`internal/app`**: one use case per file (put, get, stat, delete, list, start upload, complete upload, create link, transfer, sweep, copy bucket), each checking policy and writing one audit record, denials included. Policy denies by default.
- **`internal/config`**: defaults, then YAML, then environment, then flags. Secrets come from the environment or a `*_file` path, never from YAML. A bad config stops the boot and names the setting.

**Keys** are one or more segments separated by `/`: ASCII letters in either case, digits and `_ . -`, each starting with a letter or digit, 1,024 bytes at most. So `photo.png` is valid, and callers can never address `_pending`. Bad keys are refused, never tidied up.

### HTTP API

```
PUT    /v1/buckets/{bucket}/objects/{key...}   If-None-Match: * means "only if new"
GET    /v1/buckets/{bucket}/objects/{key...}   streams, or 302 to the provider; Range, ETag, 304
HEAD   /v1/buckets/{bucket}/objects/{key...}
DELETE /v1/buckets/{bucket}/objects/{key...}
GET    /v1/buckets/{bucket}/objects?prefix=&cursor=&limit=
POST   /v1/buckets/{bucket}/uploads            -> signed request + ticket
POST   /v1/uploads/complete                    -> checked, moved, object returned
POST   /v1/buckets/{bucket}/links              -> expiring link, on storelet's address
GET    /v1/transfers/{token}                   follows such a link: streams or redirects
PUT    /v1/transfers/{token}                   local disk's signed upload
GET    /healthz  /readyz  /v1/openapi.yaml
```

- Standard library `net/http` routing. Errors are `application/problem+json` (RFC 9457) with a stable `code`.
- A bucket you may not use answers exactly like one that does not exist.
- A `public` bucket can be read without a key, at the same address apps save. Everything else needs a key. Provider buckets stay private.
- `api/openapi.yaml` is written first. Tests check every response against it, and that the routes and the document match.

### Config

```yaml
listen: ':8080'
public_url: https://media.example.com
backends:
  main: { kind: r2, account_id: abc123, bucket: media }
  cdn:  { kind: cloudinary, cloud_name: example }
buckets:
  receipts: { backend: main, visibility: private, delivery: stream, max_bytes: 10MiB, allowed_types: [application/pdf, image/jpeg] }
  avatars:  { backend: cdn,  visibility: public,  delivery: redirect, path: 'Old Avatars', max_bytes: 5MiB, allowed_types: [image/png, image/webp] }
clients:
  - name: billing
    key_hashes: ['sha256:...']          # two entries while rotating
    allow: [{ bucket: receipts, prefix: 'u/', actions: [read, write, delete, list] }]
```

Files are stored at `<backend prefix>/<bucket path>/<key>`. `path` defaults to the bucket's name. At boot, storelet works out every bucket's real provider location, across all backends, and refuses to start if two overlap.

### Existing files and moving a bucket

- Files storelet did not upload work as they are: a missing storelet marker is normal. Files whose names break the key rules are not listed, and `copy` reports how many it skipped.
- `storelet copy <bucket> --to <backend>` copies every file, reads each one back to check it, and never deletes the source. Running it again copies only what changed. The runbook: copy, copy again, switch the bucket's backend, restart, check.
- Local disk uses its own layout, so it cannot point at an ordinary folder.

### Details that are easy to get wrong

- **Streaming:** sniff the first 3 KiB, then stream under a hard size limit. Never hold a whole file in memory. A failed upload must leave nothing behind.
- **Completing twice** returns the same object: the upload id is kept in the object's metadata, so a retry after a lost answer succeeds.
- **Sweep:** `serve` deletes pending files older than 24 hours, every hour. Also `storelet sweep`.
- **S3:** use `feature/s3/transfermanager` (the older `manager` is deprecated; the new one is pre-1.0, so pin it). Send checksums only when required, for R2 and other compatible servers. Promote with a copy conditional on the ETag.
- **Cloudinary:** the key is the public id, extension included, so `a.png` and `a.jpg` never collide. The resource type comes from the extension, or from a backend setting for old files without one. It has no conditional move, so pending uploads are signed with `overwrite=false`, which should stop a file being swapped after its check. Signed uploads are capped at 100 MB, because larger files must be sent in chunks. The id scheme, `overwrite=false` and byte-for-byte return all need proving on a real account.
- **Local disk:** one folder per object, named by the key's hash, so `a` cannot clash with `a/b` and macOS ignoring case does not matter. Each write uses a new data file name; renaming `meta.json`, which names that file, is the single commit step.

## Repository

```
README.md ARCHITECTURE.md AGENTS.md CLAUDE.md CONTRIBUTING.md SECURITY.md CHANGELOG.md LICENSE
Makefile Dockerfile compose.dev.yaml mise.toml .golangci.yml .goreleaser.yaml .githooks/
.claude/skills/  .github/  api/openapi.yaml  client/ (public Go client)  cmd/storelet/
internal/{domain,ports,app,config}
internal/adapters/driving/{httpapi,cli}
internal/adapters/driven/{s3,gcs,azblob,cloudinary,local,hmacseal,mimetype,logaudit}
test/{architecture,conformance,e2e,security,load}
docs/{PLAN.md,PLAN-STATUS.md,adrs/,runbooks/}  examples/
```

**Docs** (`CLAUDE.md` imports `AGENTS.md`, ADR template `0000`, an index in each folder):

- **ADRs:** 0001 ports and adapters, boundaries tested; 0002 buckets route to backends; 0003 no database; 0004 HTTP first; 0005 pending then promote; 0006 checks media, never changes it; 0007 API keys; 0008 links are storelet's address; 0009 existing files and copying a bucket; 0010 R2 on shared S3 code; 0011 keys to Cloudinary ids; 0012 coverage floors and real servers in tests; 0013 releases from a tag.
- **Runbooks:** deployment, configure-a-backend (credentials, least privilege, CORS, per provider), move-a-bucket, rotate-a-key, uploads-that-do-not-complete, monitoring, releasing.
- **Skills:** add-backend, add-endpoint, add-config-setting, run-tests, run-locally, release, write-adr, write-runbook, update-plan-status.

Each doc is written in the phase that makes it true.

## Tests

- **Floors:** 100% for `domain` and `app`, 95% for every other package. `make cover` merges coverage from the unit, integration and e2e suites and enforces them; the e2e binary is built with `-cover`, so `main` counts too. No ignore comments to reach a number.
- **`test/architecture`:** fails if `domain` imports anything outside the standard library, if `app` imports an adapter, or if one adapter imports another.
- **`test/conformance`:** one suite every backend must pass. Storing: round trip byte for byte, ranges, create-only, listing across pages, failed upload leaves nothing, files with no storelet metadata. Signing: sign, complete, complete twice, swapped after the check (refused or detected, either passes), wrong type, too large, expired.
- **Real servers** through `compose.dev.yaml`: SeaweedFS (for `s3` and `r2`), Azurite, fake-gcs-server. Tests take addresses from the environment. A missing server skips locally and fails in CI.
- **Cloudinary has no emulator.** It gets an in-repo fake, plus `make test-live`, which runs the conformance suite against real accounts for any provider. Only live runs prove real signatures and provider quirks, so the README's backend table says which backends have had one.
- **Also:** race detector everywhere, fuzz tests for keys, tickets, ranges and config, goroutine leak checks, a security suite (cross-client access, forged tickets, path tricks, disguised files), and a k6 load script.

## Build order

Each phase is test-first, ends green, and is one or more local commits.

1. **Skeleton:** `git init`, the cleaned design as `docs/PLAN.md`, Go 1.27.5 pinned, Makefile, lint, CI, architecture test, doc skeletons, ADRs 0001 to 0004.
2. **Core:** domain, ports, use cases, policy, audit, against in-memory fakes. If Cloudinary credentials are here, run its live check first, because the answer could change the ports.
3. **Local disk** and the storing half of the conformance suite.
4. **HTTP API**, API keys, config, `serve`. First version you can run.
5. **Signed uploads and links:** tickets, pending, complete, sweep, and the signing half of the suite.
6. **S3 and R2**, with stream and redirect delivery.
7. **Go client and CLI:** `put get ls rm stat link upload copy keys sweep config version`.
8. **GCS, then Azure.**
9. **Cloudinary.** Without credentials it is still built against the fake and ships marked "not verified live"; it does not hold up the release.
10. **Finish:** security and load suites, telemetry (OpenTelemetry, off by default), remaining runbooks and skills, image, release workflow, README pass.

## Needed from the owner

- **Creating the public GitHub repo, and every push.**
- **Test credentials** for `make test-live`: Cloudinary ideally before phase 2, R2 at any point. A free or throwaway account is enough.
- **`HOMEBREW_TAP_TOKEN`** on the new repo, before the first release.

## Verification

```bash
make check                          # format, lint, architecture, unit tests with the race detector
docker compose -f compose.dev.yaml up -d --wait
make cover                          # unit + integration + e2e, merged, with the coverage floors
```

By hand, after phase 5, with `storelet serve --config examples/local.yaml`:

1. `curl -T photo.png` into a bucket, download it, and `cmp` the two.
2. Rename a program to `photo.png` and upload it both ways: both answer 415, and nothing is stored under the key.
3. Start a signed upload, send the file with `curl`, complete it, complete it again: the same object both times.
4. Use one client's key on another client's bucket: the same 404 as a bucket that does not exist.

After phase 7, against SeaweedFS:

5. `storelet copy` a bucket from local disk to S3, switch its backend in config, restart, and fetch the same saved link: same address, same bytes, in both stream and redirect delivery.
