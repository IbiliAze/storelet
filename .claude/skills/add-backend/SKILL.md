---
name: add-backend
description: Add a new kind of storage backend to storelet, or finish one that is only partly there. Use when somebody wants files kept with a provider that has no `kind` yet, or a provider's own API is to replace its S3-compatible one. Not for connecting a kind that exists to an account (docs/runbooks/configure-a-backend.md), and not for a server that already works with `kind s3`.
---

# Add a backend

A backend is whatever passes `test/conformance`. The interface is `ports.Backend` in `internal/ports/ports.go`, and its comments say what each method promises.

## When to use

A provider has an API of its own, and nothing in `kinds` in `cmd/storelet/wire.go` speaks it. If the provider also speaks S3's API, try `kind: s3` with its `endpoint` first. Give it a kind of its own only when something real differs, as with R2 ([ADR-0010](../../../docs/adrs/0010-r2-is-a-backend-kind-of-its-own-on-the-s3-code.md)).

## Before you start

Answer these from the provider's documentation. Each has decided the shape of an adapter that is here already.

1. **Can it refuse to replace a file?** `OnlyIfNew` must hold when two writers come at once.
2. **Can it move or copy one exact version?** `Promote` must move the bytes that were checked, or fail with `ErrChanged`. An etag or generation as a condition is enough. Without one, as with Cloudinary, find another way to stop the waiting file being swapped, and write it down.
3. **What does a signed upload hold the sender to?** Type, size, time: each may be yes or no. What the provider lets through, completing the upload catches.
4. **How large may one request be?** `SignUpload` refuses more with `domain.ErrTooLarge`.
5. **Can it keep a small note with a file?** `Marker` goes there, so that completing twice gives the same object.
6. **Does a half-sent file ever show?** It must not.
7. **How long can a name be?** In bytes or in characters. `MaxPathBytes` answers with what is left after the prefix.
8. **What else does it keep of an upload?** A sender can add headers that nobody signed. Find out whether a copy takes them along, and how to stop it.
9. **Does it, or its SDK, unpack files that are stored compressed?** `Get` has to give back what is stored, with its `Encoding`.
10. **What is a signature good for?** If the one for reading a file might also delete it, the backend hands out no links.
11. **Is there a server to test against** that runs on one machine?

If one of the first two has no answer, stop and say so. That is a decision for an ADR, not for code.

## Steps

1. **Write the ADR** if the answers above needed a choice: [write-adr](../write-adr/SKILL.md).
2. **Give the tests a server.** Add it to `compose.dev.yaml`, pinned. Name its address `STORELET_TEST_<NAME>_ENDPOINT`, add that to `SERVERS` in the `Makefile` and the package to `test-integration`. Tests get the address from `servers.Need`. If there is no such server, write a fake in the package's own tests, as `cloudinary/fake_test.go` does, and make it as strict as the documentation.
3. **Write the conformance test first,** in `internal/adapters/driven/<kind>/<kind>_test.go`: `conformance.Run(t, conformance.Subject{…})`. Set `Large` past the size at which the SDK splits a file, `Provider` to what question 3 found, and `Plant` to store a file without storelet.
4. **Write the adapter** until the suite passes.
   - `Config` has yaml tags, a comment on each field, `secret:"true"` on each secret, and `Location()`, which names the real place its files are.
   - `New` checks the settings, reports every mistake at once, and makes no request. It is given the `*http.Client` that all backends share, and everything goes through that, signing in too: its limits are in `cmd/storelet/outbound.go`.
   - Paths go through `domain.ParseRoot`, `Join` and `Strip`, and `MaxPathBytes` is `Room` of what the provider allows.
   - Every error is wrapped in one from `ports`. An error the provider gives for "no such file" is `ErrNotFound`, and for everything it was not asked about `ErrUnavailable`.
   - `SignDownload` makes it a `ports.Redirector`. Leave the method out if links cannot expire within minutes, or if question 10 has no good answer.
   - Bodies are streamed. Retries need a body that can be read again.
5. **Test what a server will not do on request:** refusals, a connection that breaks, nonsense for an answer, a web page where a listing should be, a bad config. `s3_test.go` has a scripted server for this. `TestMain` is `goleak.VerifyTestMain(m)`.
6. **Wire it.** Add a line to `kinds` in `cmd/storelet/wire.go`, and one to `enforced` in `cmd/storelet/live_test.go`.
7. **Show it.** Add `examples/<kind>.yaml`, a row to the README's table that says "not yet" under "On a real account", a section in [configure-a-backend.md](../../../docs/runbooks/configure-a-backend.md) with the least access it needs, and a line in `CHANGELOG.md`.
8. **Group the SDK's modules** in `.github/dependabot.yml`, if it has several.

## Checks

```bash
go test ./internal/adapters/driven/<kind>     # while you work
go test ./test/architecture ./cmd/storelet    # the layers, the example, the live table
make cover                                    # 95% of the new package, against a real server
make audit                                    # what the SDK brought with it
```

Break one promise on purpose, such as the condition in `Promote`, and see the suite fail.

## Done when

- The whole suite passes with no test skipped, other than provider links for a backend that has none.
- No vendor type is in a signature that leaves the package, and no vendor error leaves unwrapped.
- `storelet config check` accepts the example, and `config check --connect` works against the test server.
- The README says what it was tested against, and claims no more.
