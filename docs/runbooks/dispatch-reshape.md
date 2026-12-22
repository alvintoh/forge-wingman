# Reshaping the dispatch collection

The `dispatch` collection of the `forge-wingman` database held thirteen kinds of
record. Each now has its own path. The copy ran while reads accepted both
paths; the cleanup below removes the old documents and the code that read them.

| Old (`dispatch/`) | New |
|---|---|
| `notice-<id>` | `notices/<id>` |
| `webhook-<session id>` | `webhook_sessions/<session id>` |
| `session-<ticket id>` | `session_bindings/<ticket id>` |
| `rejected-<ticket>` | `rejected_tickets/<ticket>` |
| `unfound-<repo>#<number>` | `unfound_prs/<repo>#<number>` |
| `ruleset-required-<project>` | `ruleset_marks/<project>` |
| `ledger`, `breaker`, `poll`, `peak-mode`, `auto-merge`, `open-rewrites`, `phase-wake` | `settings/<same id>` |

## The copy (done)

`runner firestore-reshape` copied each old document to its new path, creating
only where none existed, and was removed once the live copy had run and every
count agreed. Its record is in the history of this file and the git log.

## Cleanup

The release that removed the fallback reads also replaced the copy command with
`runner firestore-reshape-cleanup`. It deletes every document of the old
`dispatch` collection, and the retired `dispatch/autonomy` document with them,
only when each kind's old documents all exist at their new paths. When one does
not, or an id belongs to no kind, it refuses with a non-zero exit and deletes
nothing. Only presence at the new path is checked, not that the content is
equal: the singletons and notices legitimately change at the new path after the
backfill, so a content comparison would refuse every live run.

1. Confirm quiet: no dispatcher execution running and no run, fix-round or
   pr-review workflow in progress (step b of
   [firestore-single-database.md](firestore-single-database.md)). Pausing the
   scheduler is not required, but a delete can lose a write by a stale old image.

   ```
   gcloud run jobs executions list --job=forge-wingman-dispatcher --region=us-central1 --project=forge-wingman --limit=5
   ```

   ```
   gh run list --repo alvintoh/forge-wingman --status in_progress
   ```

2. Dry run. Each `firestoreCleanupKind` line gives `old` documents and how many
   are `atNew`. `firestoreCleanupReady` gives the count a live run would delete
   once they are equal for every kind; `firestoreCleanupNothingLeftToMove` reads
   only when no old document is left. `firestoreCleanupRetired` names the document deleted
   without a counterpart.

   ```
   WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-reshape-cleanup -dry-run
   ```

3. Run it live.

   ```
   WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-reshape-cleanup
   ```

4. Confirm the `dispatch` collection is empty: a second run logs `firestoreCleanupNothingLeftToMove`,
   and the Firestore console shows no `dispatch` collection in the
   `forge-wingman` database.

Undo: none. The new documents are the copies of record; restore a deleted old
one only from a backup.
