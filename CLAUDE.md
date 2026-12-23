@AGENTS.md

# Claude Code notes

## Where to look first

| For | Look at |
|---|---|
| what a backend must do | `internal/ports/ports.go`, then `test/conformance/conformance.go` |
| who may do what | `decide` in `internal/app/service.go` |
| why a file is refused | `internal/domain/media.go` |
| signed uploads | `internal/app/upload.go` and ADR-0005 |
| a setting | `internal/config/config.go`, or the adapter's own `Config` |
| how it all fits together | `cmd/storelet/wire.go` |

## Skills

| Skill | Use when |
|---|---|
| [add-backend](.claude/skills/add-backend/SKILL.md) | storelet should store files with another provider |
| [add-endpoint](.claude/skills/add-endpoint/SKILL.md) | the HTTP API needs a new route, field or error code |
| [add-config-setting](.claude/skills/add-config-setting/SKILL.md) | something should be configurable |
| [run-tests](.claude/skills/run-tests/SKILL.md) | choosing and running the right suites, or a test fails only somewhere |
| [run-locally](.claude/skills/run-locally/SKILL.md) | trying a change against a running server |
| [release](.claude/skills/release/SKILL.md) | a version is to be released |
| [write-adr](.claude/skills/write-adr/SKILL.md) | a decision is made, changed or dropped |
| [write-runbook](.claude/skills/write-runbook/SKILL.md) | operators will do something new, or differently |
| [update-plan-status](.claude/skills/update-plan-status/SKILL.md) | a planned piece of work was built, or left |

## Working style in this repo

- Read the ADR before changing what it decides. If the change goes against it, say so first.
- Run the narrowest test while working, and `make check` before saying that something is done. Say which suites did not run.
- Tests that need Docker or a provider's account are for the person to start.
- Show the output that a claim rests on.
