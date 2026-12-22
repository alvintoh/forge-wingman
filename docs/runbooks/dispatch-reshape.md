# Reshaping the dispatch collection

The `dispatch` collection of the `forge-wingman` database held thirteen kinds of
record. Each now has its own path; `runner firestore-reshape` copies the old
documents there. Reads accept both paths and writes use the new ones, so the
copy can run after the deploy. The old paths are removed by the cleanup release
that follows.

| Old (`dispatch/`) | New |
|---|---|
| `notice-<id>` | `notices/<id>` |
| `webhook-<session id>` | `webhook_sessions/<session id>` |
| `session-<ticket id>` | `session_bindings/<ticket id>` |
| `rejected-<ticket>` | `rejected_tickets/<ticket>` |
| `unfound-<repo>#<number>` | `unfound_prs/<repo>#<number>` |
| `ruleset-required-<project>` | `ruleset_marks/<project>` |
| `ledger`, `breaker`, `poll`, `peak-mode`, `auto-merge`, `open-rewrites`, `phase-wake` | `settings/<same id>` |

## What it writes and never writes

It creates a document only where none exists at the new path, so a newer write
there wins and a second run copies nothing. It deletes nothing and overwrites
nothing. A `dispatch` document that matches no row above is listed as unmapped
and left alone. After a live run it re-reads every document it created and
fails, with a non-zero exit, if one is missing or differs from its source.

## Order

1. Merge the release and wait for `deploy-surface` and `deploy-dispatcher` to be
   green.
2. Rebuild and deploy the webhook by hand, as in step e of
   [firestore-single-database.md](firestore-single-database.md). Until it runs,
   the old webhook writes its markers at the old paths; the new readers see them.
3. Before the first poll on the new dispatcher image, pause the dispatcher
   scheduler and set the webhook ingress to `internal`, as in step a of that
   runbook, and confirm quiet as in its step b: no dispatcher execution and no
   run, fix-round or pr-review workflow in progress.

   ```
   gcloud run jobs executions list --job=forge-wingman-dispatcher --region=us-central1 --project=forge-wingman --limit=5
   ```

   ```
   gh run list --repo alvintoh/forge-wingman --status in_progress
   ```

   An old image still writes `dispatch/ledger`, which nothing reads once
   `settings/ledger` exists, so a settle by an old runner or dispatcher would
   be lost.
4. Dry run, read the counts, then run it live:

   ```
   WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-reshape -dry-run
   ```

   ```
   WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-reshape
   ```

5. Resume the scheduler and restore the webhook ingress to its configured value
   with the targeted webhook plan and apply of step e of that runbook.
6. Run it live a second time: every kind reads `copied=0`.

## Reading the output

One `firestoreReshapeKind` line per kind: `found` documents under `dispatch`,
`copied` created now (in a dry run, what a live run would create) and `present`
already at the new path. `firestoreReshapeUnmapped` names each id no kind owns.
`firestoreReshaped` with `verified=true` ends a clean live run.

## Undo

Nothing was deleted, and the old documents still read as a fallback. Delete a
wrong new document by hand and run the command again.

## After

The cleanup release removes the old paths and the fallback reads; it runs only
once this has been run live and the counts agree.
