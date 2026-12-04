# Handling one hook

What the collector spends on one hook event (PreToolUse / PostToolUse with a
6.5 KB tool output, cwd a git repository), measured against a throwaway
collector (`ccdash server` in its own HOME, 2,400 hooks paced under the rate
limit, loopback HTTP):

| | p50 | p90 | p99 | DB size after |
|---|---:|---:|---:|---:|
| v1.6.0 | 14.2 ms | 24.9 ms | 28.7 ms | 10.1 MB |
| now | 1.5 ms | 2.0 ms | 3.1 ms | 5.2 MB |

In process (no HTTP), the same mix went from ~14 ms to ~1 ms a hook.

Where it went, by CPU profile, in order:

1. **Secret masking** (`redact`): 12 regexps over every string of the payload were
   54 % of the CPU. Each pattern now asks a cheap question first — could it match at
   all (`AKIA`, `ghp_`, `sk-`, `bearer`…, ASCII case folded) — and the regexp runs
   only on a yes. The two runes a `(?i)` regexp matches as ASCII letters (K KELVIN
   SIGN ~ k, ſ LONG S ~ s) send a string down the full path. `TestStringMatchesRegexps`
   (25,000 generated strings) and `FuzzStringMatchesRegexps` check the result equals
   running every regexp; removing the fold-rune rule makes it fail in 0.1 s. A 6.5 KB
   payload: 3.5 ms → 0.24 ms.
2. **git** on every hook (`hook.sh` sends no git headers): three `git rev-parse` runs.
   `gitinfo.Cached` keeps the answer per cwd for 30 s.
3. **SQL parsing**: the SQLite driver prepared every statement on every call; the
   session upsert alone was ~40 % of what remained. `db.conn` caches prepared
   statements (by text, at most 256).
4. **fsync per commit**: `synchronous(NORMAL)` in WAL mode — no corruption on a crash;
   a power cut may lose the last commits.
5. **The stored payload**: each string in an `events` row is cut to 2 KB
   (`redact.JSONTrim`). Only `ccdash events` reads that column; whole tool outputs were
   558 MB of a 565 MB database on the work machine. The tool response was also masked
   a second time for a field nothing read.

Not changed: the database file already on disk (rows keep their payloads; a
`VACUUM` after deleting old payloads would shrink it — an operator's decision).

Next candidates: one transaction per hook instead of one per statement; the
title from the UserPromptSubmit hook instead of the 10 s discovery tick;
`hook.sh` itself (5 ms in the foreground: a shell, `cat`, `tr`).
