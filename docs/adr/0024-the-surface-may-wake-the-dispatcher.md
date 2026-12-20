# 0024 — The surface may wake the dispatcher, so Refresh re-checks an unreachable repository

- **Date:** 2026-12-20
- **Status:** accepted — the owner chose it 2026-12-20; one ticket builds it with the project filter changes.

## Context

A repository's reachability is read only by the dispatcher, with its own GitHub token, on each
poll (`internal/dispatcher/reach.go`), and the owner's poll interval is 10 minutes. After the
owner fixes access on GitHub, the Projects card keeps the old "cannot read" note until the next
poll, and Refresh re-reads only what is stored. On 2026-12-20 parallax read 404 at 23:40 and the
owner had no way to ask for a new check.

The surface's own credential cannot stand in: it is the owner's merge token (`adr/0017`), a
different credential, so a read with it can succeed where the dispatcher's fails and would
report a repository reachable that every run then fails on.

## Decision

The surface's service account gets `roles/run.invoker` on the dispatcher job, the grant the
runner identity already holds for the two-stage build ("it wakes a poll and nothing else").
Refresh re-reads the page; while any listed project is unreachable it also wakes the
dispatcher, shows that project as checking, and reads again when the run ends. A wake always
polls and does not move the next scheduled poll (`cmd/dispatcher/main.go:258`).

## Consequences

- One more identity may start the dispatcher. A wake admits nothing the dispatcher would not
  admit on its schedule, so the gates are unchanged; the cost is one job run per such Refresh,
  inside Cloud Run's free tier at this volume.
- When every project is reachable, Refresh behaves as before: no wake, no GitHub call.
- Fixing access is still the owner's: Refresh only makes the dispatcher look again sooner.
