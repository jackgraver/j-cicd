# Architecture decision records

An ADR records one design decision that is hard to reverse: an on-disk
format, a wire protocol, a safety invariant, or a package boundary. Write
one before the code for anything that changes what the agent does to
production, breaks the agent protocol or a state format, or that the next
person would otherwise have to reconstruct from the diff. Smaller changes
only need a commit message that says why.

| # | Title | Status |
|---|---|---|
| [0001](0001-deploy-state-machine.md) | Agent deploy state machine, protocol and transport | Accepted |

## Conventions

- **File name:** `NNNN-short-slug.md`, numbered in order, never reused.
- **Status:** `Proposed` (open for discussion), then `Accepted` once its
  open questions are decided, then `Superseded by NNNN` or `Deprecated`.
  An accepted ADR is not rewritten to follow later changes of mind: write a
  new ADR that supersedes it, and update the old one's status line only.
  Fixing a mistake or adding something an implementer finds missing is
  fine; note it in the commit message.
- **Ground it in the code.** Describe today's behaviour with the names of
  the functions and files involved, and give the commit it was written
  against, so a reader can check the claims and see what changed since.
- **State invariants and test them.** A decision about correctness lists
  the properties that must hold (as ADR 0001's I1–I8 do) and says how the
  tests check them. The implementing PRs cite those invariants.
- **Tickets.** Name the j-task ticket that asked for the decision and the
  tickets that implement it. Implementing PRs link back to the ADR.
- Keep `CLAUDE.md` and `AGENT.md` describing what the code does *now*; the
  ADR describes what it will do. When the implementation lands, those docs
  are updated and the ADR stays as the reasoning.

## Template

```markdown
# ADR NNNN: Title

- **Status:** Proposed
- **Date:** YYYY-MM-DD
- **Ticket:** j-cicd-N. Implemented by j-cicd-M.
- **Affects:** packages, binaries, formats; say if anything breaks.

## Context

How it works today (with code references and the commit), and the gap.

## Decision

What will be built, numbered by concern. Interfaces as Go signatures,
formats as JSON examples, invariants as a list.

## Consequences

Gains, costs, and docs that become wrong.

## Alternatives considered

Each with the reason it was rejected.

## Open questions

Removed or answered (with the date agreed) before the status is Accepted.
```
