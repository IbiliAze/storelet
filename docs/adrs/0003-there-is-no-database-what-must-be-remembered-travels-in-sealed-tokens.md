# ADR-0003: There is no database: what must be remembered travels in sealed tokens

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the plan decides itself", 1

## Context

storelet has to remember a few things between two requests: that an upload was started and by whom, that somebody was given a link, where a listing had got to. A database would hold them, and would then need running, backing up, migrating and keeping in step with what the provider really has.

## Decision

- **The provider is the only store.** A file's type and storelet's marker are kept with the file, as the provider's own metadata.
- **What must be remembered goes to the caller in a sealed token and comes back with them.** There are four: the ticket of a signed upload, a link, a transfer to local disk, and a listing's cursor.
- **A token is encrypted and authenticated**, not only signed, because it names clients, buckets and keys. `internal/adapters/driven/aeadseal` uses AES-256-GCM. HKDF derives a key for every single token from the signing key, a random salt and the token's purpose.
- **A token opens for one purpose only.** A link is no ticket, and a cursor is good for one bucket and prefix, and only for somebody who may list there.
- **A token has one spelling.** Decoding is strict, so changing any character breaks it.
- **Tickets, links and transfers carry their own expiry**, and it is checked against storelet's clock.
- **There can be several signing keys.** The first seals, all of them open, and that is how one is changed ([runbook](../runbooks/rotate-a-key.md)).
- **A link acts for the client that made it, as that client is now.** Its rights are looked up when the link is followed. A client that loses access takes its links with it.

## Consequences

**Positive**

- Any number of copies of storelet can run side by side with the same config and signing keys. They share nothing else.
- There is nothing to back up but the files and the config, and nothing that can disagree with the provider.

**Negative / trade-offs**

- One link cannot be taken back by itself. Its file can be deleted, its client's access removed, or the signing key dropped, which breaks every token at once.
- There is no search, no listing by date and no count of files. A listing comes in the provider's order.
- On local disk, a listing opens a small file for every file it lists. That is fine for thousands and not for millions.
- Whoever holds the signing key can make any token. It is as sensitive as the providers' own keys.

## Alternatives considered

- **SQLite or Postgres.** Either makes the server stateful for the sake of a few short-lived facts.
- **Signed but readable tokens**, such as a JWT. Anybody with a link could read which client, bucket and key it is for.

## How it shows up in the code

- `internal/domain/grant.go` is what tokens hold; `internal/ports/ports.go` has the `Sealer`.
- `internal/adapters/driven/aeadseal/aeadseal_test.go`: `TestTokensShowNothing`, `TestOpenRefuses`, `TestChangingTheKey`, `FuzzOpen`.
- `test/security`: `TestForgedTokens` changes every character of every kind of token, and swaps their purposes.
- `internal/app/links_test.go`: `TestALinkIsOnlyAsGoodAsTheClientBehindIt`.
