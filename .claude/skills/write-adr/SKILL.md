---
name: write-adr
description: Record a decision about storelet as an ADR, or supersede one. Use when choosing between ways to build something that others will have to live with, when a change goes against an existing ADR, or when somebody asks why storelet is as it is and nothing says so. Not for how to operate it (write-runbook), and not for what a function does (a comment).
---

# Write an ADR

## When to use

Somebody could reasonably have chosen otherwise, and undoing the choice later would cost something. A new dependency, a promise to callers and a limit of a provider all qualify. A name or a refactoring does not.

## Before you start

- Read [the index](../../../docs/adrs/README.md). If a record decides this already, either keep to it or supersede it. Do not write a second one beside it.
- Know the alternatives that were really weighed. If there were none, there was no decision.

## Steps

1. **Copy** [0000-template.md](../../../docs/adrs/0000-template.md) to the next free number: `docs/adrs/NNNN-the-decision-in-kebab-case.md`.
2. **Title it as the decision,** in a full sentence: "A link is always storelet's own address", and not "Links".
3. **Context:** what was true, and what forced a choice. Facts about a provider get the date they were read, and whether they were seen or only documented.
4. **Decision:** rules that a reviewer can hold a diff against. Name files, constants and values.
5. **Consequences:** the trade-offs are never empty.
6. **Alternatives:** each with the reason it lost, fairly told.
7. **How it shows up in the code:** the files, and the tests that fail if somebody breaks the rule. If no test does, write one, or say that nothing holds it.
8. **Add the row** to the index.
9. **To supersede:** the new record says so in its context. The old one changes in its status line only, "Superseded by [ADR-NNNN](NNNN-slug.md)", and in the index.

## Checks

- Every file, constant and test that it names exists: `grep -rn "TestTheName" --include='*_test.go' .`
- Somebody who was not there can tell from the Decision section alone whether a change breaks it.

## Done when

The record and its row are in, and the code comments that need the reason point to it by number.
