# 0026 — All of the app's data lives in one database

- **Date:** 2026-12-22
- **Status:** accepted (owner, 2026-12-22) — lands through the single-database tickets (FRG-489 adds the database and the copy tool, FRG-491 moves the services and the IAM bindings, FRG-492 retires the old two)
- **Supersedes:** `0019`

## Context

`0019` put the owner's controls in a second Firestore database, `owner`, so an IAM condition could stop the runner writing them. Two things have changed. The names `(default)` and `owner` do not say which holds what, so reading the project means opening both. And Firestore draws the access boundary at the database, with no narrower scope, so the boundary costs a second database that is billed per operation because only one database per project gets the free quota.

## Decision

- **One Firestore database, `forge-wingman`, holds every collection the app uses**, including `projects` and `settings`, which were in `owner`. The data is copied with `runner firestore-copy`, counts and contents verified, before the services move.
- **The runner, webhook, plans-refresh, dispatcher and surface identities can then write the owner's controls** (`projects` and `settings`; the dispatcher and surface already did), and the pr-review identity can read them: each binding names the whole database, and Firestore draws no narrower boundary. The owner accepts this: the repository is single-owner, and the boundary protected against a bug or a prompt-injected agent changing the allowlist, which is now guarded by review of the code that writes it rather than by IAM.
- **IAM names the databases each identity may use**, replacing the "not the owner database" conditions, so a database created later is denied to every identity until a binding names it.
- **Collections are reshaped to one kind of record each** in a following ticket (one `settings` collection, one document per switch), inside the one database.

## Consequences

- One database to open, back up and reason about; no second-database free-quota cost.
- The runner can write the allowlist and phase state. A review that finds code writing them outside the surface is a defect.
- A database ID is fixed once created, so the old two are retired by copy and removal, never renamed.

## Alternatives

- **Keep both, renamed `forge-wingman-run` and `forge-wingman-system`:** keeps the boundary, but a database cannot be renamed, so it is the same copy migration for the same two databases.
- **Keep `owner` separate and move only `(default)`:** keeps the boundary and still leaves two databases with unclear names.
