---
name: add-config-setting
description: Add or change a setting in storelet's config, for the server, a bucket, a client or one kind of backend. Use when operators need to choose something that is fixed in the code, or a setting's default, limits or meaning is to change. Not for choosing values in somebody's own config (the runbooks and examples/ do that).
---

# Add a config setting

`internal/config/config.go` is the reference that people read, so a setting's comment is its documentation.

## When to use

Two operators would want different values, and both would be right. If one value is right for everybody, make it a constant. The limits in `internal/app` are constants for that reason.

## Before you start

Decide where it lives:

| It is about | It goes in |
|---|---|
| the server | `Config` in `internal/config/config.go` |
| one bucket | `Bucket`, in the same file |
| who may do what | `Client` or `Rule`, in the same file |
| one kind of backend | the adapter's own `Config`, which `internal/config` never sees |

Then decide its default. A config that worked yesterday must work today and mean the same.

## Steps

1. **Write the tests first.** In `internal/config/config_test.go`: the value in `full` arrives, the default is what you say, and each mistake is an error that names the setting (`TestMistakesNameTheSetting`). For an adapter's setting, use the adapter's tests.
2. **Add the field** with its yaml tag. Its comment says what it does, its default, and whether it is required. Use `Duration`, `Size` and `List`, which refuse a time without a unit and a size that is none.
3. **Set the default:** the server's in `defaults()`, a bucket's in `validate()`, an adapter's in its `withDefaults()`.
4. **Check it** in `validate()` or in the adapter's `New`. Refuse a value that cannot work, and say what would. Never repeat a secret in the message.
5. **If it is secret,** tag it `secret:"true"`. It is then refused in the file, and taken from the environment or from the file that `<setting>_file` names.
6. **Carry it to where it is used,** through `cmd/storelet`: `wire.go` or `operator.go`. Nothing under `internal/app` reads config.
7. **Show it** in the runbook of the task it belongs to, and in an example if most people need it. Add a line to `CHANGELOG.md`.

There is nothing to do for the environment: every setting that is not in a list can be set as `STORELET_<SETTING>`, with two underscores for each step down.

## Checks

```bash
go test ./internal/config ./cmd/storelet
STORELET_<SETTING>=nonsense storelet config check    # names the variable, and says what it wants
```

## Done when

- Leaving it out changes nothing for anybody.
- A wrong value stops the start, and the message is enough to put it right.
- The test for its effect fails when the code ignores the setting.
