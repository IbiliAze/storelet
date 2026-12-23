# ADR-0009: Existing files are served where they are, and a bucket moves by copying

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "Existing files and moving a bucket"

## Context

Most people who try storelet already have files somewhere. Importing them all before anything works is a poor start. Later, moving a bucket to another provider must not lose a file, and must not need a long stop.

## Decision

- **A bucket can point at a folder that was there before**, with `path`. A file without storelet's marker or type is normal: a missing or unreadable type becomes `application/octet-stream`.
- **Files whose names no key could have are left alone.** They are not listed and cannot be fetched, and `copy` counts them as skipped.
- **`storelet copy <bucket> --to <backend>` moves a bucket's files.** It reads every copy back and compares SHA-256 hashes. A copy that differs, or that could not be read back, is deleted, and the command stops.
- **A copy deletes nothing else, on either side.**
- **Running it again copies only what is new.** Each copy's marker holds a hash of the source's etag and time, so nothing has to be remembered elsewhere. The time is in it because many etags stand for the contents alone, and somebody can correct a file's type without changing those.
- **A file deleted while the copy runs is left out,** and does not stop it.
- **What cannot be copied does not stop the rest.** That is a file which cannot be read to its end, or whose name is longer than the other backend takes. Each is named, and the command ends with an error.
- **A listing has to be one, and to have an end.** A copy takes what is listed for all that there is. The SDKs for S3 and Azure take any page for an empty listing, such as one from a web console at the wrong port, and a server can say that there is more without saying how to ask for it. storelet calls both an error.
- **A copy never goes over another bucket.** If the place it would write to has files of any bucket in the config, the command refuses.
- **It reports what only the other side has.** Those are files deleted since the last run, or files that were there already. They would turn up in the bucket after the switch, so the operator is told and decides.
- **The config decides when the bucket moves.** The steps are in [the runbook](../runbooks/move-a-bucket.md): copy while running, stop, copy again, change `backend`, start.
- **Local disk is the exception to the first rule.** It has a layout of its own (a folder for each file, named by a hash), so it cannot be pointed at an ordinary folder.

## Consequences

**Positive**

- storelet can be put in front of an existing bucket in minutes, and taken away again. What it stored are ordinary files under their own names, and only what starts with `_pending/storelet-` is left to delete.
- The stop is as long as the second copy, which has little to do.

**Negative / trade-offs**

- Files go through the machine that runs `copy`, twice: once to write and once to check.
- A file's type and encoding are copied with it. A provider's other properties are not: tags, storage class, old versions, and headers such as `Cache-Control` and `Content-Disposition`.
- `copy` holds every key in memory, about 100 MB for a million files.
- A copy is written under its real key and checked there. If the command is killed outright in between, that one file stays unchecked, and the next run takes it for a good one. The runbook says how to find it.
- Going back copies every file, because the originals do not say that they are copies of anything.
- A signed upload that was started before the switch cannot be completed after it. The caller starts again.

## Alternatives considered

- **Writing to both backends during a move.** No stop at all, and a new kind of failure for every write.
- **Falling back to the old backend for files not found on the new one.** It would make every missing file cost two calls for as long as nobody turned it off.
- **Deleting at the other side what the source no longer has.** One wrong `path` in the config would then delete files.
- **Copying into the holding area, and moving each file once it is checked,** as uploads do. Even a killed command would leave nothing unchecked. It costs two or three more calls for every file, against one file to delete by hand after a power cut.

## How it shows up in the code

- `internal/app/copy.go`; `internal/app/copy_test.go`: `TestCopyABucketToAnotherBackend`, `TestCopyChecksWhatItWrote`, `TestACopyThatWasNotCheckedDoesNotStay`, `TestCopyBringsACorrectedType`, `TestCopyGoesOnPastAFileThatCannotBeRead`, `TestCopySaysWhatOnlyTheOtherBackendHas`, `TestCopyWhileFilesAreDeleted`, `TestCopyIsNotCompleteWithoutTheDamagedFiles`, `TestCopyToWhereSomeNamesDoNotFit`, `TestCopyKeepsHowAFileIsEncoded`, `TestCopyRefusals`.
- `TestAListingThatIsNone` in `internal/adapters/driven/s3` and in `internal/adapters/driven/azure`.
- `test/conformance`: "files storelet did not write", "a file stored compressed", "the longest path".
- `test/e2e`: `TestABucketMovesAndItsLinksStay`.
