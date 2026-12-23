# Releasing

For maintainers. A release is made by pushing a tag, and CI does the rest: [ADR-0013](../adrs/0013-a-release-is-made-from-a-tag-by-ci.md) says why.

## Once, before the first release

1. **The repository.** `github.com/IbiliAze/storelet`, public, with `main` pushed and CI green.
2. **The Homebrew tap.** A public repository `IbiliAze/homebrew-tap`, with at least one commit.
3. **Its token.** On GitHub, make a fine-grained token that can reach the tap and nothing else, with **Contents: read and write**. Save it in storelet's repository, under **Settings**, **Secrets and variables**, **Actions**, as `HOMEBREW_TAP_TOKEN`. Note the day it expires.
4. **Reports of security problems.** Under **Settings**, **Security**, switch on **Private vulnerability reporting**: [SECURITY.md](../../SECURITY.md) sends people there.
5. **Rules.** Protect `main`, and tags that start with `v`, so that a tag cannot be moved or deleted.

After the first release, try `docker pull ghcr.io/ibiliaze/storelet:latest` without being signed in. If it is refused, the package is still private: make it public in the package's own settings.

## Every release

1. **CI is green** on `main`, for the commit to be released.
2. **Choose the number.** The HTTP API, the config file and the Go client are what counts. A change that breaks a user of any of them raises the first number, or the second before 1.0. Something new raises the second, and a fix the third.
3. **Bring [CHANGELOG.md](../../CHANGELOG.md) up to date:** what is under "Unreleased" goes under the new number and the date. Say first what a user has to do when they upgrade.
4. **Try the build.** `make snapshot` makes everything but the image, and publishes nothing. `make image` makes the image.
5. **Commit, push, tag:**

   ```sh
   git tag -a v0.1.0 -m v0.1.0
   git push origin v0.1.0
   ```

   A number such as `v0.2.0-rc.1` is a pre-release: it gets no `latest` image and stays out of Homebrew.
6. **Watch it:** `gh run watch`. The checks take most of the time, and nothing is published until they have all passed.

## Check it worked

```sh
gh release view v0.1.0
docker run --rm ghcr.io/ibiliaze/storelet:0.1.0 version
gh attestation verify --owner IbiliAze oci://ghcr.io/ibiliaze/storelet:0.1.0
brew update && brew install --cask ibiliaze/tap/storelet && storelet version
go install -tags disable_grpc_modules github.com/IbiliAze/storelet/cmd/storelet@v0.1.0
```

`version` names the release, and the attestation names this repository and the workflow `release.yml`.

## When it goes wrong

- **The checks fail:** nothing was published. Put it right on `main` and release the next number. Do not move the tag: Go's module proxy may have kept the old one already, and would then report the new one as tampered with.
- **Publishing fails half-way:** delete the release that was begun, `gh release delete v0.1.0`, and run the failed job again: `gh run rerun <id> --failed`. The tag stays as it is.
- **Homebrew alone fails**, with a 403 or a 404: the token has expired or cannot reach the tap. Make a new one, then do the same.
- **A release is bad:** release the fix as the next number, at once. Do not delete the bad one, because somebody has it by now. Say so at the top of its notes. If the Go client is what is wrong, add a `retract` line for it to `go.mod` in the fix.
