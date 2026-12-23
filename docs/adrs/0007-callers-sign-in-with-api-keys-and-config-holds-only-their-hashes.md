# ADR-0007: Callers sign in with API keys, and config holds only their hashes

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the owner decided"; "Config"

## Context

The callers are apps, not people. Each needs to be told apart, held to its own part of the storage, and cut off alone if its key leaks.

## Decision

- **An API key is `stl_` and 256 random bits**, sent as `Authorization: Bearer`. `storelet keys new` makes one and prints its hash.
- **Config holds the SHA-256 of a key and never the key.** One round is enough for a random key; slow hashes protect secrets that people choose.
- **A client may have several hashes.** That is how a key is changed without a gap.
- **What a client may do is a list of rules:** a bucket, a folder in it, and any of `read`, `write`, `delete` and `list`. What no rule allows is denied. A rule for a bucket or an action that does not exist stops the start.
- **A folder ends in a slash.** `bob/` does not cover `bobby/`.
- **A bucket you have no part in answers exactly like one that does not exist**, down to the headers.
- **A wrong key is always an error**, also where no key was needed, so that a typo is not taken for a missing file.
- **A `public` bucket can be read by anybody.** Writing to it, deleting from it and listing it still need a rule.
- **Browsers hold no API key.** Pages use links and signed uploads, and the CORS answers do not allow the `Authorization` header.
- **Every decision is written to the audit log**, refusals included: who, what, where, and how it ended. A ticket or a link that storelet did not make, or that has expired, is a refusal too.

## Consequences

**Positive**

- A leaked config file gives nobody access.
- There is no login to run, and no user table.

**Negative / trade-offs**

- A new client or key needs a change to the config and a restart.
- Keys do not expire by themselves. Changing them is a habit ([runbook](../runbooks/rotate-a-key.md)).
- There is no limit on how often somebody may try. A guess has one chance in 2²⁵⁶, but a proxy in front should still limit the rate.

## Alternatives considered

- **Tokens from an identity provider (OIDC).** Worth adding for those who have one. As the only way in, it would make a first try of storelet need another service.
- **Mutual TLS.** TLS usually ends at a proxy in front, which would then have to be trusted to pass on who is calling.

## How it shows up in the code

- `internal/app/keys.go`, `policy.go`, and `decide` in `service.go`, which is the whole of authorization.
- `test/security`: `TestNobodyLearnsWhichBucketsExist`, `TestARuleStopsAtItsPrefix`, `TestATicketIsNoUseToAnybodyElse`, `TestNothingSecretIsWrittenDown`.
- `internal/app/policy_test.go`: `TestWhoMayDoWhat`, `TestAPrivateBucketLooksMissing`; `uploads_test.go`: `TestTickets`; `links_test.go`: `TestForgedLinks`.
