# ADR-0010: R2 is a backend kind of its own, on the S3 code

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the plan decides itself", 4

## Context

Cloudflare R2 speaks S3's API, and most tools treat it as S3 with another address. It is not quite that: it has its own way to address an account, its own regions, and it leaves out parts of the API. Whoever sets it up as plain S3 has to know all of it.

## Decision

- **`kind: r2` has its own settings:** `account_id`, `jurisdiction` (`eu`, `us` or `fedramp`), `bucket`, `prefix` and the two halves of a key. The endpoint, the region and the way of addressing follow from them.
- **It runs on the same code as `kind: s3`**, in `internal/adapters/driven/s3`. Where the two differ, the difference is a field on `Backend` and not a second copy.
- **There is one difference today.** A copy that must not replace a file is asked for with `cf-copy-destination-if-none-match` on R2 and `If-None-Match` on S3. Both are preceded by a look, for servers that ignore the header.
- **What a server changed on the way is not taken for the file.** R2 is said to unpack a file that was stored as gzip for whoever does not say that they take gzip, and a proxy in front of any server may do the like. Such an answer has no length. storelet then asks once more, saying that it takes gzip. If what comes is still not the file, or not the part that was asked for, the call fails.
- **Checksums are sent only where the API requires them.** R2 and many other servers refuse the ones that the SDK would add by itself.
- **A signed upload is a `PUT` on both.** R2 has no form POST.
- **R2 runs the whole conformance suite by itself**, set up the way R2 is.

## Consequences

**Positive**

- Setting up R2 takes the account's id and a token, and no reading about endpoints.
- What works on one is shown to work on the other.

**Negative / trade-offs**

- The suite runs against SeaweedFS and not against R2. Only `make test-live` shows what R2 itself does. The backend table in the [README](../../README.md) says whether that has happened.
- What R2 does with a file stored as gzip is known from [rclone's documentation](https://rclone.org/s3/#cloudflare-r2). Cloudflare's own does not mention it.

## Alternatives considered

- **Only documenting how to set `kind: s3` up for R2.** It works until somebody needs the one header that differs.
- **A package of its own.** Nine tenths of it would be a copy.

## How it shows up in the code

- `internal/adapters/driven/s3/config.go`: `R2Config`, `NewR2`. `s3.go`: `fileSize` and `takingGzip`, for what was changed on the way.
- `internal/adapters/driven/s3/s3_test.go`: `TestConformance` runs as `s3` and as `r2`; `TestPromoteOnlyIfNew` checks each one's header; `TestAFileThatIsChangedOnTheWay` and `TestAnAnswerThatIsNotTheFile`.
