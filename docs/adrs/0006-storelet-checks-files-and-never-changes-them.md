# ADR-0006: storelet checks files and never changes them

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the owner decided"; "What the plan decides itself", 8

## Context

A service in front of image hosts invites features: resizing, conversion, stripping of metadata. Each needs decoders for hostile files, and each means that what comes back is not what went in. On the other hand, a file whose name says `photo.png` and whose bytes are a program should not get in at all.

## Decision

- **What comes back is what went in**, byte for byte. storelet does not resize, convert, compress or strip.
- **A file's type is what its first 3 KiB say**, by `internal/adapters/driven/mimetype`, and never what its name says.
- **A declared type is kept only if it is true.** If the bytes say something else, the file is refused with `type_mismatch` and not quietly relabelled. A type that is also true, such as `.docx` for what looks like a zip, is kept. Text has no signature, so among kinds of text the caller's word is taken.
- **Every bucket has `max_bytes` and `allowed_types`, and both are required.** `*/*` is how a bucket says that it takes anything.
- **The size limit holds while the file streams.** storelet never reads past it, and a file that breaks it leaves nothing behind.
- **A type that a browser could run script from is never shown as a page.** HTML, SVG, XML and JavaScript are always streamed by storelet and never redirected, as an attachment under a sandbox policy. A provider's own link could not carry those headers.
- **A type that nobody has thought of gets the sandbox too.** Only pictures, sound, films, fonts, PDF, JSON, plain text and CSV go without. Every file is sent with `X-Content-Type-Options: nosniff`.
- **A file that was stored compressed goes out as it was stored**, with its `Content-Encoding`, and its size is that of what is stored. storelet stores none that way itself. They come with folders that were there before it.

## Consequences

**Positive**

- A checksum taken before the upload is good for ever after.
- There is no image decoder in the program to attack.

**Negative / trade-offs**

- A phone's photo keeps the place it was taken in its metadata. Strip that before the upload if it matters.
- Reading the first 3 KiB is not a virus scan, and a valid file can carry something after its beginning. The headers above keep a browser from running it; they do nothing for a program that opens the file.
- Resized pictures need another service in front of or behind storelet.

## Alternatives considered

- **Transformations as an option per bucket.** It would double the program and give it a second job. It can still be added as an adapter if there is ever a need.
- **Trusting `Content-Type`.** The person sending the file writes it.

## How it shows up in the code

- `internal/domain/media.go`: `Reconcile`, `Risky`, `Harmless`, `UploadRules`.
- `internal/adapters/driving/httpapi/objects.go`: `fileHeaders`; `httpapi_test.go`: `TestARiskyFileIsOnlyEverADownload`, `TestOnlyHarmlessTypesGoWithoutASandbox`, `TestAFileThatWasStoredCompressed`.
- `test/security`: `TestDisguisedFiles` sends programs, pages and other disguises both ways, and checks that nothing was kept.
- `internal/app/objects_test.go`: `TestARiskyFileIsNeverRedirected`, `TestPutNeverReadsPastTheLimit`.
