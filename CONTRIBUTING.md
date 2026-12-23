# Contributing

Thank you for wanting to. Small fixes can come straight as a pull request. For anything that changes what storelet does, open an issue first, so that nobody writes code that cannot be taken.

What it does **not** do is on purpose: no resizing, no database, no web page. [docs/adrs](docs/adrs/README.md) has the reasons, and is the place to change one.

## Setting up

You need Go, at the version in [mise.toml](mise.toml) (`mise install` fetches it), and Docker for the tests against storage servers. The linters and the other tools run from the Makefile, at pinned versions.

```bash
git clone https://github.com/IbiliAze/storelet && cd storelet
make check
```

`make help` lists the rest. To run it, follow the README's "Try it".

`git config core.hooksPath .githooks` is optional. If you use Claude Code, it then drafts your commit messages, for which it sends what you staged to Claude. `NO_AI_COMMIT_MSG=1 git commit` skips it once.

## Making a change

1. **Write the test first,** and see it fail.
2. **Keep to the layers.** [ARCHITECTURE.md](ARCHITECTURE.md) says what goes where, and `test/architecture` checks it.
3. **For the HTTP API, start with [api/openapi.yaml](api/openapi.yaml).** The tests check every answer against it.
4. **Say it where people look:** the docs, and a line under "Unreleased" in [CHANGELOG.md](CHANGELOG.md).

The recipes in [.claude/skills](.claude/skills) go through the common changes step by step. They are written for coding agents and serve people as well: [a new backend](.claude/skills/add-backend/SKILL.md), [a new endpoint](.claude/skills/add-endpoint/SKILL.md), [a new setting](.claude/skills/add-config-setting/SKILL.md).

## Tests

| Command | Runs | Needs |
|---|---|---|
| `make test` | every test that needs no server, with the race detector | |
| `make servers`, then `make test-integration` | S3, R2, GCS and Azure against real servers | Docker |
| `make test-e2e` | the built program from outside, and attacks on it | Docker, for moving a bucket to S3 |
| `make cover` | all of these, merged, with the coverage floors | Docker |
| `make fuzz` | each parser for 30 seconds, or `FUZZTIME` | |
| `make load URL=… KEY=… BUCKET=…` | a load test against a running server | k6 |
| `make test-live` | the conformance suite on a real account | [an account](docs/runbooks/configure-a-backend.md#the-whole-test-on-a-real-account) |

The suites in `test/`:

- **`conformance`** is what a backend is. Every one passes it, the fake included.
- **`architecture`** keeps the layers apart.
- **`e2e`** follows the README's quick start, and moves a bucket from disk to S3 while its links stay.
- **`security`** tries what [SECURITY.md](SECURITY.md) says cannot be done.
- **`load`** is for k6.
- `binary`, `servers` and `site` are helpers.

The coverage floors are 100% of statements for `internal/domain` and `internal/app`, and 95% for every other package ([ADR-0012](docs/adrs/0012-every-backend-passes-one-suite-on-a-real-server-and-coverage-has-a-floor.md)). Please do not reach them with tests that only run lines: a test should fail when the code is wrong.

If you have an account with one of the providers, a run of `make test-live` helps more than most code. Open an issue with the result, good or bad.

## Definition of done

- `make check` passes, and `make cover` where an adapter, the program or a suite changed.
- The contract, the client, the command line and the docs say the same as the code.
- A decision has an [ADR](docs/adrs/README.md). A new thing for operators to do has a [runbook](docs/runbooks/README.md).
- No key, account, host or name of anybody's is in it.

## Commits

One change to a commit. The subject says what it does, in the imperative and in under 72 characters. The body says why, if that is not plain. `docs:`, `test:`, `ci:` and `chore:` at the start keep a commit out of the release notes.

Releases are made from tags, by maintainers: [releasing](docs/runbooks/releasing.md).

## Security

Please do not open an issue about a hole. [SECURITY.md](SECURITY.md) says where to send it.
