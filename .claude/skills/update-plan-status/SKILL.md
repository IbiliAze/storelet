---
name: update-plan-status
description: Bring docs/PLAN-STATUS.md up to date after a session of planned work on storelet. Use when a phase or a planned piece was built, changed or put off, when the plan and the code went different ways, or when a check that was open has been done, such as a run on a real provider. Not for the changelog (what users notice), and not for decisions (write-adr).
---

# Update the plan's status

[docs/PLAN.md](../../../docs/PLAN.md) stays as it was approved. [docs/PLAN-STATUS.md](../../../docs/PLAN-STATUS.md) is the record of what became of it. It is what the next person, or the next session, starts from.

## When to use

At the end of a piece of work that belongs to the plan, and whenever something under "Not checked yet" has been checked.

## Before you start

Have the output at hand: which suites ran, on what, and with what result. What you do not have, you write down as not checked.

## Steps

1. **The phase board:** set the state to "done", "done, with something open" or "not started", and say what is open.
2. **Deviations:** one row for each place where the code is not what the plan says, with the reason. Leave earlier rows alone.
3. **Decisions:** what was settled while building and has no ADR. If it needs one, write that and link it: [write-adr](../write-adr/SKILL.md).
4. **Not checked yet:** take out what has been checked, and add what has not.
5. **The session log,** newest last: what was built, which checks ran with their numbers, what was not checked, what comes next. Give the date.
6. **A run on a real provider** also changes the README's table, with its date.

## Checks

- Every number is from output that you have seen.
- Nothing names a private machine, account, host or person.

## Done when

Somebody who reads only this file knows what is finished, what is not, and what to do next.
