# Invariants

Rules ccdash relies on that no single function states, each checked by a test that
searches for a counterexample instead of trying a few hand-picked cases.

## Sessions in the database — `TestStateMachine` (`internal/db/statemachine_test.go`)

Random sequences of what the collector, the clients and MCP do to sessions (hook /
discovery upserts with random status and time, pin, project, project rename, manual
archive, AutoArchive, seen, roles, parents, titles, watch later), with the invariants
checked after every step:

- `num` is unique, and a session keeps its `num` forever;
- at most one project-orchestrator per project, and `projects.orchestrator` names a row
  that is one, in that project;
- AutoArchive never archives a pinned row, a project member or an active / idle session;
- an active session is never unseen; right after MarkSeen it isn't;
- pinned ⇔ `PinnedAt` set;
- a manual archive is never undone by the session coming back;
- `SetTitleIfEmpty` never replaces a title;
- after `RenameProject(from, to)` nothing is left under `from`.

CI runs 40 sequences of 60 steps; `CCDASH_SM_RUNS=1000` searches longer. A failure
prints the seed and the steps. 2026-12-06: 1,000 × 60 steps, no counterexample;
removing the "not pinned" condition from AutoArchive fails it at once.

## Secret masking — `TestStringMatchesRegexps` (`internal/redact`)

The fast path (`may` pre-checks) masks exactly what running every regexp masks —
25,000 generated strings per run plus `FuzzStringMatchesRegexps`. See
`docs/perf/hook.md`.
