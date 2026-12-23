---
name: write-runbook
description: Write or correct a runbook for people who operate storelet. Use when a change gives operators something new to do, look at or worry about, when a runbook turned out wrong or incomplete, or after a problem that took thought to solve. Not for why something was decided (write-adr), and not for contributors (CONTRIBUTING.md).
---

# Write a runbook

## When to use

An operator has to do something, in an order, perhaps at a bad moment. If they only need to know a setting, its comment in `internal/config/config.go` is the place.

## Before you start

- Look through [the index](../../../docs/runbooks/README.md): most things belong in a runbook that is there already.
- **Do it once yourself,** on a throwaway setup, and keep the output. A step that nobody has done is marked as such.

## Steps

1. **Name it after the task or the trouble:** `move-a-bucket.md`, `uploads-that-do-not-complete.md`.
2. **Open with one or two sentences:** what it is for, and a link to the ADR that has the reasons.
3. **Number the steps.** Each starts with what to do, then the command. Write to "you", in plain British English.
4. **Say what they should see.** Paste real output, shortened, with nothing real in it: `example.com`, `<account id>`.
5. **Put dangers before the step** they belong to, never after it.
6. **Say how to go back,** and up to where that is possible.
7. **For trouble, start from what they see:** the message or the code, then the usual cause, then what to do. `uploads-that-do-not-complete.md` is an example.
8. **Add the row** to the index, and a link from where people will be when they need it.

## Checks

- Paste each command from the page, not from memory, and see it work.
- Each error code is in `api/openapi.yaml`, each setting in the config's reference, each flag in `--help`.
- A provider's screen or role is named as the provider names it today.

## Done when

Somebody who has never seen storelet's code could follow it alone, and would know at the end whether it had worked.
