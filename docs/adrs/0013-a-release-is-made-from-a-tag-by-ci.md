# ADR-0013: A release is made from a tag, by CI

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "Repository"

## Context

People run this program with the keys to their storage in it. They should be able to see which commit a binary came from, and nobody's laptop should be part of the answer.

## Decision

- **Pushing a tag `v*` is the only way to release.** `.github/workflows/release.yml` does the rest.
- **The tag's commit is checked first,** by all of `ci.yml`: format, lint, known vulnerabilities, every suite against real servers, the coverage floors, macOS, and the oldest Go that `go.mod` allows. If anything fails, nothing is published.
- **goreleaser builds** for Linux and macOS, on amd64 and arm64: archives with checksums, an image at `ghcr.io/ibiliaze/storelet`, and a Homebrew cask.
- **Every file and image has a build attestation**, which `gh attestation verify` checks.
- **Builds can be repeated.** Paths are trimmed, times come from the commit, and the Go version is the one in `go.mod`.
- **The program is built with the tag `disable_grpc_modules`**, everywhere it is built. storelet uses Google's SDK over HTTP only, and the tag takes a quarter off the size.
- **The image holds the program and CA certificates.** It has no shell, and runs as user 65532.
- **Versions are semantic.** The HTTP API, the config file and the Go client are what a major version protects. Until 1.0, a minor version may break them, and [CHANGELOG.md](../../CHANGELOG.md) says so.
- **Tools are pinned by version, and actions by commit**, because a tag can be moved to other code. Dependabot proposes updates. The image's base is the exception. It follows its tag, so that every release has the newest fixes.

## Consequences

**Positive**

- A release is one command, and the same every time.
- Anybody can check that a binary came from this repository's CI.

**Negative / trade-offs**

- The cask needs a token that can write to another repository, `HOMEBREW_TAP_TOKEN`.
- The programs are not notarised by Apple. The cask takes away the mark that would stop them from opening, and somebody who downloads an archive by hand has to do that themselves.
- Windows is not built, because nothing here is tested on it.

## Alternatives considered

- **Building releases by hand with a script.** It works for one person, until it does not.
- **An image that builds the program from source.** It would be a second build, which could differ from the first.

## How it shows up in the code

- `.goreleaser.yaml`, `Dockerfile`, `.github/workflows/`, `.github/dependabot.yml`.
- `test/architecture`: `TestActionsArePinned`.
- [The runbook for releasing](../runbooks/releasing.md).
