---
name: release
description: Release a version of storelet. Use when a maintainer asks for a release, wants to know whether main is ready for one, or a release has failed part-way. Not for deploying storelet somewhere (docs/runbooks/deployment.md).
---

# Release

[docs/runbooks/releasing.md](../../../docs/runbooks/releasing.md) has the steps, and is right where this differs. This is what an agent has to watch for.

## When to use

Only when a maintainer asks. A pushed `v*` tag publishes binaries, an image, a Homebrew cask and a version of the Go module, and the module cannot be taken back.

## Before you start

- `git status` is clean, and `main` is what GitHub has.
- CI is green for that very commit: `gh run list --branch main --limit 1`.
- `CHANGELOG.md` has something under "Unreleased".

## Steps

1. **Read what changed** since the last tag, `git log --oneline "$(git describe --tags --abbrev=0)"..`, and compare it with "Unreleased". What a user would notice and is not there gets added.
2. **Propose the number,** and say why: what counts is the HTTP API, the config file and the Go client.
3. **Try the build:** `make snapshot`, and `make image` where Docker runs. Neither publishes.
4. **Prepare the commit:** "Unreleased" becomes the version and today's date, with a new empty "Unreleased" above it.
5. **Ask before pushing.** Show the number, the notes and the commit, and wait for a yes. Then follow the runbook's step 5.
6. **Watch it to the end,** and run the runbook's "Check it worked".

## Checks

- `gh release view` shows archives for Linux and macOS on both architectures, and `checksums.txt`.
- `docker run --rm ghcr.io/ibiliaze/storelet:<version> version` names the version.
- `gh attestation verify` passes for the image.

## Done when

Every way to install it in the README gives the new version, or you have said which does not and why. If something failed, follow "When it goes wrong" in the runbook. Never move or reuse a tag.
