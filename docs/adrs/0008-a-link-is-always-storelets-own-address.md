# ADR-0008: A link is always storelet's own address

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the owner decided"; "HTTP API"

## Context

Apps save addresses of files: in databases, in emails, in pages that others have copied. If those addresses are a provider's, the files can never move. But sending every byte of a large film through storelet costs traffic and machines that the provider would have taken care of.

## Decision

- **Every address storelet hands out starts with `public_url`.** The `Host` header and `X-Forwarded-*` have no say in it.
- **A public file's link is its plain address**, `/v1/buckets/<bucket>/objects/<key>`, which never expires.
- **A private file's link is `/v1/transfers/<token>`** ([ADR-0003](0003-there-is-no-database-what-must-be-remembered-travels-in-sealed-tokens.md)). It works for 15 minutes unless told otherwise, and 7 days at most.
- **Each bucket says how files are delivered.** `delivery: stream` sends them through storelet. `delivery: redirect` answers `302` with a link at the provider that lasts 5 minutes, marked `no-store`. The saved address is storelet's either way.
- **Some answers never redirect:** `HEAD`, on a link as well, and types a browser could run script from ([ADR-0006](0006-storelet-checks-files-and-never-changes-them.md)).
- **A backend that hands out no links cannot be in a bucket that redirects**, and the start is refused. Local disk has none. Cloudinary's cannot be trusted to be for reading only ([ADR-0011](0011-a-files-path-is-its-cloudinary-public-id-extension-included.md)).

## Consequences

**Positive**

- A bucket moves to another provider, or changes from one delivery to the other, and every saved link goes on working. An end-to-end test moves one.

**Negative / trade-offs**

- When storelet is down, so are the links, even if the provider is up.
- A redirect costs the reader one more round trip, and lets them see which provider it is.
- Redirecting needs one call to the provider first, to know that the file is there and what type it is.

## Alternatives considered

- **Hand out the provider's links.** Cheapest, and the reason files get stuck where they are.
- **Always stream.** Simplest, and wrong for anybody who stores films.

## How it shows up in the code

- `internal/app/link.go`, and `open` in `get.go` with `RedirectTTL`.
- `test/e2e`: `TestABucketMovesAndItsLinksStay`, once for each delivery.
- `test/security`: `TestHeadersSteerNothing`.
- `internal/app/links_test.go`: `TestAPublicFilesLinkIsItsAddress`, `TestALinkIsLookedAtWithoutOpeningOrRedirecting`; `internal/app/objects_test.go`: `TestARedirectBucketSendsCallersToTheProvider`.
