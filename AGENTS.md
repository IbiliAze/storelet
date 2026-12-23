# AGENTS.md

Instructions for any coding agent working in this repository. `CLAUDE.md` imports this file. `README.md` says what storelet is for; this file is about changing it without breaking the rules it was built on.

## What this is

storelet is a gateway for files: apps call its HTTP API and name a bucket, and its config decides which provider holds that bucket. It is one Go program, with no database, and six kinds of backend. People run it with the keys to their storage in it, and strangers send it files. That is why the rules below are strict about secrets, checks and what an answer gives away.

## Docs map

| File | Read it for |
|---|---|
| [ARCHITECTURE.md](ARCHITECTURE.md) | The parts, what happens to a file, how errors travel |
| [SECURITY.md](SECURITY.md) | What is defended against what, and the test behind each control |
| [CONTRIBUTING.md](CONTRIBUTING.md) | Setting up, the suites, commits, releases |
| [docs/adrs/README.md](docs/adrs/README.md) | The decisions, by number |
| [docs/runbooks/README.md](docs/runbooks/README.md) | Operating it |
| [docs/PLAN.md](docs/PLAN.md), [docs/PLAN-STATUS.md](docs/PLAN-STATUS.md) | The plan it was built from, and what was really built, checked and left open |
| [api/openapi.yaml](api/openapi.yaml) | The HTTP API |
| [internal/config/config.go](internal/config/config.go) | Every setting |

## Layout

| Path | What lives there |
|---|---|
| `internal/domain` | Types that cannot hold a bad value. Standard library only |
| `internal/ports` | The interfaces the core needs, and their errors |
| `internal/app` | The use cases, one file each. Authorization is `decide` in `service.go` |
| `internal/config` | Settings, and their mistakes |
| `internal/adapters/driving` | `httpapi`, `cli` |
| `internal/adapters/driven` | The backends, and `aeadseal`, `mimetype`, `logaudit`, `telemetry` |
| `internal/testkit` | Fakes, for tests alone |
| `cmd/storelet` | The wiring: the only place that knows every adapter |
| `client` | The Go client, which stands alone |
| `test/conformance` | What a backend is. Every one passes it |
| `test/architecture`, `test/e2e`, `test/security`, `test/load` | The layers, the built program from outside, attacks on it, k6 |

## Setup and commands

```bash
mise install        # Go, at the pinned version
make help           # every target
make check          # formatting, lint, and every test that needs no server
make servers        # the storage servers for the rest (Docker)
make cover          # every suite, with the coverage floors
```

While working on one package: `go test ./internal/app`.

## Rules that are never broken

1. **Imports go one way:** domain, ports, app, adapters, cmd. No adapter imports another. `test/architecture` fails otherwise.
2. **No vendor type or error leaves an adapter.** Wrap it in one of the errors in `internal/ports/ports.go`.
3. **Nothing appears under its key before it is checked.** Signed uploads go to the holding area, and `Promote` moves the very version that was looked at.
4. **A file is never changed, and never held whole.** Stream, with a limit.
5. **No secret in the config file, a log, an error, a test's output or telemetry.** Tag a secret setting `secret:"true"`. Links, tickets and cursors count as secrets.
6. **An answer does not tell what the caller may not know:** not that a bucket exists, not which provider holds it, not what that provider said.
7. **The contract comes first.** A route, field or error code is in `api/openapi.yaml` or it does not exist. Codes are never renamed.
8. **Every use case goes through `guard`,** which decides and writes the audit record.
9. **A backend passes the whole of `test/conformance`.** If a provider cannot do something, say so in the ADRs and never by weakening the suite for all.
10. **Coverage floors hold without excuses:** 100% for `domain` and `app`, 95% elsewhere. No comments to leave code out, and no test that only runs lines.

## Testing

- Write the test first and see it fail for the right reason.
- Prefer the real thing. Use cases run against `testkit.Memory`, which passes the conformance suite. Adapters run against a real server. Mock nothing that you own.
- After adding a guard, break the code it guards and see the test fail. If nothing fails, the guard is not one.
- A suite that needs a server is skipped without one, and says so. In CI, `STORELET_TEST_REQUIRE_SERVERS` turns that into a failure.
- Goroutine leaks fail the packages that start any.
- No test goes red because a machine is slow. Wait for the state it needs, and not for a time. Test a time limit in fake time, with `synctest` and `testkit.Network`.

## Documentation habits

- A decision gets an ADR ([write-adr](.claude/skills/write-adr/SKILL.md)). Something an operator does gets a runbook ([write-runbook](.claude/skills/write-runbook/SKILL.md)).
- Say what is, and what was checked. The README's table of backends says "not yet" until somebody has run one on a real account.
- Plain British English. Short sentences, and no selling.
- A comment says why, or what a caller cannot see. It does not repeat the code.

## Definition of done

- The tests came first, and `make check` passes. `make cover` too, if an adapter, the program or a suite changed.
- The contract, `client/`, the CLI and the docs agree with the code.
- [CHANGELOG.md](CHANGELOG.md) has a line under "Unreleased", if somebody who uses storelet would notice.
- [docs/PLAN-STATUS.md](docs/PLAN-STATUS.md) says what was done and what was not checked, if the change was part of a planned piece of work.

## Do not

- Do not commit, tag or push unless asked. A pushed tag is a public release.
- Do not add a dependency for something small. Each one is code that runs beside people's storage keys.
- Do not add a setting for something that has one right value.
- Do not run `make test-live` without being asked: it writes to somebody's real account.
- Do not put real keys, account ids, hosts or names in code, docs, tests or commits. Use `example.com`.
