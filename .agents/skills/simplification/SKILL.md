---
name: simplification
description: Review architecture for complexity. Use when removing concepts or coupling, simplifying a live workflow, or investigating unexplained growth in lines of code (LOC).
---

# Simplification

**What must be understood together to make a correct change?** Reduce that set. A review is read-only unless edits are authorized. Scale the work to the risk; a local cleanup does not need a design review or a report.

## Trace what exists

- Follow a real caller through durable writes and external effects to retries, takeover, and downstream consumers. Cross service, database, and client boundaries where the path does. Start with current code and its owning contracts. Verify upstream assumptions against the pinned version and check what existing tests actually pin.
- Separate correctness, security, and recovery obligations from current product commitments and concrete near-term needs. Call out accidental behavior and speculative needs. Ask the owner before changing product behavior.
- For each concept, fact, or check, ask: Who already knows this? Can two distinctions collapse? What breaks if we delete it outright? Two copies of a fact that must stay in sync are different from independent checks at different times or trust boundaries. Name what a check proves before removing it.

For example, a nonce reservation that could not have been broadcast may be releasable. A saved signed transaction that may have been broadcast before a crash still needs its identity and recovery path. Merging both into “pending” is unsafe if it lets takeover reuse the nonce without reconciling the old transaction.

## Propose the smallest cut

Prefer removing a responsibility or eliminating a need to agree. Moving the same state or decisions into a helper, framework, or client doesn't count. For each candidate, briefly give the evidence and affected paths, the smallest end-to-end cut, what cost disappears or moves, and what finding or failed check would rule it out. For consequential or uncertain cuts, ask another reviewer or agent to challenge the assumptions independently, especially the failure paths.

## Account for LOC changes

When reviewing a diff, compare additions and deletions against an explicit baseline across the affected scope, including new files, tests and fixtures, SQL and generated code, docs and tooling. Report dead-code removal and fixture changes separately from changes to live code. Explain LOC growth rather than treating it as a quota; never weaken tests to improve the count.

## When edits are authorized

Make one change at a time. Measure early and again at the endpoint.

Verify affected callers and recovery on either side of changed writes and external effects, including retry and takeover where relevant. Inspect the actual diff, then say why you'd keep, revise, or drop the cut before starting the next one. Report costs that moved and checks not run. If dropping the cut, undo only your own edits.
