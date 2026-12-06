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

## Past fixes as properties

Each bug fixed before is pinned by a property over generated input
(`testing/quick`; tricky text from `internal/proptest`), not by the one case that
broke:

| fix | property | test |
|---|---|---|
| baa9865 / 36dc6c8 (open redirect after login) | `safeNext` never leads off the hub, whatever `next` is | `hub.TestSafeNextNeverLeaves` |
| upload naming (pasted into claude as one word) | the name part is letters, digits, `- _ .` only, after `-` / `.` | `server.TestUploadNameIsOneSafeWord` |
| 0f255f2 (refs across machines) | a shown ref finds its session (as shown, lower-case, `#N`, `N`) and no other | `model.TestRefRoundTrip` |
| colour stride | consecutive numbers never share a colour | `model.TestConsecutiveColorsDiffer` |
| e83aca1 (update check offered older releases) | `Newer` is a strict order; a release beats its pre-release | `selfupdate.TestNewerIsAnOrder` |
| messages / handoff-mcp keystrokes | what `plaintext.Check` passes starts with none of `/ ! # -`, has no control character, and passes again unchanged | `plaintext.TestCheckPassesOnlyPlainText` |
| model flag injection | an accepted model name is one plain argument, never a flag | `settings.TestValidModelIsOneSafeArgument` |
| 7b056ca (window title spilling onto the live pane) | the OSC filter gives the same output however the stream is chunked, only drops bytes ≥ 0x80 | `server.TestStrFilterStreams` |
| LoadTail (30 MB transcripts) | a tail read is exactly the end of a full read | `transcript.TestLoadTailIsASuffix` |

Mutation checks: making the OSC filter forget its state between writes, or letting
`plaintext.Check` accept a leading `-`, fails the property at once.
