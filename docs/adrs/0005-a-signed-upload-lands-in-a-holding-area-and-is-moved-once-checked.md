# ADR-0005: A signed upload lands in a holding area and is moved once checked

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the plan decides itself", 2; "Details that are easy to get wrong"

## Context

A browser should be able to send a large file straight to the provider. storelet then never sees the bytes go by, and what a provider can enforce on its own differs:

| Backend | Request | Type | Size | Largest file |
|---|---|---|---|---|
| `s3`, `r2` | PUT | signed header | signed header | 5 GiB |
| `gcs` | PUT | signed header | signed range header | the bucket's `max_bytes` |
| `azure` | PUT | not enforced | not enforced | 5,000 MiB |
| `cloudinary` | form POST | not enforced | not enforced | 100 MB |
| `local` | PUT to storelet | enforced | enforced | the bucket's `max_bytes` |

None of them looks at what the bytes are. And a signed request goes on working after the file has been checked, so a file that was good can be replaced by one that is not.

## Decision

- **A signed upload never goes to the real key.** It goes to `_pending/storelet-<upload id>`. No caller can name that place, because a segment of a key starts with a letter or a digit. A folder called `_pending` can be older than storelet, so the sweep looks at the names that start with `storelet-` and at no others.
- **The caller says the type and the size when starting**, and the request is signed as strictly as the provider allows.
- **`POST /v1/uploads/complete` checks the file and then moves it.** It checks the size, reads the first 3 KiB, and applies the same rules as an upload through storelet ([ADR-0006](0006-storelet-checks-files-and-never-changes-them.md)).
- **The bytes that were checked are the bytes that are moved, or nothing is.** `Promote` is given the etag of the version that was read. S3, R2 and Azure copy on the condition that the source still has it, and GCS copies that generation by its number. Cloudinary has no such condition. There the file is first moved to a name that nobody knows, looked at again, and only then moved to its key ([ADR-0011](0011-a-files-path-is-its-cloudinary-public-id-extension-included.md)). The conformance suite swaps a file after the check on every backend.
- **Completing twice gives the same answer,** also when both ask at once. The upload's id is kept with the file as storelet's marker, so a caller who never heard the first answer can ask again.
- **An upload is completed once,** for as long as its file is at its key. Its signed request may go on working for a while. What else is sent with it is never looked at, and is left for the sweep.
- **A move is finished, whoever is waiting for it.** Copying and deleting are two steps on most providers. A caller who hangs up between them would leave the file in both places.
- **What the sender adds is dropped.** Whoever sends the file can put headers on the request that nobody signed, such as `Content-Disposition` or `Content-Encoding`, and most providers keep them. The file in its place has its type, storelet's marker and nothing else.
- **A bad upload is deleted. A failure on the way is not.** `condemns` in `internal/app/upload.go` lists the errors that mean the file will never be good. Anything else leaves it waiting to be completed again.
- **Times:** the request works for 15 minutes unless told otherwise, and an hour at most. The ticket works for 6 hours longer, because an upload that began in time may take a while. `serve` deletes what is older than `sweep_after` (24 hours; 7 is the least that is allowed) every hour.

## Consequences

**Positive**

- Nothing unchecked is ever visible under a real key, whatever the provider enforces.
- A provider that enforces less than another costs a wasted upload and not a hole.

**Negative / trade-offs**

- A signed upload is three requests, and on most providers it ends in a copy, which takes a moment and is billed as a request.
- Uploads that nobody completes take up space until the sweep.
- Nothing but the file at the key says that an upload was completed. Once that file has been replaced or deleted, the same ticket works again until it expires, if a second file was sent with the same request, or the provider failed to delete the first from the holding area. What is there is checked like any other file, and the client could as well have started a new upload. An app should throw a ticket away once it has been completed.
- Only the first 3 KiB are read, so a file can be a real picture and something else further on. See ADR-0006 for what is done about that.

## Alternatives considered

- **Sign the real key and check afterwards.** Simpler, and there is a time when an unchecked file is live. The signature also outlives the check.
- **Have the provider call storelet when a file arrives.** Every provider does that differently, and some need a public address to call.
- **Leave a mark in the holding area for each completed upload.** A ticket would then be of no use a second time, whatever became of the file. It costs two more calls for every upload, against something that the same client may do anyway.

## How it shows up in the code

- `internal/app/upload.go`; the ticket is in `internal/domain/grant.go`.
- `internal/app/uploads_test.go`: `TestASignedUploadAppearsOnlyOnceChecked`, `TestCompletingTwiceGivesTheSameObject`, `TestCompletingTwiceAtOnce`, `TestACompletedUploadIsNotReplacedByASecondFile`, `TestAMoveIsFinishedThoughTheCallerIsGone`, `TestAnUploadSwappedDuringTheCheck`, `TestAnUploadThatBreaksTheRulesIsDeleted`, `TestSweep`, `TestSweepGoesPastAFileThatStays`.
- `test/conformance`: "signed upload", "what a sender adds is dropped", "swapped after the check", "promoted by many at once", "promote only if new", and the three "provider refuses" tests.
- [The runbook for uploads that do not complete](../runbooks/uploads-that-do-not-complete.md).
